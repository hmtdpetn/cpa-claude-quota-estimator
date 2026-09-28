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

3. Load the plugin through CPA's plugin reload, or restart CPA.
