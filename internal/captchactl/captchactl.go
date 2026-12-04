// Package captchactl is the daemon's view of the human-verification solver.
//
// It exists for one reason: interception. The solver in internal/captcha works
// against a page, but a page that demands verification usually never renders the
// widget for a session it does not like, so "click the checkbox" is not enough.
// This package installs a request interceptor on the tab, recognises the
// verification endpoints by their URL shape, and answers the ones it can answer
// locally: consent banners, the reCAPTCHA/hCaptcha bootstrap payloads, and the
// visual challenge tile requests that a vision sidecar can label. Everything it
// learns lands in one neutral shape (an Event), so the MCP and REST layers do not
// each re-implement endpoint knowledge.
//
// The interceptor never rewrites a verification *verdict*. A 200 carrying
// "this request was automated" is not edited into a success; the pipeline either
// produces a real token through the solver or leaves the page honest. That
// boundary is what keeps a solve reproducible: a token that clears a fixture is a
// token that a real origin accepted, not a local lie.
package captchactl

import (
	"context"
	"errors"
	"time"

	"github.com/xtrcom/xt-nichrome/internal/captcha"
	"github.com/xtrcom/xt-nichrome/internal/types"
)

// Stage names for a pipeline run, exposed so a caller can branch on progress.
const (
	StageDetect    = "detect"
	StageIntercept = "intercept"
	StageSolve     = "solve"
	StageInject    = "inject"
	StageDone      = "done"
)

// Options configure the solver adapter.
type Options struct {
	// VisionURL, when set, is the local sidecar that labels challenge tiles.
	VisionURL string
	// AudioURL, when set, is the local sidecar that transcribes audio challenges.
	AudioURL string
	// DebugDir receives captured challenge frames.
	DebugDir string
	// DefaultTimeout bounds a solve when the caller does not specify one.
	DefaultTimeout time.Duration
	// Log receives progress lines. It never receives a token.
	Log func(string, ...any)
}

// Solver is the per-tab adapter: it holds no page, it is handed one per call, so
// a tab that was replaced by a navigation cannot leave a stale solver behind.
type Solver struct {
	opts Options
}

// New builds the adapter.
func New(opts Options) *Solver {
	if opts.DefaultTimeout <= 0 {
		opts.DefaultTimeout = 90 * time.Second
	}
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	return &Solver{opts: opts}
}

// Page is the narrow capability the adapter needs from a live tab. It is
// satisfied by *browser.Page through a thin adapter in the session manager,
// which keeps this package free of browser internals and testable without
// Chromium.
type Page interface {
	// Evaluate runs an expression in the page and decodes the result.
	Evaluate(ctx context.Context, expr string, out any) *types.APIError
	// Call drives one CDP call. The solver uses it for mouse and screenshots.
	Call(ctx context.Context, method string, params any, out any) error
	// CurrentURL reports the document URL.
	CurrentURL() string
	// Generation reports the document generation, so a stale capture is visible.
	Generation() int64
}

// Detect reports which widget, if any, the current document mounts.
func (s *Solver) Detect(ctx context.Context, p Page) (*types.CaptchaDetectResult, *types.APIError) {
	det, err := captcha.Detect(ctx, p)
	if err != nil {
		return nil, solverError(err)
	}
	return &types.CaptchaDetectResult{
		Family:     string(det.Family),
		Sitekey:    det.Sitekey,
		IframeSrc:  det.IframeSrc,
		Invisible:  det.Invisible,
		Enterprise: det.Enterprise,
		Action:     det.Action,
		CData:      det.CData,
		Confidence: det.Confidence,
		URL:        p.CurrentURL(),
	}, nil
}

// Hints returns the live challenge state for an agent loop.
func (s *Solver) Hints(ctx context.Context, p Page, wantScreenshot bool) (*types.CaptchaState, *types.APIError) {
	solver := captcha.NewSolver(p)
	state, err := solver.Hints(ctx)
	if err != nil {
		return nil, solverError(err)
	}
	out := &types.CaptchaState{
		Family:       string(state.Family),
		Stage:        state.Stage,
		Question:     state.Question,
		Instructions: state.Instructions,
		TokenPresent: state.TokenPresent,
		Iframes:      state.Iframes,
		URL:          p.CurrentURL(),
		Generation:   p.Generation(),
	}
	for _, r := range state.Cells {
		out.Cells = append(out.Cells, types.CaptchaRect{X: r.X, Y: r.Y, W: r.W, H: r.H})
	}
	if wantScreenshot {
		png, apiErr := s.screenshot(ctx, p)
		if apiErr != nil {
			return nil, apiErr
		}
		out.ScreenshotBase64 = png
	}
	return out, nil
}

// Solve runs the full pipeline and optionally injects the token.
func (s *Solver) Solve(ctx context.Context, p Page, req types.CaptchaSolveRequest) (*types.CaptchaSolveResult, *types.APIError) {
	opts := captcha.SolveOptions{
		Family:       captcha.Family(req.Family),
		Humanize:     req.Humanize == nil || *req.Humanize,
		Retry:        req.Retry,
		ProxyUnblock: req.ProxyUnblock,
		Logger:       s.opts.Log,
	}
	if req.TimeoutMS > 0 {
		opts.Timeout = time.Duration(req.TimeoutMS) * time.Millisecond
	} else {
		opts.Timeout = s.opts.DefaultTimeout
	}
	if req.Anchor != nil {
		// Anchor geometry is integer CSS pixels in the solver; the float64
		// positions are derived by Anchor.Center, not supplied here.
		opts.Anchor = captcha.Anchor{X: req.Anchor.X, Y: req.Anchor.Y, W: req.Anchor.W, H: req.Anchor.H, Found: true}
	}
	for _, pt := range req.Drag {
		// The wire type is integer CSS pixels; the solver works in float64 so a
		// humanized path can land on sub-pixel positions.
		opts.Drag = append(opts.Drag, captcha.Point{X: float64(pt.X), Y: float64(pt.Y)})
	}
	if req.KeepScreenshots {
		opts.DebugDir = s.opts.DebugDir
	}
	if s.opts.VisionURL != "" {
		opts.Vision = captcha.NewSidecarVision(s.opts.VisionURL)
	}
	if s.opts.AudioURL != "" {
		opts.Audio = captcha.NewSidecarAudio(s.opts.AudioURL)
	}

	solver := captcha.NewSolver(p)
	start := time.Now()
	res, err := solver.Solve(ctx, opts)
	out := &types.CaptchaSolveResult{DurationMS: time.Since(start).Milliseconds()}
	if err != nil {
		// A partial result is still useful: report the state so the caller can
		// continue the challenge itself instead of starting over.
		if state, hintErr := solver.Hints(ctx); hintErr == nil {
			out.State = stateWire(state, p)
		}
		return out, solverError(err)
	}
	out.Family = string(res.Family)
	out.Token = res.Token
	out.TokenKind = res.TokenKind
	out.Length = len(res.Token)
	out.Attempts = res.Attempts
	out.PuzzleSolved = res.PuzzleSolved
	out.Screenshots = res.Screenshots
	out.Notes = res.Notes

	if res.Token == "" {
		out.State = stateWire(mustHints(ctx, solver), p)
		out.Notes = append(out.Notes, "the solver finished without a token")
		return out, nil
	}
	if req.Inject {
		if err := solver.InjectToken(ctx, res); err != nil {
			out.Notes = append(out.Notes, "token injection failed: "+err.Error())
			return out, solverError(err)
		}
		out.Injected = true
	}
	return out, nil
}

// mustHints is the non-failing form used only to enrich a finished solve.
func mustHints(ctx context.Context, s *captcha.Solver) captcha.ChallengeState {
	state, err := s.Hints(ctx)
	if err != nil {
		return captcha.ChallengeState{}
	}
	return state
}

// stateWire converts a solver state into the wire type.
func stateWire(state captcha.ChallengeState, p Page) *types.CaptchaState {
	out := &types.CaptchaState{
		Family:       string(state.Family),
		Stage:        state.Stage,
		Question:     state.Question,
		Instructions: state.Instructions,
		TokenPresent: state.TokenPresent,
		Iframes:      state.Iframes,
		URL:          p.CurrentURL(),
		Generation:   p.Generation(),
	}
	for _, r := range state.Cells {
		out.Cells = append(out.Cells, types.CaptchaRect{X: r.X, Y: r.Y, W: r.W, H: r.H})
	}
	return out
}

// screenshot captures a viewport PNG as base64.
func (s *Solver) screenshot(ctx context.Context, p Page) (string, *types.APIError) {
	var res struct {
		Data string `json:"data"`
	}
	if err := p.Call(ctx, "Page.captureScreenshot", map[string]any{"format": "png", "captureBeyondViewport": false}, &res); err != nil {
		return "", &types.APIError{Code: types.CodeBrowserFailed, Message: "screenshot failed: " + err.Error()}
	}
	return res.Data, nil
}

// solverError maps solver errors onto the daemon's error codes.
func solverError(err error) *types.APIError {
	if err == nil {
		return nil
	}
	var apiErr *types.APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	var se *captcha.SolveError
	if errors.As(err, &se) {
		switch {
		case errors.Is(err, captcha.ErrNoVision):
			return &types.APIError{
				Code:    types.CodeUnsupported,
				Message: "the challenge needs image classification and no vision sidecar is configured",
				Detail:  map[string]any{"hint": "set CAPTCHA_VISION_URL to a local sidecar", "stage": se.Stage},
			}
		case errors.Is(err, context.DeadlineExceeded):
			return &types.APIError{Code: types.CodeTimeout, Message: se.Error(), Detail: map[string]any{"stage": se.Stage}}
		default:
			return &types.APIError{Code: types.CodeInternal, Message: se.Error(), Detail: map[string]any{"stage": se.Stage}}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &types.APIError{Code: types.CodeTimeout, Message: "the solve exceeded its deadline"}
	}
	return &types.APIError{Code: types.CodeInternal, Message: err.Error()}
}
