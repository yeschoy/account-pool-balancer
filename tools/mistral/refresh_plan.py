#!/usr/bin/env python3
"""刷新 Mistral 账号的订阅套餐。

输入（stdin JSON）:
  {"accounts":[{"id":"candidate-id","email":"a@b","session":{storage_state}}]}

输出（stdout 单行 JSON）:
  {"ok":true,"accounts":N,"results":[
     {"id","email","plan","status","renew","is_billing_setup",
      "is_payment_setup","error"}]}

识别依据（2026-12-14 实测）:
  GET /api/local-trpc/billing.subscriptions.get?input={"json":{"planType":"CHAT"}}
  planType 枚举：API | CHAT | ON_PREMISE | LICENSE | MISTRAL_CODE
  没有订阅时返回 null；CHAT 有值 = Pro（LeChat/Vibe）订阅。
  billing.info 提供 is_billing_setup / is_payment_setup。
"""
from __future__ import annotations

import json
import os
import sys

sys.path.insert(0, os.environ.get("MISTRAL_WORKER_ROOT")
                or os.path.join(os.path.dirname(__file__), "signup"))
import time
from typing import Any

import requests

BASE = "https://admin.mistral.ai"
UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
      "AppleWebKit/537.36 (KHTML, like Gecko) "
      "Chrome/142.0.0.0 Safari/537.36")
NULL_INPUT = {"json": None, "meta": {"values": ["undefined"], "v": 1}}
PLAN_TYPES = ["CHAT", "API", "ON_PREMISE", "LICENSE", "MISTRAL_CODE"]
_GW = None

PLAN_LABEL = {
    "CHAT": "Pro",
    "API": "API",
    "ON_PREMISE": "On-premise",
    "LICENSE": "License",
    "MISTRAL_CODE": "Mistral Code",
}


def session_from_state(state: dict) -> requests.Session:
    s = requests.Session()
    for c in state.get("cookies") or []:
        try:
            s.cookies.set(c.get("name", ""), c.get("value", ""),
                          domain=c.get("domain", ""),
                          path=c.get("path", "/"))
        except Exception:
            continue
    s.headers.update({
        "User-Agent": UA,
        "Accept": "application/json",
        "Referer": BASE + "/organization/billing",
        "Origin": BASE,
        "x-trpc-source": "nextjs-react",
    })
    proxy = (os.environ.get("UNBIND_PROXY") or "").strip()
    if proxy:
        s.proxies = {"http": proxy, "https": proxy}
    return s


def tget(s: requests.Session, proc: str, payload: Any) -> Any:
    r = s.get(f"{BASE}/api/local-trpc/{proc}",
              params={"input": json.dumps(payload, separators=(",", ":"))},
              timeout=40)
    if r.status_code != 200:
        raise RuntimeError(f"{proc} HTTP {r.status_code}: {r.text[:160]}")
    return r.json().get("result", {}).get("data", {}).get("json")


def summarize(subs: dict) -> tuple[str, str, str]:
    for key in PLAN_TYPES:
        obj = subs.get(key)
        if not obj:
            continue
        status = str(obj.get("status") or "")
        renew = (obj.get("current_period_end")
                 or obj.get("currentPeriodEnd")
                 or obj.get("renew_at") or "")
        return PLAN_LABEL.get(key, key), status, str(renew)
    return "Free", "", ""


def refresh_one(acct: dict, _retry: bool = True) -> dict:
    out = {"id": acct.get("id", ""), "email": acct.get("email", ""),
           "plan": "", "status": "", "renew": "",
           "is_billing_setup": False, "is_payment_setup": False,
           "error": ""}
    state = acct.get("session") or {}
    if not state.get("cookies"):
        out["error"] = "no session cookies"
        return out
    try:
        s = session_from_state(state)
        proxy = (acct.get("proxy") or "").strip()
        if proxy:
            # 走和浏览器相同的 ChainGateway：requests -> 本地 SOCKS ->
            # zooproxy -> admin，保证出口 IP 与账号绑定一致。
            from core.chain_gateway import GatewayPool
            global _GW
            if _GW is None:
                _GW = GatewayPool(
                    pre_proxy=os.environ.get("MISTRAL_PRE_PROXY", "").strip())
            local = _GW.get(proxy).replace("socks5://", "socks5h://")
            s.proxies = {"http": local, "https": local}
        subs = {}
        for plan in PLAN_TYPES:
            subs[plan] = tget(s, "billing.subscriptions.get",
                              {"json": {"planType": plan}})
        plan, status, renew = summarize(subs)
        out["plan"], out["status"], out["renew"] = plan, status, renew
        info = tget(s, "billing.info", NULL_INPUT) or {}
        out["is_billing_setup"] = bool(info.get("is_billing_setup"))
        out["is_payment_setup"] = bool(info.get("is_payment_setup"))
    except Exception as e:
        if _retry:
            time.sleep(2)
            return refresh_one(acct, _retry=False)
        out["error"] = f"{type(e).__name__}: {e}"[:200]
    return out


def main() -> int:
    try:
        req = json.load(sys.stdin)
    except Exception as e:
        print(json.dumps({"ok": False, "error": f"bad input: {e}"}))
        return 2
    accounts = req.get("accounts") or []
    results = [refresh_one(a) for a in accounts]
    print(json.dumps({"ok": True, "accounts": len(results),
                      "results": results}, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
