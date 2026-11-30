# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""Tests for the downloader's safety checks. Run: python3 -m unittest test_download"""

import socket
import sys
import types
import unittest
from pathlib import Path
from unittest import mock

# The checks under test need neither library; stub them if absent.
for name in ("requests", "huggingface_hub"):
    try:
        __import__(name)
    except ImportError:
        stub = types.ModuleType(name)
        stub.get = None
        stub.hf_hub_download = stub.snapshot_download = None
        sys.modules[name] = stub

sys.path.insert(0, str(Path(__file__).parent))
import download  # noqa: E402


def resolves_to(addr):
    family = socket.AF_INET6 if ":" in addr else socket.AF_INET
    return lambda host, port: [(family, socket.SOCK_STREAM, 0, "", (addr, 0))]


class CheckURL(unittest.TestCase):
    def test_allowed_public_host(self):
        with mock.patch("socket.getaddrinfo", resolves_to("104.18.0.1")):
            download.check_url("https://civitai.com/api/download/models/1", first_hop=True)
            download.check_url("https://cdn-lfs.huggingface.co/x", first_hop=True)

    def test_rejects_host_not_on_allow_list(self):
        with mock.patch("socket.getaddrinfo", resolves_to("104.18.0.1")):
            for url in ("https://example.com/m.safetensors", "https://civitai.com.evil.example/x",
                        "https://evilcivitai.com/x"):
                with self.assertRaises(ValueError, msg=url):
                    download.check_url(url, first_hop=True)

    def test_rejects_non_public_addresses_on_every_hop(self):
        for addr in ("169.254.169.254", "10.0.0.5", "127.0.0.1", "::1", "fd00::1", "100.64.0.1"):
            with mock.patch("socket.getaddrinfo", resolves_to(addr)):
                for first in (True, False):
                    with self.assertRaises(ValueError, msg=(addr, first)):
                        download.check_url("https://civitai.com/x", first_hop=first)

    def test_rejects_plain_http(self):
        with self.assertRaises(ValueError):
            download.check_url("http://civitai.com/x", first_hop=True)

    def test_wildcard_allows_any_public_host(self):
        with mock.patch.dict("os.environ", {"DOWNLOAD_ALLOWED_HOSTS": "*"}), \
             mock.patch("socket.getaddrinfo", resolves_to("93.184.215.14")):
            download.check_url("https://example.com/m.safetensors", first_hop=True)


class Names(unittest.TestCase):
    def test_safe_filename(self):
        self.assertEqual(download.safe_filename("model.safetensors"), "model.safetensors")
        for bad in ("", ".", "..", "../x", "a/b", "a\\b", ".bashrc", "x\x00y"):
            with self.assertRaises(ValueError, msg=bad):
                download.safe_filename(bad)

    def test_safe_repo_path(self):
        self.assertEqual(download.safe_repo_path("unet/model.safetensors"), "unet/model.safetensors")
        for bad in ("../x", "a/../../x", "/etc/passwd", "a//b"):
            with self.assertRaises(ValueError, msg=bad):
                download.safe_repo_path(bad)

    def test_hf_url_with_traversal_is_rejected(self):
        with self.assertRaises(ValueError):
            download.classify_source("https://huggingface.co/org/repo/resolve/main/../../x")

    def test_safe_dest_folder(self):
        self.assertEqual(download.safe_dest_folder("loras"), "loras")
        for bad in ("../etc", "a/b", "", "Loras"):
            with self.assertRaises(ValueError, msg=bad):
                download.safe_dest_folder(bad)

    def test_content_disposition_keeps_basename(self):
        f = download._filename_from_content_disposition
        self.assertEqual(f('attachment; filename="model.safetensors"'), "model.safetensors")
        self.assertEqual(f('attachment; filename="../../etc/cron.d/x"'), "x")
        self.assertEqual(f('attachment; filename="..\\\\..\\\\x.bin"'), "x.bin")
        self.assertIsNone(f(None))


class FakeResponse:
    def __init__(self, location):
        self.is_redirect = True
        self.headers = {"location": location}

    def close(self):
        pass


class Redirects(unittest.TestCase):
    def test_redirect_to_metadata_address_is_refused(self, ):
        addrs = {"civitai.com": "104.18.0.1", "169.254.169.254": "169.254.169.254"}
        calls = []

        def fake_get(url, **kwargs):
            calls.append((url, kwargs.get("headers", {})))
            return FakeResponse("http://169.254.169.254/latest/meta-data/")

        with mock.patch("socket.getaddrinfo", lambda h, p: resolves_to(addrs[h])(h, p)), \
             mock.patch.object(download.requests, "get", fake_get, create=True), \
             mock.patch.dict("os.environ", {"CIVITAI_API_TOKEN": "secret"}):
            with self.assertRaises(ValueError):
                download.download_url("https://civitai.com/api/download/models/1", Path(self.tmp()))
        self.assertEqual(len(calls), 1, "must not request the redirect target")

    def tmp(self):
        import tempfile
        return tempfile.mkdtemp()


class Token(unittest.TestCase):
    def test_token_only_for_civitai(self):
        with mock.patch.dict("os.environ", {"CIVITAI_API_TOKEN": "secret"}):
            self.assertIn("Authorization", download._build_request_headers("https://civitai.com/api/x"))
            for url in ("https://civitai.com.evil.example/x", "https://notcivitai.com/x",
                        "https://b2.example-cdn.com/x?civitai.com"):
                self.assertNotIn("Authorization", download._build_request_headers(url), url)


if __name__ == "__main__":
    unittest.main()
