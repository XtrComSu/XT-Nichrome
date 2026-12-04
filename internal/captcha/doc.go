// Package captcha harvests response tokens from the mainstream
// human-verification widgets — reCAPTCHA v2/v3 (incl. Enterprise), hCaptcha,
// Cloudflare Turnstile and Arkose FunCaptcha — by driving a real Chromium over
// the narrow CDPPage interface.
//
// The package solves the widget, not the account: it returns the token a page
// would have produced (the "g-recaptcha-response" family of hidden fields) and
// offers InjectToken to install it into the page form. It performs no
// credential use of its own, holds no site-specific knowledge, and works the
// same against a local fixture origin and an arbitrary origin.
//
// # Layout
//
//	detect.go     widget fingerprinting in a single evaluate round trip
//	family.go     widget taxonomy, token field names, token-kind table
//	solver.go     Solve() and Hints(): pass-through -> click -> challenge
//	anchor.go     widget/anchor location, challenge-frame discovery
//	token.go      response-field reads, execute entry points, polling
//	mouse.go      humanized pointer motion, click cadence, drag paths
//	inject.go     token injection + per-family callback shims
//	challenge.go  prompt and cell geometry, grid capture, audio/unblock
//	vision.go     local vision/audio sidecar contracts (no cloud APIs)
//	keys.go       keystroke table for humanized text entry
//	types.go      CDPPage, Detection, SolveOptions, Result, ChallengeState
//
// # Solving strategies
//
//  1. Pass-through: an already-present token is returned as-is; failing that the
//     widget's own programmatic entry point is invoked (grecaptcha.execute,
//     hcaptcha.execute, turnstile.execute) and the response field is polled
//     every 250ms until it fills.
//  2. Interactive click: the anchor iframe (or the Turnstile element inside its
//     shadow root) is located, a humanized Bézier/min-jerk pointer path with
//     seeded jitter and 30-120ms inter-event gaps is dispatched, and the press
//     lands at a random point inside the checkbox — never the midpoint.
//  3. Challenge: the challenge frame is located through Page.getFrameTree, its
//     prompt and cell geometry are read through an isolated world context, each
//     cell is captured with Page.captureScreenshot clip rects, and the selected
//     indices come from a local vision sidecar. Drag/slider challenges run a
//     pressed-move-released curve. With ProxyUnblock the audio path transcribes
//     the challenge audio and types the answer with humanized cadence.
//
// # Vision sidecar contract
//
// The package never calls a cloud API. Both sidecars are served by a local model over
// plain HTTP. Configure it with the environment:
//
//	CAPTCHA_VISION_URL   base URL of the sidecar (empty = vision disabled)
//	CAPTCHA_AUDIO_URL    optional distinct URL for audio (default BASE + "/audio")
//	CAPTCHA_DEBUG_DIR    optional directory for debug frames
//
// Classify posts:
//
//	POST <CAPTCHA_VISION_URL>
//	Content-Type: application/json
//	{"question":"Select all images with traffic lights","cells":["<base64 PNG>", "..."]}
//
// and must answer one of the accepted shapes:
//
//	{"indices":[0,4,7]}                                  preferred
//	{"cells":[{"index":0,"match":true,"confidence":0.93}]} tolerated
//	[0,4,7]                                              tolerated
//
// Indices are 0-based into the cells slice; out-of-range and duplicate indices
// are dropped by the client, so a sloppy model cannot corrupt the click plan.
// An "error" string field is surfaced as an error.
//
// Transcribe posts:
//
//	POST <CAPTCHA_AUDIO_URL or BASE+"/audio">
//	{"audio":"<base64 wav/mp3>","format":"wav"}
//
// and answers {"text":"a5f2d1"} ({"answer":...} is also accepted).
//
// # Execution discipline
//
// Every CDP call is bounded by the caller's context. Solve enforces its own
// budget: a short pass-through budget (20s default) before any synthetic input,
// then the interactive budget (90s default) measured from the start of Solve.
// Nothing is written outside os.TempDir(), and only when the caller sets
// SolveOptions.DebugDir.
package captcha
