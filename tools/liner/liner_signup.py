"""
Liner (platform.liner.com) 协议注册核心。

实测链路（2026-12-15，HAR framework，真实账号）：
  1. GET  /redeem                                     预热 cookie
  2. POST /api/auth/login-methods                     {"email": ...} -> magic_link/google
  3. captcha.run Turnstile                            siteKey 0x4AAAAAAFh6RSQt-8ocmVs5
                                                      action  magic-link-request
  4. POST /api/auth/magic-link/request                发 6 位登录码，响应带 requestId；
                                                      同时 Set-Cookie ml_poll=<request>:<secret>
  5. GET  /api/auth/magic-link/poll                   每 2 秒轮询 pending/authenticated/blocked
  6. 邮箱收到 "Sign in to Liner" 6 位验证码
  7. POST /api/auth/magic-link/verify-code            {"code": "123456"} -> authenticated
                                                      响应 Set-Cookie access_token/refresh_token
  8. GET  /api/me                                      userId / accountId / team
  9. POST /api/keys                                   创建 API Key（明文只在 201 响应里）
 10. POST /api/billing/promo-codes/<code>/redeem      可选：领 promo 额度
 11. GET  /api/billing/balance / credit-history / free-quota

关键坑（全部实测）：
  - **必须浏览器 TLS 指纹**。同一 Turnstile token、同一套 Chrome 头，
    Python requests(LibreSSL) 提交 magic-link/request 仍然 403
    HUMAN_VERIFICATION_FAILED；curl_cffi(impersonate=chrome) 才 200。
    所以本模块只用 curl_cffi 访问 platform.liner.com，不能用 requests/urllib。
  - 验证码邮件必须按「请求前基线邮件 id」过滤，不能拿旧码。
  - Turnstile token 与 action（magic-link-request）绑定，action 不能省。
  - 发码响应里的 ml_poll cookie 必须与 verify-code 同一个会话；
    验证成功后才会下发 access_token/refresh_token。
  - API Key 明文只在 POST /api/keys 的响应里出现一次。

本模块不记录/打印任何 token 或 Key。
"""
from __future__ import annotations

import json
import os
import random
import re
import time
import urllib.parse
import uuid
from dataclasses import dataclass, field
from typing import Callable, Optional

import requests
from curl_cffi import requests as cffi_requests

DEFAULT_PLATFORM = "https://platform.liner.com"
# 赠金入口：只有从这个短链进入 /redeem 才会带 code 与投放参数。
DEFAULT_ENTRY_URL = "https://hey.liner.com/azr7vwx"
DEFAULT_REDEEM_PATH = "/redeem"
DEFAULT_MAIL_BASE = "https://icloud.mida.vip"
DEFAULT_CAPTCHA_BASE = "https://api.captcha-run.com"
DEFAULT_SITE_KEY = "0x4AAAAAAFh6RSQt-8ocmVs5"
DEFAULT_TURNSTILE_ACTION = "magic-link-request"
DEFAULT_ENTRY_TYPE = "enter_service_domain"
DEFAULT_PROMOTION_TYPE = "sales_promo_code"
DEFAULT_PROMO_CODE = "LNR-PW6Y-JAZD"
DEFAULT_KEY_NAME = "liner-reg"

# captcha-run 的 API 在 Cloudflare 后面，Python 默认 UA 会被拦。
BROWSER_UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
              "AppleWebKit/537.36 (KHTML, like Gecko) "
              "Chrome/142.0.0.0 Safari/537.36")


# ---------------------------------------------------------------- logging

def _noop(*_args, **_kwargs):
    pass


# ---------------------------------------------------------------- proxy

def proxy_candidates(raw: str) -> list:
    """返回要尝试的代理 URL 顺序。

    zooproxy 同时有 HTTP 网关和 SOCKS5 入口；用户给的往往是 socks5:// 形式，
    但网关实际只接受 HTTP CONNECT（socks5 会拿到 "invalid version"）。
    先按原 URL 尝试，失败再换另一种协议，避免把协议写死。
    """
    raw = (raw or "").strip()
    if not raw:
        return []
    if "://" not in raw:
        raw = "http://" + raw
    scheme = raw.split("://", 1)[0].lower()
    if scheme in ("socks5", "socks5h", "socks"):
        out = []
        http_url = "http://" + raw.split("://", 1)[1]
        out.append(http_url)
        if raw not in out:
            out.append(raw)
        return out
    return [raw]


def mask_proxy(raw: str) -> str:
    raw = (raw or "").strip()
    if not raw:
        return "direct"
    if "@" in raw:
        scheme = raw.split("://", 1)[0] + "://" if "://" in raw else ""
        return scheme + "***@" + raw.rsplit("@", 1)[1]
    return raw


def _new_session(proxy: Optional[str] = None):
    kwargs = {"impersonate": "chrome"}
    if proxy:
        kwargs["proxy"] = proxy
    s = cffi_requests.Session(**kwargs)
    s.headers.update({"Accept-Language": "en-US,en;q=0.9"})
    return s


# ---------------------------------------------------------------- captcha.run

class CaptchaRunError(RuntimeError):
    pass


class CaptchaRun:
    """captcha-run.com Turnstile / CloudFlare5s 客户端。"""

    def __init__(self, token: str = "", base: str = "", timeout: int = 180,
                 log: Callable = _noop):
        self.token = (token or "").strip()
        self.base = (base or DEFAULT_CAPTCHA_BASE).rstrip("/")
        self.timeout = timeout
        self.log = log
        # 用 curl_cffi 而不是 requests：本机 LibreSSL 访问 captcha-run 偶发
        # SSLEOFError，且该 API 本身在 Cloudflare 后面，浏览器 TLS 更稳。
        self._http = cffi_requests.Session(impersonate="chrome")
        self._http.headers.update(self._headers())

    def _headers(self) -> dict:
        return {
            "Authorization": "Bearer " + self.token,
            "Content-Type": "application/json",
            "Accept": "application/json",
            "User-Agent": BROWSER_UA,
        }

    def _create(self, payload: dict) -> str:
        if not self.token:
            raise CaptchaRunError("未配置 captcha-run API Key")
        r = self._http.post(self.base + "/v2/tasks", json=payload,
                            timeout=60)
        if r.status_code not in (200, 201):
            raise CaptchaRunError("创建打码任务失败 %d: %s" %
                                  (r.status_code, r.text[:200]))
        try:
            j = r.json()
        except Exception:
            raise CaptchaRunError("打码服务返回非 JSON: " + r.text[:200])
        tid = j.get("taskId") or j.get("id") or ""
        if not tid:
            if j.get("result") or j.get("response"):
                return ""
            raise CaptchaRunError("打码服务没有 taskId: " + json.dumps(j)[:200])
        return tid

    def _wait(self, tid: str, timeout: Optional[int] = None) -> dict:
        deadline = time.time() + (timeout or self.timeout)
        last = {}
        while time.time() < deadline:
            r = self._http.get(self.base + "/v2/tasks/" + tid, timeout=60)
            if r.status_code != 200:
                raise CaptchaRunError("查询打码任务失败 %d: %s" %
                                      (r.status_code, r.text[:200]))
            try:
                j = r.json()
            except Exception:
                raise CaptchaRunError("轮询返回非 JSON: " + r.text[:200])
            last = j
            st = str(j.get("status") or "").lower()
            if st == "success":
                return j.get("response") or j.get("result") or {}
            if st == "fail":
                reason = j.get("reason") or j.get("errorCode") or ""
                raise CaptchaRunError("打码任务失败: %s" % reason)
            time.sleep(3)
        raise CaptchaRunError("等待打码超时: " + json.dumps(last)[:200])

    def turnstile(self, site_key: str, site_referer: str, action: str = "",
                  timeout: Optional[int] = None) -> str:
        payload = {
            "captchaType": "Turnstile",
            "siteKey": site_key,
            "siteReferer": site_referer,
        }
        if action:
            payload["data"] = {"action": action}
        self.log("[captcha] 请求 Turnstile action=%s" % (action or "-"))
        tid = self._create(payload)
        res = self._wait(tid, timeout) if tid else {}
        tok = ""
        for key in ("token", "turnstileToken", "response", "value"):
            v = res.get(key)
            if isinstance(v, str) and v:
                tok = v
                break
        if not tok:
            raise CaptchaRunError("Turnstile 没有返回 token: " + json.dumps(res)[:200])
        self.log("[captcha] 已拿到 Turnstile token (%d)" % len(tok))
        return tok

    def cloudflare5s(self, site_referer: str, proxy_url: str,
                     timeout: Optional[int] = None) -> dict:
        """CloudFlare5s 过盾，返回 {"cookies": {...}, "ua": "..."}。

        要求提交给平台的出口 IP 与打码服务的解码 IP 一致；必须传上游代理
        （不能是本地转发端口），直连（无代理）时无法使用。
        """
        px = _split_proxy(proxy_url)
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
        self.log("[captcha] 请求 CloudFlare5s %s:%s" % (px["host"], px["port"]))
        tid = self._create(payload)
        res = self._wait(tid, timeout) if tid else {}
        cookies = res.get("cookies") or {}
        if not isinstance(cookies, dict) or not cookies.get("cf_clearance"):
            raise CaptchaRunError("CloudFlare5s 没有返回 cf_clearance")
        return {"cookies": cookies, "ua": res.get("ua") or ""}


def _split_proxy(raw: str) -> dict:
    raw = (raw or "").strip()
    if not raw:
        return {"host": "", "port": 0, "login": "", "password": ""}
    if "://" not in raw:
        raw = "http://" + raw
    u = urllib.parse.urlsplit(raw)
    return {
        "host": u.hostname or "",
        "port": u.port or 0,
        "login": urllib.parse.unquote(u.username or ""),
        "password": urllib.parse.unquote(u.password or ""),
    }


# ---------------------------------------------------------------- mailbox

def parse_mailbox_url(email: str, mailbox_url: str) -> tuple:
    """返回 (email, token, base)。支持 "email----url" 或单独 url。"""
    email = (email or "").strip()
    url = (mailbox_url or "").strip()
    if "----" in email and not url:
        parts = email.split("----", 1)
        email, url = parts[0].strip(), parts[1].strip()
    if "----" in url:
        parts = url.split("----", 1)
        if not email:
            email = parts[0].strip()
        url = parts[1].strip()
    token = ""
    if "token=" in url:
        token = urllib.parse.parse_qs(urllib.parse.urlsplit(url).query).get("token", [""])[0]
    if not email and "/messages/" in url:
        email = urllib.parse.unquote(url.split("/messages/", 1)[1].split("?", 1)[0])
    base = DEFAULT_MAIL_BASE
    if url.startswith("http"):
        u = urllib.parse.urlsplit(url)
        if u.netloc and "mida.vip" not in u.netloc:
            base = u.scheme + "://" + u.netloc
    return email, token, base


class ICloudMailbox:
    """icloud.mida.vip 共享邮箱取码。"""

    def __init__(self, email: str, mailbox_url: str, base: str = "",
                 timeout: int = 20, log: Callable = _noop):
        em, token, auto_base = parse_mailbox_url(email, mailbox_url)
        self.email = em
        self.token = token
        self.base = (base.rstrip("/") if base else auto_base)
        self.timeout = timeout
        self.log = log
        self._http = requests.Session()
        self._http.headers.update({"User-Agent": BROWSER_UA, "Accept": "application/json"})

    def fetch(self, rng: str = "all") -> dict:
        params = {"alias_email": self.email, "token": self.token, "range": rng}
        r = self._http.get(self.base + "/api/messages", params=params,
                           timeout=self.timeout)
        try:
            return r.json()
        except Exception:
            return {"ok": False, "error": "非 JSON 响应: " + r.text[:200]}

    def _emails(self) -> list:
        j = self.fetch("all")
        if not j.get("ok"):
            raise RuntimeError("取件失败: " + str(j.get("error") or j)[:200])
        return (j.get("data") or {}).get("emails") or []

    def baseline_ids(self) -> set:
        return {str(e.get("id")) for e in self._emails()}

    @staticmethod
    def _code_from_mail(e: dict) -> str:
        text = e.get("textContent") or ""
        # 验证码在正文里单独占一行；先找行内 6 位数字，再退回任意 6 位数字。
        m = re.search(r"(?m)^\s*(\d{6})\s*$", text)
        if not m:
            m = re.search(r"\b(\d{6})\b", text)
        if m:
            return m.group(1)
        vc = str(e.get("verificationCode") or "").strip()
        if re.fullmatch(r"\d{6}", vc):
            return vc
        if not text:
            html = e.get("htmlContent") or ""
            m = re.search(r"\b(\d{6})\b", html)
            if m:
                return m.group(1)
        return ""

    def wait_for_code(self, baseline_ids: set, timeout_s: int = 240,
                      poll_s: int = 4,
                      abort: Optional[Callable[[], Optional[str]]] = None) -> str:
        """等待请求之后新到达的 Liner 验证码邮件。abort 返回错误字符串时中止。"""
        deadline = time.time() + timeout_s
        while time.time() < deadline:
            if abort:
                err = abort()
                if err:
                    raise RuntimeError(err)
            emails = self._emails()
            fresh = [e for e in emails if str(e.get("id")) not in baseline_ids]
            fresh.sort(key=lambda e: str(e.get("createdAt") or e.get("receivedAt") or ""),
                       reverse=True)
            for e in fresh:
                blob = " ".join(str(e.get(k) or "") for k in
                                ("fromName", "fromAddress", "subject")).lower()
                if "liner" not in blob:
                    continue
                code = self._code_from_mail(e)
                if code:
                    self.log("[mail] 收到 Liner 验证邮件（%s）" % (e.get("subject") or ""))
                    return code
            time.sleep(poll_s)
        raise RuntimeError("等待 Liner 验证码超时（%ds）" % timeout_s)


# ---------------------------------------------------------------- config / result

@dataclass
class LinerConfig:
    email: str
    mailbox_url: str = ""
    proxy: str = ""
    captcha_token: str = ""
    captcha_base: str = ""
    site_key: str = DEFAULT_SITE_KEY
    turnstile_action: str = DEFAULT_TURNSTILE_ACTION
    captcha_attempts: int = 3
    entry_type: str = DEFAULT_ENTRY_TYPE
    promotion_type: str = DEFAULT_PROMOTION_TYPE
    promo_code: str = DEFAULT_PROMO_CODE
    redeem_promo: bool = True
    key_name: str = DEFAULT_KEY_NAME
    mail_timeout_sec: int = 240
    mail_poll_sec: int = 4
    request_timeout_sec: int = 45
    pace_scale: float = 1.0
    platform_base: str = DEFAULT_PLATFORM
    # entry_url 是活动入口短链（例如 https://hey.liner.com/azr7vwx）。
    # 会话先访问它并跟随重定向，从最终 /redeem?code=... 解析 promo code；
    # 后续 magic-link 请求与 redeem 都用这个 code（promo_code 仅作兜底）。
    entry_url: str = DEFAULT_ENTRY_URL
    mail_base: str = ""
    mail_api_base: str = ""
    redeem_path: str = DEFAULT_REDEEM_PATH
    # 绑卡（Paddle card setup only，不扣款）。卡池每行：
    #   卡号----MM/YY----CVV[----持卡人[----邮编]]
    # Go 控制台一般直接传单张 card_line；CLI 也可以传 card_lines + card_index。
    bind_card: bool = True
    card_line: str = ""
    card_lines: list = field(default_factory=list)
    card_index: int = 0
    cardholder: str = ""
    card_country: str = "US"
    card_postal: str = ""
    bind_timeout_sec: int = 150
    log: Callable = field(default=_noop, repr=False)
    progress: Callable = field(default=_noop, repr=False)

    @classmethod
    def from_dict(cls, d: dict) -> "LinerConfig":
        f = {}
        for name in cls.__dataclass_fields__:
            if name in ("log", "progress"):
                continue
            if name in d and d[name] is not None:
                f[name] = d[name]
        # 兼容 job 文件里的别名
        if "mail_api_base" in d and d["mail_api_base"]:
            f["mail_base"] = d["mail_api_base"]
        for k in ("captcha_attempts", "mail_timeout_sec", "mail_poll_sec",
                  "request_timeout_sec", "card_index", "bind_timeout_sec"):
            if k in f:
                f[k] = int(f[k])
        if "bind_card" in f:
            f["bind_card"] = bool(f["bind_card"])
        if "pace_scale" in f:
            f["pace_scale"] = float(f["pace_scale"])
        if "redeem_promo" in f:
            f["redeem_promo"] = bool(f["redeem_promo"])
        return cls(**f)


def _pace(cfg: LinerConfig, lo: float, hi: float):
    scale = max(0.0, float(cfg.pace_scale or 0.0))
    if scale <= 0:
        return
    time.sleep(random.uniform(lo, hi) * scale)


def _challenge(resp) -> bool:
    if resp.status_code not in (403, 429, 503):
        return False
    head = (resp.text or "")[:20000]
    return any(s in head for s in ("Just a moment", "请稍候", "cf-chl",
                                   "challenge-platform", "cf_chl_opt",
                                   "challenges.cloudflare.com"))


def _waf_block(resp) -> bool:
    if resp.status_code not in (403, 429, 503):
        return False
    head = (resp.text or "")[:20000]
    return '"ruleId"' in head or "Request blocked" in head or "error code: 10" in head


def register(cfg: LinerConfig) -> dict:
    """执行完整 Liner 注册。成功返回结果 dict；失败抛异常。"""
    log = cfg.log
    progress = cfg.progress
    started = time.time()
    email, token, auto_mail_base = parse_mailbox_url(cfg.email, cfg.mailbox_url)
    if not email or "@" not in email:
        raise ValueError("缺少有效邮箱地址")
    if not token:
        raise ValueError("缺少取件 token（邮箱链接必须带 token=）")

    platform = (cfg.platform_base or DEFAULT_PLATFORM).rstrip("/")
    entry_url = (cfg.entry_url or "").strip().rstrip("/")
    if entry_url and "://" not in entry_url:
        entry_url = "https://" + entry_url
    warm_url = entry_url or (platform + (cfg.redeem_path or DEFAULT_REDEEM_PATH))
    mailbox = ICloudMailbox(email, cfg.mailbox_url,
                            base=cfg.mail_base or cfg.mail_api_base or "",
                            timeout=max(10, cfg.request_timeout_sec), log=log)

    # 先取基线：请求之前已经在收件箱里的邮件都不算本次验证码。
    progress("mail_baseline", "读取收件箱基线")
    baseline = mailbox.baseline_ids()
    log("[mail] 收件箱基线 %d 封" % len(baseline))

    # 选择代理：给定的代理可能以 socks5:// 标称、实际是 HTTP 网关。
    proxies = proxy_candidates(cfg.proxy)
    chosen = ""
    sess = None
    if proxies:
        errors = []
        for cand in proxies:
            try:
                s = _new_session(cand)
                r = s.get(warm_url, timeout=cfg.request_timeout_sec)
                if r.status_code >= 500:
                    raise RuntimeError("HTTP %d" % r.status_code)
                if _waf_block(r):
                    raise RuntimeError("代理出口被 WAF 拒绝（自定义规则）")
                sess = s
                chosen = cand
                log("[proxy] 使用 %s" % mask_proxy(cand))
                break
            except Exception as e:
                errors.append("%s: %s" % (mask_proxy(cand), str(e)[:120]))
        if sess is None:
            raise RuntimeError("代理不可用：" + "；".join(errors[:2]))
    else:
        sess = _new_session()
        r = sess.get(warm_url, timeout=cfg.request_timeout_sec)
        log("[proxy] 直连")
    warm = r
    final_url = str(getattr(warm, "url", "") or warm_url)
    if _challenge(warm):
        solver = CaptchaRun(cfg.captcha_token, cfg.captcha_base, log=log)
        if not chosen:
            raise RuntimeError("遇到 Cloudflare challenge 且当前直连；需要可用代理后用 CloudFlare5s")
        sol = solver.cloudflare5s(final_url, cfg.proxy, timeout=180)
        for k, v in (sol.get("cookies") or {}).items():
            sess.cookies.set(k, v, domain=".liner.com")
        warm = sess.get(warm_url, timeout=cfg.request_timeout_sec)
        final_url = str(getattr(warm, "url", "") or warm_url)
    if warm.status_code != 200:
        raise RuntimeError("预热页面失败 HTTP %d: %s" %
                           (warm.status_code, (warm.text or "")[:160]))
    # 入口短链 302 → /redeem?code=...；用落地 URL 做 Referer 并解析 code。
    referer = final_url if final_url.startswith(platform) else platform + (cfg.redeem_path or DEFAULT_REDEEM_PATH)
    entry_query = urllib.parse.parse_qs(urllib.parse.urlsplit(final_url).query)
    entry_code = ""
    for key in ("code", "promo_code"):
        vals = entry_query.get(key) or []
        if vals and str(vals[0]).strip():
            entry_code = str(vals[0]).strip().upper()
            break
    if entry_url:
        try:
            eu = urllib.parse.urlsplit(entry_url)
            log("[entry] 经活动入口 %s 进入%s%s" %
                (eu.netloc + eu.path, "，落地 code=" if entry_code else "",
                 entry_code or "（未带 code）"))
        except Exception:
            pass
    landing_path = urllib.parse.urlsplit(referer).path or "/redeem"
    landing_source = (entry_query.get("utm_source") or entry_query.get("source") or ["x"])[0] or "x"
    promo = entry_code or (cfg.promo_code or "").strip().upper()
    if promo and entry_code and promo != (cfg.promo_code or "").strip().upper():
        log("[entry] 使用落地页 promo code=%s（覆盖设置值）" % promo)
    if promo:
        try:
            pr = sess.get(platform + "/api/promotions/promo-codes/" +
                          urllib.parse.quote(promo, safe=""),
                          headers={"Referer": referer},
                          timeout=cfg.request_timeout_sec)
            if pr.status_code == 200:
                pj = pr.json() or {}
                log("[entry] 入口优惠 %s（%s）" %
                    (pj.get("amountDisplay", "?"), pj.get("label", "-")))
        except Exception:
            pass
    _pace(cfg, 0.5, 1.2)

    # login-methods 只用于确认 magic_link 可用；失败不影响主流程。
    try:
        r = sess.post(platform + "/api/auth/login-methods",
                      json={"email": email},
                      headers={"Origin": platform, "Referer": referer},
                      timeout=cfg.request_timeout_sec)
        if r.status_code == 200:
            methods = (r.json() or {}).get("methods") or []
            if "magic_link" not in methods:
                log("[auth] login-methods 未返回 magic_link: %s" % methods)
        else:
            log("[auth] login-methods HTTP %d（继续）" % r.status_code)
    except Exception as e:
        log("[auth] login-methods 失败（继续）: %s" % str(e)[:120])

    solver = CaptchaRun(cfg.captcha_token, cfg.captcha_base, log=log)
    device_id = str(uuid.uuid4())
    request_id = ""
    magic_ok = False
    last_err = ""
    attempts = max(1, int(cfg.captcha_attempts or 1))
    for attempt in range(1, attempts + 1):
        progress("captcha", "获取 Turnstile token（第 %d/%d 次）" % (attempt, attempts))
        tok = solver.turnstile(cfg.site_key, referer, cfg.turnstile_action or "")
        body = {
            "email": email,
            "entryType": cfg.entry_type or DEFAULT_ENTRY_TYPE,
            "deviceId": device_id,
            "source": landing_source,
            "touchLandingEventPage": landing_path,
            "turnstileToken": tok,
        }
        if promo:
            body["promotionType"] = cfg.promotion_type or DEFAULT_PROMOTION_TYPE
            body["promotionCode"] = promo
        progress("magic_link", "提交魔法链接请求")
        r = sess.post(platform + "/api/auth/magic-link/request", json=body,
                      headers={"Origin": platform, "Referer": referer},
                      timeout=cfg.request_timeout_sec)
        if r.status_code == 200:
            try:
                j = r.json()
            except Exception:
                j = {}
            request_id = str(j.get("requestId") or "")
            magic_ok = True
            log("[magic] 已发出验证码邮件 requestId=%s expires=%s min" %
                (request_id[:8] + "…" if request_id else "-",
                 j.get("expiresInMinutes", "-")))
            break
        if _challenge(r):
            # 真 Cloudflare 5s 盾：仅在有代理时解，解完换新 token 重试。
            if not chosen:
                raise RuntimeError("魔法链接请求遇到 Cloudflare challenge（直连无法解）")
            sol = solver.cloudflare5s(referer, cfg.proxy, timeout=180)
            for k, v in (sol.get("cookies") or {}).items():
                sess.cookies.set(k, v, domain=".liner.com")
            last_err = "Cloudflare challenge"
        elif _waf_block(r):
            raise RuntimeError("魔法链接请求被 WAF 拒绝 HTTP %d" % r.status_code)
        else:
            try:
                err = ((r.json() or {}).get("error") or {})
                code = str(err.get("code") or "")
                msg = str(err.get("message") or "")
            except Exception:
                code, msg = "", (r.text or "")[:160]
            last_err = "HTTP %d %s %s" % (r.status_code, code, msg)
            if code == "HUMAN_VERIFICATION_FAILED" or r.status_code == 403:
                log("[magic] Turnstile 未被接受，换新 token 重试：%s" % last_err)
                _pace(cfg, 0.6, 1.5)
                continue
            if r.status_code == 429:
                retry_after = r.headers.get("Retry-After", "")
                wait = 5
                try:
                    wait = max(2, min(60, int(retry_after)))
                except Exception:
                    pass
                log("[magic] 被限流 429，等待 %ds" % wait)
                time.sleep(wait)
                continue
            raise RuntimeError("魔法链接请求失败：" + last_err)
    if not magic_ok:
        raise RuntimeError("Turnstile 多次未被接受：" + last_err)

    _pace(cfg, 0.4, 1.0)

    # 在等邮件期间也按前端的节奏轮询 poll（cookie ml_poll 已被 request 下发）。
    def abort_check() -> Optional[str]:
        try:
            pr = sess.get(platform + "/api/auth/magic-link/poll",
                          headers={"Referer": referer},
                          timeout=cfg.request_timeout_sec)
            if pr.status_code != 200:
                return None
            st = str((pr.json() or {}).get("status") or "")
        except Exception:
            return None
        if st == "blocked":
            return "魔法链接进入冷却（blocked）"
        if st in ("expired", "no_session"):
            return "魔法链接请求已过期（%s）" % st
        return None

    progress("mail_wait", "等待 Liner 验证码邮件")
    code = mailbox.wait_for_code(baseline, timeout_s=cfg.mail_timeout_sec,
                                 poll_s=cfg.mail_poll_sec, abort=abort_check)
    progress("verify", "提交验证码")
    r = sess.post(platform + "/api/auth/magic-link/verify-code",
                  json={"code": code},
                  headers={"Content-Type": "application/json",
                           "Origin": platform, "Referer": referer},
                  timeout=cfg.request_timeout_sec)
    if r.status_code == 403:
        raise RuntimeError("验证码校验被冷却（403 cooldown）")
    try:
        vj = r.json()
    except Exception:
        vj = {}
    vstatus = str(vj.get("status") or "")
    if r.status_code != 200 or vstatus != "authenticated":
        raise RuntimeError("验证码校验失败：HTTP %d status=%s attemptsLeft=%s" %
                           (r.status_code, vstatus or "?", vj.get("attemptsLeft", "-")))
    log("[verify] 登录成功，会话已建立")

    _pace(cfg, 0.4, 1.0)
    progress("me", "读取账号信息")
    r = sess.get(platform + "/api/me",
                 headers={"Referer": platform + "/billing"},
                 timeout=cfg.request_timeout_sec)
    if r.status_code != 200:
        raise RuntimeError("GET /api/me 失败 HTTP %d" % r.status_code)
    me = r.json() or {}
    if not me.get("userId"):
        raise RuntimeError("GET /api/me 缺少 userId")
    team_id = str(me.get("activeTeam") or "")
    if not team_id:
        for t in me.get("teams") or []:
            if t.get("isPersonal"):
                team_id = str(t.get("teamId") or "")
                break
    log("[me] userId=%s accountId=%s" % (me.get("userId"), me.get("accountId")))

    _pace(cfg, 0.9, 1.8)
    progress("key", "创建 API Key")
    r = sess.post(platform + "/api/keys",
                  json={"name": cfg.key_name or DEFAULT_KEY_NAME,
                        "creationMethod": "platform_page_key_create_page",
                        "eventPage": "/playground"},
                  headers={"Content-Type": "application/json",
                           "Origin": platform,
                           "Referer": platform + "/playground/llm-gemini-router"},
                  timeout=cfg.request_timeout_sec)
    if r.status_code not in (200, 201):
        raise RuntimeError("创建 API Key 失败 HTTP %d: %s" %
                           (r.status_code, (r.text or "")[:160]))
    kj = r.json() or {}
    api_key = str(kj.get("key") or "")
    if not api_key:
        raise RuntimeError("创建 API Key 响应没有 key 明文")
    log("[key] 已创建 keyPrefix=%s" % (kj.get("keyPrefix") or api_key[:8]))

    promo_result = {}
    promo_error = ""
    if cfg.redeem_promo and promo:
        _pace(cfg, 0.6, 1.2)
        progress("promo", "领取 promo 额度")
        try:
            r = sess.post(platform + "/api/billing/promo-codes/" +
                          urllib.parse.quote(promo, safe="") + "/redeem",
                          json={"entry": "qr", "triggerType": "promo_code_link"},
                          headers={"Content-Type": "application/json",
                                   "Origin": platform,
                                   "Referer": platform + "/billing"},
                          timeout=cfg.request_timeout_sec)
            if r.status_code == 200:
                promo_result = r.json() or {}
                log("[promo] 已领取 %s（%s）" %
                    (promo_result.get("amountDisplay", "?"),
                     promo_result.get("label", "-")))
            else:
                promo_error = "HTTP %d: %s" % (r.status_code, (r.text or "")[:160])
                log("[promo] 未领取成功（继续）: " + promo_error)
        except Exception as e:
            promo_error = str(e)[:160]
            log("[promo] 未领取成功（继续）: " + promo_error)

    _pace(cfg, 0.4, 0.9)
    progress("billing", "读取余额 / 额度")
    balance = {}
    try:
        r = sess.get(platform + "/api/billing/balance",
                     headers={"Referer": platform + "/billing"},
                     timeout=cfg.request_timeout_sec)
        if r.status_code == 200:
            balance = r.json() or {}
    except Exception as e:
        log("[billing] 读取余额失败: %s" % str(e)[:120])
    free_quota = {}
    try:
        r = sess.get(platform + "/api/billing/free-quota",
                     headers={"Referer": platform + "/billing"},
                     timeout=cfg.request_timeout_sec)
        if r.status_code == 200:
            free_quota = r.json() or {}
    except Exception as e:
        log("[billing] 读取免费额度失败: %s" % str(e)[:120])
    credits = []
    try:
        r = sess.get(platform + "/api/billing/credit-history",
                     params={"size": 20},
                     headers={"Referer": platform + "/billing"},
                     timeout=cfg.request_timeout_sec)
        if r.status_code == 200:
            credits = (r.json() or {}).get("items") or []
    except Exception:
        pass

    refresh_token = ""
    access_token = ""
    try:
        cj = sess.cookies.get_dict() or {}
        refresh_token = str(cj.get("refresh_token") or "")
        access_token = str(cj.get("access_token") or "")
    except Exception:
        pass

    egress_ip = ""
    try:
        tr = sess.get("https://www.cloudflare.com/cdn-cgi/trace", timeout=12)
        if tr.status_code == 200:
            for line in tr.text.splitlines():
                if line.startswith("ip="):
                    egress_ip = line.split("=", 1)[1].strip()
                    break
    except Exception:
        pass

    card_bound = False
    card_type = ""
    card_last4 = ""
    card_error = ""
    bonus_state = ""
    payment_method = {}
    if cfg.bind_card:
        card_line = (cfg.card_line or "").strip()
        if not card_line and cfg.card_lines:
            try:
                idx = int(cfg.card_index or 0) % len(cfg.card_lines)
                card_line = str(cfg.card_lines[idx] or "").strip()
            except Exception:
                card_line = ""
        if card_line:
            progress("bind_card", "绑定支付卡（Paddle Save card，不扣款）")
            try:
                from liner_bind import bind_card as _bind_card
                br = _bind_card({
                    "email": email,
                    "access_token": access_token,
                    "refresh_token": refresh_token,
                    "card_line": card_line,
                    "holder": cfg.cardholder or "",
                    "country": cfg.card_country or "US",
                    "postal": cfg.card_postal or "",
                    "proxy": chosen or cfg.proxy or "",
                    "timeout_sec": cfg.bind_timeout_sec or 150,
                }, log=log, progress=progress)
                card_bound = bool(br.get("card_bound"))
                card_type = str(br.get("card_type") or "")
                card_last4 = str(br.get("card_last4") or "")
                card_error = str(br.get("card_error") or "")
                payment_method = br.get("payment_method") or {}
                bonus_state = str((br.get("bonus") or {}).get("state") or "")
                if card_bound:
                    log("[bind] 已绑卡 %s ****%s" % (card_type or "card", card_last4))
                else:
                    log("[bind] 绑卡失败（账号仍注册成功）: %s" % card_error[:200])
            except Exception as e:
                card_error = str(e)[:300]
                log("[bind] 绑卡异常（账号仍注册成功）: %s" % card_error)
        else:
            log("[bind] 未配置卡池，跳过绑卡")

    progress("done", "注册完成")
    usable = balance.get("usableByProduct") or {}
    return {
        "ok": True,
        "email": email,
        "api_key": api_key,
        "key_id": kj.get("id") or "",
        "key_prefix": kj.get("keyPrefix") or "",
        "key_suffix": kj.get("keySuffix") or "",
        "key_name": cfg.key_name or DEFAULT_KEY_NAME,
        "user_id": me.get("userId") or "",
        "account_id": me.get("accountId") or "",
        "team_id": team_id,
        "balance": balance.get("balance"),
        "balance_display": balance.get("balanceDisplay") or "",
        "usable_by_product": usable,
        "billing_mode": balance.get("billingMode") or "",
        "promo": promo_result,
        "promo_error": promo_error,
        "credits": [{
            "amount": c.get("amount"),
            "amount_display": c.get("amountDisplay"),
            "type": c.get("type"),
            "label": c.get("label"),
            "expires_at": c.get("expiresAt"),
        } for c in credits[:5]] if isinstance(credits, list) else [],
        "free_quota": {
            "enabled": free_quota.get("enabled"),
            "date": free_quota.get("date"),
            "reset_at": free_quota.get("resetAt"),
            "products": len(free_quota.get("products") or []),
        } if free_quota else {},
        "refresh_token": refresh_token,
        "access_token": access_token,
        "egress_ip": egress_ip,
        "card_bound": card_bound,
        "card_type": card_type,
        "card_last4": card_last4,
        "card_error": card_error,
        "payment_method": payment_method,
        "bonus_state": bonus_state,
        "proxy": mask_proxy(chosen),
        "request_id": request_id,
        "elapsed": round(time.time() - started, 1),
        "stage": "done",
        "error": "",
    }


def run_from_dict(payload: dict, log: Callable = _noop,
                  progress: Callable = _noop) -> dict:
    cfg = LinerConfig.from_dict(payload)
    cfg.log = log
    cfg.progress = progress
    try:
        return register(cfg)
    except Exception as e:
        return {
            "ok": False,
            "email": cfg.email,
            "api_key": "",
            "stage": "",
            "error": str(e)[:500],
            "elapsed": 0,
        }
