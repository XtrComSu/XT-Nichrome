package captcha

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"sync"
	"testing"

	"github.com/xtrcom/xt-nichrome/internal/types"
)

// fakePage is a CDPPage that answers exactly the methods this package calls and
// records everything it was asked to do. It runs with no Chromium, no network,
// and no goroutines of its own.
//
// Scripted behaviour is expressed as:
//   - evalResults: an ordered queue of canned results. Each entry is matched
//     against the probe category the package is running (detect, token, anchor,
//     layout, execute, inject, verify, audio...), so tests do not depend on exact
//     expression text — only on the contract each probe implements.
//   - a per-category handler, so a test can make a probe dynamic (e.g. return an
//     empty token for the first N polls, then a real one).
type fakePage struct {
	mu sync.Mutex

	// calls records every CDP command in order: method + params.
	calls []fakeCall
	// evals records every Evaluate expression in order.
	evals []string
	// mouse holds every Input.dispatchMouseEvent params map, in order.
	mouse []map[string]any
	// keys holds every Input.dispatchKeyEvent params map, in order.
	keys []map[string]any
	// inserted holds every Input.insertText payload, in order.
	inserted []string

	// handler resolves a probe category to a canned JSON string. When nil the
	// category falls back to defaults.
	handler func(kind string, expr string) (string, error)

	// screenshotPNG is returned by Page.captureScreenshot; nil means "generate
	// a small deterministic PNG".
	screenshotPNG []byte
	// screenshotCalls counts capture requests.
	screenshotCalls int

	// frameTree is the raw Page.getFrameTree result body.
	frameTree string

	// callHook lets a test override or fail a specific CDP method.
	callHook func(method string, params any) error
}

type fakeCall struct {
	method string
	params any
}

func newFakePage() *fakePage { return &fakePage{} }

// Call implements CDPPage.
func (f *fakePage) Call(ctx context.Context, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{method: method, params: params})
	hook := f.callHook
	f.mu.Unlock()

	if hook != nil {
		if err := hook(method, params); err != nil {
			return err
		}
	}

	switch method {
	case "Input.dispatchMouseEvent":
		f.mu.Lock()
		if m, ok := params.(map[string]any); ok {
			f.mouse = append(f.mouse, m)
		}
		f.mu.Unlock()
		return nil
	case "Input.dispatchKeyEvent":
		f.mu.Lock()
		if m, ok := params.(map[string]any); ok {
			f.keys = append(f.keys, m)
		}
		f.mu.Unlock()
		return nil
	case "Input.insertText":
		f.mu.Lock()
		if m, ok := params.(map[string]any); ok {
			if s, ok := m["text"].(string); ok {
				f.inserted = append(f.inserted, s)
			}
		}
		f.mu.Unlock()
		return nil
	case "Page.captureScreenshot":
		f.mu.Lock()
		f.screenshotCalls++
		blob := f.screenshotPNG
		f.mu.Unlock()
		if blob == nil {
			// Honour the clip rect the way the real compositor does: a clip of
			// 100x100 yields a 100x100 PNG. A fake that always returned one size
			// could not catch a clip-passing bug.
			w, h := 24, 24
			if m, ok := params.(map[string]any); ok {
				if clip, ok := m["clip"].(map[string]any); ok {
					if v, ok := toFloat(clip["width"]); ok && v > 0 {
						w = int(v)
					}
					if v, ok := toFloat(clip["height"]); ok && v > 0 {
						h = int(v)
					}
				}
			}
			blob = generatePNG(w, h)
		}
		assignCallResult(out, map[string]any{"data": base64.StdEncoding.EncodeToString(blob)})
		return nil
	case "Page.getFrameTree":
		f.mu.Lock()
		tree := f.frameTree
		f.mu.Unlock()
		if tree == "" {
			tree = `{"frame":{"id":"ROOT","url":"https://fixture.test/","securityOrigin":"https://fixture.test"}}`
		}
		var body any
		if err := json.Unmarshal([]byte(tree), &body); err != nil {
			return fmt.Errorf("fakePage: bad frameTree fixture: %w", err)
		}
		assignCallResult(out, map[string]any{"frameTree": body})
		return nil
	case "Runtime.releaseObject":
		return nil
	}
	return nil
}

// Evaluate implements CDPPage. It classifies the expression, then asks the
// handler (or the defaults) for a result, and decodes it into out exactly the way
// browser.Page.Evaluate does: JSON unmarshal of a raw value.
func (f *fakePage) Evaluate(ctx context.Context, expr string, out any) *types.APIError {
	if err := ctx.Err(); err != nil {
		return &types.APIError{Code: types.CodeTimeout, Message: "context cancelled"}
	}
	f.mu.Lock()
	f.evals = append(f.evals, expr)
	handler := f.handler
	f.mu.Unlock()

	kind := classifyExpr(expr)
	raw, err := "", error(nil)
	if handler != nil {
		raw, err = handler(kind, expr)
	} else {
		raw, err = defaultEval(kind)
	}
	if err != nil {
		return &types.APIError{Code: types.CodeInternal, Message: err.Error()}
	}
	if out != nil && raw != "" {
		// Every probe in this package returns a JS string, so CDP delivers the
		// result value as a JSON-encoded string. Marshalling `raw` reproduces
		// that exactly instead of handing out a bare object.
		encoded, merr := json.Marshal(raw)
		if merr != nil {
			return &types.APIError{Code: types.CodeInternal, Message: "could not encode page result"}
		}
		if uerr := json.Unmarshal(encoded, out); uerr != nil {
			return &types.APIError{Code: types.CodeInternal, Message: "could not decode page result: " + uerr.Error()}
		}
	}
	return nil
}

// classifyExpr maps an expression to the probe category it implements, by
// looking for the shape-defining tokens the package's probes contain. This keeps
// the fake honest without coupling it to byte-exact expression text.
func classifyExpr(expr string) string {
	switch {
	case strings.Contains(expr, "___grecaptcha_cfg") && strings.Contains(expr, "shadow"):
		return "detect"
	case strings.Contains(expr, "hcaptcha.getResponse"):
		return "token"
	case strings.Contains(expr, "how:") && strings.Contains(expr, "matchFrame"):
		return "anchor"
	case strings.Contains(expr, "rc-imageselect-table"):
		return "layout"
	case strings.Contains(expr, "getterPatched"):
		return "inject"
	case strings.Contains(expr, "recaptcha-verify-button"):
		return "verify"
	case strings.Contains(expr, "audio-source"):
		return "audio-src"
	case strings.Contains(expr, "recaptcha-audio-button") || strings.Contains(expr, "audio-challenge-button"):
		return "audio-button"
	case strings.Contains(expr, "audio-response"):
		return "audio-field"
	case strings.Contains(expr, "res.how"):
		return "execute"
	}
	return "unknown"
}

// defaultEval returns a benign default for each category so a test only has to
// script the parts it cares about.
func defaultEval(kind string) (string, error) {
	switch kind {
	case "detect":
		return `{"title":"","url":"","iframes":[],"divs":[],"textareas":[],"scripts":[],"shadow":[],"cfg":null,"errs":[]}`, nil
	case "token":
		return "", nil
	case "anchor", "verify", "audio-button", "audio-field":
		return `{"found":false}`, nil
	case "layout":
		return `{"question":"","instructions":"","cells":[],"kind":"","canvas":null,"handle":null,"errs":[]}`, nil
	case "inject":
		return `{"field":"","mode":"none","fieldFound":false,"callbackCalled":false,"getterPatched":false,"fallbackCreated":false,"valueSet":false}`, nil
	case "execute":
		return `{"ok":false,"how":"","err":"no grecaptcha"}`, nil
	case "audio-src":
		return `{"src":"","kind":""}`, nil
	}
	return "", nil
}

// assignCallResult decodes a params map into an out pointer via JSON, mirroring
// the real transport's decoding.
func assignCallResult(out any, v any) {
	if out == nil {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_ = json.Unmarshal(b, out)
}

// --- inspection helpers -----------------------------------------------------

func (f *fakePage) mouseEvents() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.mouse...)
}

func (f *fakePage) keyEvents() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.keys...)
}

func (f *fakePage) insertTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.inserted...)
}

func (f *fakePage) evalCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.evals)
}

func (f *fakePage) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.method == method {
			n++
		}
	}
	return n
}

func (f *fakePage) evalKinds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.evals))
	for _, e := range f.evals {
		out = append(out, classifyExpr(e))
	}
	return out
}

func (f *fakePage) sawEvalKind(kind string) bool {
	for _, k := range f.evalKinds() {
		if k == kind {
			return true
		}
	}
	return false
}

// movePoints extracts the mouseMoved coordinates in dispatch order.
func movePoints(events []map[string]any) []Point {
	var pts []Point
	for _, ev := range events {
		if ev["type"] != "mouseMoved" {
			continue
		}
		x, _ := toFloat(ev["x"])
		y, _ := toFloat(ev["y"])
		pts = append(pts, Point{X: x, Y: y})
	}
	return pts
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// countMouseType counts events of a given type.
func countMouseType(events []map[string]any, typ string) int {
	n := 0
	for _, ev := range events {
		if ev["type"] == typ {
			n++
		}
	}
	return n
}

// generatePNG builds a small valid PNG so capture paths get real decodable bytes.
func generatePNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 5), B: 0x80, A: 0xff})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// scripted returns a handler that answers categories from a map, falling back to
// the default for anything absent.
func scripted(m map[string]string) func(string, string) (string, error) {
	return func(kind, _ string) (string, error) {
		if v, ok := m[kind]; ok {
			return v, nil
		}
		return defaultEval(kind)
	}
}

// counter returns a handler that yields the given sequence for one category and
// the default everywhere else; once the sequence is exhausted the last value
// repeats.
func counter(kind string, seq ...string) func(string, string) (string, error) {
	var mu sync.Mutex
	i := 0
	return func(k, _ string) (string, error) {
		if k != kind {
			return defaultEval(k)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seq) == 0 {
			return defaultEval(k)
		}
		v := seq[i]
		if i < len(seq)-1 {
			i++
		}
		return v, nil
	}
}

// fastPacing compresses the humanized delays for the duration of a test and
// restores the production pacing afterwards. Without it every humanized solve
// spends real seconds in inter-event sleeps and the suite becomes unusable as a
// review gate.
func fastPacing(t *testing.T) {
	t.Helper()
	const divisor = 200
	prev := paceDivisor.Load()
	paceDivisor.Store(divisor)
	t.Cleanup(func() { paceDivisor.Store(prev) })
}
