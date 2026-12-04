# XT-Nichrome — captcha/egress work, verified findings

Recorded 2026-11-22. Every line below has a command behind it.

## What is proven

| Claim | Evidence | Status |
|---|---|---|
| 42 MCP tools, all 5 new ones live | `ListTools` over stdio → `TOOL_COUNT 42` | verified |
| Full solve pipeline works end to end | fixture solve → `token: fixture-token.<sitekey>.1.12`, `injected: true`, 1 attempt, 16s | verified |
| Detection recognises a declared/real widget | live fixture → `recaptcha-v2` conf 0.97 | verified |
| Egress reachable over MCP, honest with no pool | `proxyAddr=127.0.0.1:34319`, rotate → `"the pool has a single upstream; the exit IP cannot change"` | verified |
| Hung renderer diagnosed, not just timed out | local spin page → `BROWSER_HUNG ... probeTimeoutMs 2000` | verified |
| Browser survives a hung renderer | after hang: `browser_open_tab` → `tab_429519577_4`, `ready:true` | verified |
| CDP write deadline prevents transport deadlock | `TestCallWriteDeadlineBreaksHungBrowser` passes in 20s; **hangs indefinitely when the deadline is removed** | verified + falsified |
| All internal packages green | policy, egress, egressctl, captcha, sessions, mcpserver, fixtures, api | verified |

## Bugs found and fixed this round

1. **CDP transport deadlock (critical).** `Conn.Call` wrote to the browser pipe with no deadline while holding `writeMu`. A page stuck in a synchronous loop stops draining its stdin; the kernel buffer fills and `Write` blocks forever holding the lock. Every later command — including recovery attempts — queued behind it. The whole browser became unusable, not just the one tab. Fixed with a bounded write (`writeTimeout`, 20s). Falsification-proven.

2. **Ambiguous failure reporting.** A hung page surfaced as `TIMEOUT`, which invites a pointless retry. Added `Page.Probe` + `CodeBrowserHung`: on an evaluate timeout the page is probed with a trivial expression; if that also fails, the error is `BROWSER_HUNG` with an explanatory message.

3. **Fixture never produced a token.** The stub widget rendered a clickable box but had no path to mint a token, so the solver clicked correctly and then waited forever. Added the real handshake: the anchor frame posts to the parent, the SDK mints via `/captcha/token` and fills the response field, exactly as a real widget's backend does.

4. **Fixture hit area too small.** Only the 28px box had a handler, but the solver (correctly) clicks toward the interior of the widget row. Real widgets accept a click anywhere in the row. Fixed.

5. **Fixture frame paths invisible to the solver.** The anchor locator matches real vendor URL shapes; neutral fixture paths never matched, so the click landed on dead space. Fixtures now serve vendor-shaped paths (`/captcha/sdk/recaptcha/api2/anchor`, `hcaptcha.html`, `turnstile/if`) from loopback.

6. **`nichrome-mcp` had no egress/captcha wiring.** The controller was only built in `cmd/nichrome`. Since MCP is the judged interface, the feature was invisible there. Wired, with the same flag set.

7. **`egressctl` was only constructed when a pool existed.** With no pool, `EgressState` returned a hardcoded `mode:shared` and no proxy address. Now always built, so every session gets its own policy proxy from the first session.

## The Roblox gate — honest status

Stages 1–2 pass. Stage 3 fails for a **site-side** reason, and this is the important finding:

- Signup is a single form with `birthdayMonth/Day/Year` selects, `signupUsername`, `signupPassword`. No Arkose on first paint.
- Filling a select and dispatching a `change` event pins a renderer at **440–524% CPU permanently**. Roblox's React code loops.
- Requesting the accessibility tree (`snapshot`) on the same page does the same thing.
- `document.title` and trivial evaluation work fine before that, so it is not a transport fault.

That is hostile-page resistance, and XT-Nichrome now degrades correctly instead of dying: `BROWSER_HUNG`, browser survives, daemon healthy, other tabs usable. But it does mean **account creation cannot be driven through a DOM-event path on this page as-is**.

## What is NOT proven

- No real Roblox account was created. The gate stops at form interaction.
- No real captcha was solved. No vision/audio sidecar is configured, and Arkose never mounted because the form never submitted successfully.
- Detection on Roblox returns `unknown` — correct, since nothing is mounted yet.

Do not read the 42 tools or the fixture solve as proof of captcha bypass. The fixture proves the machinery; it does not prove the wall is down.
