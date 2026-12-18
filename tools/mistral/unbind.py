#!/usr/bin/env python3
"""统一解绑 Mistral 支付方式。

输入（stdin JSON）:
  {"accounts":[{"id":"candidate-id","email":"a@b","session":{storage_state}}]}

输出（stdout 单行 JSON）:
  {"ok":true,"accounts":N,"removed":M,"results":[
     {"id","email","removed","remaining","is_payment_setup","error"}]}

实现依据（2026-12-13 从 admin 前端 chunk 反查 + 实测）:
  GET  /api/local-trpc/billing.listPaymentMethods
       -> [{"stripe_id":"pm_...", "last4":..., "default":...}]
  POST /api/local-trpc/billing.deletePaymentMethod
       body {"json":{"stripeId":"pm_..."}}
       -> 200 成功；404 "Payment method not found."
  GET  /api/local-trpc/billing.info
       -> is_payment_setup / is_billing_setup

tRPC 编码注意:
  admin 的 local-trpc 写请求体是 {"json": <input>}（不是 batch 的 {"0":...}）。
  GET 的 input 参数是 {"json":null,"meta":{"values":["undefined"],"v":1}}。

Cookie 来自注册时保存的浏览器 storage_state；只依赖会话，不再登录。
"""
from __future__ import annotations

import json
import os
import sys

sys.path.insert(0, os.environ.get("MISTRAL_WORKER_ROOT")
                or os.path.join(os.path.dirname(__file__), "signup"))
from typing import Any

import requests

BASE = "https://admin.mistral.ai"
UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
      "AppleWebKit/537.36 (KHTML, like Gecko) "
      "Chrome/142.0.0.0 Safari/537.36")
NULL_INPUT = {"json": None, "meta": {"values": ["undefined"], "v": 1}}
_GW = None


def session_from_state(state: dict) -> requests.Session:
    s = requests.Session()
    for c in state.get("cookies") or []:
        try:
            s.cookies.set(c.get("name", ""), c.get("value", ""),
                          domain=c.get("domain", ""),
                          path=c.get("path", "/"))
        except Exception:
            continue
    headers = {
        "User-Agent": UA,
        "Accept": "application/json",
        "Accept-Language": "en-US,en;q=0.9",
        "Referer": BASE + "/organization/billing",
        "Origin": BASE,
        "x-trpc-source": "nextjs-react",
    }
    # csrf 头只有在 cookie 里有才带（tRPC 写请求可能需要）
    for name in list(s.cookies.keys()):
        if name.lower().startswith("csrf"):
            headers["x-csrftoken"] = s.cookies.get(name)
            break
    s.headers.update(headers)
    proxy = (os.environ.get("UNBIND_PROXY") or "").strip()
    if proxy:
        s.proxies = {"http": proxy, "https": proxy}
    return s


def trpc_get(s: requests.Session, proc: str) -> Any:
    r = s.get(f"{BASE}/api/local-trpc/{proc}",
              params={"input": json.dumps(NULL_INPUT, separators=(",", ":"))},
              timeout=40)
    if r.status_code != 200:
        raise RuntimeError(f"{proc} HTTP {r.status_code}: {r.text[:200]}")
    return r.json().get("result", {}).get("data", {}).get("json")


def list_methods(s: requests.Session) -> list[dict]:
    return trpc_get(s, "billing.listPaymentMethods") or []


def delete_method(s: requests.Session, stripe_id: str) -> str:
    r = s.post(f"{BASE}/api/local-trpc/billing.deletePaymentMethod",
               json={"json": {"stripeId": stripe_id}}, timeout=40)
    if r.status_code == 200:
        return ""
    try:
        j = r.json()
        msg = (j.get("error", {}).get("json", {}) or {}).get("message") or r.text
    except Exception:
        msg = r.text
    return f"HTTP {r.status_code}: {str(msg)[:160]}"


def unbind_one(acct: dict) -> dict:
    out = {"id": acct.get("id", ""), "email": acct.get("email", ""),
           "removed": 0, "remaining": 0, "is_payment_setup": False,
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
        methods = list_methods(s)
        for pm in methods:
            sid = pm.get("stripe_id") or pm.get("id") or ""
            if not sid:
                continue
            err = delete_method(s, sid)
            if err:
                out["error"] = err
            else:
                out["removed"] += 1
        left = list_methods(s)
        out["remaining"] = len(left)
        info = trpc_get(s, "billing.info") or {}
        out["is_payment_setup"] = bool(info.get("is_payment_setup"))
    except Exception as e:
        out["error"] = f"{type(e).__name__}: {e}"[:200]
    return out


def main() -> int:
    try:
        req = json.load(sys.stdin)
    except Exception as e:
        print(json.dumps({"ok": False, "error": f"bad input: {e}"}))
        return 2
    accounts = req.get("accounts") or []
    results = [unbind_one(a) for a in accounts]
    total_removed = sum(r["removed"] for r in results)
    print(json.dumps({"ok": True, "accounts": len(results),
                      "removed": total_removed, "results": results},
                     ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
