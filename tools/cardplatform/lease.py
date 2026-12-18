#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Virtual-card lease state machine.

One virtual card is used for `max_binds` Mistral accounts, then invalidated
(balance refunded to the master account) before another card is created.

This module is provider-neutral: `AmzKeysClient` satisfies the small
`CardPlatform` protocol below; `FakePlatform` in `test_lease.py` is used for
offline tests.
"""
from __future__ import annotations

import time
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any, Dict, List, Optional, Protocol

from .models import AccountBalance, CreateTask, InvalidResult, TaskResult, VirtualCard
from .signing import random_aes_key


class CardPlatform(Protocol):
    def account_balance(self) -> List[AccountBalance]: ...
    def card_types(self) -> List[Dict[str, Any]]: ...
    def create_card(self, card_type: int, amount: float, number: int = 1,
                    account_type: str = "USD", remark: str = "",
                    bill_address: Optional[Dict[str, Any]] = None) -> CreateTask: ...
    def task_detail(self, task_id: str, task_type: int, aes_key: str) -> TaskResult: ...
    def invalid_card(self, request_id: str) -> Dict[str, Any]: ...
    def invalid_detail(self, request_id: str) -> InvalidResult: ...


@dataclass
class LeaseConfig:
    card_type: int = 467845
    amount: float = 10.0
    max_binds: int = 3
    currency: str = "USD"
    poll_interval: int = 15
    poll_timeout: int = 360
    # Service fee is a percentage of the card amount; new_card_fee is per card.
    new_card_fee: float = 0.01
    service_fee_pct: float = 1.0
    # Keep at least this USD available after opening a card.
    min_account_reserve: float = 0.5


@dataclass
class CardLease:
    card: VirtualCard
    task_id: str
    order_no: str
    aes_key: str
    request_id: str
    binds: int = 0
    created_at: str = ""

    def to_dict(self) -> Dict[str, Any]:
        return {
            "last4": self.card.last4,
            "number_masked": self.card.masked(),
            "task_id": self.task_id,
            "order_no": self.order_no,
            "request_id": self.request_id,
            "binds": self.binds,
            "created_at": self.created_at,
        }


class CardLeaseError(RuntimeError):
    pass


class CardLeaseManager:
    def __init__(self, platform: CardPlatform, config: LeaseConfig, logger=None):
        self.platform = platform
        self.cfg = config
        self.log = logger
        self.current: Optional[CardLease] = None

    # ------------------------------------------------------------------
    def _info(self, msg: str) -> None:
        if self.log:
            self.log.info(msg)
        else:
            print(msg, flush=True)

    def _warn(self, msg: str) -> None:
        if self.log:
            self.log.warn(msg)
        else:
            print("WARN " + msg, flush=True)

    def _usd_balance(self) -> float:
        balances = self.platform.account_balance() or []
        for b in balances:
            if str(b.currency).upper() == self.cfg.currency:
                return b.available_float
        return 0.0

    def _estimate_cost(self) -> float:
        return (self.cfg.amount * (1.0 + self.cfg.service_fee_pct / 100.0)
                + self.cfg.new_card_fee)

    def ensure(self) -> CardLease:
        """Return a lease with remaining binds, creating a new card if full."""
        if self.current and self.current.binds < self.cfg.max_binds:
            return self.current
        if self.current and self.current.binds >= self.cfg.max_binds:
            self.destroy()
        return self.create()

    # ------------------------------------------------------------------
    def create(self) -> CardLease:
        cost = self._estimate_cost()
        available = self._usd_balance()
        if available < cost + self.cfg.min_account_reserve:
            raise CardLeaseError(
                "USD balance {:.2f} is below card cost {:.2f} + reserve {:.2f}".format(
                    available, cost, self.cfg.min_account_reserve))
        aes_key = random_aes_key()
        task = self.platform.create_card(
            card_type=self.cfg.card_type,
            amount=self.cfg.amount,
            number=1,
            account_type=self.cfg.currency,
            remark="mistral-{}".format(int(time.time())),
        )
        if not task.task_id:
            raise CardLeaseError("create_card returned no task_id")
        self._info("虚拟卡开卡任务已提交 task_id={} order_no={} 等待结果...".format(
            task.task_id, task.order_no))

        deadline = time.time() + self.cfg.poll_timeout
        result: Optional[TaskResult] = None
        while time.time() < deadline:
            result = self.platform.task_detail(task.task_id, 1, aes_key)
            status = str(result.task_status)
            if result.cards:
                break
            if status in ("3", "5"):
                raise CardLeaseError("开卡任务失败 task_id={} status={}".format(
                    task.task_id, status))
            time.sleep(self.cfg.poll_interval)
        if not result or not result.cards:
            raise CardLeaseError(
                "开卡任务 {} 在 {}s 内未返回卡；不要重复开卡，先用 taskDetail 核对".format(
                    task.task_id, self.cfg.poll_timeout))

        card = result.cards[0]
        request_id = card.request_id or task.order_no
        lease = CardLease(
            card=card,
            task_id=task.task_id,
            order_no=task.order_no,
            aes_key=aes_key,
            request_id=request_id,
            created_at=datetime.now(timezone.utc).replace(microsecond=0).isoformat(),
        )
        self.current = lease
        self._info("虚拟卡已创建 {} 有效期 {} request_id={} 余额 {} 剩余可绑 {} 次".format(
            card.masked(), card.expiry, request_id, card.total_price,
            self.cfg.max_binds))
        return lease

    def record_bind(self) -> None:
        if not self.current:
            raise CardLeaseError("no active card lease")
        self.current.binds += 1
        self._info("虚拟卡 {} 已绑定 {}/{} 次".format(
            self.current.card.masked(), self.current.binds, self.cfg.max_binds))
        if self.current.binds >= self.cfg.max_binds:
            self._info("虚拟卡 {} 达到 {} 次，准备销卡".format(
                self.current.card.masked(), self.cfg.max_binds))
            self.destroy()

    # ------------------------------------------------------------------
    def destroy(self) -> Optional[Dict[str, Any]]:
        lease = self.current
        if not lease:
            return None
        self._info("销卡 {} request_id={}".format(
            lease.card.masked(), lease.request_id))
        try:
            self.platform.invalid_card(lease.request_id)
        except Exception as exc:
            raise CardLeaseError("销卡请求失败，保留当前卡，不自动开新卡: {}".format(exc)) from exc

        deadline = time.time() + self.cfg.poll_timeout
        last: Optional[InvalidResult] = None
        while time.time() < deadline:
            last = self.platform.invalid_detail(lease.request_id)
            status = str(last.status)
            if status == "2":
                self._info("销卡成功，退回可用余额 {}（{}）".format(
                    last.available_balance, last.update_time))
                self.current = None
                return {
                    "status": status,
                    "available_balance": last.available_balance,
                    "update_time": last.update_time,
                    "last4": lease.card.last4,
                }
            if status == "3":
                raise CardLeaseError("销卡失败 request_id={}，保留当前卡".format(
                    lease.request_id))
            time.sleep(self.cfg.poll_interval)
        raise CardLeaseError(
            "销卡 {} 在 {}s 内未完成（最后状态 {}）；保留当前卡，不自动开新卡".format(
                lease.card.masked(), self.cfg.poll_timeout,
                last.status if last else "?"))

    def close(self) -> Optional[Dict[str, Any]]:
        """Destroy the active card at the end of a run (refund remaining balance)."""
        return self.destroy()
