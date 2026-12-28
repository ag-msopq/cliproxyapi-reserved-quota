# Attribution and licenses

Reserved Quota is an independent derivative, not an official CLIProxyAPI plugin.
The repository starts with a new Git history. The upstream authors retain their
copyrights; the following projects are credited for their contributions.

- [Weekly Quota Router, Thomas Witt, v0.13.1](https://github.com/thomaswitt/cliproxyapi-quota-router/tree/5d81bf3ab126251be3a4af0ea08d0725a0e0f81b)
  (MIT, [LICENSE](LICENSE)). The starting point for this project. The native
  ABI bridge, quota parsing and polling, management integration, remembered
  login reader, integration test approach and multi-platform release workflow
  retain or adapt upstream work.
  The reserve engine, database schema and dashboard were rewritten for this
  narrower purpose.
- [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (MIT,
  [LICENSE-CLIProxyAPI](LICENSE-CLIProxyAPI)). Native plugin ABI and host
  interface conventions. The server is not bundled.
- [CLI Proxy API Management Center](https://github.com/router-for-me/Cli-Proxy-API-Management-Center)
  (MIT, [license](third_party/CPA-MANAGEMENT-CENTER-LICENSE)). Theme colors,
  browser preference conventions and remembered-login compatibility.
- [Lamplighter](https://github.com/PosvdM/cpa-plugin-lamplighter) was consulted
  as a reference for the embedded dashboard experience. No Lamplighter source
  or assets are included.

## Distributed dependencies

- Go runtime and standard library: [license](third_party/GO-LICENSE),
  [additional notices](third_party/GO-NOTICES) and
  [Unicode license](third_party/UNICODE-LICENSE).
- [go-sqlite3](https://github.com/mattn/go-sqlite3): [MIT](third_party/GO-SQLITE3-LICENSE).
  The driver includes [SQLite](https://sqlite.org/copyright.html) (public domain).
- [yaml.v3](https://gopkg.in/yaml.v3): [license](third_party/GO-YAML-LICENSE),
  [notice](third_party/GO-YAML-NOTICE) and [Apache 2.0](third_party/APACHE-2.0.txt).

Preserve these notices and the accompanying license files when redistributing
source or binary copies.
