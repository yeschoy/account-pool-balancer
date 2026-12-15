"""
Liner 绑卡（Paddle card setup）—— 浏览器自动化。

实测（2026-12-15，本机 + OVH）：
  - Liner Billing 页点 "Payment method" 会调
    POST /api/billing/payment-method/register 拿 transactionId，
    再用 Paddle.js 打开 inline checkout（buy.paddle.com/checkout/che_...）。
  - 该 checkout 是 **card setup only**：按钮文案 "Save card"，不扣款。
  - 表单：Cardholder / Card number / Expiry / CVV / Country / ZIP。
    默认美国，保存后 /api/billing/payment-method 变为
    {"registered":true,"type":"card","cardType":"...","cardLast4":"..."}。
  - Paddle 的 POST checkout-service.../pay 会被 Cloudflare 检查 preflight：
      * 本机/OVH 直连、headless Chrome → 403 CORS blocked
      * 美国住宅代理 + **headed** Chrome（Xvfb）→ 预检/请求通过
    所以卡绑定默认要求：每个账号有可用代理（settings.proxyPool），
    且使用 headed Chrome（容器内由 Xvfb 提供显示）。
  - 浏览器表单里点 Save card 前要等税务计算完成；过早点击会出现
    "Tax calculated! Click 'Save card' to try again."，需要再点一次。
  - 部分卡会进入 3DS："We are contacting your bank..."；
    本模块等待它完成，不做人工 OTP 输入（frictionless 3DS 自动过）。
"""
from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
import time
from typing import Callable, Optional
from urllib.parse import urlsplit

DEFAULT_CARDHOLDER = "timstone"
DEFAULT_COUNTRY = "US"
DEFAULT_POSTAL = "94612"

_PROXY_NAME_RE = re.compile(r"^[A-Za-z0-9._-]+$")


def _log_noop(*_a, **_k):
    pass


def parse_card_line(line: str, holder: str = "", postal: str = "") -> dict:
    """解析 卡号----MM/YY----CVV[----持卡人[----邮编]]。"""
    line = (line or "").strip()
    if not line:
        raise ValueError("卡行为空")
    parts = [p.strip() for p in line.split("----")]
    if len(parts) < 3:
        raise ValueError("卡行格式应为 卡号----MM/YY----CVV")
    number = re.sub(r"\D", "", parts[0])
    if not 12 <= len(number) <= 19:
        raise ValueError("卡号长度无效")
    exp = parts[1].replace(" ", "")
    m = re.match(r"^(\d{1,2})[/-]?(\d{2}|\d{4})$", exp)
    if not m:
        raise ValueError("有效期格式应为 MM/YY")
    month = int(m.group(1))
    year = m.group(2)
    year = int(year) if len(year) == 4 else 2000 + int(year)
    if not 1 <= month <= 12:
        raise ValueError("有效期月份无效")
    cvv = re.sub(r"\D", "", parts[2])
    if not 3 <= len(cvv) <= 4:
        raise ValueError("CVV 长度无效")
    return {
        "number": number,
        "month": month,
        "year": year,
        "expiry": "%02d/%02d" % (month, year % 100),
        "cvv": cvv,
        "holder": (parts[3] if len(parts) > 3 and parts[3] else (holder or DEFAULT_CARDHOLDER)),
        "postal": (parts[4] if len(parts) > 4 and parts[4] else (postal or DEFAULT_POSTAL)),
        "masked": ("****" + number[-4:]) if number else "",
    }


def _split_proxy(raw: str) -> dict:
    raw = (raw or "").strip()
    if not raw:
        return {}
    if "://" not in raw:
        raw = "http://" + raw
    scheme = raw.split("://", 1)[0].lower()
    # zooproxy 标称 socks5、实际是 HTTP CONNECT 网关；Playwright 使用 http。
    if scheme.startswith("socks"):
        raw = "http://" + raw.split("://", 1)[1]
    u = urlsplit(raw)
    if not u.hostname or not u.port:
        return {}
    p = {"server": "http://%s:%d" % (u.hostname, u.port)}
    if u.username:
        p["username"] = u.username
    if u.password:
        p["password"] = u.password
    return p


# ---------------------------------------------------------------- Xvfb

_XVFB: Optional[subprocess.Popen] = None


def _probe_display(disp: str) -> bool:
    xdpy = shutil.which("xdpyinfo")
    if not xdpy:
        return True
    try:
        r = subprocess.run([xdpy, "-display", disp], capture_output=True, timeout=5)
        return r.returncode == 0
    except Exception:
        return False


def ensure_display(log: Callable = _log_noop) -> str:
    """Linux 容器里为 headed Chrome 起一个 Xvfb。macOS/Windows 直接返回。"""
    global _XVFB
    disp = (os.environ.get("DISPLAY") or "").strip()
    if disp:
        return disp
    if os.name == "nt" or sys.platform == "darwin":
        return ""
    xvfb = shutil.which("Xvfb")
    if not xvfb:
        log("[bind] 未找到 Xvfb；headed Chrome 可能无法启动")
        return ""
    start = int(os.environ.get("LINER_XVFB_DISPLAY") or 98)
    for num in range(start, start + 12):
        sock = "/tmp/.X11-unix/X%d" % num
        if os.path.exists(sock) and _probe_display(":%d" % num):
            os.environ["DISPLAY"] = ":%d" % num
            return ":%d" % num
        try:
            proc = subprocess.Popen(
                [xvfb, ":%d" % num, "-screen", "0", "1920x1080x24", "-nolisten", "tcp"],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        except Exception as e:
            log("[bind] Xvfb 启动失败: %s" % str(e)[:120])
            return ""
        for _ in range(30):
            time.sleep(0.1)
            if os.path.exists(sock) and proc.poll() is None:
                _XVFB = proc
                os.environ["DISPLAY"] = ":%d" % num
                log("[bind] Xvfb 已启动 DISPLAY=:%d" % num)
                return ":%d" % num
        if proc.poll() is not None:
            continue
        break
    log("[bind] Xvfb 起不来")
    return ""


def stop_display():
    global _XVFB
    if _XVFB is not None:
        try:
            _XVFB.terminate()
        except Exception:
            pass
        _XVFB = None


# ---------------------------------------------------------------- bind

def _dismiss_dialogs(page, log):
    for _ in range(6):
        dialogs = page.locator('div[role="dialog"]')
        if dialogs.count() == 0:
            return
        d = dialogs.first
        clicked = False
        for name in ("Skip this offer", "Not now", "Maybe later", "Close", "Just exploring for now"):
            btn = d.get_by_role("button", name=name)
            if btn.count():
                try:
                    btn.first.click(timeout=2000)
                    clicked = True
                    break
                except Exception:
                    pass
        if not clicked:
            # 文字按钮（"Just exploring for now" 等）可能不是 role=button
            for text in ("Just exploring for now", "Skip this offer"):
                el = d.get_by_text(text, exact=False)
                if el.count():
                    try:
                        el.first.click(timeout=2000)
                        clicked = True
                        break
                    except Exception:
                        pass
        if not clicked:
            page.keyboard.press("Escape")
        page.wait_for_timeout(700)


def _payment_method(page) -> dict:
    try:
        txt = page.evaluate("fetch('/api/billing/payment-method',{credentials:'include'}).then(r=>r.text())")
    except Exception:
        return {}
    try:
        import json
        return json.loads(txt or "{}")
    except Exception:
        return {}


def _bonus(page) -> dict:
    try:
        txt = page.evaluate("fetch('/api/promotions/first-payment-bonus/me',{credentials:'include'}).then(r=>r.text())")
        import json
        return json.loads(txt or "{}")
    except Exception:
        return {}


def bind_card(cfg: dict, log: Optional[Callable] = None,
              progress: Optional[Callable] = None) -> dict:
    """用已登录的 Liner 会话走 Billing → Payment method → Paddle Save card。

    cfg 字段：
      email, access_token, refresh_token,
      card_line (或 number/month/year/cvv/holder/postal), country, postal,
      proxy (上游代理 URL；Paddle 需要干净出口), timeout_sec
    返回：{ok, card_bound, card_type, card_last4, payment_method, bonus, error}
    """
    log = log or _log_noop
    progress = progress or _log_noop
    holder = (cfg.get("holder") or "").strip()
    postal = (cfg.get("postal") or "").strip()
    country = (cfg.get("country") or DEFAULT_COUNTRY).strip().upper()
    if cfg.get("card_line"):
        card = parse_card_line(cfg["card_line"], holder, postal)
    else:
        card = parse_card_line("%s----%02d/%d----%s" % (
            cfg.get("number", ""), int(cfg.get("month") or 0),
            int(cfg.get("year") or 0), cfg.get("cvv", "")), holder, postal)
    if not cfg.get("access_token") and not cfg.get("refresh_token"):
        return {"ok": False, "card_bound": False, "card_error": "缺少 Liner 会话令牌",
                "payment_method": {}, "bonus": {}}
    try:
        from playwright.sync_api import sync_playwright
    except Exception as e:
        return {"ok": False, "card_bound": False,
                "card_error": "缺少 playwright（需要 pip install playwright）: %s" % str(e)[:120],
                "payment_method": {}, "bonus": {}}

    proxy = _split_proxy(cfg.get("proxy") or "")
    if not proxy:
        log("[bind] 未配置代理：Paddle 预检可能被 Cloudflare 403 拦截")
    timeout = int(cfg.get("timeout_sec") or 150)
    progress("bind_card", "打开 Liner Billing，准备 Paddle Save card")
    ensure_display(log)
    out = {"ok": False, "card_bound": False, "card_type": "", "card_last4": "",
           "payment_method": {}, "bonus": {}, "card_error": ""}
    browser = None
    try:
        with sync_playwright() as pw:
            launch_kwargs = {
                "headless": False,
                "args": ["--disable-blink-features=AutomationControlled",
                         "--no-sandbox", "--disable-dev-shm-usage"],
            }
            if proxy:
                launch_kwargs["proxy"] = proxy
            try:
                browser = pw.chromium.launch(channel="chrome", **launch_kwargs)
            except Exception as e:
                log("[bind] channel=chrome 启动失败（%s），改用内置 chromium" % str(e)[:100])
                browser = pw.chromium.launch(**launch_kwargs)
            ctx = browser.new_context(viewport={"width": 1400, "height": 1000},
                                      locale="en-US", timezone_id="America/Los_Angeles")
            cookies = []
            if cfg.get("access_token"):
                cookies.append({"name": "access_token", "value": cfg["access_token"],
                                "domain": ".liner.com", "path": "/api",
                                "httpOnly": True, "sameSite": "Lax"})
            if cfg.get("refresh_token"):
                cookies.append({"name": "refresh_token", "value": cfg["refresh_token"],
                                "domain": ".liner.com", "path": "/api/auth",
                                "httpOnly": True, "sameSite": "Lax"})
            ctx.add_cookies(cookies)
            page = ctx.new_page()
            diag = {"cors": False, "pay_status": 0, "pay_body": ""}

            def _on_console(m):
                try:
                    if m.type == "error" and ("CORS" in m.text or "Failed to fetch" in m.text):
                        diag["cors"] = True
                        log("[bind] 浏览器网络错误: " + m.text[:160])
                except Exception:
                    pass

            def _on_response(r):
                try:
                    if "/transaction-checkout/" in r.url and r.url.endswith("/pay"):
                        diag["pay_status"] = r.status
                        if r.status >= 400:
                            diag["pay_body"] = r.text()[:300]
                except Exception:
                    pass

            page.on("console", _on_console)
            page.on("response", _on_response)
            page.goto("https://platform.liner.com/billing",
                      wait_until="domcontentloaded", timeout=60000)
            page.wait_for_timeout(6000)
            _dismiss_dialogs(page, log)
            # 如果页面停在未登录状态，直接失败
            if "Sign in" in page.locator("body").inner_text() and \
                    page.locator('button:has-text("Payment method")').count() == 0:
                out["card_error"] = "Liner 会话无效（页面未登录）"
                return out
            pm = _payment_method(page)
            if pm.get("registered"):
                out.update({"ok": True, "card_bound": True,
                            "card_type": pm.get("cardType") or "",
                            "card_last4": pm.get("cardLast4") or "",
                            "payment_method": pm})
                return out
            frame = None
            for open_try in range(3):
                _dismiss_dialogs(page, log)
                btn = page.get_by_role("button", name="Payment method")
                if btn.count() == 0:
                    out["card_error"] = "找不到 Payment method 按钮（会话/页面异常）"
                    return out
                btn.first.evaluate("el => el.click()")
                for _ in range(25):
                    page.wait_for_timeout(1000)
                    for f in page.frames:
                        if "buy.paddle.com/checkout" in f.url:
                            frame = f
                            break
                    if frame:
                        break
                if frame:
                    break
                log("[bind] Paddle checkout 未打开，重试 %d/3" % (open_try + 1))
                page.wait_for_timeout(1500)
            if frame is None:
                out["card_error"] = "未打开 Paddle checkout（可能有弹窗拦截）"
                return out
            progress("bind_card", "填写 Paddle 卡表单")
            try:
                frame.locator('input[name="cardNumber"]').wait_for(state="visible", timeout=20000)
            except Exception:
                out["card_error"] = "Paddle 卡表单未加载"
                return out
            try:
                sel = frame.locator("select#countryCode")
                if sel.count():
                    sel.select_option(country)
            except Exception as e:
                log("[bind] 选择国家失败: %s" % str(e)[:120])
            frame.locator('input[name="cardHolder"]').fill(card["holder"])
            frame.locator('input[name="cardNumber"]').fill(card["number"])
            frame.locator('input[name="expiry"]').fill(card["expiry"])
            frame.locator('input[name="cvv"]').fill(card["cvv"])
            frame.locator('input[name="postcode"]').fill(card["postal"])
            page.wait_for_timeout(6000)
            # 税务计算完成前会提示 "Tax calculated! Click 'Save card' to try again."
            def click_save():
                try:
                    btn2 = frame.locator('button[data-testid="cardPaymentFormSubmitButton"]')
                    if btn2.count() == 0:
                        btn2 = frame.get_by_role("button", name="Save card")
                    btn2.first.evaluate("el => el.click()")
                    return True
                except Exception as e:
                    log("[bind] 点击 Save card 失败: %s" % str(e)[:120])
                    return False

            click_save()
            deadline = time.time() + timeout
            last_click = time.time()
            last_text = ""
            while time.time() < deadline:
                page.wait_for_timeout(2500)
                pm = _payment_method(page)
                if pm.get("registered"):
                    out.update({"ok": True, "card_bound": True,
                                "card_type": pm.get("cardType") or "",
                                "card_last4": pm.get("cardLast4") or "",
                                "payment_method": pm,
                                "bonus": _bonus(page)})
                    log("[bind] 绑卡成功 %s %s" %
                        (out["card_type"] or "card", out["card_last4"]))
                    return out
                # 找到当前 Paddle frame（可能被替换）
                cur = None
                for f in page.frames:
                    if "buy.paddle.com/checkout" in f.url:
                        cur = f
                        break
                if cur is None:
                    # checkout 关闭后 Liner 可能还在轮询
                    continue
                try:
                    text = cur.locator("body").inner_text()
                except Exception:
                    continue
                low = text.lower()
                if text != last_text:
                    last_text = text
                    log("[bind] paddle: " + " ".join(text[-160:].split()))
                if "unable to take payment" in low or "declined" in low:
                    detail = ""
                    if diag["pay_status"]:
                        detail = "（Paddle HTTP %d" % diag["pay_status"]
                        if diag["pay_body"]:
                            try:
                                j = json.loads(diag["pay_body"])
                                code = ((j.get("errors") or [{}])[0]).get("code") or ""
                                if code:
                                    detail += " " + code
                            except Exception:
                                pass
                        detail += "）"
                    out["card_error"] = "Paddle 拒绝该卡/扣款失败%s；请换卡或检查代理出口" % detail
                    return out
                if ("tax calculated" in low or "try again" in low) and \
                        "contacting your bank" not in low and time.time() - last_click > 4:
                    click_save()
                    last_click = time.time()
            hint = ""
            if diag["cors"]:
                hint = "；Paddle 预检被 Cloudflare 拦截，需要可用的美国/干净代理"
            out["card_error"] = "等待绑卡结果超时（%ds）%s" % (timeout, hint)
            return out
    except Exception as e:
        out["card_error"] = str(e)[:300]
        return out
    finally:
        try:
            if browser is not None:
                browser.close()
        except Exception:
            pass
        stop_display()
