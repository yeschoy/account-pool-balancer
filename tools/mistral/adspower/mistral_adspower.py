#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Mistral 注册 + MISTRALVIBE 绑卡（AdsPower 独立脚本）

这个脚本不依赖 tools/mistral/signup 下的旧代码，直接使用 AdsPower 本地 API
+ Playwright CDP 驱动 AdsPower 浏览器。

覆盖的流程
----------
1. 读取本地文本：
     accounts.txt   每行  email----icloud接码链接
     proxies.txt    每行  socks5://user:pass@host:port  （也支持 http://）
     cards.txt      每行  卡号----有效期----CVV
     cvv.txt        只有 CVV 时使用（卡号/有效期用命令行或 card.txt）
2. 为每个账号创建/复用独立的 AdsPower 环境（独立指纹 + 独立代理）。
3. 代理链：
     AdsPower -> 本地 SOCKS5 网关 -> [本地第一跳] -> zooproxy -> 目标
   zooproxy 的 5000 端口实际是 HTTP CONNECT（虽然链接写成 socks5://），
   脚本会自动识别，不需要手动改协议。
4. v2.auth.mistral.ai 注册 -> iCloud 接码 -> 邮箱验证。
5. admin.mistral.ai 兑换 MISTRALVIBE -> 填账单 -> Stripe 填卡 -> 激活 Pro。
6. 生成 Studio Key（admin /api/billing/api-keys）和 Vibe Key
   （chat /api/code-trpc/apiKey.generateApiKey），导出到 data/keys.json / .csv / keys/*.txt。
7. 状态持久化；同一张卡最多绑定 --max-card-uses 个账号（默认 3）。

常用命令
--------
  # 1) 体检：AdsPower、账号/代理/卡文件、代理链
  python3 mistral_adspower.py doctor --check-proxy --check-mail

  # 2) 只注册（不绑卡）
  python3 mistral_adspower.py register --limit 3

  # 3) 给已注册账号绑卡
  python3 mistral_adspower.py bind --limit 3

  # 4) 注册 + 绑卡（推荐；默认一张卡最多 3 个号）
  python3 mistral_adspower.py run --limit 3

  # 5) 查看状态
  python3 mistral_adspower.py status

安全约定
--------
- 不把卡号、密码、邮箱 token 写进日志；日志里只出现 last4。
- 卡使用次数记录在 data/state.json；超过上限直接拒绝，不会"先试一下"。
- 卡提交结果不明确时不会自动重试，避免重复扣款/重复绑卡。
"""
from __future__ import annotations

import argparse
import atexit
import base64
import csv
import hashlib
import json
import os
import random
import re
import select
import shutil
import socket
import struct
import subprocess
import sys
import threading
import time
import traceback
import urllib.parse
from dataclasses import dataclass, field
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

try:
    import requests
except ImportError as exc:  # pragma: no cover
    raise SystemExit("缺少 requests：pip3 install requests") from exc

try:
    from playwright.sync_api import sync_playwright, TimeoutError as PWTimeout, Error as PWError
except ImportError as exc:  # pragma: no cover
    raise SystemExit("缺少 playwright：pip3 install playwright && python3 -m playwright install chromium") from exc


# ---------------------------------------------------------------------------
# 常量 / 默认值
# ---------------------------------------------------------------------------
BASE_DIR = Path(__file__).resolve().parent
# tools/cardplatform (sibling package)
sys.path.insert(0, str(BASE_DIR.parents[1]))

AUTH_UI = "https://v2.auth.mistral.ai"
ADMIN = "https://admin.mistral.ai"
REDEEM_URL = ADMIN + "/subscription/upgrade/redeem"
DEFAULT_PASSWORD = ""
DEFAULT_REDEEM_CODE = "MISTRALVIBE"
DEFAULT_ADSPOWER = "http://local.adspower.net:50325"
DEFAULT_MAX_CARD_USES = 3
DEFAULT_MAIL_API = "https://icloud.mida.vip/api/messages"
DESKTOP_UA = (
    "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) "
    "AppleWebKit/537.36 (KHTML, like Gecko) "
    "Chrome/153.0.0.0 Safari/537.36"
)

# 允许兑换 MISTRALVIBE 的国家（DE 是当前代理的出口；CA/US 等按经验处理）。
OFFER_COUNTRIES = {
    "DE", "FR", "NL", "ES", "IT", "IE", "AT", "BE", "PT", "FI", "SE",
    "DK", "PL", "CZ", "LU", "GR", "HU", "RO", "SK", "SI", "HR", "EE",
    "LV", "LT", "BG", "CY", "MT", "US", "GB", "CH", "NO",
}

BILLING_ADDRESSES = {
    "DE": {"line1": "Friedrichstrasse 12", "city": "Berlin", "zip": "10117", "state": "Berlin"},
    "FR": {"line1": "24 rue du Faubourg Saint-Antoine", "city": "Paris", "zip": "75012", "state": "Ile-de-France"},
    "NL": {"line1": "Keizersgracht 123", "city": "Amsterdam", "zip": "1015 CJ", "state": "Noord-Holland"},
    "ES": {"line1": "Calle de Alcala 45", "city": "Madrid", "zip": "28014", "state": "Madrid"},
    "IT": {"line1": "Via Roma 12", "city": "Milano", "zip": "20121", "state": "Lombardia"},
    "GB": {"line1": "10 Downing Street", "city": "London", "zip": "SW1A 2AA", "state": "England"},
    "US": {"line1": "350 Fifth Avenue", "city": "New York", "zip": "10118", "state": "NY"},
    "AT": {"line1": "Stephansplatz 1", "city": "Wien", "zip": "1010", "state": "Wien"},
    "CH": {"line1": "Bahnhofstrasse 1", "city": "Zurich", "zip": "8001", "state": "ZH"},
    "BE": {"line1": "Rue de la Loi 16", "city": "Bruxelles", "zip": "1000", "state": "Bruxelles"},
    "PT": {"line1": "Rua Augusta 100", "city": "Lisboa", "zip": "1100-053", "state": "Lisboa"},
    "PL": {"line1": "ul. Marszalkowska 1", "city": "Warszawa", "zip": "00-001", "state": "Mazowieckie"},
}

FIRST_NAMES = [
    "James", "Michael", "Daniel", "Ryan", "Ethan", "Noah", "Liam", "Jack",
    "Owen", "Lucas", "Sarah", "Emily", "Olivia", "Emma", "Chloe", "Ava",
    "Mia", "Grace", "Ella", "Sophie",
]
LAST_NAMES = [
    "Smith", "Johnson", "Brown", "Wilson", "Taylor", "Anderson", "Martin",
    "Thompson", "White", "Clark", "Lewis", "Walker", "Hall", "Young",
    "King", "Wright", "Scott", "Green", "Baker",
]


# ---------------------------------------------------------------------------
# 小工具
# ---------------------------------------------------------------------------
def now_iso() -> str:
    return datetime.now(timezone.utc).replace(microsecond=0).isoformat().replace("+00:00", "Z")


def safe_name(text: str, limit: int = 48) -> str:
    s = re.sub(r"[^A-Za-z0-9_.-]+", "-", text.strip())
    return s[:limit].strip("-") or "account"


def derive_names(email: str) -> Tuple[str, str]:
    h = hashlib.sha256(email.encode()).hexdigest()
    return FIRST_NAMES[int(h[:8], 16) % len(FIRST_NAMES)], LAST_NAMES[int(h[8:16], 16) % len(LAST_NAMES)]


def digits(s: str) -> str:
    return "".join(ch for ch in (s or "") if ch.isdigit())


def luhn_ok(number: str) -> bool:
    total = 0
    double = False
    for ch in reversed(digits(number)):
        d = ord(ch) - 48
        if double:
            d *= 2
            if d > 9:
                d -= 9
        total += d
        double = not double
    return total % 10 == 0


def parse_expiry(raw: str) -> Tuple[int, int]:
    s = (raw or "").strip().replace("-", "/")
    if "/" in s:
        parts = [p.strip() for p in s.split("/")]
        if len(parts) != 2:
            raise ValueError("bad expiry")
        mm_s, yy_s = parts
    else:
        d = digits(s)
        if len(d) != 4:
            raise ValueError("bad expiry")
        mm_s, yy_s = d[:2], d[2:]
    month = int(mm_s)
    year = int(yy_s)
    if len(yy_s) == 2:
        year += 2000
    if not 1 <= month <= 12:
        raise ValueError("bad expiry month")
    if year < 2000 or year > 2100:
        raise ValueError("bad expiry year")
    return month, year


@dataclass
class Card:
    number: str
    exp_month: int
    exp_year: int
    cvv: str
    name: str = ""

    @property
    def expiry(self) -> str:
        return "{:02d}/{:02d}".format(self.exp_month, self.exp_year % 100)

    @property
    def last4(self) -> str:
        return self.number[-4:]

    def masked(self) -> str:
        return "{}****{}".format(self.number[:4], self.number[-4:])

    def expired(self) -> bool:
        now = datetime.now()
        return (self.exp_year, self.exp_month) < (now.year, now.month)

    def validate(self) -> None:
        if not (13 <= len(self.number) <= 19):
            raise ValueError("card number length must be 13-19")
        if not luhn_ok(self.number):
            raise ValueError("card number failed Luhn")
        if not (3 <= len(self.cvv) <= 4):
            raise ValueError("cvv length must be 3-4")
        if self.expired():
            raise ValueError("card is expired")


@dataclass
class AccountLine:
    email: str
    mailbox_url: str
    line_no: int = 0

    @property
    def mailbox_token(self) -> str:
        try:
            q = urllib.parse.urlparse(self.mailbox_url).query
            return urllib.parse.parse_qs(q).get("token", [""])[0]
        except Exception:
            return ""


# ---------------------------------------------------------------------------
# 日志
# ---------------------------------------------------------------------------
class Logger:
    def __init__(self, path: Optional[Path] = None, debug: bool = False):
        self.path = path
        self.debug_enabled = debug
        self._lock = threading.Lock()
        if path:
            path.parent.mkdir(parents=True, exist_ok=True)
            self.fh = open(path, "a", encoding="utf-8")
        else:
            self.fh = None

    @staticmethod
    def _redact(text: str) -> str:
        text = re.sub(r"(setup_intent_client_secret=)[^&\s]+", r"\1***", text)
        text = re.sub(r"seti_[A-Za-z0-9]+_secret_[A-Za-z0-9]+", "seti_***_secret_***", text)
        text = re.sub(r"(token=)[^&\s]+", r"\1***", text)
        text = re.sub(r"\b\d{13,19}\b", lambda m: m.group(0)[:4] + "****" + m.group(0)[-4:], text)
        text = re.sub(r"mstrl_[A-Za-z0-9_]+",
                      lambda m: m.group(0) if "****" in m.group(0)
                      else m.group(0)[:8] + "****" + m.group(0)[-4:], text)
        return text

    def _write(self, level: str, msg: str) -> None:
        line = "[{}] {:5s} {}".format(time.strftime("%H:%M:%S"), level, self._redact(str(msg)))
        with self._lock:
            print(line, flush=True)
            if self.fh:
                self.fh.write(line + "\n")
                self.fh.flush()

    def info(self, msg: str) -> None:
        self._write("INFO", msg)

    def warn(self, msg: str) -> None:
        self._write("WARN", msg)

    def error(self, msg: str) -> None:
        self._write("ERROR", msg)

    def debug(self, msg: str) -> None:
        if self.debug_enabled:
            self._write("DEBUG", msg)

    def close(self) -> None:
        if self.fh:
            try:
                self.fh.close()
            except Exception:
                pass


# ---------------------------------------------------------------------------
# 代理解析 / 本地 SOCKS5 链式网关
# ---------------------------------------------------------------------------
@dataclass
class ProxySpec:
    raw: str
    scheme: str
    host: str
    port: int
    user: str = ""
    password: str = ""

    @classmethod
    def parse(cls, raw: str) -> "ProxySpec":
        raw = (raw or "").strip()
        if not raw:
            raise ValueError("empty proxy")
        if "://" not in raw:
            raw = "http://" + raw
        u = urllib.parse.urlsplit(raw)
        scheme = (u.scheme or "http").lower()
        if scheme == "socks5h":
            scheme = "socks5"
        if scheme == "https":
            scheme = "http"
        if not u.hostname or not u.port:
            raise ValueError("proxy must be scheme://user:pass@host:port")
        return cls(
            raw=raw,
            scheme=scheme,
            host=u.hostname,
            port=int(u.port),
            user=urllib.parse.unquote(u.username or ""),
            password=urllib.parse.unquote(u.password or ""),
        )

    @property
    def label(self) -> str:
        m = re.search(r"sid[=-]([A-Za-z0-9]+)", self.user or "")
        return "{}:{}".format(self.host, self.port) + (" sid=" + m.group(1) if m else "")

    @property
    def local(self) -> bool:
        return self.host in ("127.0.0.1", "localhost", "::1")


def _recv_exact(sock: socket.socket, n: int) -> bytes:
    buf = b""
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise OSError("connection closed")
        buf += chunk
    return buf


def _socks5_auth(sock: socket.socket, user: str, password: str) -> None:
    ub, pb = user.encode(), password.encode()
    sock.sendall(b"\x01" + bytes([len(ub)]) + ub + bytes([len(pb)]) + pb)
    resp = _recv_exact(sock, 2)
    if resp[1] != 0:
        raise OSError("upstream socks5 auth failed")


def _socks5_connect(sock: socket.socket, host: str, port: int,
                    user: str = "", password: str = "") -> None:
    methods = b"\x00\x02" if user else b"\x00"
    sock.sendall(b"\x05" + bytes([len(methods)]) + methods)
    resp = _recv_exact(sock, 2)
    if resp[0] != 5:
        raise OSError("upstream is not socks5")
    if resp[1] == 0x02:
        if not user:
            raise OSError("upstream requires auth")
        _socks5_auth(sock, user, password)
    elif resp[1] != 0x00:
        raise OSError("upstream socks5 no acceptable auth")
    host_b = host.encode("idna") if any(ord(c) > 127 for c in host) else host.encode()
    sock.sendall(b"\x05\x01\x00\x03" + bytes([len(host_b)]) + host_b + struct.pack(">H", port))
    resp = _recv_exact(sock, 4)
    if resp[1] != 0:
        raise OSError("socks5 connect failed code={}".format(resp[1]))
    atyp = resp[3]
    if atyp == 1:
        _recv_exact(sock, 4)
    elif atyp == 3:
        ln = _recv_exact(sock, 1)[0]
        _recv_exact(sock, ln)
    elif atyp == 4:
        _recv_exact(sock, 16)
    _recv_exact(sock, 2)


def _http_connect(sock: socket.socket, host: str, port: int,
                  user: str = "", password: str = "") -> None:
    req = (
        "CONNECT {host}:{port} HTTP/1.1\r\n"
        "Host: {host}:{port}\r\n"
        "Proxy-Connection: keep-alive\r\n"
    ).format(host=host, port=port)
    if user:
        token = base64.b64encode("{}:{}".format(user, password).encode()).decode()
        req += "Proxy-Authorization: Basic {}\r\n".format(token)
    req += "\r\n"
    sock.sendall(req.encode())
    buf = b""
    while b"\r\n\r\n" not in buf:
        chunk = sock.recv(4096)
        if not chunk:
            break
        buf += chunk
        if len(buf) > 65536:
            break
    first = buf.split(b"\r\n", 1)[0].decode("latin1", "replace")
    if " 200" not in first:
        raise OSError("CONNECT rejected: {} | {}".format(first, buf[:200]))


def detect_proxy_scheme(spec: ProxySpec, timeout: float = 8.0) -> str:
    """识别代理端口到底是 SOCKS5 还是 HTTP CONNECT。

    用户给的链接写成 socks5://，但 zooproxy 的 5000 实际是 HTTP。
    先发 SOCKS5 greeting：真 SOCKS5 会回 0x05；HTTP 代理会回 400/其它。
    """
    if spec.scheme in ("http", "https"):
        return "http"
    if spec.local:
        return spec.scheme
    s = None
    try:
        s = socket.create_connection((spec.host, spec.port), timeout=timeout)
        s.sendall(b"\x05\x01\x00")
        resp = s.recv(2)
        if resp[:1] == b"\x05":
            return "socks5"
        return "http"
    except Exception:
        return spec.scheme
    finally:
        try:
            if s:
                s.close()
        except Exception:
            pass


class Socks5Gateway:
    """把上游代理（HTTP CONNECT 或 SOCKS5）包装成本地无认证 SOCKS5。

    AdsPower 只配置 socks5://127.0.0.1:<port>，真正的外网链路在网关里完成。
    """

    def __init__(self, target: ProxySpec, target_scheme: str,
                 pre: Optional[ProxySpec] = None, pre_scheme: str = "socks5",
                 host: str = "127.0.0.1", port: int = 0):
        self.target = target
        self.target_scheme = target_scheme
        self.pre = pre
        self.pre_scheme = pre_scheme
        self.host = host
        self.port = port
        self._sock: Optional[socket.socket] = None
        self._thread: Optional[threading.Thread] = None
        self._stop = threading.Event()
        self._clients: set = set()
        self._lock = threading.Lock()

    def start(self) -> int:
        s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        s.bind((self.host, self.port))
        s.listen(128)
        s.settimeout(1.0)
        self._sock = s
        self.port = s.getsockname()[1]
        self._thread = threading.Thread(target=self._serve, daemon=True)
        self._thread.start()
        return self.port

    def stop(self) -> None:
        self._stop.set()
        try:
            if self._sock:
                self._sock.close()
        except Exception:
            pass
        with self._lock:
            clients = list(self._clients)
        for c in clients:
            try:
                c.close()
            except Exception:
                pass

    @property
    def url(self) -> str:
        return "socks5://{}:{}".format(self.host, self.port)

    def _serve(self) -> None:
        while not self._stop.is_set():
            try:
                client, _ = self._sock.accept()
            except socket.timeout:
                continue
            except OSError:
                break
            with self._lock:
                self._clients.add(client)
            threading.Thread(target=self._handle, args=(client,), daemon=True).start()

    def _upstream(self) -> socket.socket:
        if self.pre is None:
            return socket.create_connection((self.target.host, self.target.port), timeout=40)
        s = socket.create_connection((self.pre.host, self.pre.port), timeout=40)
        if self.pre_scheme == "socks5":
            _socks5_connect(s, self.target.host, self.target.port, self.pre.user, self.pre.password)
        else:
            _http_connect(s, self.target.host, self.target.port, self.pre.user, self.pre.password)
        return s

    def _handle(self, client: socket.socket) -> None:
        upstream = None
        try:
            client.settimeout(90)
            hdr = _recv_exact(client, 2)
            if hdr[0] != 5:
                return
            n = hdr[1]
            _recv_exact(client, n)
            client.sendall(b"\x05\x00")

            req = _recv_exact(client, 4)
            atyp = req[3]
            if atyp == 1:
                host = socket.inet_ntoa(_recv_exact(client, 4))
            elif atyp == 3:
                ln = _recv_exact(client, 1)[0]
                host = _recv_exact(client, ln).decode("idna")
            elif atyp == 4:
                host = socket.inet_ntop(socket.AF_INET6, _recv_exact(client, 16))
            else:
                return
            port = struct.unpack(">H", _recv_exact(client, 2))[0]

            upstream = self._upstream()
            if self.target_scheme == "socks5":
                _socks5_connect(upstream, host, port, self.target.user, self.target.password)
            else:
                _http_connect(upstream, host, port, self.target.user, self.target.password)

            client.sendall(b"\x05\x00\x00\x01" + b"\x00" * 6)
            self._pump(client, upstream)
        except Exception:
            try:
                client.sendall(b"\x05\x01\x00\x01" + b"\x00" * 6)
            except Exception:
                pass
        finally:
            for s in (client, upstream):
                try:
                    if s:
                        s.close()
                except Exception:
                    pass
            with self._lock:
                self._clients.discard(client)

    @staticmethod
    def _pump(a: socket.socket, b: socket.socket) -> None:
        socks = [a, b]
        while True:
            try:
                r, _, x = select.select(socks, [], socks, 120)
            except (OSError, ValueError):
                return
            if x or not r:
                return
            for s in r:
                other = b if s is a else a
                try:
                    data = s.recv(65536)
                except OSError:
                    return
                if not data:
                    return
                try:
                    other.sendall(data)
                except OSError:
                    return


def probe_exit(gateway_url: str, timeout: int = 25) -> Dict[str, str]:
    """通过本地网关访问 cloudflare trace，返回出口 IP / 国家。不碰 Mistral。"""
    host_port = gateway_url.replace("socks5://", "").replace("socks5h://", "")
    try:
        r = subprocess.run(
            ["curl", "-s", "-m", str(timeout), "--socks5-hostname", host_port,
             "https://www.cloudflare.com/cdn-cgi/trace"],
            capture_output=True, text=True, timeout=timeout + 10,
        )
        raw = (r.stdout or "").strip()
    except Exception as exc:
        return {"ok": "0", "error": str(exc)[:120], "raw": ""}

    kv: Dict[str, str] = {}
    for line in raw.splitlines():
        if "=" in line:
            k, _, v = line.partition("=")
            kv[k.strip()] = v.strip()
    ip = kv.get("ip", "")
    loc = kv.get("loc", "").upper()
    ok = bool(ip and loc)
    return {
        "ok": "1" if ok else "0",
        "ip": ip,
        "country": loc,
        "colo": kv.get("colo", ""),
        "raw": raw[:300],
        "error": "" if ok else "trace parse failed",
    }


def local_pre_proxy_candidates() -> List[str]:
    out = []
    env = os.environ.get("MISTRAL_PRE_PROXY", "").strip()
    if env:
        out.append(env)
    out.extend([
        "socks5h://127.0.0.1:10809",
        "socks5h://127.0.0.1:10808",
        "http://127.0.0.1:10808",
        "socks5h://127.0.0.1:10813",
    ])
    seen = set()
    uniq = []
    for x in out:
        if x not in seen:
            seen.add(x)
            uniq.append(x)
    return uniq


# ---------------------------------------------------------------------------
# AdsPower API
# ---------------------------------------------------------------------------
class AdsPowerError(RuntimeError):
    pass


class AdsPower:
    def __init__(self, base: str = DEFAULT_ADSPOWER, api_key: str = "", logger: Optional[Logger] = None):
        self.base = base.rstrip("/")
        self.api_key = api_key.strip()
        self.log = logger or Logger()
        self.s = requests.Session()
        self.s.headers.update({"Content-Type": "application/json"})
        if self.api_key:
            self.s.headers.update({
                "Authorization": "Bearer " + self.api_key,
                "api-key": self.api_key,
            })

    def _req(self, method: str, path: str, **kw) -> Dict[str, Any]:
        url = self.base + path
        kw.setdefault("timeout", 60)
        try:
            r = self.s.request(method, url, **kw)
        except Exception as exc:
            raise AdsPowerError("AdsPower 连接失败 {}: {}".format(url, exc)) from exc
        try:
            j = r.json()
        except Exception:
            raise AdsPowerError("AdsPower 返回非 JSON ({}): {}".format(r.status_code, r.text[:300]))
        if j.get("code") != 0:
            raise AdsPowerError("AdsPower API 失败 {}: {} {}".format(url, j.get("code"), j.get("msg")))
        return j

    def status(self) -> Dict[str, Any]:
        return self._req("GET", "/status")

    def groups(self) -> List[Dict[str, Any]]:
        j = self._req("GET", "/api/v1/group/list", params={"page": 1, "page_size": 200})
        return (j.get("data") or {}).get("list") or []

    def ensure_group(self, name: str = "mistral") -> str:
        for g in self.groups():
            if g.get("group_name") == name:
                return str(g.get("group_id"))
        try:
            j = self._req("POST", "/api/v1/group/create", json={"group_name": name})
            return str((j.get("data") or {}).get("group_id") or "0")
        except AdsPowerError as exc:
            self.log.warn("创建分组失败，使用未分组: {}".format(exc))
            return "0"

    def list_profiles(self, page_size: int = 1000) -> List[Dict[str, Any]]:
        out: List[Dict[str, Any]] = []
        page = 1
        while True:
            j = self._req("GET", "/api/v1/user/list",
                          params={"page": page, "page_size": min(page_size, 1000)})
            data = j.get("data") or {}
            rows = data.get("list") or []
            out.extend(rows)
            if len(rows) < min(page_size, 1000):
                break
            page += 1
            if page > 50:
                break
        return out

    def find_profile_by_name(self, name: str) -> Optional[Dict[str, Any]]:
        for row in self.list_profiles():
            if row.get("name") == name:
                return row
        return None

    @staticmethod
    def _proxy_config(proxy_url: str, scheme: str = "") -> Dict[str, str]:
        spec = ProxySpec.parse(proxy_url)
        ptype = scheme or spec.scheme
        if ptype == "socks5h":
            ptype = "socks5"
        cfg = {
            "proxy_soft": "other",
            "proxy_type": ptype,
            "proxy_host": spec.host,
            "proxy_port": str(spec.port),
            "proxy_user": spec.user,
            "proxy_password": spec.password,
        }
        return cfg

    def create_profile(self, name: str, group_id: str, proxy_url: str,
                       fingerprint: Optional[Dict[str, Any]] = None,
                       proxy_scheme: str = "") -> str:
        body: Dict[str, Any] = {
            "name": name,
            "group_id": group_id,
            "domain_name": AUTH_UI,
            "user_proxy_config": self._proxy_config(proxy_url, proxy_scheme),
        }
        if fingerprint:
            body["fingerprint_config"] = fingerprint
        j = self._req("POST", "/api/v1/user/create", json=body)
        data = j.get("data") or {}
        uid = str(data.get("id") or data.get("user_id") or "")
        if not uid:
            raise AdsPowerError("创建环境未返回 user_id: {}".format(j))
        self.log.info("AdsPower 环境已创建 {} ({})".format(uid, name))
        return uid

    def update_proxy(self, user_id: str, proxy_url: str, proxy_scheme: str = "") -> None:
        body = {
            "user_id": user_id,
            "user_proxy_config": self._proxy_config(proxy_url, proxy_scheme),
        }
        self._req("POST", "/api/v1/user/update", json=body)

    def start(self, user_id: str) -> str:
        j = self._req("GET", "/api/v1/browser/start",
                      params={"user_id": user_id, "open_tabs": 0}, timeout=120)
        data = j.get("data") or {}
        ws = (data.get("ws") or {}).get("puppeteer") or ""
        if not ws:
            raise AdsPowerError("启动环境未返回 ws.puppeteer: {}".format(j))
        return ws

    def stop(self, user_id: str) -> None:
        try:
            self._req("GET", "/api/v1/browser/stop", params={"user_id": user_id}, timeout=60)
        except AdsPowerError as exc:
            self.log.debug("停止环境 {}: {}".format(user_id, exc))

    def delete_profile(self, user_ids: List[str]) -> None:
        if not user_ids:
            return
        try:
            self._req("POST", "/api/v1/user/delete", json={"user_ids": user_ids})
        except AdsPowerError as exc:
            self.log.warn("删除环境失败: {}".format(exc))


# ---------------------------------------------------------------------------
# 接码
# ---------------------------------------------------------------------------
class MailboxClient:
    def __init__(self, email: str, mailbox_url: str, logger: Logger,
                 api: str = DEFAULT_MAIL_API, proxy: str = "", timeout: int = 25):
        self.email = email
        self.mailbox_url = mailbox_url
        self.log = logger
        self.api = api
        self.timeout = timeout
        self.s = requests.Session()
        if proxy:
            self.s.proxies = {"http": proxy, "https": proxy}

    @property
    def token(self) -> str:
        try:
            q = urllib.parse.urlparse(self.mailbox_url).query
            return urllib.parse.parse_qs(q).get("token", [""])[0]
        except Exception:
            return ""

    def fetch(self) -> Dict[str, Any]:
        params = {
            "alias_email": self.email,
            "token": self.token,
            "range": "all",
        }
        try:
            r = self.s.get(self.api, params=params, timeout=self.timeout)
            return r.json()
        except Exception as exc:
            return {"ok": False, "error": str(exc)[:200]}

    def emails(self) -> List[Dict[str, Any]]:
        j = self.fetch()
        if not j.get("ok"):
            self.log.debug("接码接口失败: {}".format(str(j)[:200]))
            return []
        return (j.get("data") or {}).get("emails") or []

    def baseline(self) -> set:
        return {e.get("id") for e in self.emails()}

    def wait_for_code(self, baseline: set, timeout: int = 300,
                      interval: int = 5) -> Optional[str]:
        """只认 baseline 之后新到达的、来自 Mistral 的 6 位验证码。"""
        deadline = time.time() + timeout
        seen_bad = set()
        while time.time() < deadline:
            for e in self.emails():
                eid = e.get("id")
                if eid in baseline:
                    continue
                blob = ((e.get("fromAddress") or "") + " " + (e.get("subject") or "")).lower()
                if "mistral" not in blob:
                    continue
                body = (e.get("textContent") or e.get("htmlContent") or "")
                m = re.search(r"\b(\d{6})\b", body)
                if m:
                    return m.group(1)
                if eid not in seen_bad:
                    seen_bad.add(eid)
                    self.log.debug("Mistral 邮件没有 6 位码: {}".format((e.get("subject") or "")[:80]))
            time.sleep(interval)
        return None


# ---------------------------------------------------------------------------
# 状态
# ---------------------------------------------------------------------------
class State:
    def __init__(self, path: Path, logger: Logger, max_card_uses: int = DEFAULT_MAX_CARD_USES):
        self.path = path
        self.log = logger
        self.max_card_uses = max_card_uses
        self.data: Dict[str, Any] = {"version": 1, "accounts": {}, "cards": {}}
        if path.exists():
            try:
                self.data = json.loads(path.read_text(encoding="utf-8"))
            except Exception as exc:
                self.log.warn("状态文件解析失败，备份后重建: {}".format(exc))
                try:
                    path.rename(path.with_suffix(".bad"))
                except Exception:
                    pass
        self.data.setdefault("version", 1)
        self.data.setdefault("accounts", {})
        self.data.setdefault("cards", {})

    def save(self) -> None:
        self.path.parent.mkdir(parents=True, exist_ok=True)
        tmp = self.path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.data, ensure_ascii=False, indent=1), encoding="utf-8")
        os.replace(str(tmp), str(self.path))
        try:
            os.chmod(self.path, 0o600)
        except Exception:
            pass

    def account(self, email: str) -> Dict[str, Any]:
        return self.data["accounts"].get(email) or {}

    def update_account(self, email: str, **kw) -> Dict[str, Any]:
        row = self.data["accounts"].setdefault(email, {"email": email})
        row.update(kw)
        row["updated_at"] = now_iso()
        self.save()
        return row

    def card_row(self, last4: str) -> Dict[str, Any]:
        return self.data["cards"].setdefault(last4, {"max_uses": self.max_card_uses, "uses": {}})

    def card_use_count(self, last4: str) -> int:
        return len((self.card_row(last4).get("uses") or {}))

    def card_can_use(self, last4: str) -> bool:
        row = self.card_row(last4)
        if row.get("uses", {}).get("__blocked__"):
            return False
        return self.card_use_count(last4) < int(row.get("max_uses", self.max_card_uses))

    def mark_card_use(self, last4: str, email: str, status: str, **extra) -> None:
        row = self.card_row(last4)
        uses = row.setdefault("uses", {})
        rec = uses.setdefault(email, {})
        rec.update(extra)
        rec["status"] = status
        rec["at"] = now_iso()
        self.save()


# ---------------------------------------------------------------------------
# Key 导出
# ---------------------------------------------------------------------------
def mask_key(key: str) -> str:
    key = key or ""
    if len(key) <= 12:
        return "***" if key else ""
    return key[:6] + "..." + key[-4:]


def _atomic_write(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + ".tmp")
    tmp.write_text(text, encoding="utf-8")
    os.replace(str(tmp), str(path))
    try:
        os.chmod(path, 0o600)
    except Exception:
        pass


def export_keys(state: "State", json_path: Path, csv_path: Path,
                keys_dir: Path, logger: "Logger") -> Dict[str, Any]:
    """把本地 state 里的 Studio / Vibe key 导出成 JSON、CSV 和每个账号一个 txt。

    这些文件包含明文 key，只放在 data/ 下（已 gitignore）；不要提交、不要发群。
    """
    rows: List[Dict[str, Any]] = []
    for email, row in (state.data.get("accounts") or {}).items():
        if not (row.get("studio_key") or row.get("vibe_key")):
            continue
        rec = {
            "email": email,
            "studio_key": row.get("studio_key", ""),
            "studio_key_id": row.get("studio_key_id", ""),
            "vibe_key": row.get("vibe_key", ""),
            "vibe_key_id": row.get("vibe_key_id", ""),
            "workspace_uuid": row.get("workspace_uuid", ""),
            "pro_until": row.get("pro_until", ""),
            "created_at": row.get("keys_created_at", ""),
        }
        rows.append(rec)
        keys_dir.mkdir(parents=True, exist_ok=True)
        txt = (
            "EMAIL={email}\n"
            "STUDIO_KEY={studio_key}\n"
            "VIBE_KEY={vibe_key}\n"
            "PRO_UNTIL={pro_until}\n"
            "WORKSPACE_UUID={workspace_uuid}\n"
        ).format(**rec)
        _atomic_write(keys_dir / (safe_name(email) + ".txt"), txt)

    _atomic_write(json_path, json.dumps(rows, ensure_ascii=False, indent=1))
    tmp_csv = csv_path.with_suffix(csv_path.suffix + ".tmp")
    tmp_csv.parent.mkdir(parents=True, exist_ok=True)
    with open(tmp_csv, "w", newline="", encoding="utf-8") as f:
        w = csv.DictWriter(f, fieldnames=[
            "email", "studio_key", "studio_key_id", "vibe_key",
            "vibe_key_id", "workspace_uuid", "pro_until", "created_at",
        ])
        w.writeheader()
        w.writerows(rows)
    os.replace(str(tmp_csv), str(csv_path))
    for p in (json_path, csv_path):
        try:
            os.chmod(p, 0o600)
        except Exception:
            pass
    logger.info("已导出 {} 个账号的 key 到 {} / {} / {}".format(
        len(rows), json_path, csv_path, keys_dir))
    for rec in rows:
        logger.info("  {} studio={} vibe={}".format(
            rec["email"], mask_key(rec["studio_key"]), mask_key(rec["vibe_key"])))
    return {"count": len(rows), "rows": rows}


def _deep_find(obj: Any, key: str) -> Optional[str]:
    if isinstance(obj, dict):
        if key in obj and isinstance(obj[key], str):
            return obj[key]
        for v in obj.values():
            hit = _deep_find(v, key)
            if hit:
                return hit
    elif isinstance(obj, list):
        for v in obj:
            hit = _deep_find(v, key)
            if hit:
                return hit
    return None


def _parse_jsonl(text: str) -> List[Any]:
    out: List[Any] = []
    for line in (text or "").splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            out.append(json.loads(line))
        except Exception:
            pass
    return out


# ---------------------------------------------------------------------------
# Mistral 页面操作
# ---------------------------------------------------------------------------
def body_text(page) -> str:
    try:
        return page.locator("body").inner_text()
    except Exception:
        return ""


def lower_body(page) -> str:
    return body_text(page).lower()


def trpc_get(page, path: str, input_obj: Dict[str, Any]) -> Dict[str, Any]:
    js = """async ([path, inp]) => {
        const q = new URLSearchParams({input: JSON.stringify(inp)}).toString();
        const r = await fetch(path + '?' + q, {
            credentials: 'include',
            headers: {'x-trpc-source': 'nextjs-react'}
        });
        return {s: r.status, t: (await r.text()).slice(0, 20000)};
    }"""
    try:
        res = page.evaluate(js, [path, input_obj])
    except Exception as exc:
        return {"s": 0, "t": str(exc)}
    try:
        j = json.loads(res.get("t") or "{}")
    except Exception:
        return {"s": res.get("s", 0), "json": None, "raw": res.get("t", "")[:500]}
    data = (((j.get("result") or {}).get("data") or {}).get("json"))
    return {"s": res.get("s", 0), "json": data, "raw": res.get("t", "")[:1000]}


def me_session(page) -> Dict[str, Any]:
    r = trpc_get(page, "/api/local-trpc/user.meSession",
                 {"json": None, "meta": {"values": ["undefined"], "v": 1}})
    return r.get("json") or {}


def billing_info(page) -> Dict[str, Any]:
    r = trpc_get(page, "/api/local-trpc/billing.info",
                 {"json": None, "meta": {"values": ["undefined"], "v": 1}})
    return r.get("json") or {}


def payment_methods(page) -> List[Dict[str, Any]]:
    r = trpc_get(page, "/api/local-trpc/billing.listPaymentMethods",
                 {"json": None, "meta": {"values": ["undefined"], "v": 1}})
    return r.get("json") or []


def subscription(page, plan_type: str = "CHAT") -> Optional[Dict[str, Any]]:
    r = trpc_get(page, "/api/local-trpc/billing.subscriptions.get",
                 {"json": {"planType": plan_type}})
    return r.get("json")


def is_logged_in(page) -> bool:
    me = me_session(page)
    return bool(((me.get("workspace") or {}).get("uuid")))


def click_visible_button(page, patterns: List[str], timeout: int = 8000) -> bool:
    for pat in patterns:
        try:
            loc = page.get_by_role("button", name=re.compile(pat, re.I))
            for i in range(loc.count()):
                el = loc.nth(i)
                try:
                    if el.is_visible() and el.is_enabled():
                        el.click(timeout=timeout)
                        return True
                except Exception:
                    continue
        except Exception:
            continue
    return False


def js_submit_password_form(page) -> bool:
    js = """() => {
        const p = document.querySelector("input[name='password']");
        if (!p) return false;
        const f = p.closest('form');
        if (!f) return false;
        const b = f.querySelector('button[type=submit]');
        if (b) { b.click(); return true; }
        if (f.requestSubmit) { f.requestSubmit(); return true; }
        f.submit();
        return true;
    }"""
    try:
        return bool(page.evaluate(js))
    except Exception:
        return False


def js_submit_first_form(page) -> bool:
    js = """() => {
        const f = document.querySelector('form');
        if (!f) return false;
        const b = f.querySelector('button[type=submit]');
        if (b) { b.click(); return true; }
        if (f.requestSubmit) { f.requestSubmit(); return true; }
        f.submit();
        return true;
    }"""
    try:
        return bool(page.evaluate(js))
    except Exception:
        return False


def wait_for_password_form(page, timeout: int = 150) -> str:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            loc = page.locator("input[name='password']")
            if loc.count() and loc.first.is_visible():
                return "ok"
        except Exception:
            pass
        try:
            b = lower_body(page)
            if any(x in b for x in (
                "already exists", "already registered", "existiert bereits",
                "email is invalid", "ungültige e-mail", "too many requests",
                "zu viele anfragen", "something went wrong", "etwas ist schief",
            )):
                return "error"
        except Exception:
            pass
        time.sleep(1)
    return "timeout"


def wait_for_verification(page, timeout: int = 90) -> str:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            if page.locator("input[inputmode='numeric']").count():
                return "code"
        except Exception:
            pass
        if ADMIN in page.url:
            return "admin"
        try:
            b = lower_body(page)
            if "check your inbox" in b or "posteingang" in b or "prüfen sie ihren" in b:
                if page.locator("input[inputmode='numeric']").count():
                    return "code"
            if any(x in b for x in ("error", "fehler", "invalid", "ungültig")) and "verification" not in b:
                # 不在这里武断失败，交给调用方看页面
                pass
        except Exception:
            pass
        time.sleep(1)
    return "timeout"


def wait_for_verified(page, timeout: int = 60) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            b = lower_body(page)
            if ("successfully verified" in b or "erfolgreich verifiziert" in b
                    or "email successfully verified" in b):
                return True
        except Exception:
            pass
        if page.url.startswith(ADMIN):
            return True
        time.sleep(1)
    return False


def type_code(page, code: str, logger: Logger) -> None:
    box = page.locator("input[inputmode='numeric']").first
    box.click()
    page.wait_for_timeout(300)
    page.keyboard.type(code, delay=random.randint(90, 150))
    page.wait_for_timeout(1500)
    if not wait_for_verified(page, timeout=20):
        try:
            page.keyboard.press("Enter")
        except Exception:
            pass
        wait_for_verified(page, timeout=20)
    logger.info("邮箱验证码已提交")


class MistralFlow:
    def __init__(self, page, logger: Logger, password: str, redeem_code: str,
                 mailbox: MailboxClient, account: AccountLine, country: str = "DE",
                 billing: Optional[Dict[str, str]] = None):
        self.page = page
        self.log = logger
        self.password = password
        self.redeem_code = redeem_code
        self.mailbox = mailbox
        self.account = account
        self.country = country or "DE"
        self.billing = billing or {}
        self.billing_country = (self.billing.get("country") or self.country).upper()
        self.already_has_card = False
        self.card_submitted = False

    # ---------- 基础 ----------
    def goto_login(self) -> str:
        self.page.goto(AUTH_UI + "/login", wait_until="domcontentloaded", timeout=90000)
        self.page.wait_for_timeout(1800)
        # 已经登录时 /login 会被重定向到 console/admin，此时没有 email 输入框
        if ("v2.auth.mistral.ai" not in self.page.url
                and ("console.mistral.ai" in self.page.url or "admin.mistral.ai" in self.page.url)):
            return "already"
        self.page.wait_for_selector("input[name='email']", timeout=45000)
        self.page.wait_for_timeout(random.randint(800, 1600))
        return "ok"

    def enter_email(self, email: str) -> str:
        if self.goto_login() == "already":
            return "already"
        loc = self.page.locator("input[name='email']").first
        loc.click()
        loc.fill("")
        loc.type(email, delay=random.randint(35, 90))
        self.page.wait_for_timeout(random.randint(400, 900))
        if not js_submit_first_form(self.page):
            try:
                self.page.keyboard.press("Enter")
            except Exception:
                pass
        return wait_for_password_form(self.page, timeout=150)

    def fill_password(self, password: str) -> None:
        loc = self.page.locator("input[name='password']").first
        loc.click()
        loc.fill("")
        loc.type(password, delay=random.randint(30, 80))
        self.page.wait_for_timeout(random.randint(250, 600))

    def has_name_fields(self) -> bool:
        try:
            return self.page.locator("input[name='firstName']").count() > 0
        except Exception:
            return False

    def submit_password(self) -> None:
        if not js_submit_password_form(self.page):
            # 有些版本按钮不是 submit
            if not click_visible_button(self.page, [
                r"^Continue with password$", r"^Weiter mit Passwort$",
                r"^Sign in$", r"^Anmelden$", r"^Signup$", r"^Registrieren$",
                r"^Continue$", r"^Weiter$",
            ]):
                self.page.keyboard.press("Enter")

    def verify_if_needed(self, baseline: set) -> str:
        state = wait_for_verification(self.page, timeout=120)
        if state != "code":
            return state
        self.log.info("等待邮箱验证码（最多 300s）...")
        code = self.mailbox.wait_for_code(baseline, timeout=300, interval=5)
        if not code:
            raise RuntimeError("300s 内没有收到新的 Mistral 验证码")
        self.log.info("已收到验证码")
        type_code(self.page, code, self.log)
        if not wait_for_verified(self.page, timeout=45):
            raise RuntimeError("验证码提交后页面没有显示验证成功: " + body_text(self.page)[:200])
        return "verified"

    def ensure_admin_session(self) -> Dict[str, Any]:
        for attempt in range(3):
            try:
                self.page.goto(ADMIN + "/", wait_until="domcontentloaded", timeout=90000)
                self.page.wait_for_timeout(3000)
                me = me_session(self.page)
                if (me.get("workspace") or {}).get("uuid"):
                    return me
            except Exception as exc:
                self.log.debug("admin 会话检查失败（{}/3）: {}".format(attempt + 1, exc))
                self.page.wait_for_timeout(2000)
        return {}

    # ---------- 注册 ----------
    def register(self, baseline: set) -> Dict[str, Any]:
        email = self.account.email
        first, last = derive_names(email)
        self.log.info("打开登录页，提交邮箱 {}".format(email))
        st = self.enter_email(email)
        if st == "already":
            me = self.ensure_admin_session()
            if me:
                self.log.info("账号已处于登录状态，跳过注册")
                return me
            raise RuntimeError("页面已登录但 admin 会话不可用")
        if st == "error":
            raise RuntimeError("邮箱提交阶段返回错误: " + body_text(self.page)[:300])
        if st != "ok":
            raise RuntimeError("等待密码表单超时: " + body_text(self.page)[:300])

        self.fill_password(self.password)
        if self.has_name_fields():
            self.log.info("识别到注册表单，填写姓名 {} {}".format(first, last))
            fn = self.page.locator("input[name='firstName']").first
            fn.click(); fn.fill(""); fn.type(first, delay=random.randint(40, 90))
            ln = self.page.locator("input[name='lastName']").first
            ln.click(); ln.fill(""); ln.type(last, delay=random.randint(40, 90))
            self.page.wait_for_timeout(random.randint(400, 900))
        else:
            self.log.info("未发现姓名输入框，按已有账号登录处理")

        self.submit_password()
        self.page.wait_for_timeout(2000)
        state = self.verify_if_needed(baseline)
        if state not in ("verified", "admin"):
            raise RuntimeError("注册后没有进入验证页: " + body_text(self.page)[:300])

        me = self.ensure_admin_session()
        if not me:
            # 验证后偶尔需要重新登录
            self.log.warn("admin 会话未建立，尝试登录")
            self.login()
            me = self.ensure_admin_session()
        if not me:
            raise RuntimeError("注册/验证完成但 admin 会话无效")
        self.log.info("注册完成，workspace={}".format((me.get("workspace") or {}).get("uuid")))
        return me

    # ---------- 登录 ----------
    def login(self) -> Dict[str, Any]:
        email = self.account.email
        self.log.info("登录已有账号 {}".format(email))
        baseline = self.mailbox.baseline()
        st = self.enter_email(email)
        if st == "already":
            me = self.ensure_admin_session()
            if me:
                return me
            raise RuntimeError("页面已登录但 admin 会话不可用")
        if st != "ok":
            raise RuntimeError("登录时没有出现密码框: " + body_text(self.page)[:300])
        if self.has_name_fields():
            raise RuntimeError("该邮箱未注册（出现注册表单）")
        self.fill_password(self.password)
        self.submit_password()
        self.page.wait_for_timeout(2000)
        state = wait_for_verification(self.page, timeout=60)
        if state == "code":
            # 新设备登录可能要求邮箱验证码；baseline 已在登录前取好
            code = self.mailbox.wait_for_code(baseline, timeout=300, interval=5)
            if not code:
                raise RuntimeError("登录验证码未收到")
            type_code(self.page, code, self.log)
        me = self.ensure_admin_session()
        if not me:
            raise RuntimeError("登录后 admin 会话无效: " + body_text(self.page)[:300])
        return me

    def ensure_logged_in(self) -> Dict[str, Any]:
        me = self.ensure_admin_session()
        if me:
            return me
        return self.login()

    # ---------- 兑换 + 绑卡 ----------
    def _click_code_card(self) -> None:
        code = self.redeem_code
        try:
            loc = self.page.get_by_role("button", name=re.compile(re.escape(code), re.I))
            for i in range(loc.count()):
                el = loc.nth(i)
                if el.is_visible():
                    el.click(timeout=8000)
                    self.page.wait_for_timeout(3000)
                    return
        except Exception:
            pass
        # 有些版本直接给输入框
        try:
            inputs = self.page.locator("input:visible")
            if inputs.count():
                inp = inputs.first
                if not inp.input_value():
                    inp.fill(code)
                    self.page.wait_for_timeout(400)
        except Exception:
            pass

    def _preview(self) -> None:
        try:
            inputs = self.page.locator("input:visible")
            if inputs.count():
                inp = inputs.first
                if not inp.input_value():
                    inp.fill(self.redeem_code)
                    self.page.wait_for_timeout(400)
        except Exception:
            pass
        click_visible_button(self.page, [
            r"Belohnung anzeigen", r"Preview reward", r"Show reward",
            r"Vorschau", r"Reward anzeigen",
        ])
        self.page.wait_for_timeout(4000)

    def _continue(self) -> None:
        click_visible_button(self.page, [r"^Weiter$", r"^Continue$", r"^Next$"])
        self.page.wait_for_timeout(5000)

    def _fill_billing(self) -> None:
        if not self.page.locator("input[name='legal_name']").count():
            return
        if self.billing.get("line1"):
            addr = {
                "line1": self.billing.get("line1", ""),
                "city": self.billing.get("city", ""),
                "zip": self.billing.get("zip", ""),
                "state": self.billing.get("state", ""),
            }
            name = self.billing.get("name") or "{} {}".format(*derive_names(self.account.email))
        else:
            addr = BILLING_ADDRESSES.get(self.country) or BILLING_ADDRESSES["DE"]
            name = "{} {}".format(*derive_names(self.account.email))
        values = {
            "legal_name": name,
            "email": self.account.email,
            "address_line1": addr["line1"],
            "city": addr["city"],
            "zipcode": addr["zip"],
        }
        if addr.get("state") and self.page.locator("input[name='state']").count():
            values["state"] = addr["state"]
        for key, val in values.items():
            sel = "input[name='{}']".format(key)
            if self.page.locator(sel).count():
                loc = self.page.locator(sel).first
                try:
                    loc.fill("")
                    loc.type(val, delay=random.randint(25, 60))
                    self.page.wait_for_timeout(random.randint(120, 300))
                except Exception as exc:
                    self.log.warn("填写 {} 失败: {}".format(key, exc))
        # 个人/公司：保留页面默认值（实测默认 company 也能正常兑换）。
        # 不点 Privatperson，避免个别版本点击后触发表单重渲染。
        self.log.info("账单信息已填写（{}）".format(self.country))
        self._continue()

    def _fill_stripe_card(self, card: Card) -> None:
        frame_sel = "iframe[src*='elements-inner-accessory-target']"
        self.page.wait_for_selector(frame_sel, timeout=60000)
        fr = self.page.frame_locator(frame_sel)
        fr.locator("input[autocomplete='cc-number']").wait_for(timeout=45000)

        # 账单国家（Stripe 必填）
        sel = fr.locator("select[autocomplete='billing country']")
        if sel.count():
            try:
                sel.select_option(value=self.billing_country)
            except Exception:
                try:
                    sel.select_option(label=re.compile(
                        r"Germany|Deutschland|France|Spain|Italy|Netherlands", re.I))
                except Exception as exc:
                    self.log.warn("Stripe 国家选择失败: {}".format(exc))
        # Link 的姓名/邮箱（可选，填了更自然）
        try:
            nm = fr.locator("input[autocomplete='billing name']")
            if nm.count():
                nm.first.fill(self.billing.get("name") or "{} {}".format(*derive_names(self.account.email)))
            em = fr.locator("input[autocomplete='billing email']")
            if em.count():
                em.first.fill(self.account.email)
            pc = fr.locator("input[autocomplete='postal-code']")
            if pc.count() and self.billing.get("zip"):
                pc.first.fill(self.billing.get("zip"))
        except Exception:
            pass

        num = fr.locator("input[autocomplete='cc-number']").first
        num.click(); num.fill(""); num.type(card.number, delay=random.randint(45, 80))
        exp = fr.locator("input[autocomplete='cc-exp']").first
        exp.click(); exp.fill(""); exp.type(card.expiry, delay=random.randint(60, 100))
        cvc = fr.locator("input[autocomplete='cc-csc']").first
        cvc.click(); cvc.fill(""); cvc.type(card.cvv, delay=random.randint(60, 110))
        self.page.wait_for_timeout(1500)

        vals = [num.input_value(), exp.input_value(), cvc.input_value()]
        self.log.info("Stripe 卡字段: number={} expiry={} cvc=***".format(
            vals[0][:4] + "****" + vals[0][-4:] if len(vals[0]) > 8 else "?",
            vals[1]))
        for el, label in ((num, "number"), (exp, "expiry"), (cvc, "cvc")):
            if (el.get_attribute("aria-invalid") or "").lower() == "true":
                raise RuntimeError("Stripe {} 字段校验失败".format(label))

        self.card_submitted = True
        submitted = click_visible_button(self.page, [r"^Absenden$", r"^Submit$", r"^Pay$"], timeout=15000)
        if not submitted:
            # 兜底：找可见的 submit 按钮
            try:
                for i in range(self.page.locator("button").count()):
                    el = self.page.locator("button").nth(i)
                    if el.is_visible() and (el.get_attribute("type") or "") == "submit":
                        el.click(timeout=8000)
                        submitted = True
                        break
            except Exception:
                pass
        if not submitted:
            raise RuntimeError("没有找到提交按钮（Absenden/Submit）")
        self.log.info("已提交 Stripe 卡信息，等待结果...")
        self._wait_setup_result()
        self._after_setup()

    def _wait_setup_result(self) -> None:
        deadline = time.time() + 120
        while time.time() < deadline:
            url = self.page.url
            b = lower_body(self.page)
            if "redirect_status=succeeded" in url:
                self.log.info("Stripe setup_intent 成功")
                return
            if any(x in b for x in ("abo aktivieren", "activate subscription",
                                    "ich akzeptiere die mistral", "i accept the mistral")):
                self.log.info("已进入订阅激活步骤")
                return
            if any(x in b for x in ("declined", "abgelehnt", "card was declined",
                                    "karte wurde abgelehnt", "zahlung fehlgeschlagen",
                                    "payment failed", "incorrect cvc", "cvc ist falsch")):
                raise RuntimeError("Stripe 拒绝卡: " + b[-500:])
            if self.page.locator("iframe[src*='hooks.stripe.com']").count():
                raise RuntimeError("需要 3DS 验证，脚本无法自动完成（请人工处理）")
            time.sleep(3)
        raise RuntimeError("Stripe 提交后 120s 未返回成功/失败状态")

    def _has_final_ui(self) -> bool:
        try:
            if self.page.locator("input[type=checkbox]").count():
                return True
            return self.page.get_by_role(
                "button", name=re.compile(r"Abo aktivieren|Activate subscription", re.I)
            ).count() > 0
        except Exception:
            return False

    def _click_submit_button(self) -> bool:
        return click_visible_button(self.page, [r"^Absenden$", r"^Submit$", r"^Pay$"], timeout=10000)

    def _after_setup(self) -> None:
        """setup_intent 成功后页面还要加载支付方式，部分版本要再点一次 Absenden。"""
        deadline = time.time() + 75
        while time.time() < deadline:
            b = lower_body(self.page)
            if self._has_final_ui():
                return
            if self._click_submit_button():
                self.log.info("已点击支付方式确认（Absenden）")
                self.page.wait_for_timeout(6000)
                continue
            if any(x in b for x in ("zahlungsmethode erfolgreich", "payment method successfully",
                                    "zahlungsmethode hinzugefügt")):
                self.log.info("支付方式已添加，等待页面进入激活步骤...")
            time.sleep(3)
        # 不在这里抛错；_activate 会给出更明确的错误

    def _activate(self) -> None:
        # 等最终激活区渲染出来（setup_intent 后有几秒的支付方式加载）
        deadline = time.time() + 45
        while time.time() < deadline:
            if self._has_final_ui():
                break
            self._click_submit_button()
            self.page.wait_for_timeout(3000)
        # 勾选条款：隐藏 checkbox，点它关联的最后一个 label
        try:
            cb = self.page.locator("input[type=checkbox]").first
            if cb.count():
                checked = (cb.get_attribute("aria-checked") or "").lower() == "true" or cb.is_checked()
                if not checked:
                    cid = cb.get_attribute("id") or ""
                    if cid:
                        self.page.evaluate("""(id) => {
                            const labels = [...document.querySelectorAll(`label[for="${id}"]`)];
                            const lbl = labels[labels.length - 1];
                            if (lbl) lbl.click();
                        }""", cid)
                        self.page.wait_for_timeout(800)
                        checked = (cb.get_attribute("aria-checked") or "").lower() == "true" or cb.is_checked()
                    if not checked:
                        try:
                            cb.click(force=True, timeout=3000)
                        except Exception:
                            pass
                    self.page.wait_for_timeout(500)
        except Exception as exc:
            self.log.warn("勾选条款失败: {}".format(exc))

        if not click_visible_button(self.page, [
            r"Abo aktivieren", r"Activate subscription", r"Einlösen", r"Redeem",
            r"Aktivieren", r"Jetzt aktivieren", r"Kostenlos aktivieren",
            r"Start free trial", r"Subscribe", r"Abo abschließen",
            r"Jetzt abonnieren", r"Zahlungspflichtig bestellen",
        ], timeout=15000):
            try:
                self.log.info("激活失败页 URL={} title={}".format(
                    self.page.url, self.page.title()))
                btns = self.page.locator("button:visible").all_inner_texts()
                self.log.info("可见按钮: {}".format(" | ".join(x.strip() for x in btns if x.strip())[:1200]))
                self.log.info("页面文本: {}".format(lower_body(self.page)[:1500]))
            except Exception as exc:
                self.log.warn("收集激活失败页面信息失败: {}".format(exc))
            raise RuntimeError("没有找到激活按钮")
        self.log.info("已点击激活订阅，等待生效...")
        deadline = time.time() + 90
        while time.time() < deadline:
            b = lower_body(self.page)
            if any(x in b for x in ("kostenlos", "free until", "abo anzeigen",
                                    "view subscription", "vibe code öffnen")):
                return
            sub = subscription(self.page, "CHAT")
            if sub and sub.get("status") == "A":
                return
            time.sleep(3)
        raise RuntimeError("激活后 90s 未看到成功状态")

    # ---------- Studio / Vibe Key ----------
    def create_studio_key(self, workspace_uuid: str = "", name: str = "") -> Dict[str, Any]:
        """admin.mistral.ai/api/billing/api-keys：创建组织 API Key（Studio Key）。"""
        me = self.ensure_admin_session()
        if not me:
            raise RuntimeError("admin 会话无效，无法创建 Studio Key")
        wsu = workspace_uuid or ((me.get("workspace") or {}).get("uuid") or "")
        if not wsu:
            raise RuntimeError("拿不到 workspace_uuid")
        key_name = name or ("studio-" + time.strftime("%Y%m%d-%H%M%S"))
        body = {
            "name": key_name,
            "workspace_uuid": wsu,
            "primitive_access_scope": "personal_and_shared",
            "product": "Studio",
        }
        res = self.page.evaluate("""async (b) => {
            const r = await fetch('/api/billing/api-keys', {
                method: 'POST', credentials: 'include',
                headers: {'Content-Type': 'application/json'},
                body: JSON.stringify(b),
            });
            return {s: r.status, t: (await r.text()).slice(0, 4000)};
        }""", body)
        if res.get("s") != 200:
            raise RuntimeError("Studio Key 创建失败 {}: {}".format(
                res.get("s"), (res.get("t") or "")[:300]))
        j = json.loads(res.get("t") or "{}")
        key = j.get("key") or ""
        if not key:
            raise RuntimeError("Studio Key 响应里没有 key: " + str(j)[:300])
        self.log.info("Studio Key 已创建 {} name={}".format(mask_key(key), key_name))
        return {
            "studio_key": key,
            "studio_key_id": j.get("key_id", ""),
            "studio_key_name": j.get("name", key_name),
            "studio_key_scope": j.get("primitive_access_scope", ""),
        }

    def create_vibe_key(self) -> Dict[str, Any]:
        """chat.mistral.ai/api/code-trpc/apiKey.generateApiKey / rotateApiKey。"""
        self.page.goto("https://chat.mistral.ai/code/extensions",
                       wait_until="domcontentloaded", timeout=120000)
        self.page.wait_for_timeout(6000)
        # Vibe ToS：未接受时 generate 会 400；先直接调 acceptToS，幂等
        tos = self.page.evaluate("""async () => {
            const r = await fetch('/api/trpc/user.acceptToS?batch=1', {
                method: 'POST', credentials: 'include',
                headers: {'Content-Type': 'application/json', 'x-trpc-source': 'nextjs-react'},
                body: JSON.stringify({"0": {json: {newsletter: false}}}),
            });
            return {s: r.status, t: (await r.text()).slice(0, 500)};
        }""")
        self.log.debug("Vibe acceptToS: {} {}".format(tos.get("s"), (tos.get("t") or "")[:120]))

        def _call(proc: str) -> Dict[str, Any]:
            return self.page.evaluate("""async (proc) => {
                const body = JSON.stringify({"0": {json: null, meta: {values: ["undefined"], v: 1}}});
                const r = await fetch('/api/code-trpc/' + proc + '?batch=1', {
                    method: 'POST', credentials: 'include',
                    headers: {'Content-Type': 'application/json', 'trpc-accept': 'application/jsonl'},
                    body,
                });
                return {s: r.status, t: (await r.text()).slice(0, 8000)};
            }""", proc)

        res = _call("apiKey.generateApiKey")
        key = _deep_find(_parse_jsonl(res.get("t") or ""), "vibeApiKey")
        if not key:
            # 已有 key 时 generate 可能 400，改用 rotate 拿明文
            res2 = _call("apiKey.rotateApiKey")
            key = _deep_find(_parse_jsonl(res2.get("t") or ""), "vibeApiKey")
            key_id = _deep_find(_parse_jsonl(res2.get("t") or ""), "vibeApiKeyId")
            if not key:
                raise RuntimeError("Vibe Key 生成失败 generate={} rotate={}".format(
                    str(res)[:300], str(res2)[:300]))
            self.log.info("Vibe Key 已轮换 {}".format(mask_key(key)))
            return {"vibe_key": key, "vibe_key_id": key_id or ""}

        key_id = _deep_find(_parse_jsonl(res.get("t") or ""), "vibeApiKeyId")
        self.log.info("Vibe Key 已创建 {}".format(mask_key(key)))
        return {"vibe_key": key, "vibe_key_id": key_id or ""}

    def ensure_keys(self, need_studio: bool = True, need_vibe: bool = True) -> Dict[str, Any]:
        """生成两把 key；单个失败不回滚另一把，返回 keys_error 供调用方落库/重试。"""
        me = self.ensure_admin_session()
        if not me:
            raise RuntimeError("admin 会话无效，无法生成 key")
        wsu = (me.get("workspace") or {}).get("uuid", "")
        out: Dict[str, Any] = {}
        errors: List[str] = []
        if need_studio:
            try:
                out.update(self.create_studio_key(wsu))
            except Exception as exc:
                errors.append("studio: {}".format(str(exc)[:200]))
        if need_vibe:
            try:
                out.update(self.create_vibe_key())
            except Exception as exc:
                errors.append("vibe: {}".format(str(exc)[:200]))
        if errors:
            out["keys_error"] = " | ".join(errors)
        return out

    def redeem_and_bind(self, card: Optional[Card]) -> Dict[str, Any]:
        self.page.goto(REDEEM_URL + "?redeem_code=" + urllib.parse.quote(self.redeem_code),
                       wait_until="domcontentloaded", timeout=90000)
        self.page.wait_for_timeout(6000)
        b = lower_body(self.page)
        if any(x in b for x in ("not available in your country", "nicht in ihrem land",
                                "no disponible en su país", "non disponibile nel tuo paese")):
            return {"ok": False, "status": "ineligible", "reason": "coupon not available in this country"}

        if self.page.get_by_role("button", name=re.compile(re.escape(self.redeem_code), re.I)).count():
            self._click_code_card()
        self._preview()
        b = lower_body(self.page)
        if any(x in b for x in ("not available in your country", "nicht in ihrem land")):
            return {"ok": False, "status": "ineligible", "reason": "coupon not available in this country"}

        # 这个账号是否已经有支付方式？有的话绝不重复填卡（避免重复绑卡/消耗卡次数）。
        try:
            info0 = billing_info(self.page)
            pms0 = payment_methods(self.page)
            self.already_has_card = bool(info0.get("is_payment_setup") or pms0)
            if self.already_has_card:
                self.log.info("账号已有支付方式：{}".format(
                    ", ".join("{} ****{}".format(p.get("brand"), p.get("last4")) for p in pms0)
                    or "is_payment_setup=true"))
        except Exception:
            pass

        # 依次推进：资格页 -> 账单页 -> 支付页 -> 最终激活页（已有支付方式会直接到最终页）。
        # 注意每一步都要重新判断，不能假设只有一层。
        for _ in range(8):
            if self.page.locator("input[name='legal_name']").count():
                self._fill_billing()
                continue
            if self.page.locator("iframe[src*='elements-inner-accessory-target']").count():
                if self.already_has_card:
                    if self._click_submit_button():
                        self.log.info("复用已保存的支付方式，点击 Absenden")
                        self.page.wait_for_timeout(6000)
                        continue
                    self.page.wait_for_timeout(3000)
                    continue
                if card is None:
                    raise RuntimeError("需要填卡但未提供卡")
                self._fill_stripe_card(card)
                break
            if (self.page.locator("input[type=checkbox]").count()
                    or self.page.get_by_role(
                        "button", name=re.compile(r"Abo aktivieren|Activate subscription", re.I)
                    ).count()):
                break
            if click_visible_button(self.page, [r"^Weiter$", r"^Continue$", r"^Next$"]):
                self.page.wait_for_timeout(5000)
                continue
            # 页面还在加载（Stripe iframe / 激活区），稍后再判断
            self.page.wait_for_timeout(4000)

        self._activate()

        info = billing_info(self.page)
        pms = payment_methods(self.page)
        sub = subscription(self.page, "CHAT")
        # 激活成功后订阅接口可能延迟几秒才返回新数据
        for _ in range(12):
            if sub:
                break
            time.sleep(2)
            sub = subscription(self.page, "CHAT")
        return {
            "ok": True,
            "status": "complete",
            "billing": info,
            "payment_methods": pms,
            "subscription": sub,
            "free_until": (sub or {}).get("free_until"),
        }


def build_actcard_manager(args, logger: Logger):
    """构建 ActCard 卡密激活租约（每张卡默认只绑 1 个账号）。"""
    from cardplatform.actcard import ActCardClient, ActCardConfig, CdkLeaseConfig, CdkLeaseManager

    cfg_path = Path(args.card_config or (BASE_DIR.parents[1] / "cardplatform" / "config.actcard.json")).expanduser()
    if not cfg_path.is_file():
        raise RuntimeError("ActCard 配置文件不存在: {}".format(cfg_path))
    cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
    base = cfg_path.parent
    codes = Path(str(cfg.get("codes_file") or "secrets/actcard_codes.txt")).expanduser()
    if not codes.is_absolute():
        codes = (base / codes).resolve()
    state = Path(str(cfg.get("state_file") or "data/actcard_codes.json")).expanduser()
    if not state.is_absolute():
        state = (base / state).resolve()
    client = ActCardClient(ActCardConfig(
        base_url=str(cfg.get("base_url") or "https://actcard.xyz"),
        timeout=int(cfg.get("timeout") or 70),
        proxy=str(cfg.get("proxy") or ""),
    ), logger)
    lc = CdkLeaseConfig(
        channel_id=str(cfg.get("channel_id") or ""),
        preferred_card_head=str(cfg.get("preferred_card_head") or ""),
        codes_file=str(codes),
        state_file=str(state),
        max_binds=int(cfg.get("max_binds") or 1),
        max_attempts=int(cfg.get("max_attempts") or 3),
        min_remaining_minutes=float(cfg.get("min_remaining_minutes") or 2),
        timeout=int(cfg.get("timeout") or 70),
    )
    logger.info("ActCard 模式: channel_id={} codes={} max_binds={}".format(
        lc.channel_id or "(auto)", lc.codes_file, lc.max_binds))
    return CdkLeaseManager(client, lc, logger)


def card_from_virtual(vc) -> Card:
    """VirtualCard -> Mistral 页面使用的 Card。"""
    month, year = parse_expiry(vc.expiry)
    c = Card(number=digits(vc.number), exp_month=month, exp_year=year, cvv=digits(vc.cvv))
    c.validate()
    return c


def build_lease_manager(args, logger: Logger):
    """按 --card-source 构建卡台租约管理器。"""
    if getattr(args, "card_source", "") == "actcard":
        return build_actcard_manager(args, logger)

    from cardplatform import AmzKeysClient, AmzKeysConfig
    from cardplatform.lease import CardLeaseManager, LeaseConfig

    cfg_path = Path(args.card_config or (BASE_DIR.parents[1] / "cardplatform" / "config.test.json")).expanduser()
    if not cfg_path.is_file():
        raise RuntimeError("卡台配置文件不存在: {}".format(cfg_path))
    cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
    base = cfg_path.parent
    pk = Path(str(cfg.get("private_key_path") or "")).expanduser()
    if not pk.is_absolute():
        pk = (base / pk).resolve()
    ac = AmzKeysConfig(
        base_url=str(cfg.get("base_url") or "https://testapi.amzkeys.com"),
        app_id=str(cfg.get("app_id") or ""),
        app_key=str(cfg.get("app_key") or ""),
        private_key_path=str(pk),
        timeout=int(cfg.get("timeout") or 30),
        proxy=str(cfg.get("proxy") or ""),
        ram_mode=str(cfg.get("ram_mode") or "rsa_private"),
    )
    lc = LeaseConfig(
        card_type=int(args.card_type or cfg.get("card_type") or 467845),
        amount=float(args.card_amount or cfg.get("open_amount") or 10),
        max_binds=int(cfg.get("max_binds") or 3),
        currency=str(cfg.get("currency") or "USD"),
        poll_interval=int(cfg.get("poll_interval") or 15),
        poll_timeout=int(cfg.get("poll_timeout") or 360),
        new_card_fee=float(cfg.get("new_card_fee") or 0.01),
        service_fee_pct=float(cfg.get("service_fee_pct") or 1.0),
        min_account_reserve=float(cfg.get("min_account_reserve") or 0.5),
    )
    logger.info("卡台模式: {} app_id={} card_type={} amount={} max_binds={}".format(
        ac.base_url, ac.app_id, lc.card_type, lc.amount, lc.max_binds))
    return CardLeaseManager(AmzKeysClient(ac, logger), lc, logger)


# ---------------------------------------------------------------------------
# 单账号执行
# ---------------------------------------------------------------------------
class Runner:
    def __init__(self, args, logger: Logger, state: State, ads: AdsPower):
        self.args = args
        self.log = logger
        self.state = state
        self.ads = ads
        self.accounts = load_accounts(Path(args.accounts).expanduser())
        self.proxies = load_proxies(Path(args.proxies).expanduser())
        self.card = load_card(args)
        self.lease_manager = None
        if getattr(args, "card_source", "static") in ("amzkeys", "actcard"):
            self.lease_manager = build_lease_manager(args, logger)
            self.card = None
            atexit.register(self.close_card_manager)
        self.run_dir = BASE_DIR / "runs" / time.strftime("%Y%m%d-%H%M%S")
        self.run_dir.mkdir(parents=True, exist_ok=True)
        self._pre_proxy_choice: Optional[Tuple[Optional[ProxySpec], str]] = None
        self._pre_proxy_tried = False
        self._pw = None

    # ---------- 代理 ----------
    def _gateway_for(self, proxy: ProxySpec, pre: Optional[ProxySpec],
                     pre_scheme: str) -> Socks5Gateway:
        scheme = detect_proxy_scheme(proxy)
        return Socks5Gateway(proxy, scheme, pre=pre, pre_scheme=pre_scheme)

    def _try_chain(self, proxy: ProxySpec, pre: Optional[ProxySpec],
                   pre_scheme: str) -> Tuple[Optional[Socks5Gateway], Dict[str, str]]:
        gw = self._gateway_for(proxy, pre, pre_scheme)
        try:
            gw.start()
            info = probe_exit(gw.url)
            if info.get("ok") == "1":
                return gw, info
            gw.stop()
            return None, info
        except Exception as exc:
            try:
                gw.stop()
            except Exception:
                pass
            return None, {"ok": "0", "error": str(exc)[:120]}

    def choose_pre_proxy(self, proxy: ProxySpec) -> Tuple[Optional[ProxySpec], str]:
        if self._pre_proxy_tried:
            return self._pre_proxy_choice or (None, "http")
        self._pre_proxy_tried = True

        if proxy.local:
            self._pre_proxy_choice = (None, "http")
            return self._pre_proxy_choice

        if self.args.no_chain:
            self._pre_proxy_choice = (None, "http")
            return self._pre_proxy_choice

        forced = (self.args.pre_proxy or "").strip()
        if forced:
            pre = ProxySpec.parse(forced)
            self._pre_proxy_choice = (pre, "socks5" if pre.scheme == "socks5" else "http")
            self.log.info("使用指定第一跳: {}".format(forced))
            return self._pre_proxy_choice

        # 先试直连第二跳
        gw, info = self._try_chain(proxy, None, "http")
        if gw:
            self.log.info("代理直连可用，出口 {} {}".format(info.get("ip"), info.get("country")))
            gw.stop()
            self._pre_proxy_choice = (None, "http")
            return self._pre_proxy_choice

        self.log.info("直连代理不可用（{}），尝试本地第一跳...".format(
            info.get("error") or info.get("raw", "")[:80]))
        for cand in local_pre_proxy_candidates():
            try:
                pre = ProxySpec.parse(cand)
            except Exception:
                continue
            scheme = "socks5" if pre.scheme == "socks5" else "http"
            gw, info = self._try_chain(proxy, pre, scheme)
            if gw:
                self.log.info("第一跳可用: {}（出口 {} {}）".format(cand, info.get("ip"), info.get("country")))
                gw.stop()
                self._pre_proxy_choice = (pre, scheme)
                return self._pre_proxy_choice
            self.log.debug("第一跳不可用: {} ({})".format(cand, info.get("error")))
        raise RuntimeError(
            "代理链不可用。zooproxy 可能拒绝本机 IP；请先启动本地 sing-box，"
            "或用 --pre-proxy socks5h://127.0.0.1:10809 指定第一跳。"
        )

    def pick_proxy_for(self, email: str, used: set) -> ProxySpec:
        row = self.state.account(email)
        if row.get("proxy"):
            try:
                p = ProxySpec.parse(row["proxy"])
                self.log.info("复用账号代理: {}".format(p.label))
                return p
            except Exception:
                pass
        for p in self.proxies:
            if p.raw in used:
                continue
            used.add(p.raw)
            return p
        if not self.proxies:
            raise RuntimeError("proxies.txt 为空")
        return self.proxies[0]

    def open_account_browser(self, email: str, proxy: ProxySpec) -> Tuple[Any, Any, str, Socks5Gateway]:
        pre, pre_scheme = self.choose_pre_proxy(proxy)
        gw = self._gateway_for(proxy, pre, pre_scheme)
        gw.start()
        info = probe_exit(gw.url)
        if info.get("ok") != "1":
            gw.stop()
            raise RuntimeError("代理出口探测失败: {}".format(info))
        country = (info.get("country") or "").upper()
        self.log.info("出口 IP {} 国家 {} colo {}".format(info.get("ip"), country, info.get("colo")))
        if country and country not in OFFER_COUNTRIES:
            self.log.warn("出口国家 {} 可能无法兑换 {}（DE/US/EU 才稳）".format(country, self.redeem_code))

        profile_id = self.state.account(email).get("profile_id") or ""
        name = "mistral-" + safe_name(email.split("@")[0]) + "-" + hashlib.sha256(email.encode()).hexdigest()[:6]
        group_id = self.args.group_id or self.ads.ensure_group(self.args.group_name)

        if not profile_id:
            found = self.ads.find_profile_by_name(name)
            if found:
                profile_id = str(found.get("user_id"))
                self.log.info("复用同名 AdsPower 环境 {}".format(profile_id))
            else:
                profile_id = self.ads.create_profile(
                    name=name, group_id=group_id, proxy_url=gw.url,
                    fingerprint=self.args.fingerprint_config(),
                )
        else:
            self.ads.stop(profile_id)
            self.ads.update_proxy(profile_id, gw.url)
        self.state.update_account(email, profile_id=profile_id, profile_name=name,
                                  proxy=proxy.raw, country=country,
                                  gateway_port=gw.port)

        ws = self.ads.start(profile_id)
        self.log.info("AdsPower 浏览器已启动 debug_ws={}".format(ws[:60] + "..."))

        browser = None
        for attempt in range(3):
            try:
                browser = self._playwright().chromium.connect_over_cdp(ws, timeout=30000)
                break
            except Exception as exc:
                self.log.warn("CDP 连接失败（{}/3）: {}".format(attempt + 1, exc))
                time.sleep(3)
        if browser is None:
            gw.stop()
            raise RuntimeError("无法连接 AdsPower 浏览器 CDP")

        if not browser.contexts:
            browser.close()
            gw.stop()
            raise RuntimeError("AdsPower 浏览器没有默认 context")
        ctx = browser.contexts[0]
        page = None
        for p in ctx.pages:
            if p.url.startswith("http"):
                page = p
                break
        if page is None:
            page = ctx.new_page()
        page.set_default_timeout(30000)
        return browser, page, profile_id, gw

    def _playwright(self):
        if self._pw is None:
            self._pw = sync_playwright().start()
        return self._pw

    def close_browser(self, browser, profile_id: str, gw: Socks5Gateway) -> None:
        try:
            if browser:
                browser.close()
        except Exception:
            pass
        try:
            self.ads.stop(profile_id)
        except Exception:
            pass
        try:
            gw.stop()
        except Exception:
            pass

    # ---------- 账号 ----------
    def process(self, acc: AccountLine, do_bind: bool) -> Dict[str, Any]:
        email = acc.email
        row = self.state.account(email)
        if row.get("status") in ("complete", "ineligible") and not self.args.retry:
            self.log.info("跳过 {}（状态 {}）".format(email, row.get("status")))
            return row
        if row.get("status") == "failed" and not self.args.retry:
            self.log.info("跳过失败账号 {}（加 --retry 重试）".format(email))
            return row

        if do_bind and self.card and not self.lease_manager:
            last4 = self.card.last4
            # 这张卡已经绑在这个账号上、只是激活没完成：允许补激活，不再占用新次数
            same_card_bound = (str(row.get("card_last4") or "") == last4
                               and row.get("status") in ("card_bound", "card_declined",
                                                         "activation_failed"))
            if not same_card_bound and not self.state.card_can_use(last4):
                self.log.warn("卡 ****{} 已用 {} 次，达到上限 {}，跳过绑卡".format(
                    last4, self.state.card_use_count(last4), self.args.max_card_uses))
                do_bind = False

        used_proxies = {str(r.get("proxy") or "") for r in self.state.data.get("accounts", {}).values()
                        if r.get("proxy")}
        proxy = self.pick_proxy_for(email, used_proxies)
        mailbox = MailboxClient(email, acc.mailbox_url, self.log, proxy=self.args.mail_proxy)
        browser = None
        page = None
        gw = None
        profile_id = ""
        card = self.card
        lease = None
        bind_recorded = False
        try:
            self.log.info("=" * 60)
            self.log.info("处理 {}（注册={} 绑卡={}）".format(
                email, "否" if self.args.cmd == "bind" else "是", "是" if do_bind else "否"))
            browser, page, profile_id, gw = self.open_account_browser(email, proxy)
            billing = {}
            if getattr(self.args, "billing_address", ""):
                billing = {
                    "name": self.args.billing_name,
                    "line1": self.args.billing_address,
                    "city": self.args.billing_city,
                    "state": self.args.billing_state,
                    "zip": self.args.billing_zip,
                    "country": self.args.billing_country or "US",
                }
            flow = MistralFlow(page, self.log, self.args.password, self.args.redeem_code,
                               mailbox, acc, country=self.state.account(email).get("country") or self.args.country,
                               billing=billing)

            # 1) 注册 / 登录
            # 已有 profile 的账号先尝试复用会话/登录，避免重复走注册把已登录页面搞乱。
            me = {}
            reuse = bool(row.get("profile_id") or row.get("workspace_uuid")
                         or row.get("status") in ("registered", "verified", "card_bound",
                                                  "complete", "card_declined",
                                                  "activation_failed"))
            if reuse:
                try:
                    me = flow.ensure_logged_in()
                    self.log.info("复用已注册账号，登录成功")
                except Exception as exc:
                    if self.args.cmd == "bind":
                        raise RuntimeError("登录失败（bind 不自动注册）: {}".format(exc))
                    self.log.warn("复用登录失败，转为注册: {}".format(str(exc)[:160]))
            if not me:
                if self.args.cmd == "bind":
                    raise RuntimeError("账号未注册或没有可复用环境；bind 不会自动注册，请先 run/register")
                baseline = mailbox.baseline()
                self.log.info("接码基线 {} 封".format(len(baseline)))
                me = flow.register(baseline)
            self.state.update_account(email, status="verified", password=self.args.password,
                                      workspace_uuid=(me.get("workspace") or {}).get("uuid"),
                                      org_uuid=(me.get("organization") or {}).get("uuid"))

            # 2) 绑卡
            if do_bind:
                if self.lease_manager:
                    lease = self.lease_manager.ensure()
                    card = card_from_virtual(lease.card)
                    ba = getattr(lease.card, "billing_address", None) or {}
                    if ba.get("street") or ba.get("line1"):
                        flow.billing = {
                            "name": ba.get("name", ""),
                            "line1": ba.get("street") or ba.get("line1", ""),
                            "city": ba.get("city", ""),
                            "state": ba.get("state", ""),
                            "zip": ba.get("zip", ""),
                            "country": ba.get("country", "US"),
                        }
                        flow.billing_country = (flow.billing.get("country") or "US").upper()
                        self.log.info("使用卡台返回的账单地址: {} {} {} {}".format(
                            flow.billing.get("line1"), flow.billing.get("city"),
                            flow.billing.get("state"), flow.billing.get("zip")))
                    self.log.info("使用虚拟卡 {} 有效期 {}（已绑 {}/{}）".format(
                        card.last4, card.expiry, lease.binds, self.lease_manager.cfg.max_binds))
                if not card:
                    raise RuntimeError("未加载到卡（静态 cards.txt 或卡台虚拟卡）")
                self.log.info("开始兑换 {} 并绑卡 ****{}".format(
                    self.args.redeem_code, card.last4))
                self.page_screenshot(page, email, "before_redeem")
                res = flow.redeem_and_bind(card)
                self.page_screenshot(page, email, "after_redeem")
                if not res.get("ok"):
                    self.state.update_account(email, status=res.get("status", "ineligible"),
                                              error=res.get("reason", ""))
                    self.log.warn("绑卡未完成: {}".format(res))
                    return self.state.account(email)

                pms = res.get("payment_methods") or []
                attached = any(str(pm.get("last4")) == card.last4 for pm in pms)
                free_until = res.get("free_until")
                sub = res.get("subscription") or {}
                self.state.update_account(
                    email, status="complete", card_last4=card.last4,
                    pro_until=free_until, subscription_status=sub.get("status"),
                    plan=sub.get("plan"), payment_methods=pms,
                    error="",
                )
                if attached:
                    self.state.mark_card_use(
                        card.last4, email, "activated",
                        pro_until=free_until, subscription_status=sub.get("status"),
                    )
                else:
                    self.log.warn("billing.listPaymentMethods 未看到 ****{}，但激活页已成功".format(
                        card.last4))
                    self.state.mark_card_use(card.last4, email, "activated_unverified",
                                             pro_until=free_until)
                self.log.info("绑卡成功：卡 ****{}，Pro 到 {}".format(card.last4, free_until))

                # 虚拟卡：一次成功绑定计一次；第 3 次后自动销卡退余额
                if lease and not bind_recorded:
                    bind_recorded = True
                    try:
                        self.lease_manager.record_bind()
                    except Exception as exc:
                        self.log.warn("虚拟卡计数/销卡失败，请人工核对: {}".format(exc))

                # 3) 生成并导出 Studio / Vibe Key
                missing_studio = not self.state.account(email).get("studio_key")
                missing_vibe = not self.state.account(email).get("vibe_key")
                if missing_studio or missing_vibe:
                    try:
                        keys = flow.ensure_keys(need_studio=missing_studio,
                                                need_vibe=missing_vibe)
                        err = keys.pop("keys_error", "")
                        self.state.update_account(email, keys_created_at=now_iso(), **keys)
                        if err:
                            self.log.warn("部分 Key 生成失败（可稍后用 keys 重试）: {}".format(err))
                            self.state.update_account(email, keys_error=err)
                        self._export_keys()
                    except Exception as exc:
                        self.log.warn("Key 生成失败（可稍后用 keys 命令重试）: {}".format(str(exc)[:300]))
                        self.state.update_account(email, keys_error=str(exc)[:500])
            else:
                self.state.update_account(email, status="verified")

            return self.state.account(email)
        except Exception as exc:
            self.log.error("{} 失败: {}".format(email, exc))
            self.log.debug(traceback.format_exc())
            try:
                if browser:
                    for pg in browser.contexts[0].pages:
                        if pg.url.startswith("http"):
                            self.page_screenshot(pg, email, "failed")
                            break
            except Exception:
                pass
            # 关键保护：卡已经提交过，即使后续激活失败，也要把这张卡占用一次，
            # 否则重跑新账号时可能把同一张卡绑到第 4 个账号。
            attached = None
            try:
                if page and card:
                    pms = payment_methods(page)
                    attached = any(str(pm.get("last4")) == card.last4 for pm in pms)
            except Exception:
                attached = None
            flow_obj = locals().get("flow")
            submitted = bool(card and flow_obj is not None
                             and getattr(flow_obj, "card_submitted", False))
            if submitted and attached is not False:
                self.state.mark_card_use(card.last4, email, "payment_method_added")
                self.state.update_account(
                    email, status="card_bound", card_last4=card.last4,
                    error="payment method submitted; activation pending: {}".format(str(exc)[:300]),
                )
                self.log.warn("卡 ****{} 已提交，按已占用计数（可在 --retry 后继续激活）".format(
                    card.last4))
                if lease and not bind_recorded:
                    bind_recorded = True
                    try:
                        self.lease_manager.record_bind()
                    except Exception as card_exc:
                        self.log.warn("虚拟卡计数/销卡失败，请人工核对: {}".format(card_exc))
            else:
                self.state.update_account(email, status="failed", error=str(exc)[:500])
            return self.state.account(email)
        finally:
            self.close_browser(browser, profile_id, gw) if browser or gw else None

    def close_card_manager(self) -> None:
        if not self.lease_manager:
            return
        try:
            res = self.lease_manager.close()
            if res:
                self.log.info("卡台收尾: {}".format(res))
        except Exception as exc:
            self.log.error("销卡失败，请人工核对卡台: {}".format(exc))

    def _export_keys(self) -> None:
        export_keys(self.state, Path(self.args.keys), Path(self.args.keys_csv),
                    Path(self.args.keys_dir), self.log)

    def process_keys(self, acc: AccountLine) -> Dict[str, Any]:
        """只补 Studio / Vibe Key，不碰注册和绑卡。"""
        email = acc.email
        row = self.state.account(email)
        if row.get("status") not in ("complete", "card_bound"):
            self.log.info("跳过 {}（状态 {}，keys 只处理已激活账号）".format(
                email, row.get("status") or "未处理"))
            return row
        need_studio = not row.get("studio_key")
        need_vibe = not row.get("vibe_key")
        if not need_studio and not need_vibe:
            self.log.info("跳过 {}（Studio/Vibe key 都已存在）".format(email))
            return row

        used_proxies = {str(r.get("proxy") or "") for r in self.state.data.get("accounts", {}).values()
                        if r.get("proxy")}
        proxy = self.pick_proxy_for(email, used_proxies)
        browser = None
        page = None
        gw = None
        profile_id = ""
        try:
            self.log.info("=" * 60)
            self.log.info("生成 Key {}（Studio={} Vibe={}）".format(
                email, "是" if need_studio else "否", "是" if need_vibe else "否"))
            browser, page, profile_id, gw = self.open_account_browser(email, proxy)
            billing = {}
            if getattr(self.args, "billing_address", ""):
                billing = {
                    "name": self.args.billing_name,
                    "line1": self.args.billing_address,
                    "city": self.args.billing_city,
                    "state": self.args.billing_state,
                    "zip": self.args.billing_zip,
                    "country": self.args.billing_country or "US",
                }
            flow = MistralFlow(page, self.log, self.args.password, self.args.redeem_code,
                               MailboxClient(email, acc.mailbox_url, self.log,
                                             proxy=self.args.mail_proxy),
                               acc, country=row.get("country") or self.args.country,
                               billing=billing)
            me = flow.ensure_logged_in()
            self.state.update_account(
                email,
                workspace_uuid=(me.get("workspace") or {}).get("uuid", ""),
                org_uuid=(me.get("organization") or {}).get("uuid", ""),
            )
            keys = flow.ensure_keys(need_studio=need_studio, need_vibe=need_vibe)
            err = keys.pop("keys_error", "")
            self.state.update_account(email, keys_created_at=now_iso(), keys_error=err, **keys)
            self._export_keys()
            if err:
                self.log.warn("部分 Key 生成失败: {}".format(err))
            self.log.info("Key 完成：studio={} vibe={}".format(
                mask_key(self.state.account(email).get("studio_key")),
                mask_key(self.state.account(email).get("vibe_key"))))
            return self.state.account(email)
        except Exception as exc:
            self.log.error("{} Key 失败: {}".format(email, exc))
            self.log.debug(traceback.format_exc())
            try:
                if page:
                    self.page_screenshot(page, email, "keys_failed")
            except Exception:
                pass
            self.state.update_account(email, keys_error=str(exc)[:500])
            return self.state.account(email)
        finally:
            if browser or gw:
                self.close_browser(browser, profile_id, gw)

    def page_screenshot(self, page, email: str, tag: str) -> None:
        try:
            name = "{}-{}.png".format(safe_name(email), tag)
            page.screenshot(path=str(self.run_dir / name), full_page=True)
        except Exception:
            pass


# ---------------------------------------------------------------------------
# 输入文件
# ---------------------------------------------------------------------------
def load_accounts(path: Path) -> List[AccountLine]:
    out: List[AccountLine] = []
    if not path.exists():
        raise SystemExit("账号文件不存在: {}".format(path))
    for no, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        if "----" not in line:
            continue
        email, _, url = line.partition("----")
        email, url = email.strip(), url.strip()
        if "@" in email and url:
            out.append(AccountLine(email=email, mailbox_url=url, line_no=no))
    return out


def load_proxies(path: Path) -> List[ProxySpec]:
    if not path.exists():
        raise SystemExit("代理文件不存在: {}".format(path))
    out: List[ProxySpec] = []
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        try:
            out.append(ProxySpec.parse(line))
        except Exception as exc:
            print("跳过无效代理: {} ({})".format(line[:40], exc))
    return out


def _card_from_line(line: str) -> Optional[Card]:
    parts = [p.strip() for p in line.strip().split("----")]
    if len(parts) == 3:
        num, exp, cvv = parts
    elif len(parts) == 2:
        num, exp = parts
        cvv = ""
    else:
        return None
    number = digits(num)
    try:
        month, year = parse_expiry(exp)
    except Exception:
        return None
    c = Card(number=number, exp_month=month, exp_year=year, cvv=digits(cvv))
    try:
        c.validate()
    except Exception:
        # cvv 可能来自独立文件；先保留，后面合并
        if not (13 <= len(c.number) <= 19 and luhn_ok(c.number)):
            return None
    return c


def load_card(args) -> Optional[Card]:
    # 1) cards.txt 完整三字段
    p = Path(args.cards).expanduser()
    if p.exists():
        for line in p.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            c = _card_from_line(line)
            if c is None:
                continue
            if not c.cvv:
                # 从 cvv.txt 补
                cp = Path(args.cvv).expanduser()
                if cp.exists():
                    for l in cp.read_text(encoding="utf-8").splitlines():
                        l = l.strip()
                        if l and not l.startswith("#"):
                            c.cvv = digits(l)
                            break
            try:
                c.validate()
                return c
            except Exception as exc:
                print("跳过无效卡 {}: {}".format(c.masked(), exc))
    # 2) 命令行 / card.txt + cvv.txt
    num = args.card_number or ""
    exp = args.card_expiry or ""
    cp = Path(args.cards).expanduser()
    if not num and cp.exists():
        for line in cp.read_text(encoding="utf-8").splitlines():
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            parts = [x.strip() for x in line.split("----")]
            if len(parts) >= 2:
                num, exp = parts[0], parts[1]
                break
    if num and exp:
        cvv = args.cvv_value or ""
        if not cvv:
            vp = Path(args.cvv).expanduser()
            if vp.exists():
                for l in vp.read_text(encoding="utf-8").splitlines():
                    l = l.strip()
                    if l and not l.startswith("#"):
                        cvv = digits(l)
                        break
        try:
            month, year = parse_expiry(exp)
            c = Card(number=digits(num), exp_month=month, exp_year=year, cvv=digits(cvv))
            c.validate()
            return c
        except Exception as exc:
            print("卡解析失败: {}".format(exc))
    return None


def load_config(path: Path) -> Dict[str, Any]:
    if path.exists():
        try:
            return json.loads(path.read_text(encoding="utf-8"))
        except Exception as exc:
            print("配置文件解析失败: {}".format(exc))
    return {}


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------
def build_parser() -> argparse.ArgumentParser:
    common = argparse.ArgumentParser(add_help=False)
    common.add_argument("--config", default=str(BASE_DIR / "config.json"))
    common.add_argument("--accounts", default=str(BASE_DIR / "accounts.txt"))
    common.add_argument("--proxies", default=str(BASE_DIR / "proxies.txt"))
    common.add_argument("--cards", default=str(BASE_DIR / "cards.txt"))
    common.add_argument("--cvv", default=str(BASE_DIR / "cvv.txt"))
    common.add_argument("--state", default=str(BASE_DIR / "data" / "state.json"))
    common.add_argument("--keys", default=str(BASE_DIR / "data" / "keys.json"))
    common.add_argument("--keys-csv", default=str(BASE_DIR / "data" / "keys.csv"))
    common.add_argument("--keys-dir", default=str(BASE_DIR / "data" / "keys"))
    common.add_argument("--adspower", default="")
    common.add_argument("--api-key", default="")
    common.add_argument("--group-id", default="")
    common.add_argument("--group-name", default="mistral")
    common.add_argument("--pre-proxy", default="")
    common.add_argument("--no-chain", action="store_true")
    common.add_argument("--password", default=DEFAULT_PASSWORD)
    common.add_argument("--redeem-code", default=DEFAULT_REDEEM_CODE)
    common.add_argument("--max-card-uses", type=int, default=DEFAULT_MAX_CARD_USES)
    common.add_argument("--limit", type=int, default=1)
    common.add_argument("--only", default="")
    common.add_argument("--retry", action="store_true")
    common.add_argument("--debug", action="store_true")
    common.add_argument("--dry-run", action="store_true")
    common.add_argument("--mail-proxy", default="")
    common.add_argument("--country", default="")
    common.add_argument("--card-number", default="")
    common.add_argument("--card-expiry", default="")
    common.add_argument("--cvv-value", default="")
    common.add_argument("--billing-name", default="")
    common.add_argument("--billing-address", default="")
    common.add_argument("--billing-city", default="")
    common.add_argument("--billing-state", default="")
    common.add_argument("--billing-zip", default="")
    common.add_argument("--billing-country", default="")
    common.add_argument("--card-source", choices=["static", "amzkeys", "actcard"], default="static",
                        help="static=cards.txt；amzkeys=余额开卡；actcard=卡密激活")
    common.add_argument("--card-config", default="",
                        help="卡台配置；amzkeys 默认 config.test.json，actcard 默认 config.actcard.json")
    common.add_argument("--card-amount", type=float, default=0.0,
                        help="覆盖卡台配置里的开卡金额 USD")
    common.add_argument("--card-type", type=int, default=0,
                        help="覆盖卡台配置里的 card_type")
    common.add_argument("--ua", default=DESKTOP_UA)

    p = argparse.ArgumentParser(description="Mistral 注册 + MISTRALVIBE 绑卡（AdsPower）")
    sub = p.add_subparsers(dest="cmd", required=True)
    for name, help_text in (
        ("doctor", "检查 AdsPower/文件/代理/接码"),
        ("register", "只注册"),
        ("bind", "只绑卡"),
        ("run", "注册 + 绑卡"),
        ("keys", "生成并导出 Studio / Vibe Key"),
        ("status", "查看状态"),
    ):
        sp = sub.add_parser(name, parents=[common], help=help_text)
        if name in ("register", "bind", "run"):
            sp.add_argument("--bind-limit", type=int, default=DEFAULT_MAX_CARD_USES)
        if name == "doctor":
            sp.add_argument("--check-proxy", action="store_true")
            sp.add_argument("--check-mail", action="store_true")
            sp.add_argument("--check-all-proxies", action="store_true")
    return p


def apply_config(args, cfg: Dict[str, Any]) -> None:
    if not args.adspower:
        args.adspower = cfg.get("adspower_base") or DEFAULT_ADSPOWER
    if not args.api_key:
        args.api_key = os.environ.get("ADSPOWER_API_KEY") or cfg.get("adspower_api_key") or ""
    if not args.group_id:
        args.group_id = str(cfg.get("group_id") or "")
    if not args.pre_proxy:
        args.pre_proxy = cfg.get("pre_proxy") or ""
    if args.max_card_uses == DEFAULT_MAX_CARD_USES and cfg.get("max_card_uses"):
        args.max_card_uses = int(cfg["max_card_uses"])
    if not args.password:
        args.password = os.environ.get("MISTRAL_PASSWORD") or cfg.get("password") or ""
    if not args.mail_proxy:
        args.mail_proxy = cfg.get("mail_proxy") or ""
    if args.ua == DESKTOP_UA and cfg.get("ua"):
        args.ua = cfg["ua"]
    args.fingerprint_config = lambda: {
        "automatic_timezone": "1",
        "language": ["en-US", "en"],
        "ua": args.ua,
        "screen_resolution": "1920_1080",
        "hardware_concurrency": "4",
        "device_memory": "8",
    }


def filter_accounts(accounts: List[AccountLine], only: str) -> List[AccountLine]:
    if not only:
        return accounts
    keys = [x.strip().lower() for x in only.split(",") if x.strip()]
    return [a for a in accounts if any(k in a.email.lower() for k in keys)]


def cmd_doctor(args, logger: Logger) -> int:
    ads = AdsPower(args.adspower, args.api_key, logger)
    ok = True
    try:
        st = ads.status()
        logger.info("AdsPower: OK {}".format(st))
    except Exception as exc:
        logger.error("AdsPower 不可用: {}".format(exc))
        logger.error("请先启动 AdsPower 客户端，并确认本地 API 端口 50325。")
        ok = False

    if ok:
        try:
            groups = ads.groups()
            logger.info("分组: {}".format(", ".join(
                "{}={}".format(g.get("group_name"), g.get("group_id")) for g in groups) or "(空)"))
            profiles = ads.list_profiles()
            logger.info("环境数量: {}".format(len(profiles)))
        except Exception as exc:
            logger.warn("读取环境失败: {}".format(exc))

    try:
        accounts = load_accounts(Path(args.accounts))
        proxies = load_proxies(Path(args.proxies))
        logger.info("账号: {} 个；代理: {} 条".format(len(accounts), len(proxies)))
    except SystemExit as exc:
        logger.error(str(exc))
        accounts, proxies = [], []
        ok = False

    card = load_card(args)
    if card:
        logger.info("卡: {} 有效期 {} cvv=***".format(card.masked(), card.expiry))
    else:
        logger.warn("未加载到有效卡（cards.txt 或 --card-number/--card-expiry + cvv.txt）")

    state = State(Path(args.state), logger, args.max_card_uses)
    for a in accounts[:5]:
        row = state.account(a.email)
        logger.info("  {} -> {}".format(a.email, row.get("status") or "未处理"))

    if args.check_proxy and proxies:
        runner = Runner(args, logger, state, ads)
        for p in (proxies if args.check_all_proxies else proxies[:1]):
            try:
                pre, scheme = runner.choose_pre_proxy(p)
                gw = runner._gateway_for(p, pre, scheme)
                gw.start()
                info = probe_exit(gw.url)
                gw.stop()
                logger.info("代理 {} -> ok={} ip={} country={}".format(
                    p.label, info.get("ok"), info.get("ip"), info.get("country")))
            except Exception as exc:
                logger.error("代理 {} 失败: {}".format(p.label, exc))
                ok = False

    if args.check_mail and accounts:
        mb = MailboxClient(accounts[0].email, accounts[0].mailbox_url, logger, proxy=args.mail_proxy)
        emails = mb.emails()
        logger.info("接码 {}: {} 封邮件".format(accounts[0].email, len(emails)))
        if not emails:
            logger.error("接码接口没有返回邮件，检查 token/链接")
            ok = False

    logger.info("体检结果: {}".format("通过" if ok else "有失败项"))
    return 0 if ok else 1


def cmd_keys(args, logger: Logger) -> int:
    ads = AdsPower(args.adspower, args.api_key, logger)
    state = State(Path(args.state), logger, args.max_card_uses)
    runner = Runner(args, logger, state, ads)
    accounts = filter_accounts(runner.accounts, args.only)
    done = 0
    for acc in accounts:
        row = state.account(acc.email)
        if row.get("status") not in ("complete", "card_bound"):
            logger.info("跳过 {}（状态 {}）".format(acc.email, row.get("status") or "未处理"))
            continue
        if row.get("studio_key") and row.get("vibe_key"):
            logger.info("跳过 {}（两把 key 已存在）".format(acc.email))
            continue
        if done >= args.limit:
            break
        runner.process_keys(acc)
        done += 1
    runner._export_keys()
    runner.close_card_manager()
    logger.info("Key 处理完成 {} 个".format(done))
    return 0


def cmd_status(args, logger: Logger) -> int:
    state = State(Path(args.state), logger, args.max_card_uses)
    rows = state.data.get("accounts") or {}
    if not rows:
        logger.info("还没有账号状态")
        return 0
    for email, row in rows.items():
        logger.info("{:32s} {:14s} profile={} card={} pro_until={} err={}".format(
            email, str(row.get("status")), row.get("profile_id", "-"),
            row.get("card_last4", "-"), row.get("pro_until", "-"),
            str(row.get("error", ""))[:60]))
        if row.get("studio_key") or row.get("vibe_key"):
            logger.info("    studio={} vibe={}".format(
                mask_key(row.get("studio_key", "")), mask_key(row.get("vibe_key", ""))))
    for last4, row in (state.data.get("cards") or {}).items():
        logger.info("卡 ****{}: {}/{} 次".format(
            last4, len(row.get("uses") or {}), row.get("max_uses", args.max_card_uses)))
    return 0


def main(argv: Optional[List[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    cfg = load_config(Path(args.config).expanduser())
    apply_config(args, cfg)

    log_dir = BASE_DIR / "runs"
    log_dir.mkdir(parents=True, exist_ok=True)
    logger = Logger(log_dir / "mistral_adspower.log", debug=args.debug)
    logger.info("命令={} AdsPower={}".format(args.cmd, args.adspower))

    if args.cmd in ("register", "bind", "run", "keys") and not args.password:
        logger.error("未设置统一密码：请在 config.json 填 password，或用 --password 传入")
        return 2

    if args.cmd == "doctor":
        return cmd_doctor(args, logger)
    if args.cmd == "status":
        return cmd_status(args, logger)
    if args.cmd == "keys":
        return cmd_keys(args, logger)

    ads = AdsPower(args.adspower, args.api_key, logger)
    state = State(Path(args.state), logger, args.max_card_uses)
    runner = Runner(args, logger, state, ads)
    accounts = filter_accounts(runner.accounts, args.only)

    if args.dry_run:
        logger.info("dry-run: 账号 {} 个，代理 {} 条，卡 {}".format(
            len(accounts), len(runner.proxies),
            runner.card.masked() if runner.card else "无"))
        for a in accounts:
            logger.info("  {} -> {}".format(a.email, state.account(a.email).get("status") or "未处理"))
        return 0

    if not accounts:
        logger.error("没有匹配账号")
        return 1

    done = 0
    bind_done = 0
    for acc in accounts:
        if done >= args.limit:
            break
        row = state.account(acc.email)
        do_bind = False
        if args.cmd in ("bind", "run"):
            if bind_done >= args.bind_limit:
                logger.info("绑卡数量达到 --bind-limit={}，后续只注册".format(args.bind_limit))
            elif args.cmd == "bind":
                do_bind = True
            elif args.cmd == "run":
                # run 对新账号/已注册未绑卡账号都要绑；已完成/明确不可兑换的跳过
                do_bind = row.get("status") not in ("complete", "ineligible")
        if args.cmd == "register":
            do_bind = False
        if args.cmd == "bind" and not do_bind:
            continue
        if args.cmd == "bind" and not (row.get("profile_id") or row.get("status")):
            logger.info("跳过未注册账号 {}（bind 不自动注册）".format(acc.email))
            continue
        if args.cmd == "bind" and row.get("status") in ("complete",) and not args.retry:
            logger.info("跳过已完成账号 {}".format(acc.email))
            continue
        result = runner.process(acc, do_bind=do_bind)
        if result.get("status") in ("verified", "complete"):
            done += 1
        if do_bind and result.get("status") == "complete":
            bind_done += 1
        logger.info("结果 {} -> {}".format(acc.email, result.get("status")))

    runner.close_card_manager()
    logger.info("完成：处理 {} 个，绑卡成功 {} 个".format(done, bind_done))
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        print("\n中断")
        sys.exit(130)
    except Exception as exc:
        print("FATAL: {}".format(exc))
        traceback.print_exc()
        sys.exit(1)
