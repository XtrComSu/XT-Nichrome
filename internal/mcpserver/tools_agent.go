package mcpserver

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xtrcom/xt-nichrome/internal/types"
)

// MCP surface for human-verification solving and per-session exit control.
//
// Three tools, deliberately split along the line an agent actually needs:
//
//   - browser_captcha_detect answers "is there a gate here at all" cheaply, so a
//     loop can check every page without paying for a solve.
//   - browser_captcha_solve runs the pipeline and returns a token.
//   - browser_captcha_hints returns the live challenge state instead of a token,
//     for the case where a vision-capable agent wants to decide the clicks
//     itself rather than hand the decision to the sidecar.
//
// The egress pair exposes which exit a session is on and lets an agent rotate it
// mid-run, which is the operation that makes an IP block recoverable without
// throwing away the session's cookies.

// CaptchaDetectInput is the input for browser_captcha_detect.
type CaptchaDetectInput struct {
	SessionID string `json:"sessionId,omitempty" jsonschema:"session ID (defaults to active session)"`
	TabID     string `json:"tabId,omitempty" jsonschema:"tab ID (defaults to active tab)"`
}

// CaptchaHintsInput is the input for browser_captcha_hints.
type CaptchaHintsInput struct {
	SessionID string `json:"sessionId,omitempty" jsonschema:"session ID (defaults to active session)"`
	TabID     string `json:"tabId,omitempty" jsonschema:"tab ID (defaults to active tab)"`
	// Screenshot returns a base64 PNG of the challenge area so a vision-capable
	// model can look at the grid itself.
	Screenshot bool `json:"screenshot,omitempty" jsonschema:"include a base64 PNG of the challenge area"`
	// Family forces a detector; omit to detect.
	Family string `json:"family,omitempty" jsonschema:"optional family override: recaptcha-v2, recaptcha-v3, hcaptcha, turnstile, arkose-funcaptcha"`
}

// CaptchaSolveInput is the input for browser_captcha_solve.
type CaptchaSolveInput struct {
	SessionID string `json:"sessionId,omitempty" jsonschema:"session ID (defaults to active session)"`
	TabID     string `json:"tabId,omitempty" jsonschema:"tab ID (defaults to active tab)"`
	// Family forces a solver; omit to detect.
	Family string `json:"family,omitempty" jsonschema:"optional family override: recaptcha-v2, recaptcha-v3, hcaptcha, turnstile, arkose-funcaptcha"`
	// AnchorX/Y/W/H override automatic widget location. All four, or omit all.
	AnchorX int `json:"anchorX,omitempty" jsonschema:"optional widget anchor X in CSS px (requires anchorY, anchorW, anchorH)"`
	AnchorY int `json:"anchorY,omitempty" jsonschema:"optional widget anchor Y in CSS px"`
	AnchorW int `json:"anchorW,omitempty" jsonschema:"optional widget anchor width in CSS px"`
	AnchorH int `json:"anchorH,omitempty" jsonschema:"optional widget anchor height in CSS px"`
	// TimeoutMS bounds the solve.
	TimeoutMS int `json:"timeoutMs,omitempty" jsonschema:"solve deadline in milliseconds (default 90000)"`
	// Humanize defaults to true. Set false only for a widget known to accept
	// synthetic clicks.
	Humanize *bool `json:"humanize,omitempty" jsonschema:"humanized pointer movement and off-centre click targeting (default true)"`
	// Retry is the interactive attempt budget.
	Retry int `json:"retry,omitempty" jsonschema:"interactive attempt budget (default 3)"`
	// ProxyUnblock permits the audio/unblock detour.
	ProxyUnblock bool `json:"proxyUnblock,omitempty" jsonschema:"try the audio/unblock path when an image challenge appears"`
	// Inject installs the token into the page.
	Inject bool `json:"inject,omitempty" jsonschema:"install the returned token into the page before responding"`
	// KeepScreenshots writes debug frames.
	KeepScreenshots bool `json:"keepScreenshots,omitempty" jsonschema:"keep debug screenshots of each attempt"`
	// DragX/DragY are a caller-computed drag path, as flat [x,y,x,y,...] CSS px
	// pairs inside the challenge canvas. Empty delegates the path to the vision
	// sidecar.
	DragX []int `json:"dragX,omitempty" jsonschema:"optional flat X coordinates of a drag path inside the challenge canvas"`
	DragY []int `json:"dragY,omitempty" jsonschema:"optional flat Y coordinates matching dragX"`
}

// EgressInput is the input for browser_egress_state.
type EgressInput struct {
	SessionID string `json:"sessionId,omitempty" jsonschema:"session ID (defaults to active session)"`
	// Key reports the assignment for a different sticky key in the same pool,
	// without changing the session's own exit.
	Key string `json:"key,omitempty" jsonschema:"optional sticky key to report instead of the session's own"`
}

// EgressRotateInput is the input for browser_egress_rotate.
type EgressRotateInput struct {
	SessionID string `json:"sessionId,omitempty" jsonschema:"session ID (defaults to active session)"`
	Key       string `json:"key,omitempty" jsonschema:"optional sticky key to rotate instead of the session's own"`
	// NoDrain keeps existing tunnels alive. Default false, because keeping them
	// alive is exactly what makes a rotation appear to do nothing.
	NoDrain bool `json:"noDrain,omitempty" jsonschema:"keep existing connections alive instead of draining them"`
}

// registerAgentTools adds the captcha and egress tools.
func (s *Server) registerAgentTools() {
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "browser_captcha_detect",
		Description: "Detect which human-verification widget the current page mounts (reCAPTCHA v2/v3, hCaptcha, Turnstile, " +
			"Arkose) and return its sitekey, action and iframe. Cheap: one DOM read, no interaction. Use it to decide whether a page needs solving.",
	}, s.handleCaptchaDetect)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "browser_captcha_solve",
		Description: "Solve the human-verification widget on the current page and return a response token, optionally injecting it. " +
			"Tries a pass-through token first, then a humanized checkbox click, then the challenge (image grid via the local vision sidecar, " +
			"drag path, or audio). A partial result carries the live challenge state so you can continue instead of restarting.",
	}, s.handleCaptchaSolve)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "browser_captcha_hints",
		Description: "Return the live challenge state (stage, question, cell rectangles, token presence, iframe URLs) without " +
			"attempting a solve. Use it when you want to decide the next clicks yourself, optionally with a base64 screenshot " +
			"of the challenge area.",
	}, s.handleCaptchaHints)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "browser_egress_state",
		Description: "Report which upstream exit this session is currently using, the full pool with per-upstream success/failure " +
			"counters, and the active rotation policy. Read-only: it never reassigns an exit.",
	}, s.handleEgressState)

	mcp.AddTool(s.mcp, &mcp.Tool{
		Name: "browser_egress_rotate",
		Description: "Force this session onto a different upstream exit and drain its live connections so the change takes effect " +
			"on the next request. Use it after a block, a challenge loop, or a geo-restriction, without losing the session's cookies.",
	}, s.handleEgressRotate)
}

func (s *Server) handleCaptchaDetect(ctx context.Context, req *mcp.CallToolRequest, in CaptchaDetectInput) (*mcp.CallToolResult, types.CaptchaDetectResult, error) {
	sid, tid, apiErr := s.resolveSessionAndTab(req, in.SessionID, in.TabID)
	if apiErr != nil {
		return nil, types.CaptchaDetectResult{}, FormatError(apiErr)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, apiErr := s.cfg.Manager.CaptchaDetect(ctx, sid, tid)
	if apiErr != nil {
		return nil, types.CaptchaDetectResult{}, FormatError(apiErr)
	}
	return nil, *res, nil
}

func (s *Server) handleCaptchaHints(ctx context.Context, req *mcp.CallToolRequest, in CaptchaHintsInput) (*mcp.CallToolResult, types.CaptchaState, error) {
	sid, tid, apiErr := s.resolveSessionAndTab(req, in.SessionID, in.TabID)
	if apiErr != nil {
		return nil, types.CaptchaState{}, FormatError(apiErr)
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	res, apiErr := s.cfg.Manager.CaptchaHints(ctx, sid, tid, types.CaptchaHintsRequest{
		Family:     in.Family,
		Screenshot: in.Screenshot,
	})
	if apiErr != nil {
		return nil, types.CaptchaState{}, FormatError(apiErr)
	}
	return nil, *res, nil
}

func (s *Server) handleCaptchaSolve(ctx context.Context, req *mcp.CallToolRequest, in CaptchaSolveInput) (*mcp.CallToolResult, types.CaptchaSolveResult, error) {
	sid, tid, apiErr := s.resolveSessionAndTab(req, in.SessionID, in.TabID)
	if apiErr != nil {
		return nil, types.CaptchaSolveResult{}, FormatError(apiErr)
	}
	anchor, apiErr := anchorFrom(in)
	if apiErr != nil {
		return nil, types.CaptchaSolveResult{}, FormatError(apiErr)
	}
	drag, apiErr := dragFrom(in)
	if apiErr != nil {
		return nil, types.CaptchaSolveResult{}, FormatError(apiErr)
	}
	// The manager owns the authoritative deadline; this outer one only guards
	// against a caller asking for more than the transport should hold.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	res, apiErr := s.cfg.Manager.CaptchaSolve(ctx, sid, tid, types.CaptchaSolveRequest{
		Family:          in.Family,
		Anchor:          anchor,
		TimeoutMS:       in.TimeoutMS,
		Humanize:        in.Humanize,
		Retry:           in.Retry,
		ProxyUnblock:    in.ProxyUnblock,
		Inject:          in.Inject,
		KeepScreenshots: in.KeepScreenshots,
		Drag:            drag,
	})
	if apiErr != nil {
		return nil, types.CaptchaSolveResult{}, FormatError(apiErr)
	}
	return nil, *res, nil
}

// anchorFrom validates the all-or-nothing anchor override.
func anchorFrom(in CaptchaSolveInput) (*types.CaptchaRect, *types.APIError) {
	present := in.AnchorX != 0 || in.AnchorY != 0 || in.AnchorW != 0 || in.AnchorH != 0
	if !present {
		return nil, nil
	}
	if in.AnchorW <= 0 || in.AnchorH <= 0 {
		return nil, &types.APIError{
			Code:    types.CodeInvalidRequest,
			Message: "an anchor override needs a positive width and height",
			Detail:  map[string]any{"field": "anchorW/anchorH"},
		}
	}
	return &types.CaptchaRect{X: in.AnchorX, Y: in.AnchorY, W: in.AnchorW, H: in.AnchorH}, nil
}

// dragFrom zips the two coordinate arrays into a path.
func dragFrom(in CaptchaSolveInput) ([]types.CaptchaPoint, *types.APIError) {
	if len(in.DragX) == 0 && len(in.DragY) == 0 {
		return nil, nil
	}
	if len(in.DragX) != len(in.DragY) {
		return nil, &types.APIError{
			Code:    types.CodeInvalidRequest,
			Message: "dragX and dragY must have the same length",
			Detail:  map[string]any{"dragXLen": len(in.DragX), "dragYLen": len(in.DragY)},
		}
	}
	pts := make([]types.CaptchaPoint, 0, len(in.DragX))
	for i := range in.DragX {
		pts = append(pts, types.CaptchaPoint{X: in.DragX[i], Y: in.DragY[i]})
	}
	return pts, nil
}

func (s *Server) handleEgressState(ctx context.Context, req *mcp.CallToolRequest, in EgressInput) (*mcp.CallToolResult, types.EgressState, error) {
	sid, apiErr := s.resolveSession(req, in.SessionID)
	if apiErr != nil {
		return nil, types.EgressState{}, FormatError(apiErr)
	}
	res, apiErr := s.cfg.Manager.EgressState(sid, in.Key)
	if apiErr != nil {
		return nil, types.EgressState{}, FormatError(apiErr)
	}
	return nil, *res, nil
}

func (s *Server) handleEgressRotate(ctx context.Context, req *mcp.CallToolRequest, in EgressRotateInput) (*mcp.CallToolResult, types.RotateResult, error) {
	sid, apiErr := s.resolveSession(req, in.SessionID)
	if apiErr != nil {
		return nil, types.RotateResult{}, FormatError(apiErr)
	}
	res, apiErr := s.cfg.Manager.RotateEgress(sid, in.Key, in.NoDrain)
	if apiErr != nil {
		return nil, types.RotateResult{}, FormatError(apiErr)
	}
	return nil, *res, nil
}
