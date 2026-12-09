"""Kratos flow 初始化：必须用 JSON 头拿 flow，非 JSON 时给出明确错误"""
from __future__ import annotations

import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parent / "signup"))

from core.protocol import (  # noqa: E402
    AUTH, KratosProtocol, ProtocolClient, ProtocolSession, Resp)


class _FakeClient:
    def __init__(self, resp: Resp):
        self.resp = resp
        self.calls = []

    def get(self, url, params=None, headers=None, nav=False, csrf=True, **kw):
        self.calls.append({"url": url, "params": params, "nav": nav, "csrf": csrf})
        return self.resp


def test_flow_uses_xhr_headers_without_csrf():
    flow = '{"id":"f1","ui":{"nodes":[]}}'
    cli = _FakeClient(Resp(200, flow))
    got = KratosProtocol(cli)._init_flow("registration", {"return_to": "x"})
    assert got["id"] == "f1"
    assert cli.calls == [{"url": f"{AUTH}/self-service/registration/browser",
                          "params": {"return_to": "x"}, "nav": False, "csrf": False}]


def test_flow_html_raises_clear_error():
    cli = _FakeClient(Resp(200, "<!DOCTYPE html><html><head>"))
    with pytest.raises(RuntimeError, match=r"registration flow returned non-JSON \(HTTP 200\): <!DOCTYPE html>"):
        KratosProtocol(cli)._init_flow("registration")


def test_flow_without_id_raises():
    cli = _FakeClient(Resp(403, '{"error":{"code":403}}'))
    with pytest.raises(RuntimeError, match="login flow missing id"):
        KratosProtocol(cli)._init_flow("login")


def test_client_get_sends_json_accept_for_flows(monkeypatch):
    sess = ProtocolSession(cookies={"csrf_token_abc": "tok"},
                           headers={"Accept": "application/json"},
                           nav_headers={"Accept": "text/html"})
    cli = ProtocolClient(sess, curl_bin="curl")
    seen = {}

    def fake_run(method, url, headers=None, body=None, params=None, nav=False):
        seen.update(headers=headers or {}, nav=nav)
        return 200, "{}"

    monkeypatch.setattr(cli, "_run", fake_run)
    try:
        cli.get(f"{AUTH}/self-service/registration/browser", csrf=False)
        assert seen["nav"] is False
        assert "x-csrftoken" not in seen["headers"]
        cli.get(f"{AUTH}/sessions/whoami")
        assert seen["headers"].get("x-csrftoken") == "tok"
    finally:
        cli.close()
