#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Small CLI for the AmzKeys card platform (test/prod).

Examples:
  python3 -m cardplatform.cli --config tools/cardplatform/config.test.json balance
  python3 -m cardplatform.cli --config ... types
  python3 -m cardplatform.cli --config ... create --amount 10 --out /tmp/lease.json
  python3 -m cardplatform.cli --config ... task --lease /tmp/lease.json --show-secret
  python3 -m cardplatform.cli --config ... destroy --request-id req_xxx
"""
from __future__ import annotations

import argparse
import json
import sys
import time
from pathlib import Path

from .amzkeys import AmzKeysClient, AmzKeysConfig
from .signing import random_aes_key


def load_client(path: str) -> AmzKeysClient:
    cfg_path = Path(path).expanduser()
    cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
    pk = Path(str(cfg.get("private_key_path") or "")).expanduser()
    if not pk.is_absolute():
        pk = (cfg_path.parent / pk).resolve()
    return AmzKeysClient(AmzKeysConfig(
        base_url=str(cfg.get("base_url") or "https://testapi.amzkeys.com"),
        app_id=str(cfg.get("app_id") or ""),
        app_key=str(cfg.get("app_key") or ""),
        private_key_path=str(pk),
        timeout=int(cfg.get("timeout") or 30),
        proxy=str(cfg.get("proxy") or ""),
        ram_mode=str(cfg.get("ram_mode") or "rsa_private"),
    ))


def main(argv=None) -> int:
    p = argparse.ArgumentParser(description="AmzKeys card platform CLI")
    p.add_argument("--config", required=True)
    sub = p.add_subparsers(dest="cmd", required=True)

    sub.add_parser("balance")
    sub.add_parser("types")
    sub.add_parser("auth-codes")
    sub.add_parser("recharge-methods")

    c = sub.add_parser("create")
    c.add_argument("--card-type", type=int, default=467845)
    c.add_argument("--amount", type=float, default=10)
    c.add_argument("--number", type=int, default=1)
    c.add_argument("--out", default="/tmp/amzkeys_lease.json")

    t = sub.add_parser("task")
    t.add_argument("--lease", required=True)
    t.add_argument("--show-secret", action="store_true")

    d = sub.add_parser("destroy")
    d.add_argument("--request-id", required=True)
    d.add_argument("--timeout", type=int, default=180)
    d.add_argument("--interval", type=int, default=15)

    l = sub.add_parser("list")
    l.add_argument("--page-no", type=int, default=1)
    l.add_argument("--page-size", type=int, default=10)
    l.add_argument("--show-secret", action="store_true")

    args = p.parse_args(argv)
    client = load_client(args.config)

    if args.cmd == "balance":
        print(json.dumps([b.__dict__ for b in client.account_balance()], ensure_ascii=False, indent=1))
    elif args.cmd == "types":
        print(json.dumps(client.card_types(), ensure_ascii=False, indent=1))
    elif args.cmd == "auth-codes":
        print(json.dumps(client.auth_codes(), ensure_ascii=False, indent=1))
    elif args.cmd == "recharge-methods":
        print(json.dumps(client.recharge_methods(), ensure_ascii=False, indent=1))
    elif args.cmd == "create":
        aes_key = random_aes_key()
        task = client.create_card(args.card_type, args.amount, args.number)
        Path(args.out).write_text(json.dumps({
            "task_id": task.task_id, "order_no": task.order_no,
            "aes_key": aes_key, "amount": args.amount,
            "card_type": args.card_type,
        }, ensure_ascii=False, indent=1), encoding="utf-8")
        print(json.dumps({"task_id": task.task_id, "order_no": task.order_no,
                          "lease": args.out}, ensure_ascii=False, indent=1))
    elif args.cmd == "task":
        lease = json.loads(Path(args.lease).read_text(encoding="utf-8"))
        deadline = time.time() + 180
        result = None
        while time.time() < deadline:
            result = client.task_detail(lease["task_id"], 1, lease["aes_key"])
            if result.cards or str(result.task_status) in ("3", "5"):
                break
            time.sleep(15)
        if not result or not result.cards:
            print("no card yet / task_status={}".format(result.task_status if result else "?"))
            return 1
        card = result.cards[0]
        lease["request_id"] = card.request_id
        lease["card"] = {
            "number": card.number if args.show_secret else card.masked(),
            "cvv": card.cvv if args.show_secret else "***",
            "valid_date": card.valid_date,
            "last4": card.last4,
            "total_price": card.total_price,
        }
        Path(args.lease).write_text(json.dumps(lease, ensure_ascii=False, indent=1), encoding="utf-8")
        print(json.dumps(lease, ensure_ascii=False, indent=1))
    elif args.cmd == "destroy":
        print(json.dumps(client.invalid_card(args.request_id), ensure_ascii=False, indent=1))
        deadline = time.time() + args.timeout
        while time.time() < deadline:
            res = client.invalid_detail(args.request_id)
            print(json.dumps(res.__dict__, ensure_ascii=False))
            if res.status in ("2", "3"):
                return 0 if res.status == "2" else 1
            time.sleep(args.interval)
        return 1
    elif args.cmd == "list":
        data = client.get_card_list(args.page_no, args.page_size)
        for row in data.get("cards", []):
            if args.show_secret:
                print(json.dumps(row, ensure_ascii=False))
            else:
                n = str(row.get("card_no", ""))
                print("{}****{} {}".format(n[:4], n[-4:], row.get("valid_date", "")))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:
        print("ERROR {}: {}".format(type(exc).__name__, exc))
        sys.exit(1)
