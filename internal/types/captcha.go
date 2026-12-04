package types

// Wire contract for the human-verification solver. A solve returns a token; the
// caller decides whether to inject it. Nothing here exchanges an account, and no
// credential ever appears in the response.

// CaptchaDetectResult is GET /v1/sessions/{id}/tabs/{tab}/captcha.
type CaptchaDetectResult struct {
	// Family is the detected widget family, or "unknown".
	Family string `json:"family"`
	// Sitekey is the public site key the widget was initialised with.
	Sitekey string `json:"sitekey,omitempty"`
	// IframeSrc is the widget iframe URL that produced the detection.
	IframeSrc string `json:"iframeSrc,omitempty"`
	// Invisible reports an invisible/execute-only widget.
	Invisible bool `json:"invisible,omitempty"`
	// Enterprise reports the reCAPTCHA Enterprise variant.
	Enterprise bool `json:"enterprise,omitempty"`
	// Action is the reCAPTCHA v3 / Turnstile action name.
	Action string `json:"action,omitempty"`
	// CData is the hCaptcha custom data payload, when present.
	CData string `json:"cdata,omitempty"`
	// Confidence is 0..1.
	Confidence float64 `json:"confidence"`
	// URL is the page the detection ran on.
	URL string `json:"url,omitempty"`
}

// CaptchaRect is a CSS-pixel rectangle.
type CaptchaRect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// CaptchaState is the live challenge description returned by hints and by a
// solve that could not finish on its own.
type CaptchaState struct {
	Family string `json:"family"`
	// Stage is "idle", "checkbox", "challenge", "token", "blocked", or "error".
	Stage string `json:"stage"`
	// Question is the challenge prompt, e.g. "Select all images with buses".
	Question string `json:"question,omitempty"`
	// Instructions is any secondary text inside the challenge iframe.
	Instructions string `json:"instructions,omitempty"`
	// Cells are the clickable cell rectangles of an image-grid challenge.
	Cells []CaptchaRect `json:"cells,omitempty"`
	// TokenPresent reports whether a response field already holds a value.
	TokenPresent bool `json:"tokenPresent"`
	// Iframes lists the challenge iframe URLs currently mounted.
	Iframes []string `json:"iframes,omitempty"`
	// ScreenshotBase64 is a PNG of the challenge area, when requested.
	ScreenshotBase64 string `json:"screenshotBase64,omitempty"`
	// URL is the page URL at capture time.
	URL string `json:"url,omitempty"`
	// Generation is the document generation the state describes.
	Generation int64 `json:"generation"`
}

// CaptchaHintsRequest is POST /v1/sessions/{id}/tabs/{tab}/captcha/hints.
type CaptchaHintsRequest struct {
	// Family forces a detector; empty means detect.
	Family string `json:"family,omitempty"`
	// Screenshot requests a PNG of the challenge area, base64-encoded in the
	// response, so a vision-capable caller can decide the next action itself.
	Screenshot bool `json:"screenshot,omitempty"`
}

// CaptchaSolveRequest is POST /v1/sessions/{id}/tabs/{tab}/captcha/solve.
type CaptchaSolveRequest struct {
	// Family forces a solver; empty means detect.
	Family string `json:"family,omitempty"`
	// Anchor overrides automatic widget location.
	Anchor *CaptchaRect `json:"anchor,omitempty"`
	// TimeoutMS bounds the solve (default 90000 for interactive, 20000 for
	// pass-through).
	TimeoutMS int `json:"timeoutMs,omitempty"`
	// Humanize enables Bézier mouse movement and randomised click offsets.
	Humanize *bool `json:"humanize,omitempty"`
	// Retry is the interactive attempt budget (default 3).
	Retry int `json:"retry,omitempty"`
	// ProxyUnblock permits the audio/unblock fallback paths.
	ProxyUnblock bool `json:"proxyUnblock,omitempty"`
	// Drag is a caller-computed drag path in CSS pixels inside the challenge
	// canvas; empty means the solver delegates to the vision sidecar.
	Drag []CaptchaPoint `json:"drag,omitempty"`
	// Inject installs the returned token into the page before responding.
	Inject bool `json:"inject,omitempty"`
	// KeepScreenshots writes debug frames and returns their paths.
	KeepScreenshots bool `json:"keepScreenshots,omitempty"`
}

// CaptchaPoint is one point of a drag path.
type CaptchaPoint struct {
	X int `json:"x"`
	Y int `json:"y"`
}

// CaptchaSolveResult is the response from a solve.
type CaptchaSolveResult struct {
	Family string `json:"family"`
	// Token is the response value; empty when the solve did not finish.
	Token string `json:"token,omitempty"`
	// TokenKind is "pass", "unblock", "hsw", or "empty".
	TokenKind string `json:"tokenKind"`
	// Length is the token length (the token itself is frequently a JWT and is
	// reported in full only when the caller asked for injection).
	Length int `json:"length"`
	// Attempts is how many interactive attempts were spent.
	Attempts int `json:"attempts"`
	// PuzzleSolved reports that an image/drag challenge was completed.
	PuzzleSolved bool `json:"puzzleSolved"`
	// Injected reports that the token was installed into the page.
	Injected bool `json:"injected"`
	// DurationMS is the wall-clock solve time.
	DurationMS int64 `json:"durationMs"`
	// State is the challenge state at the end of the solve, useful when the
	// solve stopped early for an agent to continue.
	State *CaptchaState `json:"state,omitempty"`
	// Screenshots are debug frame paths.
	Screenshots []string `json:"screenshots,omitempty"`
	// Notes are human-readable observations ("audio fallback attempted", ...).
	Notes []string `json:"notes,omitempty"`
}
