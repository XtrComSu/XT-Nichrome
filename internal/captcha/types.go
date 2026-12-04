package captcha

import (
	"context"
	"time"

	"github.com/xtrcom/xt-nichrome/internal/types"
)

// CDPPage is the narrow slice of *browser.Page this package drives. Keeping it
// this small is deliberate: the solver must be exercisable from a fake without
// a browser process, and it must not grow a dependency on internal/browser.
//
// *browser.Page satisfies CDPPage directly:
//
//	func (p *Page) Call(ctx context.Context, method string, params any, out any) error
//	func (p *Page) Evaluate(ctx context.Context, expr string, out any) *types.APIError
type CDPPage interface {
	// Call issues one raw CDP command and decodes the result into out.
	Call(ctx context.Context, method string, params any, out any) error
	// Evaluate runs a JS expression in the page's main world, decoding the
	// JSON-serialisable result into out.
	Evaluate(ctx context.Context, expr string, out any) *types.APIError
}

// Point is a viewport coordinate in CSS pixels.
type Point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Rect is a viewport rectangle in CSS pixels.
type Rect struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

// Center returns the rect midpoint.
func (r Rect) Center() Point {
	return Point{X: float64(r.X) + float64(r.W)/2, Y: float64(r.Y) + float64(r.H)/2}
}

// Empty reports a zero or negative-area rect.
func (r Rect) Empty() bool { return r.W <= 0 || r.H <= 0 }

// Anchor is where the widget is on screen.
type Anchor struct {
	X, Y, W, H int
	Found      bool
}

// Rect returns the anchor as a Rect.
func (a Anchor) Rect() Rect { return Rect{X: a.X, Y: a.Y, W: a.W, H: a.H} }

// Detection is the fingerprint of the widget found on the current page.
type Detection struct {
	Family     Family  `json:"family"`
	Sitekey    string  `json:"sitekey,omitempty"`
	IframeSrc  string  `json:"iframeSrc,omitempty"`
	Invisible  bool    `json:"invisible,omitempty"`
	Enterprise bool    `json:"enterprise,omitempty"`
	Action     string  `json:"action,omitempty"`
	CData      string  `json:"cdata,omitempty"`
	Confidence float64 `json:"confidence"`

	// Pending is true when the family was identified from a mounted container
	// element alone and no vendor asset (script, iframe, or grecaptcha config)
	// has loaded yet. That is a real intermediate state: the page has rendered
	// its widget slot but the SDK is still in flight, or a privacy extension
	// blocked the vendor host.
	//
	// A caller should treat Pending as "wait and re-probe" rather than "act":
	// the checkbox is not clickable yet, and a form submitted now will bounce.
	// Pending is never set for vendor-URL evidence, which is confirmed by
	// construction.
	Pending bool `json:"pending,omitempty"`
}

// MouseDriver lets a caller supply its own pointer implementation (a physical
// cursor, an OS-level input daemon, or a recorder in tests). When it is nil the
// solver dispatches CDP Input.dispatchMouseEvent itself.
type MouseDriver interface {
	MoveTo(ctx context.Context, x, y int) error
	Down(ctx context.Context) error
	Up(ctx context.Context) error
}

// VisionSolver classifies challenge cells for a prompt. cells holds encoded
// PNG bytes in reading order (row-major, 0-based indices).
//
// A returned index that is out of range or duplicated is dropped by the caller,
// so implementations may be approximate.
type VisionSolver interface {
	Classify(ctx context.Context, question string, cells [][]byte) ([]int, error)
}

// AudioSolver transcribes challenge audio.
type AudioSolver interface {
	Transcribe(ctx context.Context, wav []byte) (string, error)
}

// SolveOptions tunes one Solve run. The zero value is valid: family is detected,
// the anchor is located, timeouts default, and three interactive attempts are
// allowed.
type SolveOptions struct {
	// Family skips detection when set to a known family.
	Family Family
	// Anchor skips anchor location when Found is true.
	Anchor Anchor
	// Timeout bounds the whole run. Default 90s (interactive) — a pass-through
	// attempt against an already-solved widget is additionally capped at 20s.
	Timeout time.Duration
	// Mouse overrides synthetic CDP pointer events.
	Mouse MouseDriver
	// Humanize enables jitter, micro-moves and off-centre targeting.
	Humanize bool
	// Retry is the number of interactive attempts. Default 3, minimum 1.
	Retry int
	// ProxyUnblock enables the audio/unblock detour when a challenge appears.
	ProxyUnblock bool
	// Drag is a caller-supplied drag path in pixels inside the puzzle canvas.
	// When empty the path is derived by the vision sidecar.
	Drag []Point
	// Logger receives progress lines. Never receives tokens.
	Logger func(string, ...any)

	// Vision overrides the default local sidecar (CAPTCHA_VISION_URL).
	Vision VisionSolver
	// Audio overrides the default local sidecar (CAPTCHA_AUDIO_URL,
	// CAPTCHA_VISION_URL+"/audio").
	Audio AudioSolver
	// DebugDir, when set, receives captured PNG frames; their paths land in
	// Result.Screenshots. Empty means no frames are written.
	DebugDir string
}

// Result is the outcome of one Solve run.
//
// It carries no JSON tags on purpose. The wire contract belongs to the daemon's
// own result type, which maps Duration to an explicit millisecond field. Encoding
// a time.Duration directly would emit NANOSECONDS under any tag name, so a tag
// here could only ever be misleading.
type Result struct {
	Family       Family
	Token        string
	TokenKind    string
	Attempts     int
	PuzzleSolved bool
	Duration     time.Duration
	Screenshots  []string
	Notes        []string
}

// ChallengeState is the compact live description an agent loop uses to decide
// the next action instead of clicking blindly.
//
// SnapshotURL and Generation are caller-populated: this package has no notion of
// tab identity or document generation, so Hints leaves them zero and the adapter
// that holds the session fills them in. Untagged for the same nanos-vs-millis
// reason as Result.
type ChallengeState struct {
	Family         Family
	Stage          string
	Question       string
	Cells          []Rect
	Instructions   string
	ScreenshotPath string
	TokenPresent   bool
	Iframes        []string

	// SnapshotURL is the page URL at the time of the probe. Caller-populated.
	SnapshotURL string
	// Generation is the document generation at the time of the probe.
	// Caller-populated.
	Generation int64
}

// Solve stages reported in ChallengeState.Stage and SolveError.Stage.
const (
	StageIdle      = "idle"
	StageCheckbox  = "checkbox"
	StageChallenge = "challenge"
	StageToken     = "token"
	StageBlocked   = "blocked"
	StageError     = "error"
)
