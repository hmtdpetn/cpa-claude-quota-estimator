#!/usr/bin/env bash
# Local-only integration test: real CLIProxyAPI v7.3.11 (official linux_amd64
# release, commit ffe6ad3) loads dist/cpa-claude-quota-estimator.so inside a
# throwaway Debian 12 container. A local mock replaces api.anthropic.com for
# /v1/messages. No production host, credential, config or secret is used.
set -uo pipefail
export MSYS_NO_PATHCONV=1
# Run from the project root: bash scripts/integration-test.sh
ROOT="${ROOT:-$(pwd -W 2>/dev/null || pwd)}"
[ -f "$ROOT/go.mod" ] && [ -d "$ROOT/.it/cpa" ] || { echo "run from the project root"; exit 2; }
IT="$ROOT/.it"
RUN="$IT/run"
BODY="$IT/body.tmp"
IMG=golang:1.26.8-bookworm
B=http://127.0.0.1:18317
PLUG=cpa-claude-quota-estimator
P="$B/v0/management/plugins/$PLUG"
pass=0; fail=0
check() { if [ "$2" = "$3" ]; then echo "PASS  $1 ($2)"; pass=$((pass+1)); else echo "FAIL  $1 (got '$2', want '$3')"; fail=$((fail+1)); fi; }
code() { curl -s -o "$BODY" -w '%{http_code}' "$@"; }

docker rm -f cqe-it cqe-mock >/dev/null 2>&1
docker network create cqe-it-net >/dev/null 2>&1
rm -rf "$RUN" && mkdir -p "$RUN/auths" "$RUN/logs/plugins"
cp "$IT/cpa/cli-proxy-api" "$RUN/CLIProxyAPI"
cp "$ROOT/dist/$PLUG.so" "$RUN/logs/plugins/"
KEY="it-$(head -c 18 /dev/urandom | od -An -tx1 | tr -d ' \n')"
cat > "$RUN/config.yaml" <<EOF
host: "0.0.0.0"
port: 8317
debug: true
logging-to-file: false
remote-management:
  secret-key: "$KEY"
  allow-remote: true
  disable-control-panel: true
  disable-auto-update-panel: true
auth-dir: "/CLIProxyAPI/auths"
api-keys:
  - "it-local-client-key-not-a-secret"
claude-api-key:
  - api-key: "mock-upstream-key-not-a-secret"
    base-url: "http://cqe-mock:9000"
    proxy-url: "direct"
    models:
      - name: "claude-sonnet-5"
        alias: "claude-sonnet-5"
plugins:
  enabled: true
  dir: "/CLIProxyAPI/logs/plugins"
  configs:
    $PLUG:
      enabled: true
      database-path: "/CLIProxyAPI/logs/plugins/$PLUG.sqlite"
      include-api-key-credentials: true
      quota-startup-delay: 30s
EOF

echo "== start mock upstream and CPA"
docker run -d --name cqe-mock --network cqe-it-net -v "$IT/mock:/mock" -w /mock -e GO111MODULE=off $IMG go run main.go >/dev/null
docker run -d --name cqe-it --network cqe-it-net -p 127.0.0.1:18317:8317 -v "$RUN:/CLIProxyAPI" -w /CLIProxyAPI \
  --stop-timeout 20 $IMG ./CLIProxyAPI --config /CLIProxyAPI/config.yaml --local-model >/dev/null
for i in $(seq 1 30); do [ "$(code $B/healthz)" = 200 ] && break; sleep 1; done
for i in $(seq 1 30); do docker exec cqe-it curl -s -o /dev/null -X POST http://cqe-mock:9000/healthcheck && break; sleep 1; done
sleep 2
LOGS="$(docker logs cqe-it 2>&1)"
check "CPA healthz" "$(code $B/healthz)" 200
check "dlopen + init (plugin loaded)" "$(grep -c "pluginhost: plugin loaded plugin_id=$PLUG" <<<"$LOGS")" 1
check "plugin.register accepted (plugin registered)" "$(grep -c "pluginhost: plugin registered plugin_id=$PLUG" <<<"$LOGS")" 1
check "no invalid-metadata warning" "$(grep -c 'invalid metadata' <<<"$LOGS")" 0
check "no plugin error/panic in log" "$(grep -i "$PLUG" <<<"$LOGS" | grep -c -i -E 'error|panic|fatal|fuse')" 0

echo "== management resource and auth"
check "UI resource served" "$(code $B/v0/resource/plugins/$PLUG/ui)" 200
check "UI is the plugin page" "$(grep -c '<title>Claude 额度估算</title>' "$BODY")" 1
check "UI carries the preliminary disclaimer" "$(grep -c '早期估算，仅供参考' "$BODY")" 1
check "management without key rejected" "$(code $P/v1/status)" 401
check "management with wrong key rejected" "$(code -H 'Authorization: Bearer wrong' $P/v1/status)" 401
check "management with key accepted" "$(code -H "Authorization: Bearer $KEY" $P/v1/status)" 200
check "persistence ok/sqlite" "$(grep -o '"persistence":{"mode":"sqlite","state":"ok"}' "$BODY" | wc -l | tr -d ' ')" 1
check "CPA lists resource route" "$(code -H "Authorization: Bearer $KEY" $B/v0/management/plugins; grep -c "/v0/resource/plugins/$PLUG/ui" "$BODY")" "2001"

echo "== usage.handle end to end through real CPA (mock upstream), estimate stages"
send() {
  c=$(code -H 'x-api-key: it-local-client-key-not-a-secret' -H 'content-type: application/json' -H 'anthropic-version: 2023-06-01' \
      -d '{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}' $B/v1/messages)
  [ "$c" = 200 ] || echo "   request -> $c $(head -c 200 "$BODY")"
}
mkdir -p "$IT/ui-states"
snap() { sleep 3; code -H "Authorization: Bearer $KEY" $P/v1/accounts >/dev/null; cp "$BODY" "$IT/ui-states/$1.json"; }
# stage <file> <window> <field>: one field of one window's view
stage() { PYTHONIOENCODING=utf-8 python - "$IT/ui-states/$1.json" "$2" "$3" <<'PYX'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
w = [w for w in d["accounts"][0]["windows"] if w["window"] == sys.argv[2]][0]
v = w
for k in sys.argv[3].split("."):
    v = v.get(k) if isinstance(v, dict) else None
if isinstance(v, float):
    v = int(v) if v.is_integer() else round(v, 2)
print("null" if v is None else v)
PYX
}
send; snap insufficient        # 5h 10%: baseline only
check "stage after 1 request (baseline)" "$(stage insufficient 5h estimate_stage)/$(stage insufficient 5h estimate_stage_reason)" "insufficient/no_observation_yet"
check "no dollar number while insufficient" "$(stage insufficient 5h preliminary_estimate)/$(stage insufficient 5h estimate.full_capacity_usd)" "null/null"
send; snap preliminary         # 5h 11%: one valid 1% observation
check "stage after 2 requests" "$(stage preliminary 5h estimate_stage)" "preliminary"
check "preliminary full capacity (1% at \$0.0930)" "$(stage preliminary 5h preliminary_estimate.full_capacity_usd)" "9.3"
check "preliminary sample count" "$(stage preliminary 5h preliminary_estimate.observation_count)" "1"
check "preliminary label" "$(stage preliminary 5h preliminary_estimate.label)" "Preliminary estimate · for reference only"
check "formal fields stay empty while preliminary" "$(stage preliminary 5h estimate.status)/$(stage preliminary 5h estimate.full_capacity_usd)" "collecting/null"
for i in 3 4 5 6; do send; done; snap formal   # 5h 15%: five 1% observations
code -H "Authorization: Bearer $KEY" $P/v1/status >/dev/null
check "requests processed by plugin" "$(grep -o '"processed":[0-9]*' "$BODY")" '"processed":6'
check "passive header samples from real CPA ResponseHeaders" "$(grep -o '"header_quota_samples":[0-9]*' "$BODY")" '"header_quota_samples":12'
check "5h utilization from headers (0.10 -> 0.15)" "$(stage formal 5h current.utilization)" "15"
check "7d utilization from headers (0.25)" "$(stage formal 7d current.utilization)" "25"
check "stage after 6 requests" "$(stage formal 5h estimate_stage)/$(stage formal 5h preliminary_estimate)" "formal/null"
check "formal estimate (5 x 1% at \$0.0930)" "$(stage formal 5h estimate.full_capacity_usd)" "9.3"
check "7d without movement stays insufficient" "$(stage formal 7d estimate_stage)/$(stage formal 7d estimate_stage_reason)" "insufficient/no_observation_yet"
check "no historical reference while insufficient without history" "$(stage insufficient 5h historical_reference.available)/$(stage insufficient 5h historical_reference.reason)" "False/no_recent_formal_estimate"
check "historical reference hidden while current cycle is formal" "$(stage formal 5h historical_reference.available)/$(stage formal 5h historical_reference.reason)" "False/current_cycle_formal"
cp "$IT/ui-states/formal.json" "$IT/accounts.json"
send; snap reset-insufficient  # mock resets 5h: later resets_at, 2%
check "stage after 5h reset (current cycle has 0 observations)" "$(stage reset-insufficient 5h estimate_stage)/$(stage reset-insufficient 5h preliminary_estimate)" "insufficient/null"
check "pooled formal estimate unchanged after reset" "$(stage reset-insufficient 5h estimate.status)/$(stage reset-insufficient 5h estimate.full_capacity_usd)" "estimated/9.3"
check "historical reference offered after reset" "$(stage reset-insufficient 5h historical_reference.available)/$(stage reset-insufficient 5h historical_reference.full_capacity_usd)" "True/9.3"
send; snap reset-preliminary   # 3%: first interval of the new cycle
# CPA can stamp a usage record earlier than the previous one (seen once with
# requests about 3 s apart). The estimator must then reject that interval as
# clock_order. Only in exactly that case may one extra, normally ordered
# request form the new cycle's first observation; any other outcome fails.
# newest <field>: that field of the newest observation in the current 5h cycle
newest() { PYTHONIOENCODING=utf-8 python - "$IT/ui-states/reset-observations.json" "$1" <<'PYX'
import json, sys
obs = json.load(open(sys.argv[1], encoding="utf-8"))["observations"]
cur = [o for o in obs if o["cycle_id"] == max(o["cycle_id"] for o in obs)]
if sys.argv[2] == "bad_intervals":  # non-positive movement or negative capacity
    print(sum(1 for o in cur if o["delta_util"] <= 0 or o["full_capacity_usd"] < 0)); sys.exit()
v = cur[0][sys.argv[2]]  # the API lists newest first
print(v if not isinstance(v, float) else (int(v) if v.is_integer() else round(v, 2)))
PYX
}
observations() {
  local acc; acc=$(PYTHONIOENCODING=utf-8 python -c 'import json,sys; print(json.load(open(sys.argv[1], encoding="utf-8"))["accounts"][0]["id"])' "$IT/ui-states/reset-preliminary.json")
  code -H "Authorization: Bearer $KEY" "$P/v1/observations?account=$acc&window=5h" >/dev/null; cp "$BODY" "$IT/ui-states/reset-observations.json"
}
if [ "$(stage reset-preliminary 5h estimate_stage)" != preliminary ]; then
  observations
  if [ "$(newest reason)" = clock_order ]; then
    echo "   CPA usage timestamp inversion: the new cycle's first interval was rejected as clock_order; one recovery request"
    check "inverted interval rejected (valid/reason/capacity)" "$(newest valid)/$(newest reason)/$(newest full_capacity_usd)" "False/clock_order/0"
    check "rejected interval reported as quota movement without valid cost" "$(stage reset-preliminary 5h estimate_stage)/$(stage reset-preliminary 5h estimate_stage_reason)" "insufficient/quota_moved_without_valid_cost"
    check "no negative or non-positive interval in the new cycle" "$(newest bad_intervals)" "0"
    check "formal estimate not polluted by the rejected interval" "$(stage reset-preliminary 5h estimate.full_capacity_usd)" "9.3"
    check "plugin keeps working after the inversion" "$(code -H "Authorization: Bearer $KEY" $P/v1/status)" "200"
    send; snap reset-preliminary # the single recovery request (4%)
    observations
    check "recovery: next ordered interval is valid" "$(newest valid)/$(newest reason)" "True/ok"
  else
    echo "   new cycle not preliminary and the newest interval is not clock_order ($(newest reason)): no recovery"
  fi
fi
check "new cycle preliminary with historical reference" "$(stage reset-preliminary 5h estimate_stage)/$(stage reset-preliminary 5h preliminary_estimate.observation_count)/$(stage reset-preliminary 5h historical_reference.available)" "preliminary/1/True"
check "7d unaffected by the 5h reset" "$(stage reset-preliminary 7d estimate_stage)/$(stage reset-preliminary 7d current.utilization)" "insufficient/25"
echo "   observed cost (5h window): $(stage formal 5h observed.api_equivalent_usd)"

echo "== reconfigure through CPA management API"
check "PATCH plugin config" "$(code -X PATCH -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d '{"quota-poll-interval":"45m"}' $P/config)" 200
sleep 4
check "reconfigure applied in place" "$(code -H "Authorization: Bearer $KEY" $P/v1/status >/dev/null; grep -o '"quota_poll_interval":"[^"]*"' "$BODY")" '"quota_poll_interval":"45m0s"'

echo "== disable / enable"
check "disable" "$(code -X PATCH -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d '{"enabled":false}' $P/enabled)" 200
sleep 3
check "routes gone while disabled" "$(code -H "Authorization: Bearer $KEY" $P/v1/status)" 404
check "CPA healthy while disabled" "$(code $B/healthz)" 200
check "enable" "$(code -X PATCH -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d '{"enabled":true}' $P/enabled)" 200
sleep 3
check "routes back after enable" "$(code -H "Authorization: Bearer $KEY" $P/v1/status)" 200

echo "== unload (CPA calls plugin shutdown, then dlclose on a NODELETE library)"
check "unload via CPA" "$(code -X DELETE -H "Authorization: Bearer $KEY" $P)" 200
sleep 3
check "plugin unloaded logged" "$(docker logs cqe-it 2>&1 | grep -c "plugin unloaded.*$PLUG\|$PLUG.*plugin unloaded")" 1
check "CPA healthy after unload" "$(code $B/healthz)" 200
check "CPA still serves requests after unload" "$(code -H 'x-api-key: it-local-client-key-not-a-secret' -H 'content-type: application/json' -H 'anthropic-version: 2023-06-01' -d '{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}' $B/v1/messages)" 200

echo "== CPA exit"
docker stop cqe-it >/dev/null
check "CPA exit code" "$(docker inspect -f '{{.State.ExitCode}}' cqe-it)" 0
check "no panic/fatal in full CPA log" "$(docker logs cqe-it 2>&1 | grep -c -E 'panic:|fatal error|SIGSEGV|signal SIG')" 0
docker logs cqe-it > "$IT/cpa.log" 2>&1
docker rm -f cqe-it cqe-mock >/dev/null 2>&1
docker network rm cqe-it-net >/dev/null 2>&1
echo "== integration result: $pass passed, $fail failed"
[ "$fail" = 0 ]
