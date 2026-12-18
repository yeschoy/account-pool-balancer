#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Offline tests for the card lease state machine (no network)."""
from __future__ import annotations

import unittest

from cardplatform.lease import CardLeaseManager, LeaseConfig
from cardplatform.models import AccountBalance, CreateTask, InvalidResult, TaskResult, VirtualCard


class FakePlatform:
    def __init__(self):
        self.n = 0
        self.destroyed = []

    def account_balance(self):
        return [AccountBalance("USD", "100", "0")]

    def card_types(self):
        return [{"card_type": 467845, "new_card_fee": "0.01",
                 "service_fee": "1", "min_opencard_amount": "10"}]

    def create_card(self, **kwargs):
        self.n += 1
        self.last_task = "task-{}".format(self.n)
        return CreateTask(self.last_task, "order-{}".format(self.n))

    def task_detail(self, task_id, task_type, aes_key):
        card = VirtualCard(
            number="400000000000{:04d}".format(self.n),
            cvv="123",
            valid_date="2028-11",
            request_id="req-{}".format(self.n),
            total_price="10",
        )
        return TaskResult(task_id, "1", [card])

    def invalid_card(self, request_id):
        self.destroyed.append(request_id)
        return {"card_status": 4}

    def invalid_detail(self, request_id):
        return InvalidResult("2", "10", "now")


class LeaseTest(unittest.TestCase):
    def test_three_binds_then_destroy_and_new_card(self):
        platform = FakePlatform()
        manager = CardLeaseManager(
            platform,
            LeaseConfig(card_type=467845, amount=10, max_binds=3,
                        poll_interval=0, poll_timeout=1),
        )
        lease = manager.ensure()
        self.assertEqual(lease.binds, 0)
        manager.record_bind()
        manager.record_bind()
        manager.record_bind()
        self.assertIsNone(manager.current)
        self.assertEqual(platform.destroyed, ["req-1"])
        lease2 = manager.ensure()
        self.assertNotEqual(lease2.request_id, lease.request_id)
        manager.record_bind()
        result = manager.close()
        self.assertEqual(result["status"], "2")
        self.assertIsNone(manager.current)

    def test_balance_guard(self):
        class Poor(FakePlatform):
            def account_balance(self):
                return [AccountBalance("USD", "1", "0")]

        manager = CardLeaseManager(Poor(), LeaseConfig(amount=10, max_binds=3))
        with self.assertRaises(Exception):
            manager.ensure()


if __name__ == "__main__":
    unittest.main()
