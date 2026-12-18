#!/usr/bin/env python3
# -*- coding: utf-8 -*-
from __future__ import annotations

import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

from cardplatform.actcard import (
    ActCardChannel, ActCardData, ActivateItem, ActivateResult,
    CdkLeaseConfig, CdkLeaseManager,
)


class FakeClient:
    def __init__(self):
        self.n = 0

    def channels(self):
        return [ActCardChannel(id="ch_test", name="test", card_head="451311", stock=10)]

    def activate(self, codes, channel_id, limit=1, delay_ms=120):
        self.n += 1
        code = codes[0] if isinstance(codes, list) else codes
        exp = (datetime.now(timezone.utc) + timedelta(minutes=30)).isoformat()
        data = ActCardData(
            card_number="451311813900{:04d}".format(self.n),
            exp="11/27", cvc="540", card_type="451311",
            limit=0, remaining_minutes=30,
            billing_address={"name": "Michael Brown", "street": "26939 Fisher St",
                             "city": "Highland", "state": "CA", "zip": "92346",
                             "country": "US"},
            activated_at=datetime.now(timezone.utc).isoformat(),
            expires_at=exp, channel_id=channel_id, status="active",
            raw={"channel_id": channel_id},
        )
        return ActivateResult(True, 1, 1, 0, [ActivateItem(True, code, 1, False, data)])


class CdkLeaseTest(unittest.TestCase):
    def test_one_code_per_card(self):
        with tempfile.TemporaryDirectory() as td:
            td = Path(td)
            codes = td / "codes.txt"
            codes.write_text("code-one\ncode-two\n", encoding="utf-8")
            state = td / "state.json"
            mgr = CdkLeaseManager(FakeClient(), CdkLeaseConfig(
                channel_id="ch_test", codes_file=str(codes), state_file=str(state),
                max_binds=1, max_attempts=2,
            ))
            lease = mgr.ensure()
            self.assertEqual(lease.card.last4, "0001")
            self.assertEqual(lease.binds, 0)
            mgr.record_bind()
            lease2 = mgr.ensure()
            self.assertEqual(lease2.card.last4, "0002")
            self.assertNotEqual(lease.code_id, lease2.code_id)
            mgr.record_bind()
            closed = mgr.close()
            self.assertEqual(closed["last4"], "0002")
            self.assertIn("cannot be destroyed", closed["note"])

    def test_no_codes(self):
        with tempfile.TemporaryDirectory() as td:
            td = Path(td)
            codes = td / "codes.txt"
            codes.write_text("# empty\n", encoding="utf-8")
            mgr = CdkLeaseManager(FakeClient(), CdkLeaseConfig(
                channel_id="ch_test", codes_file=str(codes),
                state_file=str(td / "state.json"), max_binds=1,
            ))
            with self.assertRaises(Exception):
                mgr.ensure()


if __name__ == "__main__":
    unittest.main()
