#!/usr/bin/env python3
"""Liner 注册 worker —— Go 服务通过 subprocess 调用。

契约：
  stdin  或 --job-file : 单个账号的 JSON（见 LinerConfig）
  stdout              : 单行 JSON 结果（ok/api_key/...）
  stderr              : 进度日志；`STAGE <name> <message>` 行用于驱动控制台进度

输入字段（全部大小写下划线）：
  email, mailbox_url, proxy, captcha_token, site_key, turnstile_action,
  captcha_attempts, entry_type, promotion_type, promo_code, redeem_promo,
  key_name, mail_timeout_sec, mail_poll_sec, request_timeout_sec, pace_scale,
  platform_base, mail_base, redeem_path

环境变量兜底：
  CAPTCHARUN_TOKEN / CAPTCHA_TOKEN   打码 API Key（设置页保存的值优先）
  LINER_PACE_SCALE                   节奏缩放（job 里没给时）
"""
from __future__ import annotations

import argparse
import json
import os
import sys
import traceback
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from liner_signup import run_from_dict  # noqa: E402


def _log(msg: str):
    print(msg, file=sys.stderr, flush=True)


def _stage(name: str, msg: str):
    print("STAGE %s %s" % (name, msg), file=sys.stderr, flush=True)


def main() -> int:
    ap = argparse.ArgumentParser(add_help=False)
    ap.add_argument("--job-file", default="")
    ns, _ = ap.parse_known_args()
    raw = ""
    if ns.job_file:
        raw = Path(ns.job_file).read_text(encoding="utf-8")
    else:
        raw = sys.stdin.read()
    try:
        payload = json.loads(raw or "{}")
    except Exception as e:
        print(json.dumps({"ok": False, "error": "job json 解析失败: %s" % e},
                         ensure_ascii=False))
        return 2

    if not payload.get("captcha_token"):
        payload["captcha_token"] = (os.environ.get("CAPTCHARUN_TOKEN")
                                    or os.environ.get("CAPTCHA_TOKEN") or "")
    if payload.get("pace_scale") in (None, ""):
        payload["pace_scale"] = os.environ.get("LINER_PACE_SCALE") or 1.0

    try:
        result = run_from_dict(payload, log=_log, progress=_stage)
    except Exception as e:  # 防御：run_from_dict 正常会自己兜底
        _log(traceback.format_exc())
        result = {"ok": False, "email": payload.get("email", ""),
                  "error": str(e)[:500], "stage": ""}
    print(json.dumps(result, ensure_ascii=False), flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
