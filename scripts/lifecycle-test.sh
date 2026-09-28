#!/usr/bin/env bash
# Local-only lifecycle test against the official CLIProxyAPI v7.3.11 linux_amd64
# release. Each scenario runs on its own `docker network --internal` (no
# internet). CPA's global proxy-url points at a mock CONNECT proxy that counts
# the plugin's quota polls to api.anthropic.com:443 and forwards nothing.
# Credentials are fake; nothing touches production.
#
#   A  plugins.configs.<id>.enabled: false by editing config.yaml
#   B  PATCH /v0/management/plugins/<id>/enabled {"enabled":false}
#   C  DELETE /v0/management/plugins/<id> while a quota request is in flight
#   D  PATCH plugin config {"quota-polling-enabled": false} (control)
#
# Run from the project root: bash scripts/lifecycle-test.sh
set -uo pipefail
export MSYS_NO_PATHCONV=1
ROOT="$(pwd -W 2>/dev/null || pwd)"
[ -f "$ROOT/go.mod" ] && [ -f "$ROOT/.it/lifecycle-mock" ] || { echo "run from project root after building .it/lifecycle-mock"; exit 2; }
IT="$ROOT/.it"
OUT="$IT/lifecycle"
IMG=golang:1.26.8-bookworm
PLUG=cpa-claude-quota-estimator
LONG_MIN=${LONG_MIN:-57}
rm -rf "$OUT" && mkdir -p "$OUT"

setup() { # name hold_seconds
  local n=$1 hold=$2 dir="$OUT/$1/stage"
  docker rm -f "cqe-lc-$n" "cqe-lc-$n-mock" >/dev/null 2>&1
  docker network rm "cqe-lc-$n" >/dev/null 2>&1
  docker network create --internal "cqe-lc-$n" >/dev/null
  mkdir -p "$dir/auths" "$dir/logs/plugins"
  cp "$IT/cpa/cli-proxy-api" "$dir/CLIProxyAPI"
  cp "$ROOT/dist/$PLUG.so" "$dir/logs/plugins/"
  local key="lc-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  echo "$key" > "$OUT/$n/key"
  cat > "$dir/auths/claude-it-fake.json" <<'EOF'
{"type":"claude","email":"it-fake-user@example.invalid","access_token":"it-fake-access-token-not-real","refresh_token":"it-fake-refresh-token-not-real","expired":"2099-01-01T00:00:00Z","last_refresh":"2026-09-28T00:00:00Z","disabled":false}
EOF
  cat > "$dir/config.yaml" <<EOF
host: "0.0.0.0"
port: 8317
debug: true
logging-to-file: false
proxy-url: "http://mock:9001"
remote-management:
  secret-key: "$key"
  allow-remote: true
  disable-control-panel: true
  disable-auto-update-panel: true
auth-dir: "/CLIProxyAPI/auths"
api-keys:
  - "lc-client-key-not-a-secret"
claude-api-key:
  - api-key: "lc-upstream-key-not-a-secret"
    base-url: "http://mock:9000"
    proxy-url: "direct"
    prefix: "lc"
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
      quota-startup-delay: 30s
      quota-poll-interval: 15m
      quota-poll-idle-stop: 45m
      include-api-key-credentials: true
EOF
  docker create --name "cqe-lc-$n-mock" --network "cqe-lc-$n" --network-alias mock -e HOLD_FIRST_SECONDS="$hold" $IMG bash -c "chmod +x /lifecycle-mock && exec /lifecycle-mock" >/dev/null
  docker cp "$IT/lifecycle-mock" "cqe-lc-$n-mock:/lifecycle-mock" >/dev/null
  docker start "cqe-lc-$n-mock" >/dev/null
  docker create --name "cqe-lc-$n" --network "cqe-lc-$n" -w /CLIProxyAPI --stop-timeout 20 $IMG bash -c "chmod +x ./CLIProxyAPI && exec ./CLIProxyAPI --config /CLIProxyAPI/config.yaml --local-model" >/dev/null
  docker cp "$dir/." "cqe-lc-$n:/CLIProxyAPI" >/dev/null
  docker start "cqe-lc-$n" >/dev/null
}

# helpers, all executed inside the scenario's CPA container
x()        { docker exec "cqe-lc-$1" bash -c "$2"; }
key()      { cat "$OUT/$1/key"; }
mcode()    { x "$1" "curl -s -o /tmp/b -w '%{http_code}' -H 'Authorization: Bearer $(key $1)' -X ${3:-GET} ${4:+-H 'Content-Type: application/json' -d '$4'} http://127.0.0.1:8317$2"; }
mbody()    { x "$1" "cat /tmp/b"; }
status()   { x "$1" "curl -s -H 'Authorization: Bearer $(key $1)' http://127.0.0.1:8317/v0/management/plugins/$PLUG/v1/status"; }
uicode()   { x "$1" "curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8317/v0/resource/plugins/$PLUG/ui"; }
usage()    { x "$1" "curl -s -o /dev/null -w '%{http_code}' -H 'x-api-key: lc-client-key-not-a-secret' -H 'content-type: application/json' -H 'anthropic-version: 2023-06-01' -d '{\"model\":\"lc/claude-sonnet-5\",\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}' http://127.0.0.1:8317/v1/messages"; }
sqlfds()   { x "$1" "ls -l /proc/1/fd 2>/dev/null | grep -c 'sqlite' || true"; }
connects() { docker logs "cqe-lc-$1-mock" 2>&1 | grep -c ' CONNECT #[0-9]* api.anthropic.com' || true; }
mocklog()  { docker logs "cqe-lc-$1-mock" 2>&1; }
cpalog()   { docker logs "cqe-lc-$1" 2>&1; }
fetchlogs(){ cpalog "$1" | grep -c 'claude quota fetch failed' || true; }
field()    { grep -o "\"$2\":[^,}]*" <<<"$3" | head -1; }
now()      { date -u +%H:%M:%S; }
say()      { echo "[$(now)] [$1] $2" | tee -a "$OUT/$1/timeline.txt"; }

wait_ready() {
  local n=$1
  for i in $(seq 1 60); do [ "$(x "$n" "curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8317/healthz" 2>/dev/null)" = 200 ] && break; sleep 1; done
  for i in $(seq 1 30); do cpalog "$n" | grep -q "plugin registered plugin_id=$PLUG" && break; sleep 1; done
  cpalog "$n" | grep -q "plugin registered plugin_id=$PLUG" && say "$n" "CPA up; plugin loaded+registered" || say "$n" "ERROR plugin not registered"
  for i in $(seq 1 150); do [ "$(connects "$n")" -ge 1 ] && break; sleep 1; done
  say "$n" "quota poll #1 seen at proxy (CONNECTs=$(connects "$n")) target=$(mocklog "$n" | grep -o 'CONNECT #1 [^ ]*' | cut -d' ' -f3)"
}

before_change() {
  local n=$1
  for i in 1 2; do usage "$n" >/dev/null; done
  sleep 3
  local s; s=$(status "$n")
  say "$n" "enabled state: usage processed=$(field x processed "$s") polling=$(field x polling "$s") persistence=$(grep -o '"persistence":{[^}]*}' <<<"$s") sqlite_fds=$(sqlfds "$n")"
}

while_disabled() {
  local n=$1
  sleep 5
  say "$n" "after disable: plugin API=$(mcode "$n" /v0/management/plugins/$PLUG/v1/status) ui=$(uicode "$n") sqlite_fds=$(sqlfds "$n") 'plugin unloaded' log lines=$(cpalog "$n" | grep -c "plugin unloaded" || true)"
  mcode "$n" /v0/management/plugins >/dev/null
  say "$n" "CPA plugin list entry: $(mbody "$n" | grep -o '"id":"'$PLUG'"[^{]*"effective_enabled":[a-z]*' | sed 's/"config_fields".*//' | head -c 200)"
  local c=""; for i in 1 2 3; do c="$c $(usage "$n")"; done
  say "$n" "3 model requests while disabled -> HTTP$c"
}

long_watch() { # name disabled_at_epoch
  local n=$1
  local t1; t1=$(date +%s)
  mocklog "$n" | grep -q 'CONNECT #1 ' && true
  for i in $(seq 1 200); do mocklog "$n" | grep -q -E 'CONNECT #1 (closed|released)' && break; sleep 3; done
  say "$n" "in-flight request #1: $(mocklog "$n" | grep -o -E 'CONNECT #1 (closed by client while held|released by mock[^)]*\))')"
  sleep 3
  say "$n" "plugin processed result of in-flight #1 after the change: 'claude quota fetch failed' log lines=$(fetchlogs "$n") sqlite_fds=$(sqlfds "$n")"
  local marks=(17 32 47 $LONG_MIN)
  local start; start=$(date -u -d "$(mocklog "$n" | grep ' CONNECT #1 ' | head -1 | cut -c1-8)" +%s 2>/dev/null || date +%s)
  for m in "${marks[@]}"; do
    local target=$((start + m*60))
    while [ "$(date +%s)" -lt "$target" ]; do sleep 20; done
    say "$n" "t+${m}m since poll #1: CONNECTs=$(connects "$n") fetch-log lines=$(fetchlogs "$n") sqlite_fds=$(sqlfds "$n") wal_mtime=$(x "$n" "stat -c %y /CLIProxyAPI/logs/plugins/$PLUG.sqlite-wal 2>/dev/null | cut -c12-19")"
  done
  say "$n" "proxy log: $(mocklog "$n" | grep -E 'CONNECT|NON' | tr '\n' ';')"
}

finish() {
  local n=$1
  docker stop "cqe-lc-$n" >/dev/null
  say "$n" "CPA exit code=$(docker inspect -f '{{.State.ExitCode}}' cqe-lc-$n) panic/fatal lines=$(cpalog "$n" | grep -c -E 'panic:|fatal error|SIGSEGV' || true)"
  cpalog "$n" > "$OUT/$n/cpa.log"; mocklog "$n" > "$OUT/$n/mock.log"
  docker rm -f "cqe-lc-$n" "cqe-lc-$n-mock" >/dev/null 2>&1
  docker network rm "cqe-lc-$n" >/dev/null 2>&1
}

scenario_A() {
  setup A 120; wait_ready A; before_change A
  x A "sed '/^    $PLUG:/{n;s/enabled: true/enabled: false/}' config.yaml > /tmp/c && cat /tmp/c > config.yaml"
  say A "edited config.yaml: plugins.configs.$PLUG.enabled -> false"
  for i in $(seq 1 30); do cpalog A | grep -q 'config file changed' && break; sleep 1; done
  say A "CPA reload seen=$(cpalog A | grep -c 'config file changed' || true); plugin.reconfigure is not sent to disabled plugins"
  while_disabled A; long_watch A
  x A "sed '/^    $PLUG:/{n;s/enabled: false/enabled: true/}' config.yaml > /tmp/c && cat /tmp/c > config.yaml"
  say A "re-enabled via config.yaml"; sleep 45
  local s; s=$(status A)
  say A "after re-enable: CONNECTs=$(connects A) polling=$(field x polling "$s") usage processed=$(field x processed "$s") (2 = only requests sent while enabled)"
  finish A
}

scenario_B() {
  setup B 120; wait_ready B; before_change B
  say B "PATCH enabled=false -> $(mcode B /v0/management/plugins/$PLUG/enabled PATCH '{"enabled":false}') $(mbody B)"
  while_disabled B; long_watch B
  say B "PATCH enabled=true -> $(mcode B /v0/management/plugins/$PLUG/enabled PATCH '{"enabled":true}')"; sleep 45
  local s; s=$(status B)
  say B "after re-enable: CONNECTs=$(connects B) polling=$(field x polling "$s") usage processed=$(field x processed "$s") (2 = only requests sent while enabled)"
  finish B
}

scenario_C() {
  setup C 120; wait_ready C; before_change C
  say C "files before: $(x C "ls /CLIProxyAPI/logs/plugins | tr '\n' ' '") config entry lines=$(x C "grep -c '$PLUG:' config.yaml")"
  local t0 t1; t0=$(date +%s%N)
  local code; code=$(mcode C /v0/management/plugins/$PLUG DELETE)
  t1=$(date +%s%N)
  say C "DELETE -> $code in $(( (t1-t0)/1000000 )) ms: $(mbody C)"
  sleep 3
  say C "after DELETE: 'plugin unloaded' log=$(cpalog C | grep -c 'plugin unloaded' || true) sqlite_fds=$(sqlfds C) plugin API=$(mcode C /v0/management/plugins/$PLUG/v1/status) ui=$(uicode C)"
  say C "files after: $(x C "ls /CLIProxyAPI/logs/plugins | tr '\n' ' '") config entry lines=$(x C "grep -c '$PLUG:' config.yaml")"
  local c=""; for i in 1 2; do c="$c $(usage C)"; done
  say C "2 model requests after DELETE -> HTTP$c"
  local fl; fl=$(fetchlogs C)
  for i in $(seq 1 60); do mocklog C | grep -q -E 'CONNECT #1 (closed|released)' && break; sleep 3; done
  say C "in-flight request #1: $(mocklog C | grep -o -E 'CONNECT #1 (closed by client while held|released by mock[^)]*\))')"
  sleep 60
  say C "60s after in-flight ended: CONNECTs=$(connects C) plugin fetch-log lines $fl -> $(fetchlogs C) healthz=$(x C "curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8317/healthz") model request=$(usage C)"
  finish C
}

scenario_D() {
  setup D 0; wait_ready D; before_change D
  say D "PATCH config quota-polling-enabled=false -> $(mcode D /v0/management/plugins/$PLUG/config PATCH '{"quota-polling-enabled":false}')"
  sleep 5
  local s; s=$(status D)
  say D "after: polling=$(field x polling "$s") plugin API=200 sqlite_fds=$(sqlfds D) model request=$(usage D)"
  sleep 3; s=$(status D); say D "usage still processed=$(field x processed "$s")"
  local start; start=$(date -u -d "$(mocklog D | grep ' CONNECT #1 ' | head -1 | cut -c1-8)" +%s)
  while [ "$(date +%s)" -lt $((start + LONG_MIN*60)) ]; do sleep 30; status D >/dev/null; done # keep activity, rule out idle pause
  say D "t+${LONG_MIN}m: CONNECTs=$(connects D) (1 = no poll after the change) polling=$(field x polling "$(status D)")"
  finish D
}

for s in ${SCENARIOS:-A B C D}; do "scenario_$s" > "$OUT/$s.out" 2>&1 & done
wait
echo "== lifecycle test finished"
for n in ${SCENARIOS:-A B C D}; do echo "---- $n"; cat "$OUT/$n/timeline.txt"; echo "(stderr)"; grep -v "^\[" "$OUT/$n.out" | head -5; done
