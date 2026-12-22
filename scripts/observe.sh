#!/usr/bin/env bash
# Runs the gateway over HTTP with metrics and traces on, and sends it a steady
# mix of traffic for the dashboard in deploy/observability. Start that stack
# first with `make observe`, then run this with `make observe-run`.
#
# Two upstreams, both the fake server:
#   fake    gets allowed calls, calls with a denied argument, a tool no rule
#           allows, an unknown tool, and more count calls than its rate
#           limit lets through.
#   crashy  exits whenever its add tool is called, which happens every 30s,
#           and is restarted. After the first minute it comes back with a
#           hidden instruction in echo's description, so pinning quarantines
#           echo.
#
# OBSERVE_SECONDS (default 300) says how long to run; Ctrl+C stops it early.
# The gateway listens on OBSERVE_HTTP_ADDR (127.0.0.1:8080) and serves
# metrics on 127.0.0.1:9090, where deploy/observability/prometheus.yml
# looks for them.
set -euo pipefail

seconds="${OBSERVE_SECONDS:-300}"
http_addr="${OBSERVE_HTTP_ADDR:-127.0.0.1:8080}"
metrics_addr="127.0.0.1:9090"
meta='"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}'

go build -o bin/gateway ./cmd/gateway
go build -o bin/fakeupstream ./testdata/fakeupstream
dir="$(mktemp -d bin/observe.XXXXXX)"
marker="$dir/poison"

# keygen prints the key on stdout and the config lines on stderr, so the key
# stays in this shell and only its hash is written to disk.
api_key="$(bin/gateway keygen -agent observer 2>"$dir/agents.yaml")"

cat >"$dir/gateway.yaml" <<EOF
upstreams:
  - name: fake
    command: $PWD/bin/fakeupstream
    pinning: {trust_on_first_use: true}
  - name: crashy
    command: sh
    # Starts the fake server, with echo poisoned once the marker file exists.
    args: ["-c", 'if [ -e "\$0" ]; then exec "\$1" -crash-on add -poison echo; else exec "\$1" -crash-on add; fi', "$marker", "$PWD/bin/fakeupstream"]
    pinning: {trust_on_first_use: true}
agents:
$(cat "$dir/agents.yaml")
EOF

cat >"$dir/policy.yaml" <<'EOF'
roles:
  observer:
    allow:
      - tool: fake__echo
        args:
          text: { max_length: 100, deny_patterns: ['\bpassword\b'] }
      - tool: fake__count
      - tool: crashy__*
agents:
  observer: [observer]
limits:
  default: { rate: 600/minute, burst: 50 }
  tools:
    - tool: fake__count
      rate: 30/minute
      burst: 5
EOF

OTEL_EXPORTER_OTLP_ENDPOINT="http://127.0.0.1:4318" MCP_GATEWAY_API_KEY="$api_key" \
	bin/gateway -config "$dir/gateway.yaml" -policy "$dir/policy.yaml" -audit-db "$dir/audit.db" \
	-http "$http_addr" -metrics "$metrics_addr" -trace </dev/null 2>"$dir/gateway.log" &
gateway_pid=$!
trap 'kill "$gateway_pid" 2>/dev/null; wait "$gateway_pid" 2>/dev/null || true' EXIT

for _ in $(seq 100); do
	grep -q 'http listening' "$dir/gateway.log" && break
	kill -0 "$gateway_pid" 2>/dev/null || { cat "$dir/gateway.log"; exit 1; }
	sleep 0.1
done

# post METHOD NAME BODY sends one request. The API key goes to curl on stdin,
# so it never shows up in the process list.
post() {
	printf 'header = "Authorization: Bearer %s"\n' "$api_key" | curl -sS -o /dev/null -K - \
		-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
		-H 'MCP-Protocol-Version: 2026-07-28' -H "Mcp-Method: $1" ${2:+-H "Mcp-Name: $2"} \
		--data "$3" "http://$http_addr/mcp" || true
}
call() { post tools/call "$1" "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2,$meta}}"; }

echo "Gateway on http://$http_addr/mcp, metrics on http://$metrics_addr/metrics, files in $dir"
echo "Dashboard: http://localhost:3000   Traces: http://localhost:16686/search?service=mcp-gateway"
echo "Sending traffic for ${seconds}s (Ctrl+C stops)..."
post tools/list "" "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\",\"params\":{$meta}}"

start=$SECONDS
next_crash=$((start + 30))
tick=0
while ((SECONDS - start < seconds)); do
	call fake__echo '{"text":"hello"}'
	call fake__echo '{"text":"hello"}'
	call fake__count '{"n":3}'
	call crashy__echo '{"text":"hi"}'
	if ((tick % 5 == 0)); then call fake__echo '{"text":"my password is hunter2"}'; fi
	if ((tick % 7 == 0)); then call fake__add '{"a":1,"b":2}'; fi
	if ((tick % 11 == 0)); then call fake__made_up '{}'; fi
	if ((SECONDS >= next_crash)); then
		if ((SECONDS - start >= 60)); then touch "$marker"; fi
		call crashy__add '{"a":1,"b":2}' # crashes crashy; never retried
		next_crash=$((SECONDS + 30))
	fi
	tick=$((tick + 1))
	sleep 0.2
done
echo "Done. Gateway log: $dir/gateway.log"
