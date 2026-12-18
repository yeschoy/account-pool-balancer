#!/usr/bin/env python3
"""批量取消 Mistral Pro 订阅（仅用于已入池账号）。

输入（stdin JSON）:
  {"accounts":[{"id":"candidate-id","email":"a@b","proxy":"socks5://...","session":{storage_state}}]}

输出（stdout 单行 JSON）:
  {"ok":true,"accounts":N,"results":[
     {"id","email","ok","status","error"}]}

接口（来自 HAR 实测）:
  POST /api/local-trpc/billing.subscriptions.unsubscribe
       {"json":{"planType":"CHAT","refund":true}}
  取消后 billing.subscriptions.get planType=CHAT 返回 null。
"""
from __future__ import annotations

import json
import os
import random
import sys
import time

sys.path.insert(0, os.environ.get("MISTRAL_WORKER_ROOT")
                or os.path.join(os.path.dirname(__file__), "signup"))
sys.path.insert(0, os.path.dirname(__file__))

from refresh_plan import session_from_state, tget  # noqa: E402
from core.chain_gateway import GatewayPool  # noqa: E402

BASE = "https://admin.mistral.ai"
_GW = None


def set_proxy(s, proxy: str):
    global _GW
    if not proxy:
        return
    if _GW is None:
        _GW = GatewayPool(pre_proxy=os.environ.get("MISTRAL_PRE_PROXY", "").strip())
    local = _GW.get(proxy).replace("socks5://", "socks5h://")
    s.proxies = {"http": local, "https": local}


def tpost(s, proc: str, payload):
    r = s.post(f"{BASE}/api/local-trpc/{proc}", json=payload, timeout=40,
               headers={"Content-Type": "application/json"})
    if r.status_code != 200:
        raise RuntimeError(f"{proc} HTTP {r.status_code}: {r.text[:160]}")
    return r.json()


def unsubscribe_one(acct: dict, retry: bool = True) -> dict:
    out = {"id": acct.get("id", ""), "email": acct.get("email", ""),
           "ok": False, "status": "", "error": ""}
    state = acct.get("session") or {}
    if not state.get("cookies"):
        out["error"] = "no session cookies"
        return out
    try:
        s = session_from_state(state)
        set_proxy(s, (acct.get("proxy") or "").strip())
        before = tget(s, "billing.subscriptions.get", {"json": {"planType": "CHAT"}})
        if not before:
            out["ok"] = True
            out["status"] = "not_subscribed"
            return out
        tpost(s, "billing.subscriptions.unsubscribe",
              {"json": {"planType": "CHAT", "refund": True}})
        after = tget(s, "billing.subscriptions.get", {"json": {"planType": "CHAT"}})
        if after:
            out["status"] = "still_subscribed"
            out["error"] = "取消后订阅仍然存在"
        else:
            out["ok"] = True
            out["status"] = "unsubscribed"
    except Exception as e:
        if retry:
            time.sleep(2)
            return unsubscribe_one(acct, retry=False)
        out["error"] = f"{type(e).__name__}: {e}"[:200]
    return out


def main() -> int:
    try:
        req = json.load(sys.stdin)
    except Exception as e:
        print(json.dumps({"ok": False, "error": f"bad input: {e}"}))
        return 2
    accounts = req.get("accounts") or []
    results = []
    for i, a in enumerate(accounts):
        if i:
            time.sleep(random.uniform(2.0, 5.0))
        results.append(unsubscribe_one(a))
    print(json.dumps({"ok": True, "accounts": len(results),
                      "results": results}, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
