#!/usr/bin/env python3
"""Liner 注册机独立 CLI（不依赖 Go 服务）。

用法：
  python3 cli.py run --email X@icloud.com --mailbox "https://icloud.mida.vip/messages/..." \
      --captcha-token "$CAPTCHARUN_TOKEN" [--proxy URL] [--no-promo]

  python3 cli.py batch --accounts accounts.txt [--proxies proxies.txt] [-c 2] \
      --out accounts.jsonl --captcha-token "$CAPTCHARUN_TOKEN"

  python3 cli.py test-mail --email X@icloud.com --mailbox "https://..."
  python3 cli.py test-captcha --captcha-token "$CAPTCHARUN_TOKEN"
  python3 cli.py test-proxy --proxy "socks5://user:pass@host:5000"

accounts.txt 每行：email----mailbox_url（# 开头为注释）
proxies.txt 每行一个代理 URL；一个账号固定一个代理（按序号轮转）。
"""
from __future__ import annotations

import argparse
import concurrent.futures
import json
import os
import sys
import threading
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from liner_signup import (CaptchaRun, ICloudMailbox, LinerConfig,  # noqa: E402
                          DEFAULT_ENTRY_URL, DEFAULT_SITE_KEY,
                          DEFAULT_TURNSTILE_ACTION,
                          _new_session, mask_proxy, run_from_dict)


def env_token(explicit: str) -> str:
    return (explicit or os.environ.get("CAPTCHARUN_TOKEN")
            or os.environ.get("CAPTCHA_TOKEN") or "").strip()


def read_lines(path: str) -> list:
    out = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line and not line.startswith("#"):
                out.append(line)
    return out


def run_single(args, email: str, mailbox: str, proxy: str, card_index: int = 0) -> dict:
    card_lines = read_lines(args.cards) if getattr(args, "cards", "") else []
    payload = {
        "email": email,
        "mailbox_url": mailbox,
        "proxy": proxy or "",
        "captcha_token": env_token(args.captcha_token),
        "site_key": args.site_key,
        "turnstile_action": args.action,
        "captcha_attempts": args.captcha_attempts,
        "entry_type": args.entry_type,
        "promo_code": args.promo_code,
        "redeem_promo": not args.no_promo,
        "key_name": args.key_name,
        "mail_timeout_sec": args.mail_timeout,
        "mail_poll_sec": args.mail_poll,
        "request_timeout_sec": args.request_timeout,
        "pace_scale": args.pace_scale,
        "platform_base": args.platform_base,
        "entry_url": args.entry_url,
        "mail_base": args.mail_base,
        "redeem_path": args.redeem_path,
        "bind_card": not getattr(args, "no_bind_card", False),
        "card_line": getattr(args, "card_line", ""),
        "card_lines": card_lines,
        "card_index": card_index,
        "cardholder": getattr(args, "card_holder", ""),
        "card_country": getattr(args, "card_country", "US"),
        "card_postal": getattr(args, "card_postal", ""),
        "bind_timeout_sec": getattr(args, "bind_timeout", 150),
    }
    prefix = "[%s] " % email

    def log(msg):
        print(prefix + msg, file=sys.stderr, flush=True)

    def progress(stage, msg):
        print(prefix + "STAGE %s %s" % (stage, msg), file=sys.stderr, flush=True)

    return run_from_dict(payload, log=log, progress=progress)


def cmd_run(args):
    res = run_single(args, args.email, args.mailbox, args.proxy or "")
    print(json.dumps(res, ensure_ascii=False, indent=2 if args.json else None))
    return 0 if res.get("ok") else 1


def cmd_batch(args):
    lines = read_lines(args.accounts)
    proxies = read_lines(args.proxies) if args.proxies else []
    if not lines:
        print("没有账号", file=sys.stderr)
        return 2
    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    os.chmod(out_path, 0o600) if out_path.exists() else None
    lock = threading.Lock()
    results = []

    def work(idx_line):
        idx, line = idx_line
        if "----" not in line:
            res = {"ok": False, "email": line, "error": "行格式应为 email----mailbox_url"}
        else:
            email, mailbox = line.split("----", 1)
            proxy = proxies[idx % len(proxies)] if proxies else ""
            res = run_single(args, email.strip(), mailbox.strip(), proxy, card_index=idx)
            res.setdefault("proxy", mask_proxy(proxy))
        with lock:
            results.append(res)
            with open(out_path, "a", encoding="utf-8") as f:
                f.write(json.dumps(res, ensure_ascii=False) + "\n")
            if out_path.exists():
                os.chmod(out_path, 0o600)
            if res.get("ok"):
                print("OK   %s  key=%s  balance=%s  %.1fs" % (
                    res.get("email"), res.get("api_key", ""),
                    res.get("balance_display", "?"), res.get("elapsed", 0)),
                    file=sys.stderr, flush=True)
            else:
                print("FAIL %s  %s" % (res.get("email"), res.get("error", "")),
                    file=sys.stderr, flush=True)
        return res

    workers = max(1, int(args.concurrency or 1))
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as ex:
        list(ex.map(work, enumerate(lines)))

    ok = [r for r in results if r.get("ok")]
    print("\n完成 %d/%d，结果追加写入 %s" % (len(ok), len(results), out_path))
    for r in ok:
        print("%s\t%s\t%s\t%s" % (r.get("email"), r.get("api_key"),
                                  r.get("balance_display", ""),
                                  r.get("promo", {}).get("amountDisplay", "")))
    return 0 if len(ok) == len(results) else 1


def cmd_test_mail(args):
    box = ICloudMailbox(args.email, args.mailbox, base=args.mail_base,
                        log=lambda m: print(m, file=sys.stderr))
    emails = box._emails()
    print("ok: %d 封邮件" % len(emails))
    for e in emails[:5]:
        print("- id=%s from=%s subject=%s" % (e.get("id"), e.get("fromAddress"),
                                              e.get("subject")))
    return 0


def cmd_test_captcha(args):
    solver = CaptchaRun(env_token(args.captcha_token),
                        log=lambda m: print(m, file=sys.stderr))
    tok = solver.turnstile(args.site_key,
                           args.platform_base.rstrip("/") + args.redeem_path,
                           args.action)
    print("token length=%d prefix=%s" % (len(tok), tok[:12]))
    return 0


def cmd_test_proxy(args):
    from liner_signup import proxy_candidates
    for cand in proxy_candidates(args.proxy):
        try:
            s = _new_session(cand)
            r = s.get(args.platform_base.rstrip("/") + args.redeem_path, timeout=30)
            ip = ""
            try:
                tr = s.get("https://www.cloudflare.com/cdn-cgi/trace", timeout=12)
                ip = next((l.split("=", 1)[1] for l in tr.text.splitlines()
                           if l.startswith("ip=")), "")
            except Exception:
                pass
            print("%s -> HTTP %d ip=%s" % (mask_proxy(cand), r.status_code, ip))
        except Exception as e:
            print("%s -> ERROR %s" % (mask_proxy(cand), str(e)[:160]))
    return 0


def main():
    ap = argparse.ArgumentParser(description="Liner 注册机")
    sub = ap.add_subparsers(dest="cmd", required=True)

    def common(p, batch=False):
        p.add_argument("--captcha-token", default="", help="captcha-run API Key（默认读 CAPTCHARUN_TOKEN）")
        p.add_argument("--site-key", default=DEFAULT_SITE_KEY)
        p.add_argument("--action", default=DEFAULT_TURNSTILE_ACTION)
        p.add_argument("--platform-base", default="https://platform.liner.com")
        p.add_argument("--entry-url", default=DEFAULT_ENTRY_URL,
                       help="活动入口短链（默认 https://hey.liner.com/azr7vwx）；先访问它解析落地 code")
        p.add_argument("--mail-base", default="")
        p.add_argument("--redeem-path", default="/redeem")
        p.add_argument("--no-bind-card", action="store_true", help="跳过注册后的 Paddle 绑卡")
        p.add_argument("--card-line", default="", help="单张卡：卡号----MM/YY----CVV[----持卡人[----邮编]]")
        p.add_argument("--cards", default="", help="卡池文件（每行一张卡，格式同 --card-line）")
        p.add_argument("--card-holder", default="", help="持卡人姓名（卡行未写时使用，默认 timstone）")
        p.add_argument("--card-country", default="US")
        p.add_argument("--card-postal", default="", help="账单邮编（卡行未写时使用，默认 94612）")
        p.add_argument("--bind-timeout", type=int, default=150)
        if not batch:
            p.add_argument("--email", required=True)
            p.add_argument("--mailbox", required=True)
            p.add_argument("--proxy", default="")
            p.add_argument("--entry-type", default="enter_service_domain")
            p.add_argument("--promo-code", default="LNR-PW6Y-JAZD")
            p.add_argument("--no-promo", action="store_true")
            p.add_argument("--key-name", default="liner-reg")
            p.add_argument("--captcha-attempts", type=int, default=3)
            p.add_argument("--mail-timeout", type=int, default=240)
            p.add_argument("--mail-poll", type=int, default=4)
            p.add_argument("--request-timeout", type=int, default=45)
            p.add_argument("--pace-scale", type=float, default=1.0)
            p.add_argument("--json", action="store_true")

    p = sub.add_parser("run", help="注册单个账号")
    common(p)
    p.set_defaults(func=cmd_run)

    p = sub.add_parser("batch", help="批量注册")
    common(p, batch=True)
    p.add_argument("--accounts", required=True)
    p.add_argument("--proxies", default="")
    p.add_argument("--concurrency", "-c", type=int, default=1)
    p.add_argument("--out", default="accounts.jsonl")
    p.set_defaults(func=cmd_batch)

    p = sub.add_parser("test-mail", help="查看共享邮箱")
    p.add_argument("--email", required=True)
    p.add_argument("--mailbox", required=True)
    p.add_argument("--mail-base", default="")
    p.set_defaults(func=cmd_test_mail)

    p = sub.add_parser("test-captcha", help="测试 Turnstile 打码")
    p.add_argument("--captcha-token", default="")
    p.add_argument("--site-key", default=DEFAULT_SITE_KEY)
    p.add_argument("--action", default=DEFAULT_TURNSTILE_ACTION)
    p.add_argument("--platform-base", default="https://platform.liner.com")
    p.add_argument("--redeem-path", default="/redeem")
    p.set_defaults(func=cmd_test_captcha)

    p = sub.add_parser("test-proxy", help="测试代理")
    p.add_argument("--proxy", required=True)
    p.add_argument("--platform-base", default="https://platform.liner.com")
    p.add_argument("--redeem-path", default="/redeem")
    p.set_defaults(func=cmd_test_proxy)

    args = ap.parse_args()
    sys.exit(args.func(args))


if __name__ == "__main__":
    main()
