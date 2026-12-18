#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Provider-neutral virtual card models."""
from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Dict, Optional


@dataclass
class VirtualCard:
    number: str
    cvv: str
    valid_date: str          # platform "YYYY-MM" (or MM/YY after normalization)
    card_type: Any = ""
    request_id: str = ""
    open_card_amount: str = ""
    total_price: str = ""
    create_time: str = ""
    billing_address: Dict[str, Any] = field(default_factory=dict)
    raw: Dict[str, Any] = field(default_factory=dict)

    @property
    def last4(self) -> str:
        return self.number[-4:]

    @property
    def expiry(self) -> str:
        """Return MM/YY for Stripe."""
        s = str(self.valid_date or "").strip()
        if "-" in s:
            parts = s.split("-")
            if len(parts) >= 2:
                y, m = parts[0], parts[1]
                return "{:02d}/{:02d}".format(int(m), int(y) % 100)
        if "/" in s:
            return s
        if len(s) == 6:  # YYYYMM
            return "{}/{}".format(s[4:6], s[2:4])
        return s

    def masked(self) -> str:
        return "{}****{}".format(self.number[:4], self.number[-4:])


@dataclass
class CreateTask:
    task_id: str
    order_no: str = ""


@dataclass
class TaskResult:
    task_id: str
    task_status: str
    cards: list = field(default_factory=list)
    raw_item: Any = None


@dataclass
class AccountBalance:
    currency: str
    available: str
    frozen: str

    @property
    def available_float(self) -> float:
        try:
            return float(self.available)
        except Exception:
            return 0.0


@dataclass
class InvalidResult:
    status: str
    available_balance: str = ""
    update_time: str = ""
