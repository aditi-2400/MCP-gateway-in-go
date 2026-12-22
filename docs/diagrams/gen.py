"""Draws the gateway's flowcharts as SVG. Standard library only.

Run from the repo root: python3 docs/diagrams/gen.py docs/diagrams
The Mermaid blocks in README.md and PROGRESS.md show the same flows; update
both when a flow changes.

A diagram is a title, a list of rows (each row is one or more boxes, top to
bottom), and side boxes attached to a box in the main column (left or right,
joined by a dashed arrow).
"""
import sys
from html import escape

STYLES = {
    "client":    ("#f3f4f6", "#4b5563"),
    "transport": ("#dbeafe", "#1d4ed8"),
    "check":     ("#fef3c7", "#b45309"),
    "router":    ("#dcfce7", "#15803d"),
    "resilience":("#fce7f3", "#be185d"),
    "upstream":  ("#ede9fe", "#6d28d9"),
    "storage":   ("#ccfbf1", "#0f766e"),
    "refusal":   ("#ffffff", "#dc2626"),
}
LEGEND = [("client", "client"), ("transport", "transport"), ("check", "gateway checks"),
          ("router", "routing"), ("resilience", "resilience"), ("upstream", "MCP servers"),
          ("storage", "records"), ("refusal", "call stopped here")]

W = 940
MAIN_W, SIDE_W = 270, 220
CX = W // 2
LINE = 16
ROW_GAP = 46
HALO = 'stroke="#ffffff" stroke-width="4" paint-order="stroke"'  # keeps labels readable over lines
FONT = "-apple-system, 'Segoe UI', Helvetica, Arial, sans-serif"


def box_h(node):
    return 22 + LINE * (1 + len(node.get("sub", [])))


def draw_box(out, x, y, w, node):
    fill, stroke = STYLES[node["kind"]]
    h = box_h(node)
    dash = ' stroke-dasharray="6 4"' if node["kind"] == "refusal" else ""
    out.append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="10" fill="{fill}" stroke="{stroke}" stroke-width="2"{dash}/>')
    title_color = stroke if node["kind"] == "refusal" else "#111827"
    out.append(f'<text x="{x + w / 2}" y="{y + 24}" text-anchor="middle" font-weight="700" font-size="14" fill="{title_color}">{escape(node["title"])}</text>')
    for i, line in enumerate(node.get("sub", [])):
        out.append(f'<text x="{x + w / 2}" y="{y + 24 + LINE * (i + 1)}" text-anchor="middle" font-size="12" fill="#374151">{escape(line)}</text>')
    return h


def arrow(out, x1, y1, x2, y2, dashed=False, color="#374151", label=None, label_side="right"):
    dash = ' stroke-dasharray="5 4"' if dashed else ""
    marker = "url(#arrow-red)" if color == "#dc2626" else ("url(#arrow-teal)" if color == "#0f766e" else "url(#arrow)")
    out.append(f'<line x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}" stroke="{color}" stroke-width="2"{dash} marker-end="{marker}"/>')
    if label:
        mx, my = (x1 + x2) / 2, (y1 + y2) / 2
        if x1 == x2:  # vertical: label beside the line
            anchor = "start" if label_side == "right" else "end"
            lx = mx + 8 if label_side == "right" else mx - 8
            out.append(f'<text x="{lx}" y="{my + 4}" text-anchor="{anchor}" font-size="11" fill="#6b7280" font-style="italic" {HALO}>{escape(label)}</text>')
        else:  # horizontal: label above the line
            out.append(f'<text x="{mx}" y="{my - 7}" text-anchor="middle" font-size="11" fill="{color}" font-style="italic" {HALO}>{escape(label)}</text>')


def render(diagram):
    out = []
    y = 64
    placed = []  # per row: list of (x, y, w, h)
    for row in diagram["rows"]:
        nodes = row["nodes"]
        n = len(nodes)
        w = MAIN_W if n == 1 else min(MAIN_W, (W - 2 * 240 - 20 * (n - 1)) // n if n > 2 else 230)
        total = n * w + (n - 1) * 24
        x0 = CX - total / 2
        h = max(box_h(nd) for nd in nodes)
        boxes = []
        for i, nd in enumerate(nodes):
            x = x0 + i * (w + 24)
            nd = dict(nd)
            draw_box(out, x, y, w, nd)
            boxes.append((x, y, w, h))
        # side boxes, vertically centered on the row
        for side in ("left", "right"):
            for k, sn in enumerate(row.get(side, [])):
                sh = box_h(sn)
                sy = y + h / 2 - sh / 2 + k * (sh + 10)
                sx = 20 if side == "left" else W - 20 - SIDE_W
                draw_box(out, sx, sy, SIDE_W, sn)
                main_x, main_w = boxes[0][0], sum(b[2] for b in boxes) + 24 * (n - 1)
                color = "#dc2626" if sn["kind"] == "refusal" else "#0f766e"
                ay = sy + sh / 2
                if side == "left":
                    arrow(out, main_x, ay, sx + SIDE_W + 4, ay, dashed=True, color=color, label=sn.get("edge"))
                else:
                    arrow(out, main_x + main_w, ay, sx - 4, ay, dashed=True, color=color, label=sn.get("edge"))
        placed.append((boxes, row.get("edge")))
        y += h + ROW_GAP
    # arrows between rows
    for (top, edge), (bottom, _) in zip(placed, placed[1:]):
        tops = [(x + w / 2, y + h) for x, y, w, h in top]
        bots = [(x + w / 2, y) for x, y, w, h in bottom]
        if len(tops) == 1 and len(bots) == 1:
            arrow(out, tops[0][0], tops[0][1], bots[0][0], bots[0][1] - 4, label=edge)
        elif len(tops) == 1:
            for bx, by in bots:
                arrow(out, tops[0][0], tops[0][1], bx, by - 4)
            if edge:  # in the open space between the diverging arrows
                out.append(f'<text x="{tops[0][0]}" y="{bots[0][1] - 8}" text-anchor="middle" font-size="11" fill="#6b7280" font-style="italic" {HALO}>{escape(edge)}</text>')
        else:
            for tx, ty in tops:
                arrow(out, tx, ty, bots[0][0], bots[0][1] - 4)
            if edge:
                out.append(f'<text x="{bots[0][0] + 8}" y="{bots[0][1] - 14}" font-size="11" fill="#6b7280" font-style="italic">{escape(edge)}</text>')
    # footnote
    if diagram.get("note"):
        out.append(f'<text x="{CX}" y="{y - 10}" text-anchor="middle" font-size="12" fill="#4b5563">{escape(diagram["note"])}</text>')
        y += 14
    # legend: only the kinds this diagram uses
    used = {nd["kind"] for r in diagram["rows"] for nd in r["nodes"] + r.get("left", []) + r.get("right", [])}
    items = [(k, t) for k, t in LEGEND if k in used]
    # Legend in an even grid, wrapping to a new line when it runs out of room.
    col_w = 150
    per_row = (W - 40) // col_w
    ly = y + 6
    for i, (k, t) in enumerate(items):
        lx = 20 + (i % per_row) * col_w
        row_y = ly + (i // per_row) * 22
        fill, stroke = STYLES[k]
        dash = ' stroke-dasharray="4 3"' if k == "refusal" else ""
        out.append(f'<rect x="{lx}" y="{row_y}" width="14" height="14" rx="3" fill="{fill}" stroke="{stroke}" stroke-width="1.5"{dash}/>')
        out.append(f'<text x="{lx + 20}" y="{row_y + 11}" font-size="11" fill="#374151">{escape(t)}</text>')
    ly += ((len(items) - 1) // per_row) * 22
    height = ly + 34
    head = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{height}" viewBox="0 0 {W} {height}" font-family="{FONT}">',
        f'<title>{escape(diagram["title"])}</title>',
        '<defs>',
        '<marker id="arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#374151"/></marker>',
        '<marker id="arrow-red" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#dc2626"/></marker>',
        '<marker id="arrow-teal" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#0f766e"/></marker>',
        '</defs>',
        f'<rect width="{W}" height="{height}" fill="#ffffff"/>',
        f'<text x="{CX}" y="34" text-anchor="middle" font-size="18" font-weight="700" fill="#111827">{escape(diagram["title"])}</text>',
    ]
    return "\n".join(head + out + ["</svg>"]) + "\n"


def N(kind, title, *sub, edge=None):
    d = {"kind": kind, "title": title, "sub": list(sub)}
    if edge:
        d["edge"] = edge
    return d


def R(*nodes, left=(), right=(), edge=None):
    return {"nodes": list(nodes), "left": list(left), "right": list(right), "edge": edge}


CLIENTS = R(N("client", "AI agent", "stdin / stdout"), N("client", "AI agent", "HTTP POST /mcp"))
UPSTREAMS = R(N("upstream", "upstream \"alpha\"", "MCP server, child process", "tools: alpha__echo, ..."),
              N("upstream", "upstream \"beta\"", "MCP server, child process", "tools: beta__echo, ..."))
TRANSPORT_AUTH = R(N("transport", "Transport + API key", "stdio or Streamable HTTP", "key -> agent name"),
                   left=[N("refusal", "Turned away", "missing or wrong key:", "401 / exit at startup", edge="bad key")])
POLICY = R(N("check", "Policy", "default deny; hides tools", "checks tool and arguments"),
           left=[N("refusal", "Call stopped", "\"Unknown tool\" or", "\"Denied by gateway policy\"", edge="not allowed")])
ROUTER = R(N("router", "Router", "tools/list: ask all, merge, prefix", "tools/call: pick upstream by prefix"))

DIAGRAMS = {
    "week1-flow": {
        "title": "Week 1: one client, one server, passthrough",
        "rows": [
            R(N("client", "AI agent", "writes one JSON-RPC message per line"), edge="stdin / stdout"),
            R(N("transport", "Gateway proxy", "valid JSON-RPC? new request ID", "per-call timeout (60s)"),
              left=[N("refusal", "Error reply", "\"upstream timed out\"", edge="too slow")], edge="stdin / stdout"),
            R(N("upstream", "Upstream MCP server", "child process started by the gateway")),
        ],
        "note": "The reply comes back up the same path, with the client's own ID put back.",
    },
    "week2-flow": {
        "title": "Week 2: several servers, two transports",
        "rows": [
            CLIENTS,
            R(N("transport", "Transport", "stdio, or one POST per message", "headers and Origin checked")),
            R(N("router", "Router", "tools/list: ask all, merge, prefix", "tools/call: pick upstream by prefix"),
              right=[N("refusal", "Left out of the list", "an upstream that fails", "tools/list", edge="fails")],
              edge="prefix removed"),
            UPSTREAMS,
        ],
        "note": "Config lists the upstreams; each must answer server/discover before clients are served.",
    },
    "week3-flow": {
        "title": "Week 3: who is calling, and what may they do",
        "rows": [CLIENTS, TRANSPORT_AUTH, POLICY, R(*ROUTER["nodes"], edge="allowed calls only"), UPSTREAMS],
        "note": "If the policy can't decide, the call is denied (fail closed).",
    },
    "week4-flow": {
        "title": "Week 4: every call limited, recorded, measured",
        "rows": [
            CLIENTS, TRANSPORT_AUTH,
            R(N("check", "Audit", "reserves a log slot first", "writes one entry when the call ends"),
              left=[N("refusal", "Refused", "log full: fail closed", edge="no room")],
              right=[N("storage", "Records", "SQLite audit log, secrets removed", "Prometheus /metrics, OTel traces", edge="every call")]),
            POLICY,
            R(N("check", "Rate limit", "token bucket per agent + tool"),
              left=[N("refusal", "Rate limited", "out of tokens for this tool", "-31029, retry after N ms", edge="over the limit")]),
            ROUTER, UPSTREAMS,
        ],
    },
    "week5-flow": {
        "title": "Week 5: protecting against slow, broken, crashed, or changed servers",
        "rows": [
            CLIENTS, TRANSPORT_AUTH,
            R(N("check", "Audit", "reserve slot, record outcome"),
              right=[N("storage", "Records", "audit log, metrics, traces", edge="every call")]),
            R(N("check", "Policy", "tool and arguments"),
              left=[N("refusal", "Call stopped", "not allowed", edge="denied")]),
            R(N("check", "Rate limit", "per agent + tool"),
              left=[N("refusal", "Rate limited", "out of tokens for this tool", "-31029, retry after N ms", edge="over the limit")]),
            ROUTER,
            R(N("check", "Tool pinning", "tool must match its approved version", "checked on every tools/list"),
              left=[N("refusal", "Tool quarantined", "hidden from tools/list", "\"waiting for review\"", edge="changed or new")],
              right=[N("storage", "Pins", "approved + pending versions", "same SQLite file", edge="hashes")]),
            R(N("resilience", "Circuit breaker", "one per upstream", "opens after 5 failures in a row"),
              left=[N("refusal", "Refused at once", "\"upstream unavailable\"", "tools leave tools/list", edge="open")]),
            R(N("resilience", "Per-upstream timeout", "from the config, never retried"),
              left=[N("refusal", "Error reply", "\"upstream timed out\"", "counts for the breaker", edge="too slow")]),
            R(N("resilience", "Restart supervisor", "one per upstream", "restarts a crashed server: 1s, 2s ... 30s"),
              left=[N("refusal", "Down while restarting", "\"upstream unavailable\"", "tools leave tools/list", edge="crashed")]),
            UPSTREAMS,
        ],
    },
}
DIAGRAMS["gateway-flow"] = dict(DIAGRAMS["week5-flow"], title="How a tool call flows through the gateway")

if __name__ == "__main__":
    outdir = sys.argv[1]
    for name, d in DIAGRAMS.items():
        with open(f"{outdir}/{name}.svg", "w") as f:
            f.write(render(d))
        print("wrote", name)
