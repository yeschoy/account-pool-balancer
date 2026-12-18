#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""CLI for ActCard CDK activation (https://actcard.xyz).

Read-only commands (health/channels/query) are safe.  `activate` consumes a
card code; do not run it until a real test is intended.
"""
from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

from .actcard import ActCardClient, ActCardConfig


def load_client(path: str) -> ActCardClient:
    cfg_path = Path(path).expanduser()
    cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
    return ActCardClient(ActCardConfig(
        base_url=str(cfg.get("base_url") or "https://actcard.xyz"),
        timeout=int(cfg.get("timeout") or 70),
        proxy=str(cfg.get("proxy") or ""),
    ))


def main(argv=None) -> int:
    p = argparse.ArgumentParser(description="ActCard customer API CLI")
    p.add_argument("--config", default="tools/cardplatform/config.actcard.json")
    sub = p.add_subparsers(dest="cmd", required=True)

    sub.add_parser("health")
    sub.add_parser("channels")

    q = sub.add_parser("query")
    q.add_argument("--code", action="append", default=[])
    q.add_argument("--codes-file", default="")

    a = sub.add_parser("activate")
    a.add_argument("--code", required=True)
    a.add_argument("--channel-id", default="")
    a.add_argument("--show-secret", action="store_true")

    args = p.parse_args(argv)
    client = load_client(args.config)

    if args.cmd == "health":
        print(json.dumps(client.health(), ensure_ascii=False, indent=1))
    elif args.cmd == "channels":
        rows = [ch.to_dict() for ch in client.channels()]
        print(json.dumps(rows, ensure_ascii=False, indent=1))
    elif args.cmd == "query":
        codes = list(args.code)
        if args.codes_file:
            cfg = json.loads(Path(args.config).read_text(encoding="utf-8"))
            cf = Path(cfg.get("codes_file") or args.codes_file).expanduser()
            if not cf.is_absolute():
                cf = Path(args.config).parent / cf
            for line in cf.read_text(encoding="utf-8").splitlines():
                line = line.strip()
                if line and not line.startswith("#"):
                    codes.append(line)
        if not codes:
            print("no codes")
            return 2
        res = client.query(codes)
        print("total={} activated={} unused={} invalid={}".format(
            res.total, res.activated, res.unused, res.invalid))
        for item in res.items:
            d = item.data
            last4 = (d.card_number[-4:] if d and d.card_number else "")
            print(json.dumps({
                "ok": item.ok, "status": item.status, "activated": item.activated,
                "message": item.message, "last4": last4,
                "exp": d.exp if d else "", "expires_at": d.expires_at if d else "",
            }, ensure_ascii=False))
    elif args.cmd == "activate":
        channel_id = args.channel_id
        if not channel_id:
            chs = [c for c in client.channels() if c.stock is None or c.stock > 0]
            if not chs:
                print("no channel with stock")
                return 1
            channel_id = chs[0].id
        res = client.activate([args.code], channel_id, 1, 120)
        for item in res.items:
            d = item.data
            out = {
                "ok": item.ok, "existing": item.existing, "error": item.error,
                "card_number": (d.card_number if args.show_secret and d else
                                ("{}****{}".format(d.card_number[:4], d.card_number[-4:])
                                 if d and d.card_number else "")),
                "exp": d.exp if d else "", "cvc": (d.cvc if args.show_secret and d else "***"),
                "expires_at": d.expires_at if d else "",
                "billing_address": d.billing_address if d else {},
            }
            print(json.dumps(out, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:
        print("ERROR {}: {}".format(type(exc).__name__, exc))
        sys.exit(1)
