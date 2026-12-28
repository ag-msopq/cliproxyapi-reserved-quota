"""Run against a stock Linux CPA build; synthetic OAuth accounts, no live quota."""

import json
import os
import re
import secrets
import socket
import subprocess
import tempfile
import threading
import time
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener

from playwright.sync_api import sync_playwright

ROOT = Path(__file__).resolve().parents[1]
ADMIN = "/v0/management/plugins/reserved-quota/status"
OPEN = build_opener(ProxyHandler({})).open


class Quota(BaseHTTPRequestHandler):
    def do_GET(self):
        now = int(time.time())
        if self.path == "/claude":
            end = datetime.fromtimestamp(now + 600, timezone.utc).isoformat()
            payload = {"five_hour": {"utilization": 95, "resets_at": end}}
        elif self.path == "/codex":
            payload = {
                "rate_limit": {
                    "primary_window": {
                        "limit_window_seconds": 604800,
                        "used_percent": 91,
                        "reset_at": now + 900,
                    }
                }
            }
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(payload).encode())


def build_plugin(folder, base):
    # Redirect only the two fixed endpoints in a temporary test build.
    source = ROOT / "provider.go"
    text = source.read_text()
    for url, path in [
        ("https://api.anthropic.com/api/oauth/usage", "/claude"),
        ("https://chatgpt.com/backend-api/wham/usage", "/codex"),
    ]:
        assert text.count(url) == 1
        text = text.replace(url, base + path)
    assert text.count("quotaURL(a.Provider), hostProxy)") == 1
    text = text.replace(
        "quotaURL(a.Provider), hostProxy)", 'quotaURL(a.Provider), "direct")'
    )
    fixture = folder / "provider.go"
    fixture.write_text(text)
    overlay = folder / "overlay.json"
    overlay.write_text(json.dumps({"Replace": {str(source): str(fixture)}}))
    lib = folder / "plugins/reserved-quota.so"
    lib.parent.mkdir()
    subprocess.run(
        ["go", "build", "-overlay", overlay, "-buildmode=c-shared", "-o", lib, "."],
        cwd=ROOT,
        check=True,
    )


def wait_for(fn):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        try:
            if fn():
                return
        except URLError as error:
            print("waiting:", error, flush=True)
        time.sleep(0.5)
    raise AssertionError("condition did not become true")


def verify_panel(browser, url, admin):
    """Model CPA's same-origin frame and floating toolbar, with a synthetic login."""
    page = browser.new_page(color_scheme="dark")
    page.set_default_timeout(6000)
    errors, requests = [], []
    page.on("pageerror", errors.append)
    page.on(
        "request",
        lambda req: requests.append(req.url) if req.url.endswith(ADMIN) else None,
    )
    overview = url + "/v0/resource/plugins/reserved-quota/overview"
    page.goto(overview)
    page.locator("#login").wait_for()
    assert (
        page.evaluate("getComputedStyle(document.documentElement).backgroundColor")
        == "rgb(21, 20, 18)"
    )
    page.emulate_media(color_scheme="light")
    assert (
        page.evaluate("getComputedStyle(document.documentElement).backgroundColor")
        == "rgb(255, 255, 255)"
    )

    def remember(base, remember=True, logged_in=True):
        # Management Center v1.29.9, current persisted state format only.
        page.evaluate(
            """state => {
          const bytes = new TextEncoder().encode(JSON.stringify({state, version: 0}));
          const mask = new TextEncoder().encode('cli-proxy-api-webui::secure-storage|' + location.host);
          const encoded = bytes.map((byte, i) => byte ^ mask[i % mask.length]);
          localStorage.setItem('cli-proxy-auth', 'enc::v2::' + btoa(String.fromCharCode(...encoded)));
        }""",
            {"apiBase": base, "rememberPassword": remember, "managementKey": admin},
        )
        page.evaluate(
            "flag => localStorage.setItem('isLoggedIn', flag)", str(logged_in).lower()
        )

    for base, remember_password, signed_in in [
        ("https://other.invalid", True, True),
        (url + "/different", True, True),
        (url, False, True),
        (url, True, False),
    ]:
        remember(base, remember_password, signed_in)
        page.reload()
        page.locator("#login").wait_for()
    page.evaluate("localStorage.setItem('cli-proxy-auth', 'enc::v2::invalid!')")
    page.reload()
    page.locator("#login").wait_for()
    assert not requests
    remember(url)
    # A rejected login must not retry in a loop or modify the panel's own storage.
    page.route("**" + ADMIN, lambda route: route.fulfill(status=401), times=1)
    page.reload()
    page.locator("#login").wait_for()
    assert len(requests) == 1 and page.locator("#key").input_value() == ""
    page.evaluate(
        """() => localStorage.setItem('cli-proxy-theme', JSON.stringify({state:{theme:'dark'}}))"""
    )
    page.reload()
    page.locator("#panel").wait_for()
    assert page.locator("html").get_attribute("data-theme") == "dark"
    assert page.locator("#key").input_value() == ""
    assert page.evaluate("sessionStorage.length === 0 && localStorage.length === 3")

    # The plugin should remain usable below an overlapping host header. No
    # production assets, credentials or browser profile are used for this test.
    page.route(
        url + "/panel-fixture",
        lambda route: route.fulfill(
            content_type="text/html",
            body=f'''<!doctype html><html data-theme="white">
        <style>:root {{ --bg-secondary: #fff }} body {{ margin: 0 }}
        iframe {{ width:100%;height:100vh;border:0 }}
        header {{position:fixed;inset:0 0 auto;height:80px;z-index:1}}</style>
        <body><iframe src="{overview}"></iframe><header></header></body></html>''',
        ),
    )
    page.goto(url + "/panel-fixture")
    frame = page.frame_locator("iframe")
    frame.locator("#panel").wait_for()
    frame.locator("html[data-theme=white]").wait_for()
    page.evaluate("document.documentElement.dataset.theme = 'dark'")
    frame.locator("html[data-theme=dark]").wait_for()
    page.evaluate("document.documentElement.removeAttribute('data-theme')")
    frame.locator("html[data-theme=light]").wait_for()
    for width in (380, 860, 1100):
        page.set_viewport_size({"width": width, "height": 820})
        refresh = frame.get_by_role("button", name="Refresh")
        assert refresh.bounding_box()["y"] >= 80
        with page.expect_response("**" + ADMIN):
            refresh.click()
        frame.locator("#accounts:enabled").wait_for()
        assert frame.locator("html").evaluate("root => root.scrollWidth <= innerWidth")
    page.evaluate("localStorage.removeItem('isLoggedIn')")
    frame.locator("#login").wait_for()
    assert frame.locator("#accounts").inner_text() == ""
    assert not errors, errors
    page.close()


def verify_times(browser, url):
    """Times follow the preferred languages even if the browser's interface is English."""
    at = int(datetime(2100, 12, 28, 19, 0, 14, tzinfo=timezone.utc).timestamp())
    reading = {"used": 96, "reset": at}
    state = {
        "ready": True,
        "accounts": [
            {
                "key": "fixture",
                "provider": "claude",
                "name": "claude.json",
                "policy": {
                    "weekly": {"enabled": False, "percent": 5},
                    "five_hour": {"enabled": True, "percent": 5},
                    "revision": 1,
                },
                "readings": {"five_hour": reading},
            }
        ],
        "events": [
            {
                "id": 1,
                "at": at,
                "provider": "claude",
                "name": "claude.json",
                "kind": "five_hour",
                "reserve": 5,
                **reading,
            }
        ],
    }
    for languages, expected, updated in [
        (["es-ES", "es", "en"], "28 dic, 20:00", r"Updated \d\d:\d\d"),
        (["en-US", "en"], "Dec 28, 08:00 PM", r"Updated \d\d:\d\d [AP]M"),
    ]:
        page = browser.new_page(locale="en-US", timezone_id="Europe/Madrid")
        page.set_default_timeout(6000)
        page.add_init_script(
            "Object.defineProperty(navigator, 'languages', {get: () => %s})"
            % json.dumps(languages)
        )
        page.route("**" + ADMIN, lambda route: route.fulfill(json=state))
        page.goto(url + "/v0/resource/plugins/reserved-quota/overview")
        page.locator("#key").fill("fixture")
        page.get_by_text("Open", exact=True).click()
        page.locator("#events tr").wait_for()

        def text(selector):
            # Browsers may separate the time and AM/PM with a narrow space.
            return " ".join(page.locator(selector).inner_text().split())

        assert text("#events td:first-child") == expected, text("#events")
        assert text("#events td:last-child") == expected, text("#events")
        assert text("#events td:nth-child(5)") == "4%", text("#events")
        assert text("th:nth-child(5)") == "Remaining quota at time of block"
        held = f"Quota remaining: 4% · held until {expected}"
        assert held in text(".account"), text(".account")
        assert re.fullmatch(updated, text("#snapshot")), text("#snapshot")
        page.close()


def exercise(folder, blocked_proxy):
    auth = folder / "auth"
    auth.mkdir()
    for provider in ("claude", "codex"):
        (auth / f"{provider}.json").write_text(
            json.dumps(
                {
                    "type": provider,
                    "email": f"{provider}@example.invalid",
                    "account_id": provider,
                    "access_token": "fixture-" + provider,
                }
            )
        )
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    admin, client = secrets.token_hex(24), secrets.token_hex(24)
    url = f"http://127.0.0.1:{port}"
    cfg = folder / "config.yaml"
    cfg.write_text(
        json.dumps(
            {
                "config-version": 8,
                "server": {
                    "host": "127.0.0.1",
                    "port": port,
                    "kv-store": {"path": str(folder / "kv.db")},
                },
                "access": {"api-keys": [client]},
                "management": {"secret-key": admin, "disable-control-panel": True},
                "requests": {"proxy-url": blocked_proxy},
                "oauth": {"auth-dir": str(auth)},
                "plugins": {
                    "enabled": True,
                    "dir": str(folder / "plugins"),
                    "configs": {
                        "reserved-quota": {
                            "enabled": True,
                            "database": str(folder / "state.sqlite"),
                        }
                    },
                },
            }
        )
    )

    # Only the test quota server should receive traffic, never a provider.
    def status():
        with OPEN(
            Request(url + ADMIN, headers={"Authorization": "Bearer " + admin}),
            timeout=3,
        ) as r:
            return json.load(r)

    def loaded():
        state = status()
        return len(state["accounts"]) == 2 and not state["passive"]

    def measured():
        accounts = status()["accounts"]
        return all(a["readings"] for a in accounts) and len(accounts) == 2

    def verify(browser):
        page = browser.new_page()
        page.set_default_timeout(6000)
        errors = []
        page.on("pageerror", errors.append)
        page.goto(url + "/v0/resource/plugins/reserved-quota/overview")
        page.locator("#key").fill(admin)
        page.get_by_text("Open", exact=True).click()
        for name, kind, value in [("claude", "5-hour", "5"), ("codex", "Weekly", "10")]:
            form = page.locator(".account").filter(has_text=name + ".json")
            form.get_by_role("checkbox", name=kind).check()
            form.get_by_role("spinbutton", name=kind).fill(value)
            form.get_by_role("button", name="Save").click()
            form.get_by_text("Saved", exact=True).wait_for()
        assert page.evaluate("sessionStorage.length === 0 && localStorage.length === 0")
        wait_for(measured)
        with OPEN(
            Request(url + "/v1/models", headers={"Authorization": "Bearer " + client}),
            timeout=3,
        ) as r:
            models = [m["id"] for m in json.load(r)["data"]]
        claude = next(m for m in models if m.startswith("claude-opus"))
        codex = next(
            m
            for m in models
            if m.startswith("gpt-")
            and not any(x in m for x in ("live", "image", "audio"))
        )
        for path, body in [
            (
                "/v1/messages",
                {
                    "model": claude,
                    "max_tokens": 10,
                    "messages": [{"role": "user", "content": "fixture"}],
                },
            ),
            ("/v1/responses", {"model": codex, "input": "fixture"}),
        ]:
            for stream in (False, True):
                request = Request(
                    url + path,
                    json.dumps(dict(body, stream=stream)).encode(),
                    headers={
                        "Authorization": "Bearer " + client,
                        "Content-Type": "application/json",
                        "anthropic-version": "2023-06-01",
                    },
                )
                try:
                    OPEN(request, timeout=8).close()
                    raise AssertionError("expected rejection")
                except HTTPError as error:
                    with error:
                        raw = error.read()
                        assert (
                            error.code == 429
                            and b"reserved_quota" in raw
                            and b" UTC (in " in raw
                        ), (
                            error.code,
                            raw,
                        )
                        assert int(error.headers["Retry-After"]) > 0
        page.get_by_text("Refresh", exact=True).click()
        page.locator("#events tr").nth(1).wait_for()
        assert page.locator("#events tr").count() == 2
        for width in (380, 1100):
            page.set_viewport_size({"width": width, "height": 820})
            assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
        state = status()
        assert {(r["provider"], r["kind"], r["reserve"]) for r in state["events"]} == {
            ("codex", "weekly", 10),
            ("claude", "five_hour", 5),
        }
        a, b = state["accounts"]
        assert (
            not a["policy"]["weekly"]["enabled"]
            and not b["policy"]["five_hour"]["enabled"]
        )
        assert (
            page.get_by_role(
                "spinbutton", name="Weekly reserve for codex"
            ).input_value()
            == "10"
        )
        row = page.locator(".account").filter(has_text="claude.json")
        toggle = row.get_by_role("checkbox", name="Weekly")
        percent = row.get_by_role("spinbutton", name="Weekly")
        toggle.check()
        percent.fill("27")
        row.get_by_text("Save", exact=True).click()
        row.get_by_text("Saved", exact=True).wait_for()
        assert row.get_by_role("checkbox", name="5-hour").is_checked()
        assert "No reading" in row.inner_text()
        percent.fill("")
        toggle.uncheck()
        assert percent.input_value() == "27"
        row.get_by_text("Save", exact=True).click()
        row.get_by_text("Saved", exact=True).wait_for()
        assert status()["accounts"][0]["policy"]["weekly"] == {
            "enabled": False,
            "percent": 27,
        }

        # Hold a full refresh in flight; no edits should be accepted then lost.
        pending = []
        page.route("**" + ADMIN, lambda route: pending.append(route), times=1)
        with page.expect_request("**" + ADMIN):
            page.get_by_text("Refresh", exact=True).click()
        page.locator("#accounts:disabled").wait_for()
        assert toggle.is_disabled()
        pending.pop().continue_()
        page.locator("#accounts:enabled").wait_for()
        assert percent.input_value() == "27" and not toggle.is_checked()
        # A file replacement can preserve the host index, email and timestamp.
        original = auth / "codex.json"
        timestamps = original.stat()
        replacement = folder / "replacement.tmp"
        payload = json.loads(original.read_text())
        payload.update(account_id="second-workspace", note="switched")
        replacement.write_text(json.dumps(payload))
        os.utime(replacement, ns=(timestamps.st_atime_ns, timestamps.st_mtime_ns))
        replacement.replace(original)

        def switched():
            accounts = status()["accounts"]
            return next(
                (
                    a
                    for a in accounts
                    if a["provider"] == "codex"
                    and a["key"] != b["key"]
                    and not a.get("problem")
                ),
                None,
            )

        wait_for(switched)
        fresh = switched()
        assert fresh["policy"]["revision"] == 0 and not fresh["readings"], fresh

        clear = page.get_by_role("button", name="Clear")
        assert page.locator("#events tr").count() == 2
        # Playwright dismisses dialogs, so this also fails if Clear asks first.
        clear.click()
        page.locator("#empty").wait_for()
        assert page.locator("#events tr").count() == 0 and clear.is_hidden()
        assert not status()["events"]
        page.reload()
        page.locator("#key").fill(admin)
        page.get_by_text("Open", exact=True).click()
        page.locator("#empty").wait_for()
        assert page.get_by_role(
            "checkbox", name="5-hour reserve for claude"
        ).is_checked()
        assert not errors, errors
        print(
            "PASS: native registration, UI, both OAuth providers, stream and nonstream 429, activation dedup"
        )

    with (folder / "host.log").open("w") as log:
        host = subprocess.Popen(
            [Path(os.environ["CPA"]).resolve(), "--local-model", "-config", cfg],
            cwd=folder,
            stdout=log,
            stderr=subprocess.STDOUT,
            env={"HOME": str(folder), "PATH": os.environ["PATH"]},
        )
        try:
            wait_for(loaded)
            try:
                OPEN(url + ADMIN, timeout=3).close()
                raise AssertionError("unauthenticated status accepted")
            except HTTPError as error:
                assert error.code in (401, 403)
            with sync_playwright() as pw:
                browser = pw.chromium.launch(
                    executable_path=os.environ.get("CHROMIUM") or None
                )
                verify_times(browser, url)
                verify_panel(browser, url, admin)
                verify(browser)
                browser.close()
        except Exception:
            print((folder / "host.log").read_text()[:2500])
            raise
        finally:
            host.terminate()
            try:
                host.wait(timeout=10)
            except subprocess.TimeoutExpired:
                host.kill()
                host.wait()
                raise


if __name__ == "__main__":
    with (
        tempfile.TemporaryDirectory() as temp,
        socket.socket() as proxy,
        ThreadingHTTPServer(("127.0.0.1", 0), Quota) as server,
    ):
        proxy.bind(("127.0.0.1", 0))
        threading.Thread(target=server.serve_forever, daemon=True).start()
        build_plugin(Path(temp), f"http://127.0.0.1:{server.server_port}")
        exercise(Path(temp), f"http://127.0.0.1:{proxy.getsockname()[1]}")
