#!/usr/bin/env python3
"""绑卡并订阅 Mistral Pro（INDIVIDUAL / MONTHLY）。

输入（stdin JSON）:
  {"email","password","card_line":"卡号----MM/YY----CVV",
   "plan":"INDIVIDUAL","periodicity":"MONTHLY","dry_run":false}

输出（stdout 单行 JSON）:
  {"ok":bool,"email","status","last4","subscription","error"}

流程（2026-12-13 实测页面结构）:
  1. /subscription/upgrade/subscribe?plan=INDIVIDUAL&periodicity=MONTHLY
  2. Payment methods 里的 Submit 会展开 Stripe Elements 卡表单
  3. 填卡（Stripe 需要逐字符输入才会更新内部状态）
  4. 勾选 ToS，点 Subscribe（这一步才会真正扣费）
  5. 通过 billing.subscriptions.get 读取订阅状态

dry_run=true 时只填卡并勾选 ToS，不点 Subscribe，不会扣费。
"""
from __future__ import annotations

import json
import os
import random
import sys
import time
import urllib.parse

sys.path.insert(0, os.environ.get("MISTRAL_WORKER_ROOT")
                or os.path.join(os.path.dirname(__file__), "signup"))
sys.path.insert(0, os.path.dirname(__file__))

_REAL_STDOUT = sys.stdout
sys.stdout = sys.stderr  # 库里的 print 一律进 stderr，真正 stdout 只留最终 JSON

from worker import ensure_display, stop_display  # noqa: E402

ensure_display()


def emit(obj):
    print(json.dumps(obj, ensure_ascii=False), file=_REAL_STDOUT, flush=True)

from core.browser import BrowserOptions, SignupBrowser  # noqa: E402
from core.chain_gateway import GatewayPool  # noqa: E402
from core.fingerprint import billing_address, build_profile  # noqa: E402
from core.cf import CaptchaRun, TwoCaptcha  # noqa: E402
from core.pacing import Pacer  # noqa: E402

ADMIN = "https://admin.mistral.ai"
SUB_URL = (ADMIN + "/subscription/upgrade/subscribe"
           "?plan=INDIVIDUAL&periodicity=MONTHLY")


def log(msg: str):
    print(msg, file=sys.stderr, flush=True)


def json_obj(resp: dict) -> dict:
    """解析完整 JSON 响应。

    Stripe 的 confirm 响应（尤其带 next_action/error 时）可超过 1 KB。
    以前先 slice 再 json.loads，响应一旦变长就报
    JSONDecodeError: Unterminated string；只在写日志时截断，解析必须用全文。
    """
    text = (resp or {}).get("t") or ""
    try:
        v = json.loads(text)
    except Exception as e:
        raise RuntimeError(
            f"HTTP {resp.get('s')} 响应不是合法 JSON（{len(text)} 字节）: {text[:200]}") from e
    if not isinstance(v, dict):
        raise RuntimeError(f"HTTP {resp.get('s')} 响应不是 JSON 对象: {text[:200]}")
    return v


def _stripe_err(j: dict) -> str:
    """把 Stripe confirm 的 error 压成一行，用于日志与候选详情。"""
    e = (j or {}).get("error")
    if not isinstance(e, dict):
        return str(e)[:200] if e else ""
    parts = [e.get("decline_code"), e.get("code"), e.get("message")]
    return " / ".join(str(p) for p in parts if p)[:200]


def login(page, sb, email: str, password: str):
    page.goto("https://v2.auth.mistral.ai/login",
              wait_until="domcontentloaded", timeout=60000)
    page.wait_for_selector("input[name='email']", timeout=30000)
    sb.human_type(page, "input[name='email']", email)
    page.get_by_role("button", name="Continue").first.click(timeout=10000)
    page.wait_for_selector("input[name='password']", timeout=25000)
    time.sleep(1)
    sb.human_type(page, "input[name='password']", password)
    page.get_by_role("button", name="Continue with password").first.click(timeout=10000)
    time.sleep(12)


def find_card_frame(page, timeout=45):
    """页面有两个同名 iframe，直接按 title 会 strict mode 冲突。
    遍历所有 frame，找出真正包含 cc-number 输入框的那个。"""
    deadline = time.time() + timeout
    while time.time() < deadline:
        for f in page.frames:
            try:
                if f.locator("input[autocomplete='cc-number']").count():
                    return f
            except Exception:
                continue
        time.sleep(1)
    return None


def type_into(page, frame, selector: str, value: str, delay=(70, 130)):
    loc = frame.locator(selector)
    loc.click()
    time.sleep(0.3)
    try:
        loc.fill("")
    except Exception:
        pass
    loc.type(value, delay=random.randint(*delay))
    time.sleep(0.2)


def load_session(context, state: dict):
    cookies = []
    for c in (state or {}).get("cookies") or []:
        ck = {"name": c.get("name", ""), "value": c.get("value", ""),
              "domain": c.get("domain", ""), "path": c.get("path", "/")}
        for k in ("expires", "httpOnly", "secure", "sameSite"):
            if k in c:
                ck[k] = c[k]
        cookies.append(ck)
    if cookies:
        context.add_cookies(cookies)


def _hcaptcha_present(page) -> bool:
    for f in page.frames:
        if "hcaptcha" in (f.url or "").lower():
            return True
    try:
        return page.locator("iframe[src*='hcaptcha']").count() > 0
    except Exception:
        return False


def _rqdata(page, urls) -> str:
    from urllib.parse import parse_qs, urlparse
    seen = list(urls or [])
    for f in page.frames:
        if f.url:
            seen.append(f.url)
    try:
        seen.append(page.evaluate(
            """()=>{const e=document.querySelector('[data-rqdata]');return e?e.getAttribute('data-rqdata'):''}"""))
    except Exception:
        pass
    for u in seen:
        try:
            p = urlparse(u)
            for part in (p.query, p.fragment):
                q = parse_qs(part)
                v = (q.get("rqdata") or q.get("rqData") or [""])[0]
                if v:
                    return v
        except Exception:
            continue
    return ""


def _deliver_hcaptcha_response(page, token: str, ekey: str = "") -> bool:
    """按 Stripe third-party frame 协议，把 response 直接送到 hcaptcha-inner 父框架。"""
    for parent in page.frames:
        if "hcaptcha-inner" not in (parent.url or ""):
            continue
        try:
            info = parent.evaluate("""()=>{
              const ifr=[...document.querySelectorAll('iframe')].find(e=>(e.src||'').includes('HCaptchaInvisible'));
              if(!ifr) return null;
              const m=(ifr.src||'').match(/[?&]id=([^&]+)/);
              return {id:m?decodeURIComponent(m[1]):'', name:ifr.name||'', src:ifr.src.slice(0,120)};
            }""")
            if not info:
                continue
            fid = info.get("id") or info.get("name") or ""
            ok = parent.evaluate("""([fid,token,ekey])=>{
              const ifr=[...document.querySelectorAll('iframe')].find(e=>(e.src||'').includes('HCaptchaInvisible'));
              const data={type:"stripe-third-party-child-to-parent", frameID:fid,
                payload:{type:"response", response:token, ekey:ekey}, requestID:null};
              window.dispatchEvent(new MessageEvent('message',{data,
                origin:'https://b.stripecdn.com', source: ifr?ifr.contentWindow:null}));
              return true;
            }""", [fid, token, ekey])
            log(f"[pro] delivered hcaptcha response fid={fid} ekey_len={len(ekey)} ok={ok}")
            return bool(ok)
        except Exception as e:
            log(f"[pro] deliver err: {e}")
    return False


def _inject_hcaptcha(page, token: str) -> bool:
    """按 captcharun 文档，向持有 widget 的 frame 派发 challenge-passed。"""
    js = """(token)=>{
      let n=0;
      for (const ele of document.querySelectorAll("iframe[data-hcaptcha-widget-id]")) {
        const id = ele.attributes["data-hcaptcha-widget-id"].value;
        const data = JSON.stringify({source:"hcaptcha",label:"challenge-closed",id,
          contents:{event:"challenge-passed",response:token,expiration:120}});
        window.dispatchEvent(new MessageEvent('message',{data}));
        n++;
      }
      return n;
    }"""
    ok = False
    for f in page.frames:
        try:
            if f.locator("iframe[data-hcaptcha-widget-id]").count():
                if f.evaluate(js, token):
                    ok = True
        except Exception:
            continue
    # Stripe 的 HCaptchaInvisible.html 里是 textarea[name=h-captcha-response]，
    # 直接写入 token 并触发 input/change，让 wrapper 读取。
    fill_js = """(token)=>{
      let n=0;
      for (const el of document.querySelectorAll("textarea[name='h-captcha-response'],input[name='h-captcha-response']")) {
        el.value=token;
        el.dispatchEvent(new Event('input',{bubbles:true}));
        el.dispatchEvent(new Event('change',{bubbles:true}));
        n++;
      }
      return n;
    }"""
    msg_js = """(token)=>{
      let n=0;
      for (const ta of document.querySelectorAll("textarea[name='h-captcha-response']")) {
        const id=(ta.id||'').replace('h-captcha-response-','');
        const data=JSON.stringify({source:"hcaptcha",label:"challenge-closed",id,
          contents:{event:"challenge-passed",response:token,expiration:120}});
        window.dispatchEvent(new MessageEvent('message',{data}));
        n++;
      }
      return n;
    }"""
    for f in page.frames:
        try:
            if f.locator("textarea[name='h-captcha-response']").count() or \
               f.locator("input[name='h-captcha-response']").count():
                if f.evaluate(fill_js, token):
                    ok = True
                if f.evaluate(msg_js, token):
                    ok = True
        except Exception:
            continue
    # 再从 hCaptcha 子 iframe 向 parent 发一次（wrapper 通常校验 event.source）
    ids = []
    for f in page.frames:
        try:
            ids += f.evaluate("""()=>[...document.querySelectorAll("textarea[name='h-captcha-response']")].map(e=>(e.id||'').replace('h-captcha-response-','')).filter(Boolean)""")
        except Exception:
            pass
    parent_js = """([id,token])=>window.parent.postMessage(JSON.stringify({
      source:"hcaptcha", label:"challenge-closed", id,
      contents:{event:"challenge-passed",response:token,expiration:120}}), "*")"""
    for f in page.frames:
        if "newassets.hcaptcha.com" not in (f.url or ""):
            continue
        for wid in ids or [""]:
            try:
                f.evaluate(parent_js, [wid, token]); ok = True
            except Exception:
                pass
    # Stripe 的 HCaptchaInvisible 包装层暴露了 window.hcaptcha.updateToken，
    # 这是给它注入外部 token 的入口。
    for f in page.frames:
        try:
            if f.evaluate("()=>!!(window.hcaptcha && typeof window.hcaptcha.updateToken === 'function')"):
                r = f.evaluate("""async (t)=>{try{await window.hcaptcha.updateToken(t);return 'ok'}catch(e){return String(e)}}""", token)
                log(f"[pro] hcaptcha.updateToken -> {r}")
                if r == "ok":
                    ok = True
        except Exception as e:
            log(f"[pro] updateToken err: {e}")
    ekey = ""
    for f in page.frames:
        try:
            if f.evaluate("()=>!!(window.hcaptcha && typeof window.hcaptcha.getRespKey === 'function')"):
                ekey = f.evaluate("()=>{try{return window.hcaptcha.getRespKey()||''}catch(e){return ''}}") or ""
        except Exception:
            pass
    if _deliver_hcaptcha_response(page, token, ekey):
        ok = True
    if ok:
        return True
    try:
        return bool(page.evaluate(js, token))
    except Exception:
        return False


def _form_default_billing(page) -> dict:
    """打开账单信息表单，读取页面默认展示的值（空输入框用 placeholder）。"""
    try:
        btn = page.get_by_role("button", name="Update").first
        if not btn.count():
            btn = page.get_by_role("button", name="Edit").first
        if not btn.count():
            return {}
        btn.click(timeout=8000)
        page.wait_for_selector("input[name='address_line1']", timeout=10000)
        vals = page.evaluate("""() => {
            const text = (n) => {
              const e = document.querySelector(`input[name='${n}']`);
              if (!e) return '';
              const v = (e.value || '').trim();
              return v || (e.placeholder || '').trim();
            };
            const sels = Array.from(document.querySelectorAll('select'));
            return {
              address_line1: text('address_line1'),
              city: text('city'),
              zipcode: text('zipcode'),
              country: sels[0] ? (sels[0].value || (sels[0].options[sels[0].selectedIndex]||{}).text || '') : '',
              state: sels[1] ? (sels[1].value || (sels[1].options[sels[1].selectedIndex]||{}).text || '') : '',
            };
        }""")
        return vals if isinstance(vals, dict) else {}
    except Exception as e:
        log(f"[pro] read default billing form failed: {str(e)[:120]}")
        return {}
    finally:
        try:
            page.keyboard.press("Escape")
        except Exception:
            pass


def ensure_billing(page, email: str, country: str) -> dict:
    """订阅页要求先有账单地址，否则卡表单不会出现。

    已有的账单信息（页面默认展示的）原样保留；没有时按页面表单默认显示的值填写。
    返回生效的账单信息，供 Stripe 卡表单的 billing_details 使用。
    """
    try:
        info = page.evaluate("""async()=>{const u=new URLSearchParams({input:JSON.stringify({json:null,meta:{values:['undefined'],v:1}})});const r=await fetch('/api/local-trpc/billing.info?'+u,{credentials:'include',headers:{'x-trpc-source':'nextjs-react'}});const j=await r.json();return (j.result&&j.result.data&&j.result.data.json)||{}}""")
    except Exception as e:
        log(f"[pro] billing.info failed: {e}")
        info = {}
    if info.get("address_line1"):
        return info
    shown = _form_default_billing(page)
    if not (shown.get("address_line1") or "").strip():
        # 表单默认也没给出地址时，才回退到画像地址
        b = billing_address(email, country or "US")
        shown = {
            "address_line1": b.get("line1") or b.get("address_line1") or "",
            "city": b.get("city") or "",
            "zipcode": b.get("zip") or b.get("zipcode") or "",
            "country": b.get("country") or country or "US",
            "state": b.get("state_code") or b.get("state") or "",
        }
    payload = {
        "legal_name": info.get("legal_name") or info.get("name") or email.split("@")[0],
        "email": info.get("email") or email,
        "address_line1": shown.get("address_line1") or "",
        "city": shown.get("city") or "",
        "zipcode": shown.get("zipcode") or "",
        "country": shown.get("country") or info.get("country") or country or "US",
        "state": shown.get("state") or info.get("state") or "",
        "customer_type": info.get("customer_type") or "individual",
        "currency": info.get("currency") or "USD",
    }
    log(f"[pro] billing defaults from page: {shown}")
    try:
        r = page.evaluate("""async (info)=>{const r=await fetch('/api/local-trpc/billing.updateInfo',{method:'POST',credentials:'include',headers:{'Content-Type':'application/json','x-trpc-source':'nextjs-react'},body:JSON.stringify({json:info})});return JSON.stringify({s:r.status,b:(await r.text()).slice(0,200)})}""", payload)
        log(f"[pro] billing.updateInfo -> {r}")
    except Exception as e:
        log(f"[pro] billing.updateInfo failed: {e}")
    return payload


def subscriptions(page) -> dict:
    out = {}
    for plan in ("CHAT", "API", "ON_PREMISE", "MISTRAL_CODE"):
        try:
            js = """async (plan)=>{const u=new URLSearchParams({input:JSON.stringify({json:{planType:plan}})});const r=await fetch('/api/local-trpc/billing.subscriptions.get?'+u,{credentials:'include',headers:{'x-trpc-source':'nextjs-react'}});return await r.text()}"""
            out[plan] = page.evaluate(js, plan)
        except Exception as e:
            out[plan] = f"err: {e}"
    return out


def main() -> int:
    try:
        req = json.load(sys.stdin)
    except Exception as e:
        emit({"ok": False, "error": f"bad input: {e}"})
        return 2

    email = (req.get("email") or "").strip()
    password = req.get("password") or ""
    card_line = (req.get("card_line") or "").strip()
    dry_run = bool(req.get("dry_run"))
    out = {"ok": False, "email": email, "status": "", "last4": "",
           "subscription": {}, "error": ""}
    if not email or not password or not card_line:
        out["error"] = "email/password/card_line required"
        emit(out)
        return 2
    try:
        number, exp, cvv = card_line.split("----")
        mm, yy = [x.strip() for x in exp.split("/")]
    except Exception as e:
        out["error"] = f"bad card_line: {e}"
        emit(out)
        return 2
    out["last4"] = number[-4:]

    pacer = Pacer(debug=lambda m: log(m))
    # 协议绑卡/订阅的核心操作之间保留真人节奏，避免短时间内连续打 Stripe/Mistral 接口
    pacer.wait("before_billing")
    proxy = (req.get("proxy") or "").strip()
    gw = GatewayPool(pre_proxy=os.environ.get("MISTRAL_PRE_PROXY", "").strip())
    local = gw.get(proxy) if proxy else ""
    prof = build_profile(email, req.get("country") or "US")
    try:
        with SignupBrowser(prof, local, BrowserOptions(headless=False)) as sb:
            page = sb.page
            state = req.get("session") or {}
            if state.get("cookies"):
                load_session(sb.context, state)
                log("[pro] using saved session")
            else:
                login(page, sb, email, password)
                log("[pro] login ok")
            page.goto(ADMIN + "/organization/billing",
                      wait_until="domcontentloaded", timeout=60000)
            time.sleep(3)
            billing = ensure_billing(page, email, req.get("country") or "US") or {}

            existing = subscriptions(page)
            chat = existing.get("CHAT") or ""
            if '"json":null' not in chat and '"plan"' in chat:
                out["ok"] = True
                out["status"] = "already_subscribed"
                out["subscription"] = existing
                log("[pro] already subscribed")
                emit(out)
                return 0

            def tpost(proc: str, body: dict) -> dict:
                r = page.evaluate("""async ([proc,body])=>{
                  const r=await fetch("/api/local-trpc/"+proc,{method:"POST",credentials:"include",headers:{"Content-Type":"application/json","x-trpc-source":"nextjs-react"},body:JSON.stringify(body)});
                  return {s:r.status,t:(await r.text())};
                }""", [proc, body])
                return r

            def pm_list():
                try:
                    return page.evaluate("""async()=>{const u=new URLSearchParams({input:JSON.stringify({json:null,meta:{values:["undefined"],v:1}})});const r=await fetch("/api/local-trpc/billing.listPaymentMethods?"+u,{credentials:"include",headers:{"x-trpc-source":"nextjs-react"}});const j=await r.json();return (j.result&&j.result.data&&j.result.data.json)||[]}""")
                except Exception:
                    return []

            pms = pm_list()
            log(f"[pro] existing payment methods: {len(pms)}")
            if not pms:
                pacer.wait("before_card")
                r = tpost("billing.createPaymentMethodSetupIntent",
                          {"json": None, "meta": {"values": ["undefined"], "v": 1}})
                log(f"[pro] setup intent {r['s']}")
                sec = (((json.loads(r["t"]).get("result") or {}).get("data") or {})
                       .get("json") or {}).get("intent_secret") or ""
                if not sec:
                    raise RuntimeError("createPaymentMethodSetupIntent 没返回 intent_secret")
                sid = sec.split("_secret_")[0]
                pk = (os.environ.get("STRIPE_PK") or
                      "pk_live_51OXmPYJVYnTkVDT62rlV1FhcrLaqzSenvN6879thCz9fXFccV1x8XWwyLKgDhW66VX8uhgWCDULKe9dHZGpNAWyj00vdhBgOQP")
                base = {
                    "client_secret": sec, "key": pk,
                    "expected_payment_method_type": "card",
                    "payment_method_data[type]": "card",
                    "payment_method_data[card][number]": number,
                    "payment_method_data[card][exp_month]": str(int(mm)),
                    "payment_method_data[card][exp_year]": yy[-2:],
                    "payment_method_data[card][cvc]": cvv,
                    # 卡表单账单地址用账号页面默认展示的账单信息，不再写死 US / 20261
                    "payment_method_data[billing_details][name]": billing.get("legal_name") or email.split("@")[0],
                    "payment_method_data[billing_details][email]": billing.get("email") or email,
                    "payment_method_data[billing_details][address][line1]": billing.get("address_line1") or "",
                    "payment_method_data[billing_details][address][city]": billing.get("city") or "",
                    "payment_method_data[billing_details][address][state]": billing.get("state") or "",
                    "payment_method_data[billing_details][address][postal_code]": billing.get("zipcode") or "",
                    "payment_method_data[billing_details][address][country]": (billing.get("country") or "US"),
                    "payment_method_data[allow_redisplay]": "unspecified",
                    "payment_method_data[referrer]": "https://admin.mistral.ai",
                    "payment_method_data[pasted_fields]": "number,zip",
                    "payment_method_data[time_on_page]": str(random.randint(25000, 90000)),
                    "return_url": ("https://admin.mistral.ai/subscription/upgrade/subscribe"
                                   "?plan=INDIVIDUAL&periodicity=MONTHLY"
                                   "&return_to=https%3A%2F%2Fconsole.mistral.ai"
                                   "&setup_intent_state=%7B%22type%22%3A%22subscription%22%7D"),
                    "use_stripe_sdk": "true",
                }

                def confirm(extra=None):
                    b = dict(base)
                    b.update(extra or {})
                    body = urllib.parse.urlencode(b)
                    last_err = ""
                    for attempt in range(3):
                        try:
                            return page.evaluate("""async ([id,body])=>{
                              const r=await fetch("https://api.stripe.com/v1/setup_intents/"+id+"/confirm",{method:"POST",headers:{"Content-Type":"application/x-www-form-urlencoded"},body});
                              return {s:r.status,t:await r.text()};
                            }""", [sid, body])
                        except Exception as e:
                            last_err = str(e)[:160]
                            log(f"[pro] confirm fetch 失败({attempt+1}/3): {last_err}")
                            time.sleep(2 + attempt * 2)
                    # 浏览器 fetch 被网络/CORS 拦截时，用同一代理直接请求 Stripe API
                    try:
                        import requests
                        sess = requests.Session()
                        sess.proxies = {"http": local, "https": local}
                        rr = sess.post(
                            "https://api.stripe.com/v1/setup_intents/%s/confirm" % sid,
                            data=b, timeout=40)
                        log(f"[pro] confirm 改用 requests: {rr.status_code}")
                        return {"s": rr.status_code, "t": rr.text}
                    except Exception as e:
                        log(f"[pro] confirm requests 也失败: {str(e)[:160]}")
                        return {"s": 0, "t": json.dumps({"error": last_err or str(e)})}

                pacer.wait("before_subscribe")
                r1 = confirm()
                j1 = json_obj(r1)
                bind_err = ""
                log(f"[pro] confirm1 {r1['s']} status={j1.get('status')}")
                if j1.get("status") != "succeeded":
                    if j1.get("error"):
                        # 发卡行/Stripe 明确拒绝（如 card_declined）：再解验证码重试没有意义
                        bind_err = _stripe_err(j1)
                        log(f"[pro] confirm1 error={bind_err}")
                    else:
                        sj = (((j1.get("next_action") or {}).get("use_stripe_sdk") or {})
                              .get("stripe_js") or {})
                        rq = sj.get("rqdata") or ""
                        token = ""
                        for site in (sj.get("site_key"),
                                     "463b917e-e264-403f-ad34-34af0ee10294",
                                     "24ed0064-62cf-4d42-9960-5dd1a41d4e29"):
                            if not site:
                                continue
                            try:
                                token = CaptchaRun(log=log).solve_hcaptcha(
                                    site, "https://b.stripecdn.com/", rq)
                                if token:
                                    break
                            except Exception as e:
                                log(f"[pro] solve {site} failed: {e}")
                        if token:
                            r2 = confirm({"radar_options[hcaptcha_token]": token})
                            j2 = json_obj(r2)
                            bind_err = _stripe_err(j2)
                            log(f"[pro] confirm2 {r2['s']} status={j2.get('status')} err={bind_err[:120]}")
                pms = pm_list()
                log(f"[pro] payment methods after bind: {len(pms)}")
                if not pms:
                    raise RuntimeError("绑卡失败：Stripe 未生成支付方式" +
                                       (f"（{bind_err}）" if bind_err else ""))

            if dry_run:
                out["ok"] = True
                out["status"] = "dry_run_card_bound"
                emit(out)
                return 0

            pacer.wait("before_subscribe")
            r = tpost("billing.subscribeLeChat",
                      {"json": {"plan": "INDIVIDUAL", "periodicity": "MONTHLY",
                                "seats": None, "upgradeFlowId": None, "source": None},
                       "meta": {"values": {"seats": ["undefined"]}, "v": 1}})
            log(f"[pro] subscribeLeChat {r['s']} {r['t'][:200]}")
            pacer.wait("after_subscribe")
            out["subscription"] = subscriptions(page)
            chat = out["subscription"].get("CHAT") or ""
            if '"json":null' not in chat and '"plan"' in chat:
                out["ok"] = True
                out["status"] = "subscribed"
            else:
                out["status"] = "unknown"
                out["error"] = r["t"][:200]

            if out.get("status") == "subscribed":
                # 订阅生效后生成 Vibe CHAT Key（chat.mistral.ai），入池用
                try:
                    pacer.wait("after_subscribe")
                    page.goto("https://chat.mistral.ai/code/extensions",
                              wait_until="domcontentloaded", timeout=60000)
                    time.sleep(6)
                    page.evaluate("""async () => {
                      try {
                        await fetch('/api/trpc/user.acceptToS?batch=1', {
                          method:'POST', credentials:'include',
                          headers:{'Content-Type':'application/json','x-trpc-source':'nextjs-react'},
                          body: JSON.stringify({"0":{json:{newsletter:false}}})});
                      } catch(e) {}
                    }""")
                    time.sleep(1)
                    vr = page.evaluate("""async () => {
                      const res = await fetch('/api/code-trpc/apiKey.createApiKey?batch=1', {
                        method:'POST', credentials:'include',
                        headers:{'Content-Type':'application/json','x-trpc-source':'nextjs-react'},
                        body: JSON.stringify({"0":{json:{name:"vibe-cli"}}})});
                      return {s:res.status, t:await res.text()};
                    }""")
                    vk = ""
                    if vr.get("s") == 200:
                        arr = json.loads(vr["t"])
                        if not isinstance(arr, list) or not arr or not isinstance(arr[0], dict):
                            raise RuntimeError(f"vibe key 响应格式异常: {vr['t'][:200]}")
                        vk = ((((arr[0] or {}).get("result") or {}).get("data") or {})
                              .get("json") or {}).get("vibeApiKey", "")
                    out["vibe_cli_key"] = vk
                    log(f"[pro] vibe_cli_key len={len(vk)}")
                except Exception as e:
                    log(f"[pro] vibe key failed: {str(e)[:160]}")
    except Exception as e:
        out["error"] = f"{type(e).__name__}: {e}"[:300]
    emit(out)
    return 0 if out["ok"] else 1


if __name__ == "__main__":
    # Xvfb 是容器级共享显示，不在单次任务结束时销毁，避免并发任务互相打断显示。
    sys.exit(main())
