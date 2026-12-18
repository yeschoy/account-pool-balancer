#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""RSA2 / AES helpers for the AmzKeys card platform.

The platform signs the sorted non-empty public parameters with
SHA256WithRSA (RSA2) and base64-encodes the signature.  The test/production
merchant private key is supplied by the caller; it is never logged here.
"""
from __future__ import annotations

import base64
import os
import subprocess
from pathlib import Path
from typing import Mapping, Optional


class SigningError(RuntimeError):
    pass


def canonical_string(params: Mapping[str, object]) -> str:
    """key=value&key=value ... sorted by key, excluding sign/empty values.

    Values are used verbatim (no URL encoding), including requestBody JSON.
    """
    items = []
    for key, value in params.items():
        if key == "sign" or value is None:
            continue
        text = str(value)
        if text == "":
            continue
        items.append((key, text))
    items.sort(key=lambda kv: kv[0])
    return "&".join("{}={}".format(k, v) for k, v in items)


class RSA2Signer:
    def __init__(self, private_key_path: str):
        self.path = Path(private_key_path).expanduser()
        if not self.path.is_file():
            raise SigningError("private key not found: {}".format(self.path))

    def _openssl(self, args, data: bytes) -> bytes:
        proc = subprocess.run(
            ["openssl"] + args,
            input=data,
            capture_output=True,
            timeout=30,
        )
        if proc.returncode != 0:
            raise SigningError(
                "openssl {} failed: {}".format(args[0], proc.stderr.decode("utf-8", "replace")[:300])
            )
        return proc.stdout

    def sign_text(self, text: str) -> str:
        """RSA2 / SHA256WithRSA signature, base64."""
        sig = self._openssl(
            ["dgst", "-sha256", "-sign", str(self.path)],
            text.encode("utf-8"),
        )
        return base64.b64encode(sig).decode("ascii")

    def private_encrypt(self, data: bytes) -> bytes:
        """Raw RSA private-key operation with PKCS#1 v1.5 padding.

        Used for the `ram` field (16-byte AES key encrypted with the
        merchant private key; the platform decrypts with the merchant public
        key).  This is *not* a signature: openssl pkeyutl -sign with PKCS#1
        padding performs the raw private transform for a short input.
        """
        return self._openssl(
            ["pkeyutl", "-sign", "-inkey", str(self.path),
             "-pkeyopt", "rsa_padding_mode:pkcs1"],
            data,
        )


# ---------------------------------------------------------------------------
# AES-128-CFB (platform response item)
# ---------------------------------------------------------------------------
AES_IV = b"SADEUT78WE23HGKW"


def random_aes_key() -> str:
    """16 ASCII characters (16-byte AES-128 key)."""
    alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
    # Deterministic length; secrets is used only for the key material.
    import secrets
    return "".join(secrets.choice(alphabet) for _ in range(16))


def aes_decrypt_item(item_b64: str, aes_key: str,
                     iv: bytes = AES_IV) -> bytes:
    """Decrypt the platform `item` field: base64 -> AES-128-CFB."""
    if len(aes_key.encode("utf-8")) != 16:
        raise SigningError("AES key must be exactly 16 bytes")
    raw = base64.b64decode(item_b64)
    proc = subprocess.run(
        ["openssl", "enc", "-aes-128-cfb", "-d", "-nopad",
         "-K", aes_key.encode("utf-8").hex(),
         "-iv", iv.hex()],
        input=raw,
        capture_output=True,
        timeout=30,
    )
    if proc.returncode != 0:
        raise SigningError(
            "openssl aes decrypt failed: {}".format(
                proc.stderr.decode("utf-8", "replace")[:300])
        )
    return proc.stdout


def aes_encrypt_item(plain: bytes, aes_key: str,
                     iv: bytes = AES_IV) -> str:
    """Inverse helper for tests / mock servers."""
    if len(aes_key.encode("utf-8")) != 16:
        raise SigningError("AES key must be exactly 16 bytes")
    proc = subprocess.run(
        ["openssl", "enc", "-aes-128-cfb", "-nopad",
         "-K", aes_key.encode("utf-8").hex(),
         "-iv", iv.hex()],
        input=plain,
        capture_output=True,
        timeout=30,
    )
    if proc.returncode != 0:
        raise SigningError(proc.stderr.decode("utf-8", "replace")[:300])
    return base64.b64encode(proc.stdout).decode("ascii")
