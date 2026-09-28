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
check "management without key rejected" "$(code $P/v1/status)" 401
check "management with wrong key rejected" "$(code -H 'Authorization: Bearer wrong' $P/v1/status)" 401
check "management with key accepted" "$(code -H "Authorization: Bearer $KEY" $P/v1/status)" 200
check "persistence ok/sqlite" "$(grep -o '"persistence":{"mode":"sqlite","state":"ok"}' "$BODY" | wc -l | tr -d ' ')" 1
check "CPA lists resource route" "$(code -H "Authorization: Bearer $KEY" $B/v0/management/plugins; grep -c "/v0/resource/plugins/$PLUG/ui" "$BODY")" "2001"

echo "== usage.handle end to end through real CPA (mock upstream)"
for i in 1 2 3 4 5 6; do
  c=$(code -H 'x-api-key: it-local-client-key-not-a-secret' -H 'content-type: application/json' -H 'anthropic-version: 2023-06-01' \
      -d '{"model":"claude-sonnet-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}' $B/v1/messages)
  [ "$c" = 200 ] || echo "   request $i -> $c $(head -c 200 "$BODY")"
done
sleep 4
code -H "Authorization: Bearer $KEY" $P/v1/accounts >/dev/null
cp "$BODY" "$IT/accounts.json"
check "requests processed by plugin" "$(code -H "Authorization: Bearer $KEY" $P/v1/status >/dev/null; grep -o '"processed":[0-9]*' "$BODY")" '"processed":6'
check "passive header samples from real CPA ResponseHeaders" "$(grep -o '"header_quota_samples":[0-9]*' "$BODY")" '"header_quota_samples":12'
check "5h utilization from headers (0.10 -> 0.15)" "$(grep -o '"window":"5h"[^{]*"current":{[^}]*' "$IT/accounts.json" | grep -o '"utilization":[0-9.]*' | head -1)" '"utilization":15'
check "7d utilization from headers (0.25)" "$(grep -o '"window":"7d"[^{]*"current":{[^}]*' "$IT/accounts.json" | grep -o '"utilization":[0-9.]*' | head -1)" '"utilization":25'
check "estimate formed (5 x 1% at \$0.0930)" "$(grep -o '"full_capacity_usd":[0-9.]*' "$IT/accounts.json" | head -1 | cut -c1-25)" '"full_capacity_usd":9.300'
echo "   observed cost (5h window): $(grep -o '"api_equivalent_usd":[0-9.]*' "$IT/accounts.json" | head -1)"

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
