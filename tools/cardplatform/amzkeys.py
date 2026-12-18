#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""AmzKeys virtual-card API client.

Docs: https://amzkeys.com/?c=apiDoc (login required; public test credentials
are on the page).  Test host: https://testapi.amzkeys.com
Production host is provided by the merchant dashboard.

Protocol (v1.0):
  POST JSON, UTF-8
  public params: app_id, app_key, request_no, timestamp, sign_type=RSA2,
                 requestBody (JSON string), sign
  sign = base64(SHA256WithRSA(sorted(non-empty params except sign)))
  response: {"code": "10000", "msg": "SUCCESS", "responseBody": ...}

`ram` is a 16-char AES key, encrypted with the merchant RSA private key
(PKCS#1 v1.5) and base64-encoded.  Encrypted `item` fields are
base64(AES-128-CFB(item, key, iv="SADEUT78WE23HGKW")).
"""
from __future__ import annotations

import base64
import json
import random
import time
from dataclasses import dataclass
from typing import Any, Dict, List, Optional

import requests

from .models import (
    AccountBalance,
    CreateTask,
    InvalidResult,
    TaskResult,
    VirtualCard,
)
from .signing import (
    AES_IV,
    RSA2Signer,
    aes_decrypt_item,
    canonical_string,
    random_aes_key,
)


class AmzKeysError(RuntimeError):
    pass


class AmzKeysIPError(AmzKeysError):
    """HTTP 403 from nginx: the source IP is not in the merchant allowlist."""


@dataclass
class AmzKeysConfig:
    base_url: str = "https://testapi.amzkeys.com"
    app_id: str = ""
    app_key: str = ""
    private_key_path: str = ""
    timeout: int = 30
    proxy: str = ""
    # rsa_private: base64(RSA private-key encrypt(aes_key))  [doc wording]
    # plain:       send the 16-char AES key as-is (fallback for platforms
    #              that only use ram as a shared secret)
    ram_mode: str = "rsa_private"


class AmzKeysClient:
    def __init__(self, config: AmzKeysConfig, logger=None):
        self.cfg = config
        self.log = logger
        self.base = config.base_url.rstrip("/")
        self.signer = RSA2Signer(config.private_key_path)
        self.s = requests.Session()
        if config.proxy:
            self.s.proxies = {"http": config.proxy, "https": config.proxy}
        self.s.headers.update({"Content-Type": "application/json"})

    # ------------------------------------------------------------------
    # protocol
    # ------------------------------------------------------------------
    def _request_no(self) -> str:
        return (str(int(time.time() * 1000)) + str(random.randint(100, 999)))[:20]

    def _ram(self, aes_key: str) -> str:
        if self.cfg.ram_mode == "plain":
            return aes_key
        enc = self.signer.private_encrypt(aes_key.encode("utf-8"))
        return base64.b64encode(enc).decode("ascii")

    def _post(self, path: str, body: Dict[str, Any]) -> Any:
        request_body = json.dumps(body, separators=(",", ":"), ensure_ascii=False)
        params: Dict[str, Any] = {
            "app_id": self.cfg.app_id,
            "app_key": self.cfg.app_key,
            "request_no": self._request_no(),
            "timestamp": time.strftime("%Y-%m-%d %H:%M:%S"),
            "sign_type": "RSA2",
            "requestBody": request_body,
        }
        params["sign"] = self.signer.sign_text(canonical_string(params))
        try:
            r = self.s.post(self.base + path, json=params, timeout=self.cfg.timeout)
        except Exception as exc:
            raise AmzKeysError("request failed {}: {}".format(path, exc)) from exc

        if r.status_code == 403:
            raise AmzKeysIPError(
                "403 from amzkeys nginx: source IP is not whitelisted "
                "(add the production IP in the merchant dashboard)"
            )
        if r.status_code != 200:
            raise AmzKeysError("HTTP {} {}: {}".format(
                r.status_code, path, r.text[:300]))
        try:
            payload = r.json()
        except Exception as exc:
            raise AmzKeysError("non-json response {}: {}".format(path, r.text[:300])) from exc

        code = str(payload.get("code", ""))
        # PDF 1.3 says 200, all examples use 10000; accept both.
        if code not in ("10000", "200"):
            raise AmzKeysError("amzkeys {} code={} msg={}".format(
                path, code, payload.get("msg", "")))
        return payload.get("responseBody")

    # ------------------------------------------------------------------
    # account / card metadata
    # ------------------------------------------------------------------
    def account_balance(self) -> List[AccountBalance]:
        body = self._post("/api/v1/account/balance", {}) or []
        out = []
        for row in body:
            out.append(AccountBalance(
                currency=str(row.get("currency", "")),
                available=str(row.get("available_amount", "")),
                frozen=str(row.get("frozen_amount", "")),
            ))
        return out

    def card_types(self) -> List[Dict[str, Any]]:
        return self._post("/api/v1/card/getCardTypes", {}) or []

    def recharge_methods(self) -> List[Dict[str, Any]]:
        return self._post("/api/v1/account/rechargeMethods", {}) or []

    def account_records(self, start_date: str, end_date: str,
                        page_size: int = 100, page_no: int = 1) -> Any:
        return self._post("/api/v1/account/record", {
            "start_date": start_date,
            "end_date": end_date,
            "page_size": page_size,
            "page_no": page_no,
        })

    # ------------------------------------------------------------------
    # create / task / cards
    # ------------------------------------------------------------------
    def create_card(self, card_type: int, amount: float, number: int = 1,
                    account_type: str = "USD", remark: str = "",
                    bill_address: Optional[Dict[str, Any]] = None) -> CreateTask:
        body: Dict[str, Any] = {
            "card_type": int(card_type),
            "number": int(number),
            "amount": float(amount),
            "account_type": account_type,
        }
        if remark:
            body["remark"] = remark
        if bill_address:
            body["bill_address_type"] = 1
            body["bill_address"] = bill_address
        data = self._post("/api/v1/card/create", body) or {}
        return CreateTask(task_id=str(data.get("task_id", "")),
                          order_no=str(data.get("order_no", "")))

    def recharge_card(self, card_type: int, request_id: str, amount: float,
                      account_type: str = "USD") -> CreateTask:
        data = self._post("/api/v1/card/recharge", {
            "card_type": int(card_type),
            "request_id": str(request_id),
            "amount": float(amount),
            "account_type": account_type,
        }) or {}
        return CreateTask(task_id=str(data.get("task_id", "")),
                          order_no=str(data.get("order_no", "")))

    def task_detail(self, task_id: str, task_type: int,
                    aes_key: str) -> TaskResult:
        data = self._post("/api/v1/card/taskDetail", {
            "task_type": int(task_type),
            "task_id": int(task_id),
            "ram": self._ram(aes_key),
        }) or {}
        item = data.get("item")
        raw = None
        cards: List[VirtualCard] = []
        if item and int(task_type) == 2:
            # Recharge task item is plain JSON (not encrypted) per PDF 2.2.
            if isinstance(item, str):
                try:
                    raw = json.loads(item)
                except Exception:
                    raw = item
            else:
                raw = item
            return TaskResult(
                task_id=str(data.get("task_id", task_id)),
                task_status=str(data.get("task_status", "")),
                cards=[], raw_item=raw,
            )
        if item:
            plain = aes_decrypt_item(item, aes_key, AES_IV)
            try:
                raw = json.loads(plain.decode("utf-8"))
            except Exception:
                raw = plain.decode("utf-8", "replace")
            if isinstance(raw, dict):
                raw_list = [raw]
            elif isinstance(raw, list):
                raw_list = raw
            else:
                raw_list = []
            for row in raw_list:
                if isinstance(row, dict) and row.get("card_no"):
                    cards.append(VirtualCard(
                        number=str(row.get("card_no", "")),
                        cvv=str(row.get("cvv", "")),
                        valid_date=str(row.get("valid_date", "")),
                        card_type=row.get("card_type", ""),
                        request_id=str(row.get("request_id", "")),
                        open_card_amount=str(row.get("open_card_amount", "")),
                        total_price=str(row.get("total_price", "")),
                        create_time=str(row.get("create_time", "")),
                        raw=row,
                    ))
        return TaskResult(
            task_id=str(data.get("task_id", task_id)),
            task_status=str(data.get("task_status", "")),
            cards=cards,
            raw_item=raw,
        )

    def card_balance(self, request_id: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/balance", {
            "request_id": str(request_id),
        }) or {}

    def update_balance(self, request_id: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/updateBalance", {
            "request_id": str(request_id),
        }) or {}

    def get_card_list(self, page_no: int = 1, page_size: int = 10,
                      aes_key: Optional[str] = None,
                      card_status: Optional[int] = None) -> Dict[str, Any]:
        key = aes_key or random_aes_key()
        body: Dict[str, Any] = {
            "page_no": int(page_no),
            "page_size": int(page_size),
            "ram": self._ram(key),
        }
        if card_status is not None:
            body["card_status"] = int(card_status)
        data = self._post("/api/v1/card/getCardList", body) or {}
        item = data.get("item")
        cards: List[Dict[str, Any]] = []
        if item:
            plain = aes_decrypt_item(item, key, AES_IV)
            try:
                parsed = json.loads(plain.decode("utf-8"))
            except Exception:
                parsed = []
            if isinstance(parsed, dict):
                cards = parsed.get("list") or parsed.get("items") or []
            elif isinstance(parsed, list):
                cards = parsed
        return {"cards": cards, "raw": data}

    def invalid_card(self, request_id: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/invalid", {
            "request_id": str(request_id),
        }) or {}

    def invalid_detail(self, request_id: str) -> InvalidResult:
        data = self._post("/api/v1/card/getInvalidDetail", {
            "request_id": str(request_id),
        }) or {}
        return InvalidResult(
            status=str(data.get("status", data.get("card_status", ""))),
            available_balance=str(data.get("available_balance", "")),
            update_time=str(data.get("update_time", "")),
        )

    def update_remark(self, request_id: str, remark: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/updateRemark", {
            "request_id": str(request_id),
            "remark": remark,
        }) or {}

    def auth_codes(self) -> List[Dict[str, Any]]:
        return self._post("/api/v1/authorization/authCode", {}) or []

    # ------------------------------------------------------------------
    # PDF 1.6 / 3.x endpoints
    # ------------------------------------------------------------------
    def transactions(self, start_date: str, end_date: str,
                     request_id: str = "", page_no: int = 1,
                     page_size: int = 20) -> Any:
        body: Dict[str, Any] = {
            "start_date": start_date,
            "end_date": end_date,
            "page_no": int(page_no),
            "page_size": int(page_size),
        }
        if request_id:
            body["request_id"] = str(request_id)
        return self._post("/api/v1/transactions/get", body)

    def get_invalid_list(self, request_id: str, start_date: str, end_date: str,
                         operator_type: str = "") -> Any:
        body: Dict[str, Any] = {
            "request_id": str(request_id),
            "start_date": start_date,
            "end_date": end_date,
        }
        if operator_type:
            body["type"] = str(operator_type)
        return self._post("/api/v1/card/getInvalidList", body)

    def small_deductions(self, start_date: str, end_date: str,
                         page_size: int = 20, page_no: int = 1) -> Any:
        return self._post("/api/v1/deduction/small", {
            "start_date": start_date,
            "end_date": end_date,
            "page_size": int(page_size),
            "page_no": int(page_no),
        })

    def authorization_deductions(self, start_date: str, end_date: str,
                                 page_size: int = 20, page_no: int = 1,
                                 request_id: str = "") -> Any:
        body: Dict[str, Any] = {
            "start_date": start_date,
            "end_date": end_date,
            "page_size": int(page_size),
            "page_no": int(page_no),
        }
        if request_id:
            body["request_id"] = str(request_id)
        return self._post("/api/v1/deduction/authorization", body)

    def frozen(self, request_id: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/frozen", {
            "request_id": str(request_id),
        }) or {}

    def get_frozen(self, task_id: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/getFrozen", {
            "task_id": str(task_id),
        }) or {}

    def unfrozen(self, request_id: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/unfrozen", {
            "request_id": str(request_id),
        }) or {}

    def get_unfrozen(self, task_id: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/getUnfrozen", {
            "task_id": str(task_id),
        }) or {}

    # ------------------------------------------------------------------
    # transfer balance
    # ------------------------------------------------------------------
    def transfer_balance(self, request_id: str, amount: float) -> Dict[str, Any]:
        return self._post("/api/v1/card/transferBalance", {
            "request_id": str(request_id),
            "transfer_amount": float(amount),
        }) or {}

    def transfer_detail(self, task_id: str) -> Dict[str, Any]:
        return self._post("/api/v1/card/transferBalanceDetail", {
            "task_id": str(task_id),
        }) or {}
