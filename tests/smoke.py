"""Run a packaged ZIP in a real CLIProxyAPI on this platform, with its default paths."""

import json
import os
import re
import secrets
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import ProxyHandler, Request, build_opener
from zipfile import ZipFile

OPEN = build_opener(ProxyHandler({})).open
ROUTE = "/v0/management/plugins/reserved-quota"


def main(cpa, archive):
    # Windows can release a stopped process's library late.
    with tempfile.TemporaryDirectory(ignore_cleanup_errors=True) as temp:
        folder = Path(temp).resolve()
        (folder / "plugins").mkdir()
        (folder / "auth").mkdir()
        with ZipFile(archive) as z:
            (library,) = [
                n for n in z.namelist() if n.endswith((".so", ".dylib", ".dll"))
            ]
            assert library.rsplit(".", 1)[0] == "reserved-quota", library
            z.extract(library, folder / "plugins")
        for provider in ("claude", "codex"):
            (folder / f"auth/{provider}.json").write_text(
                json.dumps(
                    {
                        "type": provider,
                        "email": f"{provider}@example.invalid",
                        "account_id": provider,
                        "access_token": "fixture",
                    }
                )
            )
        # An unreachable proxy keeps synthetic credentials away from providers.
        with socket.socket() as blocked, socket.socket() as probe:
            blocked.bind(("127.0.0.1", 0))
            probe.bind(("127.0.0.1", 0))
            port = probe.getsockname()[1]
            probe.close()
            admin = secrets.token_hex(24)
            (folder / "config.yaml").write_text(
                json.dumps(
                    {
                        "config-version": 8,
                        "server": {
                            "host": "127.0.0.1",
                            "port": port,
                            "kv-store": {"path": str(folder / "kv.db")},
                        },
                        "access": {"api-keys": [secrets.token_hex(24)]},
                        "management": {
                            "secret-key": admin,
                            "disable-control-panel": True,
                        },
                        "requests": {
                            "proxy-url": f"http://127.0.0.1:{blocked.getsockname()[1]}"
                        },
                        "oauth": {"auth-dir": str(folder / "auth")},
                        "plugins": {
                            "enabled": True,
                            "configs": {"reserved-quota": {"enabled": True}},
                        },
                    }
                )
            )
            run(cpa, folder, f"http://127.0.0.1:{port}", admin)
    print("PASS:", Path(archive).name)


def excerpt(text, size=12000):
    # A crash states its reason first and may add thousands of lines of stacks.
    text = re.sub(r"\b[0-9a-f]{40,}\b", "[redacted]", text)
    if len(text) <= 2 * size:
        return text
    return f"{text[:size]}\n[... {len(text) - 2 * size} characters ...]\n{text[-size:]}"


def run(cpa, folder, url, admin):
    def call(path, body=None, key=admin):
        request = Request(
            url + path,
            None if body is None else json.dumps(body).encode(),
            {"Authorization": "Bearer " + key, "Content-Type": "application/json"},
        )
        with OPEN(request, timeout=5) as response:
            return response.read()

    def accounts():
        return json.loads(call(ROUTE + "/status"))["accounts"]

    def session(check):
        with (folder / "host.log").open("w") as log:
            host = subprocess.Popen(
                [cpa, "--local-model", "-config", folder / "config.yaml"],
                cwd=folder,
                stdout=log,
                stderr=subprocess.STDOUT,
                env=dict(os.environ, HOME=str(folder), USERPROFILE=str(folder)),
            )
            try:
                deadline = time.monotonic() + 60
                while True:
                    try:
                        if len(accounts()) == 2:
                            break
                    except OSError:
                        pass
                    if host.poll() is not None:
                        raise AssertionError(f"host exited with {host.returncode}")
                    assert time.monotonic() < deadline, "plugin not ready in time"
                    time.sleep(0.5)
                check()
            except BaseException:
                print(excerpt((folder / "host.log").read_text(errors="replace")))
                raise
            finally:
                host.terminate()
                host.wait(timeout=20)

    policy = {
        "weekly": {"enabled": False, "percent": 7},
        "five_hour": {"enabled": True, "percent": 11},
        "revision": 0,
    }

    def save():
        assert b"Reserved quota" in call("/v0/resource/plugins/reserved-quota/overview")
        try:
            call(ROUTE + "/status", key="wrong")
            raise AssertionError("unauthenticated status accepted")
        except HTTPError as error:
            assert error.code in (401, 403)
        call(ROUTE + "/settings", {"key": accounts()[0]["key"], "policy": policy})

    def reload():
        assert accounts()[0]["policy"] == dict(policy, revision=1), accounts()

    session(save)
    assert (folder / "plugins/data/reserved-quota/state.sqlite").is_file()
    session(reload)


if __name__ == "__main__":
    main(Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve())
