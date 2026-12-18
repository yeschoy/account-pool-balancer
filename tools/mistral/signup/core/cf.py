"""
Cloudflare 盾处理（captcharun 接入 + 浏览器/协议侧注入）

背景（2026-12-13 实测）:
  auth.mistral.ai 的几条 Kratos 导航端点已经被 Cloudflare 自定义规则挡住：
      GET /self-service/registration/browser -> 403 {"ruleId":"qubu-20261209f"}
      GET /self-service/verification/browser -> 403 同上
  同一套 cookie + 同一 UA 用 curl/requests 依旧 403，说明判定依据是
  TLS/HTTP2 指纹（Bot Management），不是 cookie；真浏览器访问正常。
  所以注册/验证必须走浏览器，纯协议路径只能用在 admin 业务接口上。

captcharun 的两种能力:
  - CloudFlare5s: 传代理，返回 cf_clearance + ua（用于真的 "Just a moment" 盾）
  - Turnstile:    传 siteReferer/siteKey，返回 token（用于页面里的 Turnstile 组件）

注意:
  CloudFlare5s 要求解码 IP 与提交 IP 一致，所以传的必须是上游代理
  （zooproxy 的那条 URL），而不是本机 ChainGateway 的 127.0.0.1 端口。
  zooproxy 若开了 IP 白名单，captcharun 的出口不一定在白名单里，
  失败时不要重试太多次，直接走浏览器兜底。

环境变量:
  CAPTCHARUN_TOKEN / CAPTCHARUN_KEY   API token（Bearer）
  CAPTCHARUN_BASE                     可选，默认 https://api.captcha-run.com
"""
from __future__ import annotations

import json
import os
import time
import urllib.parse
from typing import Callable, Optional

import requests

DEFAULT_BASE = "https://api.captcha-run.com"
DEFAULT_2C_BASE = "https://api.2captcha.com"
# captcharun 的 API 在 Cloudflare 后面，Python 默认 UA 会被 1010 拦截。
BROWSER_UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
              "AppleWebKit/537.36 (KHTML, like Gecko) "
              "Chrome/142.0.0.0 Safari/537.36")


def token_from_env() -> str:
    for key in ("CAPTCHA_TOKEN", "CAPTCHARUN_TOKEN", "CAPTCHARUN_KEY",
                "CAPTCHARUN_API_KEY", "TWOCAPTCHA_TOKEN", "TWOCAPTCHA_KEY"):
        v = (os.environ.get(key) or "").strip()
        if v:
            return v
    return ""


def provider_from_env() -> str:
    """选择验证码平台：captcharun（默认）/ 2captcha。

    显式 CAPTCHA_PROVIDER 优先；否则有 TWOCAPTCHA_* 就选 2captcha，
    其余按历史行为走 captcharun。
    """
    p = (os.environ.get("CAPTCHA_PROVIDER") or "").strip().lower()
    if p in ("2captcha", "twocaptcha", "two-captcha"):
        return "2captcha"
    if p in ("captcharun", "captcha-run", "captcha_run"):
        return "captcharun"
    if (os.environ.get("TWOCAPTCHA_TOKEN") or os.environ.get("TWOCAPTCHA_KEY")):
        return "2captcha"
    return "captcharun"


# ---------------------------------------------------------------- 盾识别
def detect_cf(status: int, headers: dict, text: str) -> str:
    """返回 "" / "challenge" / "waf_block"。

    challenge  = 真正的 5s 盾或交互挑战，可用 cf_clearance 解决
    waf_block  = 自定义防火墙规则直接 403（Mistral 的 ruleId 就是这种），
                 cf_clearance 不解决，只能换浏览器/换 IP
    """
    if not status or 200 <= status < 400:
        return ""
    low = {str(k).lower(): str(v) for k, v in (headers or {}).items()}
    body = text or ""
    head = body[:20000]
    if "cf-mitigated" in low:
        return "challenge"
    if ("Just a moment" in head or "请稍候" in head
            or "cf-chl" in head or "challenge-platform" in head
            or "cf_chl_opt" in head or "challenges.cloudflare.com" in head):
        return "challenge"
    if status in (403, 429, 503) and (
            '"ruleId"' in head or "Request blocked" in head
            or "error code: 10" in head):
        return "waf_block"
    return ""


def parse_proxy(url: str) -> dict:
    """把代理 URL 拆成 captcharun CloudFlare5s 要的 host/port/login/password"""
    u = urllib.parse.urlsplit(url if "://" in url else "http://" + url)
    return {
        "host": u.hostname or "",
        "port": u.port or (1080 if (u.scheme or "").startswith("socks") else 8080),
        "login": urllib.parse.unquote(u.username or ""),
        "password": urllib.parse.unquote(u.password or ""),
    }


class CaptchaRunError(RuntimeError):
    pass


class CaptchaRun:
    """captcharun 客户端（创建任务 + 轮询结果）"""

    def __init__(self, token: str = "", base: str = "",
                 timeout: int = 180, log: Optional[Callable] = None):
        self.token = (token or token_from_env()).strip()
        self.base = (base or os.environ.get("CAPTCHARUN_BASE")
                     or DEFAULT_BASE).rstrip("/")
        self.timeout = timeout
        self._log = log or (lambda *a, **k: None)

    @property
    def enabled(self) -> bool:
        return bool(self.token)

    def _headers(self) -> dict:
        return {
            "Authorization": "Bearer " + self.token,
            "Content-Type": "application/json",
            "Accept": "application/json",
            "User-Agent": BROWSER_UA,
        }

    def create(self, payload: dict) -> str:
        if not self.token:
            raise CaptchaRunError("CAPTCHARUN_TOKEN 未配置")
        r = requests.post(self.base + "/v2/tasks", json=payload,
                          headers=self._headers(), timeout=60)
        if r.status_code not in (200, 201):
            raise CaptchaRunError(
                f"create task {r.status_code}: {r.text[:200]}")
        try:
            j = r.json()
        except Exception:
            raise CaptchaRunError(f"create task bad json: {r.text[:200]}")
        tid = j.get("taskId") or j.get("id") or ""
        if not tid:
            # 同步返回的题型（图像识别）直接带 result
            if j.get("result") or j.get("response"):
                return ""
            raise CaptchaRunError(f"create task no taskId: {json.dumps(j)[:200]}")
        return tid

    def wait(self, task_id: str, timeout: Optional[int] = None,
             interval: int = 5) -> dict:
        deadline = time.time() + (timeout or self.timeout)
        last = {}
        while time.time() < deadline:
            try:
                r = requests.get(self.base + "/v2/tasks/" + task_id,
                                 headers=self._headers(), timeout=60)
                if r.status_code != 200:
                    raise CaptchaRunError(
                        f"poll {r.status_code}: {r.text[:200]}")
                j = r.json()
            except CaptchaRunError:
                raise
            except Exception as e:
                self._log(f"[cf] poll 异常 {e}")
                time.sleep(interval)
                continue
            last = j
            st = (j.get("status") or "").lower()
            if st == "success":
                return j.get("response") or j.get("result") or {}
            if st == "fail":
                raise CaptchaRunError(
                    f"task failed: {j.get('reason') or j.get('errorCode') or ''} "
                    f"{j.get('errorDescription') or ''}".strip())
            time.sleep(interval)
        raise CaptchaRunError(
            f"task timeout after {timeout or self.timeout}s: "
            f"{json.dumps(last)[:200]}")

    # ---------- 具体题型 ----------
    def solve_cloudflare5s(self, site_referer: str, proxy_url: str,
                           timeout: Optional[int] = None) -> dict:
        px = parse_proxy(proxy_url)
        if not px["host"]:
            raise CaptchaRunError("CloudFlare5s 需要上游代理 URL")
        payload = {
            "captchaType": "CloudFlare5s",
            "siteReferer": site_referer,
            "host": px["host"],
            "port": px["port"],
            "login": px["login"],
            "password": px["password"],
        }
        self._log(f"[cf] CloudFlare5s site={site_referer} via {px['host']}:{px['port']}")
        tid = self.create(payload)
        if not tid:
            raise CaptchaRunError("CloudFlare5s 未返回 taskId")
        res = self.wait(tid, timeout=timeout)
        cookies = res.get("cookies") or {}
        if not isinstance(cookies, dict) or not cookies.get("cf_clearance"):
            raise CaptchaRunError(
                f"CloudFlare5s 没拿到 cf_clearance: {json.dumps(res)[:300]}")
        return {"cookies": cookies, "ua": res.get("ua") or ""}

    def solve_hcaptcha_stripe(self, rqdata: str, site_key: str = "",
                              timeout: Optional[int] = None) -> str:
        """Stripe 的 hCaptcha：siteKey/siteHost 固定，rqdata 随页面变化。"""
        if not rqdata:
            raise CaptchaRunError("HCaptchaStripe 需要 rqdata")
        payload = {
            "captchaType": "HCaptchaStripe",
            "siteHost": "b.stripecdn.com",
            "siteKey": "ec637546-e9b8-447a-ab81-b5fb6d228ab8",
            "rqdata": rqdata,
        }
        self._log(f"[cf] HCaptchaStripe rqdata_len={len(rqdata)}")
        tid = self.create(payload)
        if not tid:
            raise CaptchaRunError("HCaptchaStripe 未返回 taskId")
        res = self.wait(tid, timeout=timeout)
        for key in ("token", "gRecaptchaResponse", "response", "value"):
            v = res.get(key)
            if isinstance(v, str) and v:
                return v
        raise CaptchaRunError(
            f"HCaptchaStripe 没拿到 token: {json.dumps(res)[:300]}")

    def solve_hcaptcha(self, site_key: str, site_referer: str,
                       rqdata: str = "", timeout: Optional[int] = None) -> str:
        """通用 HCaptcha 协议（支持动态 siteKey 和 rqdata，企业版字段）。"""
        payload = {
            "captchaType": "HCaptcha",
            "siteKey": site_key,
            "siteReferer": site_referer,
            "isInvisible": True,
        }
        if rqdata:
            payload["data"] = rqdata
        self._log(f"[cf] HCaptcha site={site_key} rqdata_len={len(rqdata or '')}")
        tid = self.create(payload)
        if not tid:
            raise CaptchaRunError("HCaptcha 未返回 taskId")
        res = self.wait(tid, timeout=timeout)
        for key in ("gRecaptchaResponse", "token", "response", "value"):
            v = res.get(key)
            if isinstance(v, str) and v:
                return v
        raise CaptchaRunError(
            f"HCaptcha 没拿到 token: {json.dumps(res)[:300]}")

    def solve_turnstile(self, site_referer: str, site_key: str,
                        action: str = "", cdata: str = "",
                        timeout: Optional[int] = None) -> str:
        payload = {
            "captchaType": "Turnstile",
            "siteReferer": site_referer,
            "siteKey": site_key,
        }
        data = {}
        if action:
            data["action"] = action
        if cdata:
            data["cData"] = cdata
        if data:
            payload["data"] = data
        self._log(f"[cf] Turnstile site={site_referer}")
        tid = self.create(payload)
        if not tid:
            raise CaptchaRunError("Turnstile 未返回 taskId")
        res = self.wait(tid, timeout=timeout)
        for key in ("token", "turnstileToken", "response", "value"):
            v = res.get(key)
            if isinstance(v, str) and v:
                return v
        raise CaptchaRunError(f"Turnstile 没拿到 token: {json.dumps(res)[:300]}")


class TwoCaptcha:
    """2captcha 客户端（createTask / getTaskResult，JSON API）。

    只实现 Turnstile：
      - TurnstileTaskProxyless：2captcha 自己的出口，适合页面上的独立组件
      - TurnstileTask：带我们的代理，用于 Cloudflare Challenge 场景
    2captcha 的 Challenge 解法返回的是 token（不是 cf_clearance），
    需要页面里有 turnstile.render 的 callback 才能落地；本流程目前没有
    challenge，所以 solve_cloudflare5s 明确报不支持，避免误以为能注入 cookie。
    """

    def __init__(self, token: str = "", base: str = "",
                 timeout: int = 180, log: Optional[Callable] = None):
        self.token = (token or os.environ.get("TWOCAPTCHA_TOKEN")
                      or os.environ.get("TWOCAPTCHA_KEY")
                      or token_from_env()).strip()
        self.base = (base or os.environ.get("TWOCAPTCHA_BASE")
                     or DEFAULT_2C_BASE).rstrip("/")
        self.timeout = timeout
        self._log = log or (lambda *a, **k: None)

    @property
    def enabled(self) -> bool:
        return bool(self.token)

    def _post(self, path: str, body: dict) -> dict:
        r = requests.post(self.base + path, json=body, timeout=60,
                          headers={"User-Agent": BROWSER_UA,
                                   "Accept": "application/json"})
        if r.status_code != 200:
            raise CaptchaRunError(f"2captcha {path} {r.status_code}: {r.text[:200]}")
        try:
            return r.json()
        except Exception:
            raise CaptchaRunError(f"2captcha {path} bad json: {r.text[:200]}")

    def create_task(self, task: dict) -> str:
        j = self._post("/createTask", {"clientKey": self.token, "task": task})
        if j.get("errorId"):
            raise CaptchaRunError(
                f"2captcha create error {j.get('errorCode')}: {j.get('errorDescription')}")
        tid = j.get("taskId")
        if not tid:
            raise CaptchaRunError(f"2captcha create no taskId: {json.dumps(j)[:200]}")
        return str(tid)

    def wait(self, task_id: str, timeout: Optional[int] = None,
             interval: int = 5) -> dict:
        deadline = time.time() + (timeout or self.timeout)
        last = {}
        while time.time() < deadline:
            j = self._post("/getTaskResult",
                           {"clientKey": self.token, "taskId": task_id})
            if j.get("errorId"):
                raise CaptchaRunError(
                    f"2captcha result error {j.get('errorCode')}: {j.get('errorDescription')}")
            last = j
            if (j.get("status") or "").lower() == "ready":
                return j.get("solution") or {}
            time.sleep(interval)
        raise CaptchaRunError(
            f"2captcha timeout after {timeout or self.timeout}s: {json.dumps(last)[:200]}")

    def solve_hcaptcha_stripe(self, rqdata: str, site_key: str = "",
                              timeout: Optional[int] = None) -> str:
        """Stripe 的 hCaptcha Enterprise（通用 HCaptchaTaskProxyless）。"""
        if not rqdata:
            raise CaptchaRunError("2captcha hCaptcha 需要 rqdata")
        task = {
            "type": "HCaptchaTaskProxyless",
            "websiteURL": "https://b.stripecdn.com/",
            "websiteKey": site_key or "ec637546-e9b8-447a-ab81-b5fb6d228ab8",
            "isInvisible": True,
            "enterprisePayload": {"rqdata": rqdata},
        }
        self._log(f"[2c] HCaptchaStripe rqdata_len={len(rqdata)}")
        tid = self.create_task(task)
        sol = self.wait(tid, timeout=timeout)
        self._log(f"[2c] solution keys={sorted(sol.keys())}")
        for key in ("gRecaptchaResponse", "token", "response"):
            v = sol.get(key)
            if isinstance(v, str) and v:
                return v
        raise CaptchaRunError(
            f"2captcha hCaptcha 没拿到 token: {json.dumps(sol)[:300]}")

    def solve_turnstile(self, site_referer: str, site_key: str,
                        action: str = "", cdata: str = "",
                        pagedata: str = "", proxy_url: str = "",
                        timeout: Optional[int] = None) -> str:
        task = {
            "type": "TurnstileTaskProxyless",
            "websiteURL": site_referer,
            "websiteKey": site_key,
        }
        if proxy_url:
            px = parse_proxy(proxy_url)
            scheme = "http"
            if proxy_url.startswith("socks5"):
                scheme = "socks5"
            elif proxy_url.startswith("socks4"):
                scheme = "socks4"
            task.update({
                "type": "TurnstileTask",
                "proxyType": scheme,
                "proxyAddress": px["host"],
                "proxyPort": px["port"],
                "proxyLogin": px["login"],
                "proxyPassword": px["password"],
            })
        if action:
            task["action"] = action
        if cdata:
            task["data"] = cdata
        if pagedata:
            task["pagedata"] = pagedata
        self._log(f"[cf] 2captcha Turnstile site={site_referer}")
        tid = self.create_task(task)
        sol = self.wait(tid, timeout=timeout)
        tok = sol.get("token") or ""
        if not tok:
            raise CaptchaRunError(f"2captcha 没拿到 token: {json.dumps(sol)[:300]}")
        return tok

    def solve_cloudflare5s(self, site_referer: str, proxy_url: str,
                           timeout: Optional[int] = None) -> dict:
        raise CaptchaRunError(
            "2captcha 的 Cloudflare Challenge 返回的是 token 而不是 cf_clearance，"
            "当前 guard 不支持；请把 CAPTCHA_PROVIDER 设为 captcharun")


def make_solver(log: Optional[Callable] = None):
    """按环境变量选平台；token 为空时返回的对象 enabled=False"""
    if provider_from_env() == "2captcha":
        return TwoCaptcha(log=log)
    return CaptchaRun(log=log)


# ---------------------------------------------------------------- 浏览器侧
def page_cf_state(page) -> str:
    """在已加载页面上判断盾类型"""
    try:
        title = page.title() or ""
    except Exception:
        title = ""
    if "Just a moment" in title or "请稍候" in title or "Attention Required" in title:
        return "challenge"
    try:
        html = (page.content() or "")[:40000]
    except Exception:
        html = ""
    if ("cf-chl" in html or "challenge-platform" in html
            or "window._cf_chl_opt" in html):
        return "challenge"
    if '"ruleId"' in html and "Request blocked" in html:
        return "waf_block"
    return ""


def apply_clearance(context, cookies: dict, ua: str = "", site_url: str = "") -> int:
    """把 captcharun 返回的 cf_clearance / ua 注入浏览器 context"""
    import urllib.parse as up
    host = up.urlsplit(site_url).hostname if site_url else ""
    site = site_url or "https://auth.mistral.ai/"

    if ua:
        # cf_clearance 与 UA 绑定。用 CDP 覆盖而不是 setExtraHTTPHeaders：
        # 后者不会改 navigator.userAgent，JS 侧和请求头会互相矛盾。
        page = context.pages[0] if getattr(context, "pages", None) else None
        changed = False
        if page is not None:
            try:
                cur = page.evaluate("navigator.userAgent")
                if cur != ua:
                    cdp = context.new_cdp_session(page)
                    cdp.send("Network.setUserAgentOverride",
                             {"userAgent": ua,
                              "acceptLanguage": "en-US,en;q=0.9"})
                    changed = True
            except Exception:
                changed = False
        if not changed:
            try:
                context.set_extra_http_headers({
                    "User-Agent": ua,
                    "Accept-Language": "en-US,en;q=0.9",
                })
            except Exception:
                pass

    added = 0
    for name, value in (cookies or {}).items():
        try:
            context.add_cookies([{
                "name": str(name), "value": str(value),
                "url": f"https://{host}/" if host else site,
            }])
            added += 1
        except Exception:
            try:
                context.add_cookies([{
                    "name": str(name), "value": str(value),
                    "domain": ".mistral.ai", "path": "/",
                }])
                added += 1
            except Exception:
                pass
    return added


def find_turnstile_sitekey(page) -> str:
    """从页面里找 Turnstile siteKey（0x 开头）"""
    try:
        key = page.evaluate("""() => {
            const nodes = [...document.querySelectorAll('[data-sitekey]')];
            for (const n of nodes) {
                const k = n.getAttribute('data-sitekey');
                if (k) return k;
            }
            const ifr = [...document.querySelectorAll('iframe')];
            for (const f of ifr) {
                const m = (f.src || '').match(/[?&/](0x[0-9A-Za-z_-]{10,})/);
                if (m) return m[1];
            }
            const html = document.documentElement.outerHTML;
            const m = html.match(/sitekey["'\\s:]+(0x[0-9A-Za-z_-]{10,})/);
            return m ? m[1] : '';
        }""")
        return key or ""
    except Exception:
        return ""


def inject_turnstile_token(page, token: str) -> int:
    """把 token 写进隐藏字段并触发 change；返回注入的字段数"""
    try:
        n = page.evaluate("""(token) => {
            let n = 0;
            const sels = ['input[name="cf-turnstile-response"]',
                          'textarea[name="cf-turnstile-response"]',
                          'input[name="turnstileToken"]'];
            for (const s of sels) {
                for (const el of document.querySelectorAll(s)) {
                    el.value = token;
                    el.dispatchEvent(new Event('input', {bubbles: true}));
                    el.dispatchEvent(new Event('change', {bubbles: true}));
                    n++;
                }
            }
            return n;
        }""", token)
        return int(n or 0)
    except Exception:
        return 0


def guard_page(page, context, url: str, proxy_url: str,
               log: Optional[Callable] = None, solver: Optional[CaptchaRun] = None,
               timeout: int = 60000) -> str:
    """浏览器导航 + 盾处理。

    返回 "" / "cleared" / "waf_block" / "unsolved"。
    只处理真 challenge；waf_block（ruleId 那种）直接返回，由调用方决定
    是换 IP 还是报错——cf_clearance 对自定义防火墙规则无效。
    """
    log = log or (lambda *a, **k: None)
    page.goto(url, wait_until="domcontentloaded", timeout=timeout)
    state = page_cf_state(page)
    if state != "challenge":
        return state
    log(f"[cf] 触发 challenge: {page.url}")
    solver = solver or make_solver(log)
    if not solver.enabled:
        log("[cf] 未配置 CAPTCHARUN_TOKEN，无法自动过盾")
        return "unsolved"
    try:
        got = solver.solve_cloudflare5s(page.url, proxy_url)
    except Exception as e:
        log(f"[cf] CloudFlare5s 失败: {e}")
        return "unsolved"
    n = apply_clearance(context, got.get("cookies") or {},
                        got.get("ua") or "", site_url=page.url)
    log(f"[cf] 注入 {n} 个 cookie，重载页面")
    page.goto(url, wait_until="domcontentloaded", timeout=timeout)
    state = page_cf_state(page)
    if state == "challenge":
        return "unsolved"
    return "cleared"
