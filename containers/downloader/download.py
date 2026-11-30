#!/usr/bin/env python3
# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""Download models from HuggingFace or direct URLs into the shared models volume."""

import argparse
import ipaddress
import logging
import os
import re
import shutil
import socket
import sys
from email.message import Message
from pathlib import Path
from urllib.parse import parse_qs, urljoin, urlparse

import requests
from huggingface_hub import hf_hub_download, snapshot_download

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s %(levelname)s %(message)s",
    datefmt="%Y-%m-%d %H:%M:%S",
)
log = logging.getLogger(__name__)

# ---------------------------------------------------------------------------
# Safety checks
# ---------------------------------------------------------------------------
#
# The source URL and filename come from whoever calls the platform service.
# Without these checks a caller could make this pod fetch internal addresses
# (cloud metadata, cluster services), write outside the models volume, or
# send the CivitAI token to another host.

# Hosts a direct URL may start at, matched exactly or as a parent domain.
# Redirects may go elsewhere (both providers redirect to CDNs) but must stay
# on public addresses. Set DOWNLOAD_ALLOWED_HOSTS to a comma-separated list
# to change it; "*" allows any public host.
DEFAULT_ALLOWED_HOSTS = "huggingface.co,civitai.com"
MAX_REDIRECTS = 10


def host_matches(host: str, domain: str) -> bool:
    """True if host is domain or a subdomain of it."""
    host = host.lower().rstrip(".")
    domain = domain.lower().strip().rstrip(".")
    return bool(domain) and (host == domain or host.endswith("." + domain))


def allowed_hosts() -> list[str]:
    raw = os.environ.get("DOWNLOAD_ALLOWED_HOSTS", DEFAULT_ALLOWED_HOSTS)
    return [h.strip() for h in raw.split(",") if h.strip()]


def check_public_host(host: str) -> None:
    """Raise ValueError unless every address host resolves to is public."""
    try:
        infos = socket.getaddrinfo(host, None)
    except socket.gaierror as exc:
        raise ValueError(f"cannot resolve {host}: {exc}") from exc
    for info in infos:
        addr = ipaddress.ip_address(info[4][0])
        if not addr.is_global:
            raise ValueError(f"refusing to download from {host}: it resolves to non-public address {addr}")


def check_url(url: str, *, first_hop: bool) -> None:
    """Raise ValueError if url must not be fetched."""
    parsed = urlparse(url)
    if parsed.scheme != "https":
        raise ValueError(f"only https downloads are allowed: {url}")
    host = parsed.hostname or ""
    if not host:
        raise ValueError(f"URL has no host: {url}")
    if first_hop:
        hosts = allowed_hosts()
        if "*" not in hosts and not any(host_matches(host, d) for d in hosts):
            raise ValueError(
                f"host {host} is not in DOWNLOAD_ALLOWED_HOSTS ({', '.join(hosts)})"
            )
    check_public_host(host)


def safe_filename(name: str) -> str:
    """Return name if it is a plain file name, else raise ValueError."""
    if (
        not name
        or name in (".", "..")
        or "/" in name
        or "\\" in name
        or "\x00" in name
        or name.startswith(".")
    ):
        raise ValueError(f"invalid filename: {name!r}")
    return name


def safe_repo_path(path: str) -> str:
    """Return a relative path inside a repo, rejecting '..' and absolute paths."""
    parts = path.split("/")
    if path.startswith("/") or any(p in ("", ".", "..") for p in parts):
        raise ValueError(f"invalid path in repo: {path!r}")
    return path


def safe_dest_folder(folder: str) -> str:
    """The destination is one folder name under --models-dir."""
    if not re.fullmatch(r"[a-z0-9_]+", folder):
        raise ValueError(f"invalid dest folder: {folder!r}")
    return folder


# ---------------------------------------------------------------------------
# Source classification
# ---------------------------------------------------------------------------

# Matches  org/repo  or  org/repo/blob/main/file.safetensors  etc.
HF_REPO_RE = re.compile(
    r"^(?P<org>[A-Za-z0-9_.\-]+)/(?P<repo>[A-Za-z0-9_.\-]+)"
    r"(?:/(?:blob|resolve)/(?P<revision>[^/]+)/(?P<filepath>.+))?$"
)

# Matches CivitAI page URLs like https://civitai.com/models/637213/slug-name
CIVITAI_PAGE_RE = re.compile(
    r"https?://civitai\.com/models/(?P<model_id>\d+)"
)


def _normalize_civitai_url(url: str) -> str:
    """Convert any CivitAI URL to the API download URL.

    Handles:
      - Page URLs:  https://civitai.com/models/637213/classic-oil-painting-ce?modelVersionId=2158859
      - API URLs:   https://civitai.com/api/download/models/2158859  (returned as-is)
    """
    # Already an API download URL — pass through
    if "/api/download/models/" in url:
        return url

    # Page URL with ?modelVersionId= query param
    parsed = urlparse(url)
    qs = parse_qs(parsed.query)
    version_ids = qs.get("modelVersionId")
    if version_ids:
        version_id = version_ids[0]
        log.info("Converted CivitAI page URL to API download URL (modelVersionId=%s)", version_id)
        return f"https://civitai.com/api/download/models/{version_id}"

    # Page URL without version — use the model ID (downloads the default/latest version)
    m = CIVITAI_PAGE_RE.match(url)
    if m:
        model_id = m.group("model_id")
        log.info("CivitAI page URL without version — using model ID %s (will download default version)", model_id)
        return f"https://civitai.com/api/download/models/{model_id}"

    # Can't parse — return as-is and let the download attempt fail with a clear error
    log.warning("Could not parse CivitAI URL, attempting download as-is: %s", url)
    return url


def classify_source(source: str):
    """Return (kind, details) for a source string.

    kind is one of "hf_file", "hf_repo", or "url".
    details is a dict with fields depending on the kind.
    """

    # HuggingFace URL  https://huggingface.co/org/repo/blob/main/file.ext
    if source.startswith("https://huggingface.co/"):
        path = source.removeprefix("https://huggingface.co/").strip("/")
        m = HF_REPO_RE.match(path)
        if not m:
            raise ValueError(f"Cannot parse HuggingFace URL: {source}")
        org, repo, revision, filepath = (
            m.group("org"),
            m.group("repo"),
            m.group("revision"),
            m.group("filepath"),
        )
        repo_id = f"{org}/{repo}"
        if filepath:
            return "hf_file", {
                "repo_id": repo_id,
                "filename": safe_repo_path(filepath),
                "revision": revision or "main",
            }
        return "hf_repo", {"repo_id": repo_id, "revision": revision or "main"}

    # CivitAI URLs — normalize page URLs to API download URLs
    if source.startswith("https://civitai.com/") or source.startswith("http://civitai.com/"):
        url = _normalize_civitai_url(source)
        return "url", {"url": url}

    # Direct URL (non-HuggingFace); download_url checks the host.
    if source.startswith("http://") or source.startswith("https://"):
        return "url", {"url": source}

    # Short-hand  org/repo  or  org/repo/blob/main/file.ext
    m = HF_REPO_RE.match(source)
    if m:
        org, repo, revision, filepath = (
            m.group("org"),
            m.group("repo"),
            m.group("revision"),
            m.group("filepath"),
        )
        repo_id = f"{org}/{repo}"
        if filepath:
            return "hf_file", {
                "repo_id": repo_id,
                "filename": safe_repo_path(filepath),
                "revision": revision or "main",
            }
        return "hf_repo", {"repo_id": repo_id, "revision": revision or "main"}

    raise ValueError(
        f"Cannot determine source type for: {source}. "
        "Provide a HuggingFace repo ID (org/repo), HuggingFace URL, or a direct download URL."
    )


# ---------------------------------------------------------------------------
# Downloaders
# ---------------------------------------------------------------------------


def download_hf_file(repo_id: str, filename: str, dest_dir: Path, revision: str = "main", rename: str | None = None):
    """Download a single file from a HuggingFace repo."""
    log.info("Downloading file '%s' from HuggingFace repo '%s' (rev=%s) to %s", filename, repo_id, revision, dest_dir)
    dest_dir.mkdir(parents=True, exist_ok=True)

    cached_path = hf_hub_download(
        repo_id=repo_id,
        filename=filename,
        revision=revision,
        local_dir=str(dest_dir),
    )
    cached = Path(cached_path)

    # hf_hub_download with local_dir puts the file at dest_dir/filename
    final_name = safe_filename(rename) if rename else Path(filename).name
    final_path = dest_dir / final_name

    # If the downloaded path differs from where we want it, move it
    if cached.resolve() != final_path.resolve():
        shutil.move(str(cached), str(final_path))

    size_mb = final_path.stat().st_size / (1024 * 1024)
    log.info("Download complete: %s (%.1f MB)", final_path, size_mb)
    return final_path


def download_hf_repo(repo_id: str, dest_dir: Path, revision: str = "main"):
    """Download an entire HuggingFace repo via snapshot_download.

    Files are placed in a subfolder named after the repo ID
    (e.g. ``Qwen/Qwen-Image-2512`` → ``dest_dir/Qwen/Qwen-Image-2512/``).
    """
    repo_dir = dest_dir / repo_id
    log.info("Downloading full repo '%s' (rev=%s) to %s", repo_id, revision, repo_dir)
    repo_dir.mkdir(parents=True, exist_ok=True)

    local_path = snapshot_download(
        repo_id=repo_id,
        revision=revision,
        local_dir=str(repo_dir),
    )

    # Compute total size
    total = sum(f.stat().st_size for f in Path(local_path).rglob("*") if f.is_file())
    size_mb = total / (1024 * 1024)
    log.info("Download complete: %s (%.1f MB total)", local_path, size_mb)
    return Path(local_path)


def _filename_from_content_disposition(header: str | None) -> str | None:
    """Extract filename from a Content-Disposition header, if present."""
    if not header:
        return None
    # Parse e.g. 'attachment; filename="model.safetensors"'
    msg = Message()
    msg["content-disposition"] = header
    name = msg.get_filename()
    if not name:
        return None
    # Keep only the last path component; the server chooses this value.
    return Path(name.replace("\\", "/")).name or None


def _build_request_headers(url: str) -> dict[str, str]:
    """Add authentication headers when downloading from known providers."""
    headers: dict[str, str] = {}
    parsed = urlparse(url)
    if parsed.hostname and host_matches(parsed.hostname, "civitai.com"):
        token = os.environ.get("CIVITAI_API_TOKEN", "")
        if token:
            headers["Authorization"] = f"Bearer {token}"
            log.info("Using CIVITAI_API_TOKEN for authentication")
        else:
            log.warning(
                "No CIVITAI_API_TOKEN set — CivitAI downloads may fail without authentication. "
                "Set the CIVITAI_API_TOKEN environment variable with your CivitAI API key."
            )
    return headers


def download_url(url: str, dest_dir: Path, filename: str | None = None):
    """Stream-download a file from a direct URL.

    Supports CivitAI download URLs when CIVITAI_API_TOKEN is set.
    Automatically extracts filenames from Content-Disposition headers.
    """
    dest_dir.mkdir(parents=True, exist_ok=True)

    # Follow redirects by hand so that every hop is checked. The CivitAI
    # token is only sent to civitai.com itself, never to the CDN it
    # redirects to.
    check_url(url, first_hop=True)
    log.info("Downloading %s", url)
    for _ in range(MAX_REDIRECTS + 1):
        resp = requests.get(
            url, stream=True, timeout=60, headers=_build_request_headers(url), allow_redirects=False
        )
        if resp.is_redirect:
            location = resp.headers.get("location", "")
            resp.close()
            url = urljoin(url, location)
            check_url(url, first_hop=False)
            continue
        break
    else:
        raise ValueError(f"too many redirects (more than {MAX_REDIRECTS})")
    resp.raise_for_status()

    # Determine filename: explicit override > Content-Disposition > URL path > fallback
    if not filename:
        filename = _filename_from_content_disposition(
            resp.headers.get("content-disposition")
        )
    if not filename:
        parsed = urlparse(resp.url)  # use final URL after redirects
        candidate = Path(parsed.path).name
        # Reject path segments that look like bare IDs (no extension)
        if candidate and "." in candidate:
            filename = candidate
    if not filename:
        filename = "downloaded_model"
        log.warning("Could not determine filename from URL or headers, using '%s'", filename)

    dest_path = dest_dir / safe_filename(filename)
    log.info("Saving to %s", dest_path)

    total = int(resp.headers.get("content-length", 0))
    downloaded = 0
    last_pct = -10  # so we print at 0%

    with open(dest_path, "wb") as f:
        for chunk in resp.iter_content(chunk_size=8 * 1024 * 1024):  # 8 MB chunks
            f.write(chunk)
            downloaded += len(chunk)
            if total > 0:
                pct = int(downloaded / total * 100)
                if pct - last_pct >= 10:
                    log.info("Progress: %d%% (%d / %d bytes)", pct, downloaded, total)
                    last_pct = pct

    size_mb = dest_path.stat().st_size / (1024 * 1024)
    log.info("Download complete: %s (%.1f MB)", dest_path, size_mb)
    return dest_path


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Download models from HuggingFace or direct URLs."
    )
    parser.add_argument(
        "--source",
        required=True,
        help=(
            "HuggingFace model ID (org/repo), HuggingFace URL, "
            "or direct download URL."
        ),
    )
    parser.add_argument(
        "--dest-folder",
        required=True,
        help="Target folder name under --models-dir (e.g. checkpoints, loras, vae).",
    )
    parser.add_argument(
        "--filename",
        default="",
        help="Optional filename override for the downloaded file.",
    )
    parser.add_argument(
        "--models-dir",
        default="/models",
        help="Base models directory (default: /models).",
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> None:
    args = parse_args(argv)

    try:
        dest_dir = Path(args.models_dir) / safe_dest_folder(args.dest_folder)
        rename = safe_filename(args.filename) if args.filename else None
        kind, details = classify_source(args.source)
    except ValueError as exc:
        log.error("%s", exc)
        sys.exit(1)

    try:
        if kind == "hf_file":
            download_hf_file(
                repo_id=details["repo_id"],
                filename=details["filename"],
                dest_dir=dest_dir,
                revision=details.get("revision", "main"),
                rename=rename,
            )
        elif kind == "hf_repo":
            download_hf_repo(
                repo_id=details["repo_id"],
                dest_dir=dest_dir,
                revision=details.get("revision", "main"),
            )
        elif kind == "url":
            download_url(
                url=details["url"],
                dest_dir=dest_dir,
                filename=rename,
            )
        else:
            log.error("Unknown source kind: %s", kind)
            sys.exit(1)
    except Exception as exc:
        log.error("Download failed: %s", exc)
        raise SystemExit(1) from exc


if __name__ == "__main__":
    main()
