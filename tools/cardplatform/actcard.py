#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""ActCard (actcard.xyz) public customer API + CDK card lease.

ActCard is a *card-code activation* service, not a balance-funded issuer:

  GET  /api/public/channels   -> channel_id + real-time stock
  POST /api/activate          -> activate one/many CDK codes, returns card data
  POST /api/query             -> query this system's activation history
  GET  /api/health            -> service health

There is no create-from-balance and no destroy/refund.  A card code is
consumed by activation and the resulting card has an `expires_at` time.
The lease manager therefore defaults to one Mistral bind per activated card.
"""
from __future__ import annotations

import hashlib
import json
import os
import time
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Dict, List, Optional

import requests

from .models import VirtualCard


class ActCardError(RuntimeError):
    pass


class ActCardNoStock(ActCardError):
    pass


@dataclass
class ActCardConfig:
    base_url: str = "https://actcard.xyz"
    timeout: int = 70
    proxy: str = ""


@dataclass
class ActCardChannel:
    id: str
    name: str = ""
    card_head: str = ""
    route_type: str = ""
    provider: str = ""
    stock: Optional[int] = None
    address_template_id: Optional[str] = None

    def to_dict(self) -> Dict[str, Any]:
        return {
            "id": self.id, "name": self.name, "card_head": self.card_head,
            "route_type": self.route_type, "provider": self.provider,
            "stock": self.stock,
            "address_template_id": self.address_template_id,
        }


@dataclass
class ActCardData:
    card_number: str = ""
    exp: str = ""
    cvc: str = ""
    card_type: str = ""
    limit: float = 0.0
    remaining_minutes: float = 0.0
    is_new: Optional[bool] = None
    billing_address: Dict[str, Any] = field(default_factory=dict)
    activated_at: str = ""
    expires_at: str = ""
    channel_id: str = ""
    channel_name: str = ""
    status: str = ""
    raw: Dict[str, Any] = field(default_factory=dict)

    def to_virtual_card(self) -> VirtualCard:
        return VirtualCard(
            number=self.card_number,
            cvv=self.cvc,
            valid_date=self.exp,
            card_type=self.card_type,
            request_id="",
            open_card_amount="",
            total_price=str(self.limit or ""),
            create_time=self.activated_at,
            billing_address=self.billing_address,
            raw=self.raw,
        )


@dataclass
class ActivateItem:
    ok: bool
    code: str
    attempts: int = 0
    existing: bool = False
    data: Optional[ActCardData] = None
    error: str = ""

    @property
    def code_id(self) -> str:
        return hashlib.sha256(self.code.encode("utf-8")).hexdigest()[:16]


@dataclass
class ActivateResult:
    ok: bool
    total: int
    success: int
    failed: int
    items: List[ActivateItem] = field(default_factory=list)


@dataclass
class QueryItem:
    ok: bool
    code: str
    status: str
    activated: bool
    message: str = ""
    data: Optional[ActCardData] = None


@dataclass
class QueryResult:
    ok: bool
    total: int
    activated: int
    unused: int
    invalid: int
    items: List[QueryItem] = field(default_factory=list)


class ActCardClient:
    def __init__(self, config: ActCardConfig, logger=None):
        self.cfg = config
        self.base = config.base_url.rstrip("/")
        self.log = logger
        self.s = requests.Session()
        self.s.headers.update({"Accept": "application/json"})
        if config.proxy:
            self.s.proxies = {"http": config.proxy, "https": config.proxy}

    # ------------------------------------------------------------------
    def _request(self, method: str, path: str, payload: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        try:
            r = self.s.request(method, self.base + path, json=payload,
                               timeout=self.cfg.timeout)
        except Exception as exc:
            raise ActCardError("ActCard request failed {}: {}".format(path, exc)) from exc
        if r.status_code == 409:
            raise ActCardNoStock("ActCard 渠道无库存（HTTP 409）；不要消耗卡密重试")
        if r.status_code == 400:
            raise ActCardError("ActCard 400: {}".format(r.text[:300]))
        if r.status_code == 404:
            raise ActCardError("ActCard 404: 接口不存在")
        if r.status_code >= 500:
            raise ActCardError("ActCard {}: {}".format(r.status_code, r.text[:300]))
        try:
            data = r.json()
        except Exception as exc:
            raise ActCardError("ActCard 非 JSON 响应 {}: {}".format(
                r.status_code, r.text[:300])) from exc
        if not data.get("ok"):
            raise ActCardError("ActCard 业务失败: {}".format(data.get("message", "")))
        return data

    @staticmethod
    def _codes(codes) -> Any:
        if isinstance(codes, str):
            return codes
        if isinstance(codes, (list, tuple)):
            return [str(x) for x in codes if str(x).strip()]
        raise ActCardError("codes 必须是字符串或字符串数组")

    # ------------------------------------------------------------------
    def health(self) -> Dict[str, Any]:
        return self._request("GET", "/api/health")

    def channels(self) -> List[ActCardChannel]:
        data = self._request("GET", "/api/public/channels")
        out = []
        for row in data.get("channels") or []:
            out.append(ActCardChannel(
                id=str(row.get("id", "")),
                name=str(row.get("name", "")),
                card_head=str(row.get("card_head", "")),
                route_type=str(row.get("route_type", "")),
                provider=str(row.get("provider", "")),
                stock=row.get("stock"),
                address_template_id=row.get("address_template_id"),
            ))
        return out

    def activate(self, codes, channel_id: str, limit: int = 1,
                 delay_ms: int = 120) -> ActivateResult:
        if not channel_id:
            raise ActCardError("channel_id 不能为空")
        payload = {
            "codes": self._codes(codes),
            "channel_id": channel_id,
            "limit": max(1, min(20, int(limit))),
            "delayMs": max(0, int(delay_ms)),
        }
        data = self._request("POST", "/api/activate", payload)
        items = []
        for row in data.get("items") or []:
            items.append(ActivateItem(
                ok=bool(row.get("ok")),
                code=str(row.get("code", "")),
                attempts=int(row.get("attempts") or 0),
                existing=bool(row.get("existing")),
                data=self._card_data(row.get("data")),
                error=str(row.get("error", "")),
            ))
        return ActivateResult(
            ok=bool(data.get("ok")),
            total=int(data.get("total") or 0),
            success=int(data.get("success") or 0),
            failed=int(data.get("failed") or 0),
            items=items,
        )

    def query(self, codes) -> QueryResult:
        data = self._request("POST", "/api/query", {"codes": self._codes(codes)})
        items = []
        for row in data.get("items") or []:
            items.append(QueryItem(
                ok=bool(row.get("ok")),
                code=str(row.get("code", "")),
                status=str(row.get("status", "")),
                activated=bool(row.get("activated")),
                message=str(row.get("message", "")),
                data=self._card_data(row.get("data")),
            ))
        return QueryResult(
            ok=bool(data.get("ok")),
            total=int(data.get("total") or 0),
            activated=int(data.get("activated") or 0),
            unused=int(data.get("unused") or 0),
            invalid=int(data.get("invalid") or 0),
            items=items,
        )

    @staticmethod
    def _card_data(row: Optional[Dict[str, Any]]) -> Optional[ActCardData]:
        if not row:
            return None
        return ActCardData(
            card_number=str(row.get("card_number") or ""),
            exp=str(row.get("exp") or ""),
            cvc=str(row.get("cvc") or ""),
            card_type=str(row.get("card_type") or ""),
            limit=float(row.get("limit") or 0),
            remaining_minutes=float(row.get("remaining_minutes") or 0),
            is_new=row.get("is_new"),
            billing_address=row.get("billing_address") or {},
            activated_at=str(row.get("activated_at") or ""),
            expires_at=str(row.get("expires_at") or ""),
            channel_id=str(row.get("channel_id") or ""),
            channel_name=str(row.get("channel_name") or ""),
            status=str(row.get("status") or ""),
            raw=row,
        )


# ---------------------------------------------------------------------------
# CDK lease
# ---------------------------------------------------------------------------
@dataclass
class CdkLeaseConfig:
    channel_id: str = ""
    preferred_card_head: str = ""
    codes_file: str = "secrets/actcard_codes.txt"
    state_file: str = "data/actcard_codes.json"
    max_binds: int = 1
    max_attempts: int = 3
    min_remaining_minutes: float = 2.0
    timeout: int = 70


@dataclass
class CdkLease:
    card: VirtualCard
    code_id: str
    channel_id: str
    activated_at: str = ""
    expires_at: str = ""
    binds: int = 0
    max_binds: int = 1
    billing_address: Dict[str, Any] = field(default_factory=dict)

    def minutes_left(self) -> Optional[float]:
        if not self.expires_at:
            return None
        try:
            s = self.expires_at.replace("Z", "+00:00")
            return (datetime.fromisoformat(s) - datetime.now(timezone.utc)).total_seconds() / 60.0
        except Exception:
            return None

    def expired(self) -> bool:
        left = self.minutes_left()
        return left is not None and left <= 0


class CdkLeaseError(ActCardError):
    pass


class CdkLeaseManager:
    def __init__(self, client: ActCardClient, config: CdkLeaseConfig, logger=None):
        self.client = client
        self.cfg = config
        self.log = logger
        self.current: Optional[CdkLease] = None
        self._state_path = Path(config.state_file).expanduser()
        self._codes_path = Path(config.codes_file).expanduser()
        self._state = self._load_state()

    # ------------------------------------------------------------------
    def _info(self, msg: str) -> None:
        if self.log:
            self.log.info(msg)
        else:
            print(msg, flush=True)

    def _warn(self, msg: str) -> None:
        if self.log:
            self.log.warn(msg)
        else:
            print("WARN " + msg, flush=True)

    def _load_state(self) -> Dict[str, Any]:
        try:
            data = json.loads(self._state_path.read_text(encoding="utf-8"))
            if isinstance(data, dict):
                return data
        except Exception:
            pass
        return {"codes": {}}

    def _save_state(self) -> None:
        try:
            self._state_path.parent.mkdir(parents=True, exist_ok=True)
            self._state_path.write_text(json.dumps(self._state, ensure_ascii=False, indent=1),
                                        encoding="utf-8")
            os.chmod(self._state_path, 0o600)
        except Exception as exc:
            self._warn("保存 ActCard 卡密状态失败: {}".format(exc))

    @staticmethod
    def _code_id(code: str) -> str:
        return hashlib.sha256(code.encode("utf-8")).hexdigest()[:16]

    def _load_codes(self) -> List[str]:
        if not self._codes_path.is_file():
            return []
        out = []
        seen = set()
        for line in self._codes_path.read_text(encoding="utf-8").splitlines():
            code = line.strip()
            if not code or code.startswith("#"):
                continue
            if code in seen:
                continue
            seen.add(code)
            out.append(code)
        return out

    def _available_codes(self) -> List[str]:
        used = self._state.get("codes") or {}
        out = []
        for code in self._load_codes():
            cid = self._code_id(code)
            st = used.get(cid) or {}
            if st.get("status") in ("used", "failed"):
                continue
            out.append(code)
        return out

    def _choose_channel(self) -> ActCardChannel:
        channels = self.client.channels()
        if not channels:
            raise CdkLeaseError("ActCard 没有返回任何渠道")
        if self.cfg.channel_id:
            for ch in channels:
                if ch.id == self.cfg.channel_id:
                    if ch.stock is not None and ch.stock <= 0:
                        raise ActCardNoStock("指定渠道 {} 当前无库存".format(ch.id))
                    return ch
            raise CdkLeaseError("配置的 channel_id 不在渠道列表中: {}".format(
                self.cfg.channel_id))
        candidates = []
        for ch in channels:
            if ch.stock is None or ch.stock > 0:
                candidates.append(ch)
        if self.cfg.preferred_card_head:
            for ch in candidates:
                if ch.card_head == self.cfg.preferred_card_head:
                    return ch
        if not candidates:
            raise ActCardNoStock("ActCard 所有渠道当前无库存（stock=0）；不要重试消耗卡密")
        return candidates[0]

    # ------------------------------------------------------------------
    def ensure(self) -> CdkLease:
        if self.current:
            if self.current.expired():
                self._info("ActCard 卡已到期，丢弃当前卡")
                self.current = None
            elif self.current.binds < self.current.max_binds:
                return self.current
            else:
                self.current = None
        return self.activate_next()

    def activate_next(self) -> CdkLease:
        codes = self._available_codes()
        if not codes:
            raise CdkLeaseError("没有可用卡密；请在 {} 追加卡密".format(self._codes_path))
        channel = self._choose_channel()
        attempts = 0
        last_error = ""
        while codes and attempts < self.cfg.max_attempts:
            code = codes.pop(0)
            attempts += 1
            cid = self._code_id(code)
            self._info("ActCard 激活卡密 {} 渠道 {} 库存 {}".format(
                cid, channel.id, channel.stock))
            try:
                res = self.client.activate([code], channel.id, 1, 120)
            except ActCardNoStock:
                raise
            except Exception as exc:
                last_error = str(exc)
                self._mark(cid, "failed", error=last_error[:300])
                continue
            if not res.items:
                last_error = "ActCard 激活响应没有 items"
                self._mark(cid, "failed", error=last_error)
                continue
            item = res.items[0]
            if not item.ok or not item.data or not item.data.card_number:
                last_error = item.error or "ActCard 激活失败（无卡号）"
                self._mark(cid, "failed", error=last_error[:300])
                continue
            d = item.data
            card = d.to_virtual_card()
            lease = CdkLease(
                card=card,
                code_id=cid,
                channel_id=d.channel_id or channel.id,
                activated_at=d.activated_at,
                expires_at=d.expires_at,
                binds=0,
                max_binds=self.cfg.max_binds,
                billing_address=d.billing_address or {},
            )
            left = lease.minutes_left()
            if left is not None and left < self.cfg.min_remaining_minutes:
                self._warn("ActCard 卡实际剩余 {:.1f} 分钟（remaining_minutes={} 是原始时长），低于阈值，换下一个卡密".format(
                    left, d.remaining_minutes))
                self._mark(cid, "expired", channel_id=lease.channel_id,
                           last4=card.last4, expires_at=lease.expires_at,
                           error="remaining below threshold")
                last_error = "card expires too soon"
                continue
            self._mark(cid, "used", channel_id=lease.channel_id,
                       last4=card.last4, expires_at=lease.expires_at,
                       activated_at=lease.activated_at)
            self.current = lease
            self._info("ActCard 已激活 {} 有效期 {} 到期 {}（实际剩余 {:.1f} 分钟）剩余可绑 {} 次".format(
                card.masked(), card.expiry, lease.expires_at,
                left if left is not None else -1, lease.max_binds))
            return lease
        raise CdkLeaseError("ActCard 连续 {} 个卡密激活失败: {}".format(attempts, last_error))

    def _mark(self, code_id: str, status: str, **kw) -> None:
        codes = self._state.setdefault("codes", {})
        row = codes.setdefault(code_id, {})
        row.update({"status": status, "updated_at": datetime.now(timezone.utc).isoformat()})
        row.update(kw)
        self._save_state()

    def record_bind(self) -> None:
        if not self.current:
            raise CdkLeaseError("no active ActCard lease")
        self.current.binds += 1
        self._info("ActCard {} 已绑定 {}/{} 次".format(
            self.current.card.masked(), self.current.binds, self.current.max_binds))
        if self.current.binds >= self.current.max_binds:
            self._info("ActCard {} 达到绑定上限（卡不可销毁，等待自然到期）".format(
                self.current.card.masked()))

    def close(self) -> Optional[Dict[str, Any]]:
        # CDK cards cannot be refunded/destroyed; leave it to expire.
        cur = self.current
        self.current = None
        if cur:
            return {"last4": cur.card.last4, "expires_at": cur.expires_at,
                    "note": "actcard card cannot be destroyed; natural expiry"}
        return None
