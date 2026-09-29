# cpa-claude-quota-estimator

A passive, observer-only CLIProxyAPI (v7.3.x) native plugin that combines each
Claude OAuth credential's real 5h / 7d utilization with the token usage CPA
routes through that credential, and estimates the **API-equivalent capacity**
of each quota window: the Claude API list-price value of the workload that
100% of the window corresponds to, for the recent workload mix.

It is **not** an official Anthropic dollar allowance or balance.

## Capabilities

`usage_plugin` and `management_api` (with one resource page) only. It
registers no scheduler, router, interceptor, executor, auth provider, model
provider, translator or quota provider, so it cannot reject, modify or reroute
a request, or change credential state.

## Data sources

1. `usage.handle`: per-request tokens for Claude records (provider `claude`),
   priced with custom > models.dev > bundled prices. Unknown models are stored
   with `price_unknown = 1` and excluded from dollar estimates.
2. Passive samples: the `anthropic-ratelimit-unified-<window>-utilization`
   and `-reset` headers CPA forwards with each Claude usage record (no extra
   request).
3. Polling `GET https://api.anthropic.com/api/oauth/usage` per credential via
   `host.http.do`, every 30 minutes by default (minimum 15 minutes), after a
   2-minute startup delay. It uses exponential backoff from 5 minutes to 6 hours,
   honours Retry-After, and allows at most one request in flight. Manual
   refreshes have a 5-minute cooldown per credential. The plugin never refreshes
   OAuth tokens and skips a credential whose token has expired.

## Utilization units

Each source has its own parser, and the internal value is always a percent from 0 to 100.

| Source | Wire unit | Internal | Accepted | Anything else |
|---|---|---|---|---|
| `anthropic-ratelimit-unified-<w>-utilization` header | fraction | ×100 | 0–1 | rejected, counted as `header:<reason>` |
| `/api/oauth/usage` `<window>.utilization` | percent | as is | 0–100 (numeric strings allowed) | rejected, counted as `poll:<reason>` |

The engine also drops a sample that looks like the other unit compared with
the same window:

- a value ≤1 whose ×100 reading reaches the current high-water mark;
- a value that is ~100× (or ~1/100×) a sample from the other source taken
  within the last 30 minutes.

Such a sample is counted as `scale_mismatch`. It never becomes a milestone, a
drop, or an early-reset confirmation. Rejection counts are shown per window
(`rejected_samples`).

## OAuth usage request

The request is `GET https://api.anthropic.com/api/oauth/usage` with these
headers: `Authorization: Bearer <token>`, `Accept: application/json`,
`anthropic-beta: oauth-2025-04-20`, and `User-Agent`.

- The credential is read from the host (`host.auth.get`) for every request,
  so a token CPA has just refreshed is used right away.
- The token lives only in local variables. It is never stored in SQLite,
  written to a log, shown in the UI or API, or placed in an error message.
- An expired token is skipped. The plugin never refreshes tokens itself.

| Response | Behaviour |
|---|---|
| 429 / 5xx / transport error | Backoff starting at 5 min, doubling up to 6 h; Retry-After is honoured |
| 401 / 403 | Backoff starting at the poll interval, doubling up to 6 h; retried as soon as CPA reports a newer `last_refresh` for the credential |

In every case the last-known-good samples stay in place (utilization is never
set to 0), and model requests are unaffected.

## Lifecycle notes (CLIProxyAPI v7.3.11)

- **Disabling the plugin** (`enabled: false`, or `PATCH …/enabled`): CPA stops
  routing calls to the plugin but does not call shutdown. Scheduled polling
  therefore pauses on its own after `quota-poll-idle-stop` (2 h) without usage
  or management calls, and resumes when calls resume.
- **Unloading** (`DELETE /v0/management/plugins/<id>`) and CPA exit call
  shutdown. Shutdown stops polling (an in-flight host call is abandoned),
  drains the usage queue, flushes and closes SQLite, and ends all goroutines.
  Later callbacks are safe no-ops: `usage.handle` is acknowledged and dropped,
  and management returns 503.
- **Replacing the plugin requires a CPA restart.** Go c-shared libraries are
  `DF_1_NODELETE`, so CPA's `dlclose` keeps the old code mapped.

## Estimator

- A window cycle is identified by `resets_at` (±10 min for 5h, ±1 h for 7d).
  A later `resets_at` closes the cycle. A drop of more than 10 points under the
  same `resets_at` counts as an early reset only when two samples at least
  one minute apart confirm it.
- The first sample of a cycle is only a baseline. Usage before it is unknown and
  never attributed.
- Only new utilization highs count, so stale concurrent responses are ignored.
  Every increase of at least 1 point since the previous anchor yields one
  observation: `capacity = Δcost / (Δutilization/100)`. An observation is valid
  when it has priced traffic, a positive cost, and ≥95% of its requests priced.
- The point estimate is the median of valid observations in the lookback
  (48 h for 5h, 21 d for 7d). Outliers are rejected when they are farther from
  the median than max(3.5·1.4826·MAD, 10% of the median). The estimate reports
  min, P25, median, P75, max, the pooled ratio, and the robust CV.
- A formal estimate needs ≥3 valid observations and ≥5 points of cumulative
  utilization movement. Otherwise the plugin shows "collecting data".
- Confidence levels:
  - **High:** ≥8 observations, ≥20 points of span, CV ≤0.25, coverage ≥98%.
  - **Medium:** ≥5 observations, ≥10 points of span, CV ≤0.5, coverage ≥95%.
  - **Low:** otherwise.

  Confidence drops one level when outliers outnumber half the inliers or the
  last sample is not fresh, and becomes Low when the last sample is stale.
- Burn rate is measured from the milestone at the start of a recent horizon
  (90 min for 5h, 24 h for 7d) up to now, so idle time lowers the rate. The UI
  labels the result as a projection.

## Estimate stages

`estimate_stage` describes the data maturity of the **current cycle only**:

| Stage | When | What is shown |
|---|---|---|
| `insufficient` | no valid observation in the current cycle (always right after a reset) | no current-cycle dollar value; `estimate_stage_reason` is `no_observation_yet`, `quota_moved_without_valid_cost` (quota moved, but prices were unknown or coverage too low), `no_active_window` or `preliminary_unavailable` |
| `preliminary` | ≥1 valid observation in the current cycle, but the current cycle does not pass the formal gates | `preliminary_estimate`, labelled "Preliminary estimate · for reference only" |
| `formal` | the current cycle's own valid observations pass the unchanged formal gates, and the formal estimate is available | `estimate`, with confidence |
| `unavailable` | window scope unknown | utilization only |

- **Formal estimate unchanged.** `estimate` is still the formal estimator
  over recent cycles (48 h / 21 d lookback, same gates, same median / MAD,
  same confidence), and it is not cleared on reset. The stage check runs the
  same `robustEstimate` with the same configuration, restricted to the
  current cycle's observations.
- **`historical_reference`.** While the current cycle is `insufficient` or
  `preliminary`, the existing formal estimate is republished as
  `historical_reference` (`source: recent_pooled_observations`), with its
  full capacity, confidence, sample count, span and lookback. It is labelled
  "Recent historical reference", never as the current cycle's estimate.
  - When the current cycle is `formal`, it is hidden
    (`reason: current_cycle_formal`).
  - When there is no recent formal estimate, it is unavailable
    (`reason: no_recent_formal_estimate`).
  - It is never averaged with the preliminary value.
- **Preliminary estimate.** It is display-only: computed when a view is
  rendered and never stored. It is the `robustEstimate` median over the
  current cycle's valid observations; from three observations on, the same
  MAD outlier rejection applies. It has no confidence level. Warnings
  (`single_observation`, `few_observations`, `small_utilization_span`) say
  how thin the data is.
- **Failure handling.** A failure while computing the stage only turns that
  window into `insufficient` / `preliminary_unavailable`. Usage handling and
  polling never call this code.

Screenshots (local CPA v7.3.11 integration run with the mock upstream,
including a simulated 5h reset): `docs/estimate-stages/`.

## Management API

All routes are exact paths under
`/v0/management/plugins/cpa-claude-quota-estimator/v1` and require the
management key:

- `GET status`
- `GET accounts`
- `GET windows?account=`
- `GET history?account=&window=`
- `GET observations?account=&window=`
- `GET prices`
- `POST refresh-quota`
- `POST prices/sync`

The UI lives at `/v0/resource/plugins/cpa-claude-quota-estimator/ui`. It is
static HTML with no data in it and calls the authenticated API.

## Build

Build inside the local `golang:1.26.8-bookworm` container:

```
docker run --rm --platform linux/amd64 -v "<repo>:/src" -w /src golang:1.26.8-bookworm \
  bash -c "tr -d '\r' < scripts/build-in-container.sh > /tmp/b.sh && bash /tmp/b.sh"
```

## Integration test (local only)

`bash scripts/integration-test.sh`, run from the project root, needs the
official CLIProxyAPI v7.3.11 `linux_amd64` release extracted to `.it/cpa/`.
The script:

- starts CPA in a throwaway container with a temporary config, key and database;
- loads `dist/*.so`;
- routes Claude requests to a local mock upstream (`.it/mock/main.go`);
- checks load and registration, the UI, auth rejection, usage and header
  samples, reconfigure, disable/enable, unload, and a clean exit.

## Install (not done; for review)

1. Copy `dist/cpa-claude-quota-estimator.so` into the CPA plugin directory
   (`/CLIProxyAPI/logs/plugins` on the target), next to the existing plugins.
2. Add under `plugins.configs` in `config.yaml`:

   ```yaml
   cpa-claude-quota-estimator:
     enabled: true
     database-path: /CLIProxyAPI/logs/plugins/cpa-claude-quota-estimator.sqlite
     # quota-poll-interval: 30m
     # models-dev-sync: false
   ```

3. Restart CPA. `config.yaml` changes on a bind mount may not reach the file
   watcher; `PATCH /v0/management/plugins/<id>/config` applies changes in place.
