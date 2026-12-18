"""
混合注册机：浏览器过 CF + 协议跑业务

为什么必须混合（实测 2026-11-08）:
  auth.mistral.ai    协议可用 ✅
  admin.mistral.ai   协议可用 ✅
  console.mistral.ai 协议 403 ❌（CF 校验 JA3，curl 过不了）
  chat.mistral.ai    协议 403 ❌（同上）

所以：
  - 注册/验证/身份/账单/Key/取消  -> 纯协议（快）
  - Studio ToS / Chat ToS / Vibe CLI Key -> 浏览器内 evaluate

性能对比（单账号，实测）:
  全浏览器路径  ~95-140 秒
  混合路径      ~55-70 秒（浏览器生命周期缩短，且很多步骤并发）
  全协议路径    ~25 秒（但 console/chat 不可用）
"""
from __future__ import annotations

import json
import random
import re
import time
from dataclasses import dataclass, field
from typing import Optional

from core.browser import BrowserOptions, SignupBrowser
from core.cf import (find_turnstile_sitekey, guard_page,
                     inject_turnstile_token, make_solver, page_cf_state)
from core.chain_gateway import GatewayPool, find_working_proxy, probe_exit
from core.fingerprint import billing_address, build_profile, resolve_country
from core.mailbox import ICloudMailbox, Mailbox
from core.pacing import Pacer
from core.protocol import (
    AdminProtocol, ChatProtocol, ConsoleProtocol,
    ProtocolClient, ProtocolSession, parse_trpc, trpc_batch,
)
from core.proxy_pool import DEFAULT_SIDS, Proxy, ProxyPool


# ---------------------------------------------------------------- 浏览器侧动作
def browser_accept_studio_tos(page, navigate=None) -> dict:
    """console.mistral.ai 的 ToS —— 必须在浏览器里做（CF）"""
    url = "https://console.mistral.ai/plateforme/studio"
    if navigate:
        navigate(page, url)
    else:
        page.goto(url, wait_until="domcontentloaded", timeout=60000)
    page.wait_for_timeout(6000)
    body = page.locator("body").inner_text()
    if "Accept and continue" not in body:
        return {"ok": True, "already": True}
    try:
        page.get_by_role("button", name="Accept and continue").first.click(timeout=10000)
        page.wait_for_timeout(5000)
        return {"ok": True, "clicked": True}
    except Exception as e:
        return {"ok": False, "error": str(e)[:100]}


def browser_chat_actions(page, pacer=None, navigate=None) -> dict:
    """
    chat.mistral.ai 全流程——必须在浏览器里做（CF 拦截协议访问）。

    实测顺序（2026-11-08）:
      1. 打开 /code/extensions，页面会弹 Vibe ToS
         -> 点 "Accept and continue"
         -> 内部调用 user.acceptToS with {"newsletter": false}
      2. 展开 "Advanced" 才露出 Vibe API Key 区域
      3. 点 "Generate API Key"
         -> POST /api/code-trpc/apiKey.generateApiKey?batch=1
         -> 返回 vibeApiKey / vibeApiKeyId

    坑 1: 没接受 Vibe ToS 就调 generateApiKey 会 400 "Bad request"
    坑 2: **账号必须先完成 billing setup**（有过支付方式）
          实测 is_billing_setup=False 的账号，即使 ToS 已接受，
          generateApiKey 仍固定返回 400 Bad request。
          判定方法: admin 的 billing.info -> is_billing_setup
    """
    url = "https://chat.mistral.ai/code/extensions"
    if navigate:
        navigate(page, url)
    else:
        page.goto(url, wait_until="domcontentloaded", timeout=60000)
    page.wait_for_timeout(9000)

    out: dict = {}

    # ---- 1. 接受 Vibe ToS ----
    accepted = False
    for _ in range(3):
        try:
            btn = page.get_by_role("button", name="Accept and continue").first
            if btn.count():
                btn.click(timeout=8000)
                page.wait_for_timeout(6000)
                accepted = True
                continue
            break
        except Exception:
            break
    out["vibe_tos_accepted"] = accepted

    # 补一次显式 acceptToS（newsletter=false，与页面一致）
    try:
        r = page.evaluate("""async () => {
            const res = await fetch('/api/trpc/user.acceptToS?batch=1', {
                method:'POST', credentials:'include',
                headers:{'Content-Type':'application/json','x-trpc-source':'nextjs-react'},
                body: JSON.stringify({"0":{json:{newsletter:false}}})});
            return JSON.stringify({s:res.status, b:(await res.text()).slice(0,200)});
        }""")
        out["tos_call"] = json.loads(r).get("s")
    except Exception as e:
        out["tos_call"] = str(e)[:60]

    # ---- 2. 隐私开关 ----
    def _post(proc, body):
        try:
            return json.loads(page.evaluate("""async ([proc, body]) => {
                const res = await fetch('/api/trpc/'+proc+'?batch=1', {
                    method:'POST', credentials:'include',
                    headers:{'Content-Type':'application/json','x-trpc-source':'nextjs-react'},
                    body: JSON.stringify({"0":{json:body}})});
                return JSON.stringify({s:res.status});
            }""", [proc, body])).get("s")
        except Exception:
            return None

    # 三个隐私开关同样是连续请求，逐条拉开
    out["training"] = _post("user.setMessageTrainingUse", {"enabled": False})
    if pacer:
        pacer.wait("after_chat_tos")
    out["knowledge"] = _post("user.setKnowledgeEnabled", {"enabled": False})
    if pacer:
        pacer.wait("after_chat_tos")
    out["localisation"] = _post("user.setLocalisationConsent", {"consent": False})

    # ---- 3. 展开 Advanced ----
    try:
        adv = page.get_by_role("button", name="Advanced").first
        if adv.count():
            adv.click(timeout=8000)
            page.wait_for_timeout(3000)
            out["advanced_expanded"] = True
    except Exception:
        out["advanced_expanded"] = False

    # ---- 4. 生成 Vibe CLI Key ----
    # 先直接调接口（页面已挂载且 ToS 已接受时可直接成功）
    out["vibe_cli_key"] = ""
    try:
        r = page.evaluate("""async () => {
            const res = await fetch('/api/code-trpc/apiKey.generateApiKey?batch=1',{
                method:'POST', credentials:'include',
                headers:{'Content-Type':'application/json','x-trpc-source':'nextjs-react'},
                body: JSON.stringify({"0":{json:null,meta:{values:["undefined"],v:1}}})});
            return JSON.stringify({s:res.status, b:(await res.text()).slice(0,400)});
        }""")
        parsed = json.loads(r)
        out["vibe_call_status"] = parsed.get("s")
        if parsed.get("s") == 200:
            d = json.loads(parsed["b"])
            if isinstance(d, list):
                j = d[0]["result"]["data"]["json"]
                out["vibe_cli_key"] = j.get("vibeApiKey", "")
                out["vibe_cli_key_id"] = j.get("vibeApiKeyId", "")
    except Exception as e:
        out["vibe_call_error"] = str(e)[:100]

    # 接口失败再走 UI 点击
    if not out["vibe_cli_key"]:
        try:
            gen = page.get_by_role("button", name="Generate API Key").first
            if gen.count():
                gen.click(timeout=10000)
                page.wait_for_timeout(10000)
                out["generate_clicked"] = True
                import re as _re
                found = _re.findall(r"mstrl_[A-Za-z0-9_]{20,}",
                                    page.locator("body").inner_text())
                if found:
                    out["vibe_cli_key"] = found[0]
        except Exception as e:
            out["generate_error"] = str(e)[:100]

    return out


# ---------------------------------------------------------------- 主流程
@dataclass
class HybridResult:
    email: str = ""
    password: str = ""
    sid: str = ""
    identity_id: str = ""
    org_uuid: str = ""
    workspace_uuid: str = ""
    keys: dict = field(default_factory=dict)
    vibe_cli_key: str = ""
    tos: dict = field(default_factory=dict)
    billing: dict = field(default_factory=dict)
    status: str = "pending"
    error: str = ""
    # 本次实际使用的出口 IP 与国家（由 cloudflare trace 实测）
    exit_ip: str = ""
    country: str = ""
    # captcharun 过盾次数（0 表示没触发挑战）
    cf_hits: int = 0
    # 浏览器 storage_state（cookies + origins），用于后续统一解绑/改卡等操作
    session: dict = field(default_factory=dict)

    def to_dict(self):
        return self.__dict__.copy()


class HybridRunner:
    def __init__(self, pool: ProxyPool | None = None,
                 gw: GatewayPool | None = None, headless: bool = False):
        self.pool = pool or ProxyPool(DEFAULT_SIDS)
        self.gw = gw or GatewayPool()
        self.headless = headless
        self._log = lambda *a, **k: None
        self.pacer = Pacer(debug=self._log)
        # Cloudflare 兜底：captcharun 只在出现真 challenge 时调用
        self._solver = None
        self._cf_proxy = ""
        self._cf_hits = 0

    def debug(self, on=True, stream=None):
        if on:
            import sys
            out = stream or sys.stdout
            self._log = lambda *a, **k: print(*a, file=out, **k)
            self.pacer = Pacer(debug=self._log)
        return self

    # ---------- 入口 ----------
    def run(self, email: str, mailbox_url: str, password: str,
            first: str = "", last: str = "", region: str = "CA",
            skip_register: bool = False, forced_proxy: str = "",
            exit_geo: dict | None = None,
            exclude_ips: list[str] | None = None,
            start_index: int = 0) -> HybridResult:
        """跑一个账号。

        forced_proxy / exit_geo 由 worker 预先解析好传进来（省一次探测）；
        不传就自己从池里挑一个出口 IP 未被占用的代理。
        region 只在出口国无法识别时作为回退，正常情况下以实测出口国为准。
        """
        r = HybridResult(email=email, password=password)
        try:
            if forced_proxy:
                px = Proxy.from_url(forced_proxy)
                local = self.gw.get(forced_proxy)
                geo = exit_geo or probe_exit(local)
            else:
                px, local, geo = find_working_proxy(
                    self.pool, self.gw,
                    exclude_ips=exclude_ips, start_index=start_index)
            if not px:
                raise RuntimeError("no working proxy (or every exit IP already used)")

            r.sid = px.sid
            r.exit_ip = (geo or {}).get("ip", "")
            # 画像国家必须来自实测出口国，而不是人工填的 region
            country = resolve_country((geo or {}).get("country"), region)
            r.country = country
            prof = build_profile(email, country)
            r.billing = billing_address(email, country)

            # ========== 阶段 A: 注册 + 验证（浏览器） ==========
            #
            # 2026-12-13 实测：auth.mistral.ai 的 /self-service/registration/browser
            # 和 /verification/browser 被 Cloudflare 自定义规则拦住
            # （403 {"ruleId":"qubu-20261209f"}）。同一套 cookie + 同一 UA 的
            # curl/requests 依然 403，说明判定依据是 TLS/HTTP2 指纹；
            # 这种自定义规则 cf_clearance 也不放行，只能走真浏览器。
            # 所以注册/验证在浏览器里完成，协议侧只保留 admin 业务接口。
            self._cf_proxy = forced_proxy or (px.url if px else "")
            with SignupBrowser(prof, local, BrowserOptions(headless=self.headless)) as sb:
                page = sb.page

                def nav(pg, url):
                    return self._guard(sb, pg, url)

                if not skip_register:
                    self.pacer.wait("register_start")
                    base_ids = self._mailbox_baseline(email, mailbox_url)
                    self._register_browser(sb, email, password, first, last)
                    r.status = "registered"
                    self.pacer.wait("after_register")

                    self.pacer.wait("before_submit_code")
                    code = self._wait_code(mailbox_url, email,
                                           baseline=base_ids, timeout_s=240)
                    if not code:
                        raise RuntimeError("no verification code")
                    self._log(f"[A] code={code}")
                    self._verify_browser(sb, code)
                    r.status = "verified"
                    self._log("[A] email verified")
                    self.pacer.wait("after_verify")
                else:
                    self._login(page, email, password, sb)
                    self.pacer.wait("after_login")

                # --- 浏览器侧：console / chat ---
                self.pacer.wait("before_studio_tos")
                r.tos["studio"] = browser_accept_studio_tos(page, navigate=nav)
                self._log(f"[B] studio tos {r.tos['studio']}")
                self.pacer.wait("after_studio_tos")

                self.pacer.wait("before_chat_act")
                chat_res = browser_chat_actions(page, pacer=self.pacer, navigate=nav)
                r.tos["chat"] = chat_res.get("tos_call")
                r.vibe_cli_key = chat_res.get("vibe_cli_key", "")
                self._log(f"[B] chat actions {list(chat_res.keys())}")

                cookies = {c["name"]: c["value"] for c in sb.context.cookies()}
                # 会话落库：后续统一解绑支付方式时直接复用，不再依赖密码/二次登录
                try:
                    r.session = sb.context.storage_state()
                except Exception as e:
                    self._log(f"[session] storage_state failed: {e}")

                # ---- 注册后账号设置：关闭训练数据留存 / 开启 Labs / 文件上限 250MB ----
                try:
                    self.pacer.wait("before_billing")
                    page.goto("https://admin.mistral.ai/plateforme/limits",
                              wait_until="domcontentloaded", timeout=60000)
                    time.sleep(2)
                    pres = page.evaluate("""async () => {
                      const out = {};
                      const html = await (await fetch("/plateforme/limits", {credentials: "include"})).text();
                      const m = html.match(/customer_uuid[^0-9a-f]{1,8}([0-9a-f-]{36})/);
                      out.customerUuid = m ? m[1] : "";
                      try {
                        const r = await fetch("/api/billing/la-plateforme/training", {
                          method: "PATCH", credentials: "include",
                          headers: {"Content-Type": "application/json"},
                          body: JSON.stringify({training_allowed: false})
                        });
                        out.training = r.status;
                      } catch (e) { out.training_err = String(e); }
                      try {
                        const r = await fetch("/api/document-library/settings", {
                          method: "PUT", credentials: "include",
                          headers: {"Content-Type": "application/json"},
                          body: JSON.stringify({max_file_size_mb: 250})
                        });
                        out.filesize = r.status;
                      } catch (e) { out.filesize_err = String(e); }
                      try {
                        if (out.customerUuid) {
                          const r = await fetch("/api/local-trpc/albe.customerMetadata.setLabsEnabled", {
                            method: "POST", credentials: "include",
                            headers: {"Content-Type": "application/json", "x-trpc-source": "nextjs-react"},
                            body: JSON.stringify({json: {customerUuid: out.customerUuid, value: true}})
                          });
                          out.labs = r.status;
                        } else { out.labs = "no-customer-uuid"; }
                      } catch (e) { out.labs_err = String(e); }
                      return out;
                    }""")
                    self._log(f"[D] post-reg settings {pres}")
                except Exception as e:
                    self._log(f"[D] post-reg settings failed: {str(e)[:160]}")


            # --- 协议侧：admin 域全部 ---
            sess = ProtocolSession(cookies=cookies, headers=prof.headers(),
                                   nav_headers=prof.nav_headers(), proxy=local)
            cli = ProtocolClient(sess)
            adm = AdminProtocol(cli)

            me = adm.me_session()
            r.org_uuid = (me.get("organization") or {}).get("uuid", "")
            r.workspace_uuid = (me.get("workspace") or {}).get("uuid", "")
            self._log(f"[C] org={r.org_uuid} ws={r.workspace_uuid}")

            if r.workspace_uuid:
                for i, prod in enumerate(("API", "Vibe", "Studio")):
                    if i > 0:
                        # 连发三把 Key 是典型机器特征，这里拉开间隔
                        self.pacer.wait("between_keys")
                    kr = adm.create_api_key(r.workspace_uuid, product=prod)
                    r.keys[prod] = kr.get("key", "")
                    self._log(f"[C] {prod}: {r.keys[prod][:20]}...")
                self.pacer.wait("after_keys")

            r.cf_hits = self._cf_hits
            r.status = "ok"
        except Exception as e:
            r.status = "failed"
            r.error = f"{type(e).__name__}: {e}"
            self._log(f"[FAIL] {r.error}")
        r.cf_hits = self._cf_hits
        return r

    # ---------- Cloudflare / captcharun ----------
    @property
    def solver(self):
        """懒加载：debug() 会替换 _log，solver 必须在之后创建。
        平台由 CAPTCHA_PROVIDER 决定（captcharun / 2captcha）。"""
        if self._solver is None:
            self._solver = make_solver(log=self._log)
        return self._solver

    def _guard(self, sb, page, url: str) -> str:
        """浏览器导航 + 盾处理；遇到 WAF/未解盾直接抛出明确错误"""
        state = guard_page(page, sb.context, url, self._cf_proxy,
                           log=self._log, solver=self.solver)
        if state == "cleared":
            self._cf_hits += 1
            self._log(f"[cf] {url} 已过盾（captcharun）")
        elif state == "waf_block":
            raise RuntimeError(
                "Cloudflare WAF 拦截（自定义规则，cf_clearance 无效，需换 IP/浏览器）：" + url)
        elif state == "unsolved":
            raise RuntimeError(
                "Cloudflare challenge 未解（检查 CAPTCHARUN_TOKEN / 代理白名单）：" + url)
        return state

    def _wait_selector(self, sb, selector: str, timeout: int = 25000) -> None:
        """等元素；如果等不到但页面是 CF challenge，先过盾再等一次。

        大部分请求在首跳就被 guard 处理了，但 CF 也可能在中间跳转
        （Continue / Signup 的 303）时插入挑战，这里兜住这种二次触发。
        """
        page = sb.page
        try:
            page.wait_for_selector(selector, timeout=timeout)
            return
        except Exception:
            if page_cf_state(page) != "challenge":
                raise
            self._log("[cf] 中间跳转触发 challenge，尝试过盾")
            self._guard(sb, page, page.url)
            page.wait_for_selector(selector, timeout=timeout)

    def _solve_turnstile(self, sb) -> bool:
        """页面里出现 Turnstile 组件时，用 captcharun 换 token 并注入"""
        key = find_turnstile_sitekey(sb.page)
        if not key:
            return False
        if not self.solver.enabled:
            self._log("[cf] 页面有 Turnstile，但没有 CAPTCHARUN_TOKEN")
            return False
        try:
            token = self.solver.solve_turnstile(sb.page.url, key)
        except Exception as e:
            self._log(f"[cf] Turnstile 失败: {e}")
            return False
        n = inject_turnstile_token(sb.page, token)
        self._log(f"[cf] Turnstile token 已注入 {n} 个字段")
        return n > 0

    # ---------- 注册 / 验证（浏览器） ----------
    def _register_browser(self, sb, email: str, password: str,
                          first: str, last: str) -> None:
        page = sb.page
        self._guard(sb, page, "https://v2.auth.mistral.ai/login")
        self._wait_selector(sb, "input[name='email']", 30000)
        sb.human_pause(1.2, 2.6)
        sb.human_type(page, "input[name='email']", email)
        sb.human_pause(0.4, 1.1)
        page.get_by_role("button", name="Continue").first.click(timeout=10000)

        # 账号不存在时出现 Signup 表单（password + firstName + lastName）；
        # 已存在则是纯登录表单（只有 password）——这里是注册，不能继续。
        self._wait_selector(sb, "input[name='password']", 25000)
        page.wait_for_timeout(900)
        if page.locator("input[name='firstName']").count() == 0:
            raise RuntimeError("account already exists (login form); use skip_register")

        sb.human_pause(0.5, 1.3)
        sb.human_type(page, "input[name='password']", password)
        sb.human_pause(0.3, 0.8)
        sb.human_type(page, "input[name='firstName']", first)
        sb.human_pause(0.2, 0.6)
        sb.human_type(page, "input[name='lastName']", last)
        sb.human_pause(0.4, 1.0)
        self._solve_turnstile(sb)

        page.get_by_role("button", name="Signup").first.click(timeout=10000)

        # 提交后应直接进 /verification（验证码由注册动作自动发出）
        deadline = time.time() + 40
        while time.time() < deadline:
            if "/verification" in page.url:
                break
            if page.locator("input[inputmode='numeric']").count():
                break
            page.wait_for_timeout(1000)
        else:
            body = page.locator("body").inner_text()[:300]
            raise RuntimeError(f"signup did not reach verification: {body}")
        self._log(f"[register] signup ok url={page.url}")

    def _verify_browser(self, sb, code: str) -> None:
        page = sb.page
        if page.locator("input[inputmode='numeric']").count() == 0:
            btn = page.get_by_role("button", name="Send me a code by email")
            if not btn.count():
                btn = page.get_by_role("button", name="Resend one")
            if btn.count():
                btn.first.click(timeout=10000)
            self._wait_selector(sb, "input[inputmode='numeric']", 25000)
        self._solve_turnstile(sb)

        box = page.locator("input[inputmode='numeric']").first
        box.click()
        for ch in code:
            page.keyboard.type(ch, delay=random.randint(90, 170))
            time.sleep(random.uniform(0.05, 0.12))

        deadline = time.time() + 35
        while time.time() < deadline:
            body = page.locator("body").inner_text()[:500]
            low = body.lower()
            if "successfully verified" in low:
                return
            if ("invalid" in low or "expired" in low
                    or "incorrect" in low or "wrong" in low):
                raise RuntimeError(f"verification failed: {body[:200]}")
            page.wait_for_timeout(1000)
        body = page.locator("body").inner_text()[:200]
        raise RuntimeError(f"verification not confirmed: {body}")

    # ---------- 内部 ----------
    def _login(self, page, email: str, password: str, sb):
        self._guard(sb, page, "https://v2.auth.mistral.ai/login")
        self._wait_selector(sb, "input[name='email']", 30000)
        sb.human_pause(1.5, 2.5)
        sb.human_type(page, "input[name='email']", email)
        page.get_by_role("button", name="Continue").first.click(timeout=10000)
        self._wait_selector(sb, "input[name='password']", 20000)
        sb.human_pause(0.6, 1.2)
        sb.human_type(page, "input[name='password']", password)
        sb.human_pause(0.4, 1.0)
        page.get_by_role("button", name="Continue with password").first.click(timeout=10000)
        page.wait_for_timeout(10000)

    def _mailbox(self, email: str, mailbox_url: str) -> ICloudMailbox:
        return ICloudMailbox(
            Mailbox.from_line(f"{email}----{mailbox_url}"),
            proxy=__import__("os").environ.get("MIDA_PROXY") or None)

    def _mailbox_baseline(self, email: str, mailbox_url: str) -> set:
        """注册前记录已有邮件 id；验证码只认之后到达的邮件。

        必须在提交注册之前调用：现在验证码是注册动作自动发出的，
        提交后再取基线有概率把刚到的验证码邮件算成"旧邮件"。
        """
        mbx = self._mailbox(email, mailbox_url)
        j = mbx.fetch("all")
        if j.get("ok"):
            return {e.get("id") for e in (j.get("data") or {}).get("emails", [])}
        return set()

    def _wait_code(self, mailbox_url: str, email: str,
                   baseline: set | None = None,
                   timeout_s: int = 240) -> Optional[str]:
        mbx = self._mailbox(email, mailbox_url)
        base = set(baseline or set())
        if baseline is None:
            j = mbx.fetch("all")
            if j.get("ok"):
                base = {e.get("id") for e in (j.get("data") or {}).get("emails", [])}
        deadline = time.time() + timeout_s
        while time.time() < deadline:
            j = mbx.fetch("all")
            if j.get("ok"):
                for e in (j.get("data") or {}).get("emails", []):
                    if e.get("id") in base:
                        continue
                    blob = ((e.get("fromAddress") or "") + (e.get("subject") or "")).lower()
                    if "mistral" not in blob:
                        continue
                    m = re.search(r"\b(\d{6})\b", e.get("textContent") or "")
                    if m:
                        return m.group(1)
            time.sleep(5)
        return None
