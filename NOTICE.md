# Notices and attribution

This plugin is an independent implementation. Algorithms and data models were
studied from the projects below and re-implemented; no source file was copied.
Where code follows a reference closely, the reference is named here.

| Project | License | What was used |
|---|---|---|
| [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) v7.3.11 — Copyright (c) Luis Pater | MIT | Native plugin C ABI (`cliproxy_plugin_init`, buffer/host tables), RPC method names and JSON shapes (`sdk/pluginabi`, `sdk/pluginapi`, `internal/pluginhost/rpc_schema.go`), Claude token semantics, `anthropic-ratelimit-unified-*` header names. The C declarations in `abi.go` mirror the host's ABI definitions. |
| [dinhkarate/cpa-quota-api-extension](https://github.com/dinhkarate/cpa-quota-api-extension) — Copyright (c) 2026 dinhkarate | MIT | Structure of the cgo host bridge (`abi.go` follows `abi.go`/`hostbridge.go` closely), Claude OAuth quota request shape (`/api/oauth/usage`, `anthropic-beta: oauth-2025-04-20`), `host.auth.list`/`host.auth.get` usage, 30-minute cache guidance. |
| [haowang02/cpa-plugin-key-billing](https://github.com/haowang02/cpa-plugin-key-billing) — Copyright (c) 2026 Hao Wang | MIT | `UsageRecord` field semantics for Claude, `mattn/go-sqlite3` version choice, c-shared build flags. The UI helper `panelStoredValue` (reading the CPA panel's stored management key) follows its `ui.html`. Its database is never read. |
| [Autsunset/cpa-quota-estimator](https://github.com/Autsunset/cpa-quota-estimator) — Copyright (c) 2026 Autsunset | MIT | Idea of using only first crossings of new utilization highs ("milestones") so stale concurrent responses cannot distort slopes; median of per-interval capacity; recent-rate burn projection; models.dev catalog layout. |
| [ludengz/claude-usage-dashboard](https://github.com/ludengz/claude-usage-dashboard) — Copyright (c) 2026 Ludeng Zhao | ISC | API-equivalent cost formula with additive cache read/write tokens, `resets_at` jitter handling as window identity, completed-cycle history and implied-100% ceiling, 429 backoff with Retry-After and stale cache. |

Third-party Go modules compiled into the binary:

- `github.com/mattn/go-sqlite3` v1.14.49 — MIT (includes SQLite, public domain)
- `gopkg.in/yaml.v3` v3.0.1 — MIT and Apache-2.0

Bundled model prices are Anthropic list prices from the Claude API reference
(snapshot dated 2026-06-24); legacy Opus 4/4.1 prices are historical list prices.
