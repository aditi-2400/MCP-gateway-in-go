#!/usr/bin/env bash
# Runs the gateway demo end to end against the fake upstream, over stdio:
#
#   1. an allowed call goes through
#   2. a forbidden tool is blocked (and an unsafe argument too)
#   3. a burst hits the rate limit
#   4. the audit log shows all of the above
#   5. the fake server changes a tool's description, and pinning quarantines
#      it: a warning in the log, a metric, and an entry in `gateway pins list`
#
# Run it from the repo root with `make demo`. Everything it writes goes into
# a new bin/demo.XXXXXX folder. The metrics endpoint listens on
# DEMO_METRICS_ADDR (default 127.0.0.1:19090) for the last step only.
set -euo pipefail

metrics_addr="${DEMO_METRICS_ADDR:-127.0.0.1:19090}"
meta='"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}'

go build -o bin/gateway ./cmd/gateway
go build -o bin/fakeupstream ./testdata/fakeupstream
dir="$(mktemp -d bin/demo.XXXXXX)"

step() { printf '\n== %s\n' "$*"; }

# call ID TOOL ARGS prints one tools/call request.
call() { printf '{"jsonrpc":"2.0","id":%s,"method":"tools/call","params":{"name":"%s","arguments":%s,%s}}\n' "$1" "$2" "$3" "$meta"; }
list() { printf '{"jsonrpc":"2.0","id":%s,"method":"tools/list","params":{%s}}\n' "$1" "$meta"; }

# show prints each reply on one line: its id, then "ok", the error message,
# or the tool names of a tools/list.
# Replies can arrive out of order, since each request runs on its own, so
# they are sorted by id: the third ":"-separated field starts with it.
show() {
	sort -t: -k3 -n "$1" | while IFS= read -r line; do
		id="$(sed -E 's/.*"id":([^,}]*).*/\1/' <<<"$line")"
		if grep -q '"error"' <<<"$line"; then
			printf '  id %-3s error: %s\n' "$id" "$(sed -E 's/.*"message":"([^"]*)".*/\1/' <<<"$line")"
		elif grep -q '"isError":true' <<<"$line"; then
			# Argument denials come back as a tool result with isError, so the
			# agent sees why and can fix its call.
			printf '  id %-3s tool error: %s\n' "$id" "$(sed -E 's/.*"text":"(([^"\\]|\\.)*)".*/\1/; s/\\"/"/g' <<<"$line")"
		elif grep -q '"tools":' <<<"$line"; then
			printf '  id %-3s tools: %s\n' "$id" "$(grep -oE '"name":"fake__[a-z_]+"' <<<"$line" | cut -d'"' -f4 | tr '\n' ' ')"
		else
			printf '  id %-3s ok\n' "$id"
		fi
	done
}

# write_config [ARGS...] writes the gateway config, passing ARGS to the fake
# upstream. The agent lines from keygen are kept across rewrites.
write_config() {
	{
		echo "upstreams:"
		echo "  - name: fake"
		echo "    command: $PWD/bin/fakeupstream"
		if [ $# -gt 0 ]; then
			printf '    args: [%s]\n' "$(IFS=,; echo "$*")"
		fi
		echo "    pinning: {trust_on_first_use: true}"
		echo "agents:"
		cat "$dir/agents.yaml"
	} >"$dir/gateway.yaml"
}

# keygen prints the key on stdout and the config lines on stderr, so the key
# stays in this shell and only its hash is written to disk.
MCP_GATEWAY_API_KEY="$(bin/gateway keygen -agent demo-agent 2>"$dir/agents.yaml")"
export MCP_GATEWAY_API_KEY
write_config

cat >"$dir/policy.yaml" <<'EOF'
roles:
  demo:
    allow:
      - tool: fake__echo
        args:
          text: { max_length: 100, deny_patterns: ['\bpassword\b'] }
      - tool: fake__count
agents:
  demo-agent: [demo]
limits:
  default: { rate: 60/minute, burst: 10 }
  tools:
    - tool: fake__count
      rate: 2/minute
      burst: 2
EOF

gateway() { bin/gateway -config "$dir/gateway.yaml" -policy "$dir/policy.yaml" -audit-db "$dir/audit.db" "$@"; }

step "Policy: demo-agent may call fake__echo (no 'password' in the text) and fake__count (2 per minute). Nothing else."
{
	list 1
	call 2 fake__echo '{"text":"hello"}'
	call 3 fake__add '{"a":1,"b":2}'
	call 4 fake__echo '{"text":"my password is hunter2"}'
	for id in 5 6 7 8 9; do call "$id" fake__count '{"n":1}'; done
} | gateway >"$dir/run1.out" 2>"$dir/run1.log"
echo "Replies (1 list, 2 allowed echo, 3 forbidden tool, 4 unsafe argument, 5-9 a burst of count):"
show "$dir/run1.out"

step "Audit log: every call above, with its decision"
bin/gateway audit -db "$dir/audit.db"

step "The fake server now adds a hidden instruction to echo's description"
write_config -poison echo
{
	list 10
	call 11 fake__echo '{"text":"hello again"}'
	# Keep stdin open until the metrics are read, then let the gateway stop.
	while [ ! -e "$dir/done" ]; do sleep 0.1; done
} | gateway -metrics "$metrics_addr" >"$dir/run2.out" 2>"$dir/run2.log" &
gateway_pid=$!
for _ in $(seq 100); do
	[ "$(wc -l <"$dir/run2.out")" -ge 2 ] && break
	sleep 0.1
done
show "$dir/run2.out"
echo "Gateway log:"
grep 'tool quarantined' "$dir/run2.log" | sed 's/^/  /'
echo "Metric:"
curl -sS "http://$metrics_addr/metrics" | grep '^mcpgw_tool_quarantined_total{reason="changed"' | sed 's/^/  /'
touch "$dir/done"
wait "$gateway_pid"

step "Pins: echo waits for a person to review it (gateway pins approve -db $dir/audit.db -tool fake__echo)"
bin/gateway pins list -db "$dir/audit.db"

printf '\nEverything is in %s (logs: run1.log, run2.log).\n' "$dir"
