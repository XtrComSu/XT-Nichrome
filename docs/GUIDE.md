# XT-Nichrome User & Developer Guide

XT-Nichrome (`Ni` — element 28) is a Linux-first stealth Chromium automation suite exposing **CLI**, **REST (`/v1/*`)**, **MCP (stdio & Streamable HTTP `/mcp`)**, and **Ni-Cursor** (a Wayland/Hyprland `wlr-layer-shell` + in-browser 2nd companion cursor).

---

## 1. Components & Binaries

| Binary | Source | Purpose |
|---|---|---|
| `bin/nichrome` | `cmd/nichrome` | HTTP daemon (`/v1/*`, optional `-mcp-http` on `/mcp`), session manager, and egress policy proxy |
| `bin/nichrome-mcp` | `cmd/nichrome-mcp` | Standalone MCP stdio server (**45 tools**, 4 resources, 3 prompts) |
| `bin/nichrome-cli` | `cmd/nichrome-cli` | Shell CLI for scripting, smoke tests, and session inspection |
| `bin/nichrome-cursor` | `cmd/nichrome-cursor` | Companion 2nd cursor daemon & CLI controller for Wayland/Hyprland |
| `bin/nichrome-screen` | `cmd/nichrome-screen` | Desktop screenshot + pointer + primary-selection handoff for Hyprland |
| `bin/fixture-server` | `cmd/fixture-server` | Local HTTP/WebSocket test fixtures (forms, storage, captchas, tiles) |

---

## 2. Building & Running Tests

```bash
# Build core binaries + CLI + fixtures
make build cli fixture

# Optional: build Wayland layer-shell cursor overlay
make cursor
```

### Running Unit Tests on Constrained `/tmp` Hosts
`cgo` and `go test` write intermediate files to `/tmp`. If `/tmp` is a small `tmpfs` (or near quota), point both `TMPDIR` and `GOTMPDIR` to a directory on disk:

```bash
mkdir -p ~/.cache/go-tmp
TMPDIR=~/.cache/go-tmp GOTMPDIR=~/.cache/go-tmp go test ./internal/...
```

---

## 3. Core Browser Workflow (MCP & CLI)

1. **Open a session & tab:**
   - Ephemeral sessions share one Chromium process with isolated contexts (`browser_open_session mode="ephemeral"`).
   - Persistent sessions lock a profile directory under `<state-dir>/profiles` (`mode="persistent"`, `profileId="my-profile"`).
2. **Inspect before acting:**
   - Call `browser_snapshot` (or `browser_find`) to get `@eN` handles bound to a `snapshotId` and document `generation`.
   - Use `browser_tab_info` when you only need `url`, `title`, `generation`, and `snapshotId` without a full tree.
3. **Humanized interactions:**
   - Actions (`browser_click`, `browser_fill`, `browser_click_text`, `browser_hover`, `browser_drag`, `browser_scroll`) move along minimum-jerk Bézier curves with natural dwell and US-QWERTY keystroke timing.
4. **Navigation & async waits:**
   - Use `browser_wait_for` for visible text appearance/disappearance, or `browser_wait_for_url` to wait for redirects (`contains` / `notContains`).

---

## 4. Safety Guarantees

- **Egress Policy Proxy:** Private/loopback IPs are blocked by default. Explicitly allowlist origins with `-allow https://example.com` (and `-allow-private` only for local fixture tests).
- **`STALE_REF` Protection:** Every `@eN` handle is verified against the document generation and structural DOM fingerprint. On `STALE_REF`, re-run `browser_snapshot`.
- **`ACTION_OUTCOME_UNKNOWN`:** If a write action was dispatched before a timeout/disconnect, **never** blindly retry—call `browser_tab_info` or `browser_snapshot` first to verify whether the action landed.

---

## 5. Related Documentation

- [MCP Server & 45-Tool Reference](MCP.md)
- [REST API Reference](API.md)
- [Internal Architecture](ARCHITECTURE.md)
- [Installation Guide](INSTALL.md)
- [Stealth & Detection Notes](DETECTION.md)
- [CAPTCHA & Egress Status](CAPTCHA-EGRESS-STATUS.md)
