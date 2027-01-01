# Reserved Quota

Set independent **five-hour** and **weekly** reserves for each Claude or Codex OAuth account in [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI).

A **5%** reserve stops new requests to that account at **95% reported usage**. CLIProxyAPI can try another account. If none is available, requests return HTTP 429 with `Retry-After`.

## Install

Requires a plugin-enabled CLIProxyAPI build (RPC schema 12+) and file-backed OAuth accounts. Releases cover Linux (glibc), macOS and Windows on amd64 and arm64.

1. Download the ZIP for your platform from [Releases](https://github.com/ag-msopq/cliproxyapi-reserved-quota/releases) and extract the `reserved-quota` library. To build it into `dist/` instead, run `make` (Linux, Docker Buildx) or `make build-local` (Go 1.26 and a C compiler).
2. Copy the library into CLIProxyAPI’s plugins directory.
3. Merge this into `config.yaml`:

   ```yaml
   plugins:
     enabled: true
     configs:
       reserved-quota:
         enabled: true
   ```

4. Ensure CLIProxyAPI can write to `plugins/data/reserved-quota/` in its working directory (`/CLIProxyAPI` in Docker), or set `plugins.configs.reserved-quota.database` to another absolute file path.
5. Restart CLIProxyAPI.

**Docker Compose:** Mount `./plugins:/CLIProxyAPI/plugins` under the service’s `volumes`, put the library in `./plugins/`, and run `docker compose up -d` to apply the mount.

## Set a reserve

Open **Reserved quota** in the management panel. For each account, enable the windows you want, enter the percentage to keep (1–99), and click **Save**. Both windows start disabled. The panel shows the last 30 days of reserve activations.

Reserves are best effort: missing readings allow requests, and concurrent requests can cross the cutoff. The highest observed usage is held until its reset. A new reset at least a minute away, earlier or later, replaces that cycle, so a manual reset or plan change releases the hold immediately. A delayed report of the replaced cycle does not; a higher usage in the replacement observation is kept.

[MIT license](LICENSE) · Derived from [Thomas Witt’s Weekly Quota Router](https://github.com/thomaswitt/cliproxyapi-quota-router) · [Credits and notices](NOTICE.md)
