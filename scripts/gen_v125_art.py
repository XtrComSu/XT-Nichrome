#!/usr/bin/env python3
"""Code-generated Obsidian/Crimson instrument-panel SVGs for XT-Nichrome v1.25."""

from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]


def write_release_banner() -> None:
    svg = """<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1120 260" role="img" aria-labelledby="title desc">
  <title id="title">XT-Nichrome v1.25 Release Banner</title>
  <desc id="desc">Obsidian instrument panel for XT-Nichrome v1.25 featuring Ni 28 badge, Real Chromium discovery, 45 MCP tools, Egress chain, and Ni-Cursor.</desc>

  <!-- Outer chamfered obsidian frame -->
  <path fill="#0A0A0A" stroke="#454545" stroke-width="2" d="M22 1h1061l36 36v201l-21 21H1V22z"/>
  <path fill="none" stroke="#262626" d="M26 12h1052l29 29v191l-14 14H14V26z"/>
  <path fill="#FF2E2E" d="M22 1h164l-5 5H17zM1083 1h10l26 26v10z"/>

  <!-- Ni / 28 Badge -->
  <g transform="translate(36 34)">
    <path fill="#111113" stroke="#3F3F46" stroke-width="2" d="M14 1h120l26 26v126l-14 14H28L1 140V14z"/>
    <path fill="none" stroke="#262626" d="M18 9h112l22 22v118l-10 10H32L9 136V18z"/>
    <path fill="#FF2E2E" d="M134 9h6l16 16v6z"/>
    <text x="20" y="34" fill="#FF5656" font-family="monospace" font-size="16" font-weight="bold">28</text>
    <text x="80" y="106" text-anchor="middle" fill="#E8E6E3" font-family="monospace" font-size="64" font-weight="bold">Ni</text>
    <path fill="#3F3F46" d="M28 138h104v2H28z"/>
    <path fill="#FF2E2E" d="M28 138h36v2H28z"/>
    <text x="80" y="156" text-anchor="middle" fill="#A1A1AA" font-family="monospace" font-size="12">NICKEL · v1.25</text>
  </g>

  <!-- Title & Subtitle -->
  <g font-family="monospace">
    <text x="232" y="78" fill="#E8E6E3" font-size="40" font-weight="bold">XT-<tspan fill="#FF2E2E">NICHROME</tspan> <tspan fill="#A1A1AA" font-size="24">v1.25.0</tspan></text>
    <text x="232" y="108" fill="#A1A1AA" font-size="15">Linux Chromium Service · Cached Real-Chromium Discovery · CLI / REST / MCP</text>
  </g>

  <!-- 4 Instrument Feature Tiles -->
  <g transform="translate(232 134)" font-family="monospace">
    <g transform="translate(0 0)">
      <path fill="#111113" stroke="#353535" d="M10 1h186l12 12v62l-10 10H1V10z"/>
      <path fill="#FF2E2E" d="M10 1h44v3H8z"/>
      <text x="16" y="31" fill="#FF5656" font-size="12" font-weight="bold">01 / CHROMIUM</text>
      <text x="16" y="54" fill="#E8E6E3" font-size="14" font-weight="bold">Real Chromium</text>
      <text x="16" y="73" fill="#A1A1AA" font-size="12">Vivaldi-safe · Cached</text>
    </g>
    <g transform="translate(216 0)">
      <path fill="#111113" stroke="#353535" d="M10 1h186l12 12v62l-10 10H1V10z"/>
      <path fill="#FF2E2E" d="M10 1h44v3H8z"/>
      <text x="16" y="31" fill="#FF5656" font-size="12" font-weight="bold">02 / MCP + REST</text>
      <text x="16" y="54" fill="#E8E6E3" font-size="14" font-weight="bold">45 Tools · Doctor</text>
      <text x="16" y="73" fill="#A1A1AA" font-size="12">Stdio · HTTP /mcp</text>
    </g>
    <g transform="translate(432 0)">
      <path fill="#111113" stroke="#353535" d="M10 1h186l12 12v62l-10 10H1V10z"/>
      <path fill="#FF2E2E" d="M10 1h44v3H8z"/>
      <text x="16" y="31" fill="#FF5656" font-size="12" font-weight="bold">03 / EGRESS</text>
      <text x="16" y="54" fill="#E8E6E3" font-size="14" font-weight="bold">Upstream Chain</text>
      <text x="16" y="73" fill="#A1A1AA" font-size="12">Allowlist · SOCKS/HTTP</text>
    </g>
    <g transform="translate(648 0)">
      <path fill="#111113" stroke="#353535" d="M10 1h186l12 12v62l-10 10H1V10z"/>
      <path fill="#FF2E2E" d="M10 1h44v3H8z"/>
      <text x="16" y="31" fill="#FF5656" font-size="12" font-weight="bold">04 / NI-CURSOR</text>
      <text x="16" y="54" fill="#E8E6E3" font-size="14" font-weight="bold">Humanized UI</text>
      <text x="16" y="73" fill="#A1A1AA" font-size="12">Wayland · Screen Handoff</text>
    </g>
  </g>
</svg>
"""
    (ROOT / "assets" / "release-v1.25-banner.svg").write_text(svg, encoding="utf-8")


def write_chromium_resolution_diagram() -> None:
    svg = """<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 880 280" role="img" aria-labelledby="title desc">
  <title id="title">v1.25 Real Chromium Resolution Pipeline</title>
  <desc id="desc">How browser.InspectChromium resolves real Chromium while rejecting Vivaldi symlinks and headless shells.</desc>
  <path d="M17 1h838l24 24v238l-16 16H1V17z" fill="#0A0A0A" stroke="#454545"/>
  <path d="M17 1h120v3H15z" fill="#FF2E2E"/>
  <g font-family="monospace">
    <text x="32" y="38" fill="#FF5656" font-size="16" font-weight="bold">Ni / 28</text>
    <text x="127" y="38" fill="#E8E6E3" font-size="18" font-weight="bold">v1.25 Real-Chromium Discovery (sync.Once cached)</text>
    <text x="32" y="66" fill="#A1A1AA" font-size="13">browser.InspectChromium() · rejects headless_shell and symlinks resolving to Vivaldi</text>

    <!-- 4 ordered stages -->
    <g transform="translate(32 92)">
      <path fill="#111113" stroke="#3F3F46" d="M8 1h170l10 10v78l-8 8H1V8z"/>
      <text x="14" y="28" fill="#FF5656" font-size="12" font-weight="bold">1. ENV OVERRIDE</text>
      <text x="14" y="52" fill="#E8E6E3" font-size="13">XT_NICHROME_BROWSER</text>
      <text x="14" y="76" fill="#A1A1AA" font-size="11">source: "env"</text>
    </g>
    <path d="M224 140h22" stroke="#FF4545" stroke-width="2"/>
    <g transform="translate(248 92)">
      <path fill="#111113" stroke="#3F3F46" d="M8 1h178l10 10v78l-8 8H1V8z"/>
      <text x="14" y="28" fill="#FF5656" font-size="12" font-weight="bold">2. PLAYWRIGHT CACHE</text>
      <text x="14" y="52" fill="#E8E6E3" font-size="13">chrome-linux64 / linux</text>
      <text x="14" y="76" fill="#A1A1AA" font-size="11">source: "playwright"</text>
    </g>
    <path d="M448 140h22" stroke="#FF4545" stroke-width="2"/>
    <g transform="translate(472 92)">
      <path fill="#111113" stroke="#3F3F46" d="M8 1h162l10 10v78l-8 8H1V8z"/>
      <text x="14" y="28" fill="#FF5656" font-size="12" font-weight="bold">3. PATH LOOKUP</text>
      <text x="14" y="52" fill="#E8E6E3" font-size="13">chromium / browser</text>
      <text x="14" y="76" fill="#A1A1AA" font-size="11">source: "path"</text>
    </g>
    <path d="M648 140h22" stroke="#FF4545" stroke-width="2"/>
    <g transform="translate(672 92)">
      <path fill="#111113" stroke="#3F3F46" d="M8 1h162l10 10v78l-8 8H1V8z"/>
      <text x="14" y="28" fill="#FF5656" font-size="12" font-weight="bold">4. SYSTEM CHROME</text>
      <text x="14" y="52" fill="#E8E6E3" font-size="13">/usr/bin/chromium*</text>
      <text x="14" y="76" fill="#A1A1AA" font-size="11">source: "system"</text>
    </g>

    <!-- Rejection bar -->
    <path fill="#1A0B0B" stroke="#FF2E2E" d="M32 210h816v38H32z"/>
    <text x="48" y="234" fill="#FF5656" font-size="13" font-weight="bold">GUARD:</text>
    <text x="110" y="234" fill="#E8E6E3" font-size="13">filepath.EvalSymlinks(cand) containing "vivaldi" is rejected (e.g. google-chrome -&gt; /opt/vivaldi/vivaldi)</text>
  </g>
</svg>
"""
    (ROOT / "docs" / "diagrams" / "chromium-resolution.svg").write_text(svg, encoding="utf-8")


def write_v125_bench_chart() -> None:
    bars = [
        ("internal/types", 2, "#A1A1AA"),
        ("internal/api", 3, "#A1A1AA"),
        ("internal/browser", 8, "#E8E6E3"),
        ("internal/companion", 14, "#E8E6E3"),
        ("cmd/nichrome-screen", 28, "#E8E6E3"),
        ("internal/egressctl", 69, "#FF5656"),
        ("internal/egress", 130, "#FF4545"),
    ]
    max_ms = 150.0
    x0, x1 = 260, 800
    lines = [
        '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 880 390" role="img" aria-labelledby="title desc">',
        '  <title id="title">XT-Nichrome v1.25 Package Test Latency</title>',
        '  <desc id="desc">Measured unit test execution time in milliseconds across core v1.25 packages.</desc>',
        '  <path d="M17 1h838l24 24v348l-16 16H1V17z" fill="#0A0A0A" stroke="#454545"/>',
        '  <path d="M17 1h120v3H15z" fill="#FF2E2E"/>',
        '  <g font-family="monospace">',
        '    <text x="32" y="38" fill="#FF5656" font-size="16" font-weight="bold">Ni / 28</text>',
        '    <text x="127" y="38" fill="#E8E6E3" font-size="18" font-weight="bold">v1.25 Core Package Test Timing</text>',
        '    <text x="32" y="66" fill="#A1A1AA" font-size="13">Measured with go test ./cmd/... ./internal/... -count=1 (ms)</text>',
    ]
    for tick in (0, 50, 100, 150):
        tx = x0 + (tick / max_ms) * (x1 - x0)
        lines.append(f'    <path d="M{tx:.1f} 90V336" fill="none" stroke="#353535"/>')
        label = f"{tick} ms" if tick == 150 else str(tick)
        lines.append(f'    <text x="{tx:.1f}" y="358" text-anchor="middle" fill="#A1A1AA" font-size="13">{label}</text>')

    for idx, (name, ms, color) in enumerate(bars):
        y = 104 + idx * 33
        w = max(8.0, (ms / max_ms) * (x1 - x0))
        lines.append(f'    <text x="32" y="{y + 15}" fill="#E8E6E3" font-size="14">{name}</text>')
        lines.append(f'    <path d="M{x0} {y}h{w:.1f}l6 6v14h-{w + 6:.1f}z" fill="{color}"/>')
        lines.append(f'    <text x="{x0 + w + 14:.1f}" y="{y + 15}" fill="#E8E6E3" font-size="14" font-weight="bold">{ms} ms</text>')

    lines.append("  </g>")
    lines.append("</svg>")
    (ROOT / "docs" / "diagrams" / "v125-latency-bench.svg").write_text("\n".join(lines) + "\n", encoding="utf-8")


if __name__ == "__main__":
    write_release_banner()
    write_chromium_resolution_diagram()
    write_v125_bench_chart()
    print("Generated v1.25 SVGs successfully.")
