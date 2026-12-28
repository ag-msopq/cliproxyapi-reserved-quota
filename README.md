# Reserved Quota

Set independent **five-hour** and **weekly** reserves for each Claude or Codex OAuth account in [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI).

A **5%** reserve stops new requests to that account at **95% reported usage**. CLIProxyAPI can try another account. If none is available, requests return HTTP 429 with `Retry-After`.

## Install on Linux

Requires a plugin-enabled CLIProxyAPI build (RPC schema 12+) and file-backed OAuth accounts.

1. Download the Linux amd64 ZIP from [Releases](https://github.com/ag-msopq/cliproxyapi-reserved-quota/releases) and extract `reserved-quota.so`. To build it into `dist/` instead, run `make` (Docker Buildx) or `make build-local` (Go 1.26 and a C compiler).
2. Copy `reserved-quota.so` into CLIProxyAPI’s plugins directory.
3. Merge this into `config.yaml`:

   ```yaml
   plugins:
     enabled: true
     configs:
       reserved-quota:
         enabled: true
   ```

4. Ensure CLIProxyAPI can write to `/CLIProxyAPI/plugins/data/reserved-quota/state.sqlite`, or set `plugins.configs.reserved-quota.database` to another absolute file path.
5. Restart CLIProxyAPI.

**Docker Compose:** Mount `./plugins:/CLIProxyAPI/plugins` under the service’s `volumes`, put the `.so` in `./plugins/`, and run `docker compose up -d` to apply the mount.

## Set a reserve

Open **Reserved quota** in the management panel. For each account, enable the windows you want, enter the percentage to keep (1–99), and click **Save**. Both windows start disabled. The panel shows the last 30 days of reserve activations.

Reserves are best effort: missing readings allow requests, and concurrent requests can cross the cutoff.

[MIT license](LICENSE) · Derived from [Thomas Witt’s Weekly Quota Router](https://github.com/thomaswitt/cliproxyapi-quota-router) · [Credits and notices](NOTICE.md)
