package captcha

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const testToken = "03AGdBq26VeryLongLookinGT0kenValueForTests_abcdefghijklmnop"

// v2Detection is the canned detection used by most solver tests.
func v2DetectionJSON() string {
	return detectProbeJSON(map[string]any{
		"iframes": []any{
			iframe("https://www.google.com/recaptcha/api2/anchor?ar=1&k=6LeIxAcTAAAAAJcZVRqyHh71UMIEGNQ_MXjiZKhI", ""),
		},
	})
}

// anchorJSON returns a found anchor result.
func anchorJSON(x, y, w, h int) string {
	return `{"found":true,"x":` + itoa(x) + `,"y":` + itoa(y) +
		`,"w":` + itoa(w) + `,"h":` + itoa(h) + `,"how":"iframe"}`
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func TestSolvePassThroughExistingToken(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{
		"detect": v2DetectionJSON(),
		"token":  testToken,
	})

	sol := NewSolver(fp)
	res, err := sol.Solve(context.Background(), SolveOptions{Humanize: true})
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	if res.Token != testToken {
		t.Fatalf("token = %q, want %q", res.Token, testToken)
	}
	if res.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", res.Attempts)
	}
	if res.TokenKind != KindPass {
		t.Errorf("token kind = %q, want %q", res.TokenKind, KindPass)
	}
	if res.Family != FamRecaptchaV2 {
		t.Errorf("family = %q, want recaptcha-v2", res.Family)
	}
	// The whole point of pass-through: no synthetic input was dispatched.
	if n := len(fp.mouseEvents()); n != 0 {
		t.Errorf("pass-through dispatched %d mouse events, want 0", n)
	}
}

func TestSolvePassThroughAfterExecute(t *testing.T) {
	fp := newFakePage()
	// First token read is empty, second (after execute) has a value.
	seq := counter("token", "", testToken)
	base := seq
	fp.handler = func(kind, expr string) (string, error) {
		if kind == "detect" {
			return v2DetectionJSON(), nil
		}
		if kind == "execute" {
			return `{"ok":true,"how":"execute(id=0)","err":""}`, nil
		}
		return base(kind, expr)
	}

	res, err := NewSolver(fp).Solve(context.Background(), SolveOptions{})
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	if res.Token != testToken {
		t.Fatalf("token = %q, want the execute-path token", res.Token)
	}
	if res.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", res.Attempts)
	}
	if !fp.sawEvalKind("execute") {
		t.Error("the widget's execute path was never invoked")
	}
	if n := len(fp.mouseEvents()); n != 0 {
		t.Errorf("execute path dispatched %d mouse events, want 0", n)
	}
}

// TestSolveInteractiveHumanized proves the click path runs a real trajectory:
// the token appears only after the press, and the pointer visits several
// intermediate points instead of teleporting onto the target.
func TestSolveInteractiveHumanized(t *testing.T) {
	fastPacing(t)
	fp := newFakePage()
	// Token stays empty until the press has been dispatched, then fills.
	var pressed bool
	fp.callHook = func(method string, params any) error {
		if method == "Input.dispatchMouseEvent" {
			if m, ok := params.(map[string]any); ok && m["type"] == "mouseReleased" {
				pressed = true
			}
		}
		return nil
	}
	base := counter("token", "")
	fp.handler = func(kind, expr string) (string, error) {
		switch kind {
		case "detect":
			return v2DetectionJSON(), nil
		case "anchor":
			return anchorJSON(100, 200, 304, 78), nil
		case "execute":
			return `{"ok":false,"how":"","err":"no grecaptcha"}`, nil
		case "token":
			if pressed {
				return testToken, nil
			}
			return "", nil
		}
		return base(kind, expr)
	}

	res, err := NewSolver(fp).Solve(context.Background(), SolveOptions{
		Humanize: true,
		Timeout:  20 * time.Second,
	})
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	if res.Token != testToken {
		t.Fatalf("token = %q, want %q", res.Token, testToken)
	}
	if res.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", res.Attempts)
	}

	events := fp.mouseEvents()
	moves := movePoints(events)
	if len(moves) < 4 {
		t.Fatalf("only %d intermediate moves recorded; humanization did not happen", len(moves))
	}
	// The path must be a real trajectory: consecutive points differ, and the
	// final point is inside the anchor box.
	distinct := 0
	for i := 1; i < len(moves); i++ {
		if moves[i] != moves[i-1] {
			distinct++
		}
	}
	if distinct < 3 {
		t.Errorf("only %d distinct movement steps; that is a teleport, not a curve", distinct)
	}
	last := moves[len(moves)-1]
	if last.X < 100 || last.X > 404 || last.Y < 200 || last.Y > 278 {
		t.Errorf("final pointer position %+v is outside the anchor box", last)
	}
	if n := countMouseType(events, "mousePressed"); n != 1 {
		t.Errorf("mousePressed count = %d, want 1", n)
	}
	if n := countMouseType(events, "mouseReleased"); n != 1 {
		t.Errorf("mouseReleased count = %d, want 1", n)
	}
}

// TestSolveInteractiveOffCentre asserts the press point is not the geometric
// centre of the box, which is the single strongest automation tell.
func TestSolveInteractiveOffCentre(t *testing.T) {
	const x, y, w, h = 100, 400, 300, 74
	centre := Point{X: x + float64(w)/2, Y: y + float64(h)/2}

	offCentre := 0
	const runs = 24
	for i := 0; i < runs; i++ {
		pt := pickTarget(Rect{X: x, Y: y, W: w, H: h}, true)
		// Inside the required 0.35-0.65 band of the box.
		fx := (pt.X - float64(x)) / float64(w)
		fy := (pt.Y - float64(y)) / float64(h)
		if fx < 0.35 || fx > 0.65 || fy < 0.35 || fy > 0.65 {
			t.Fatalf("target %+v (%.3f,%.3f) left the 0.35-0.65 band", pt, fx, fy)
		}
		if pt.X != centre.X || pt.Y != centre.Y {
			offCentre++
		}
	}
	// A triangular jitter can land on the centre occasionally; it must not do so
	// every time.
	if offCentre < runs/2 {
		t.Fatalf("only %d/%d targets were off-centre", offCentre, runs)
	}
}

func TestSolveInteractiveRetriesThenTimesOut(t *testing.T) {
	fastPacing(t)
	fp := newFakePage()
	fp.handler = func(kind, _ string) (string, error) {
		switch kind {
		case "detect":
			return v2DetectionJSON(), nil
		case "anchor":
			return anchorJSON(50, 50, 304, 78), nil
		case "execute":
			return `{"ok":false,"how":"","err":"no grecaptcha"}`, nil
		}
		return defaultEval(kind)
	}

	start := time.Now()
	_, err := NewSolver(fp).Solve(context.Background(), SolveOptions{
		Humanize: true,
		Timeout:  1200 * time.Millisecond,
		Retry:    2,
	})
	if err == nil {
		t.Fatal("Solve reported success with no token")
	}
	var se *SolveError
	if !errors.As(err, &se) {
		t.Fatalf("error is %T, want *SolveError", err)
	}
	if se.Family != FamRecaptchaV2 {
		t.Errorf("error family = %q, want recaptcha-v2", se.Family)
	}
	if se.Elapsed <= 0 {
		t.Errorf("error elapsed = %d, want the measured runtime", se.Elapsed)
	}
	if !strings.Contains(err.Error(), "recaptcha-v2") {
		t.Errorf("error message does not name the family: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "ms") {
		t.Errorf("error message does not carry an elapsed time: %q", err.Error())
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("Solve returned after %v, before its own budget", elapsed)
	}
}

func TestSolveUnknownFamilyFails(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
		"iframes": []any{}, "divs": []any{},
	})})

	_, err := NewSolver(fp).Solve(context.Background(), SolveOptions{})
	if err == nil {
		t.Fatal("Solve succeeded with no widget on the page")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("error = %v, want it to wrap ErrNotFound", err)
	}
}

// TestSolveInvisibleV3FailsStructured covers the score-based branch: there is no
// checkbox to press, so the only honest outcome is a structured failure that
// names the family.
func TestSolveInvisibleV3FailsStructured(t *testing.T) {
	fp := newFakePage()
	fp.handler = func(kind, _ string) (string, error) {
		if kind == "detect" {
			return detectProbeJSON(map[string]any{
				"scripts": []any{"https://www.google.com/recaptcha/api.js?render=6Lc_aCMTAAAAABx7u2W0WPXnVbI_v6ZdbM6rYf16"},
				"cfg":     map[string]any{"clients": 1, "sitekey": "6Lc_aCMTAAAAABx7u2W0WPXnVbI_v6ZdbM6rYf16", "action": "login"},
			}), nil
		}
		if kind == "execute" {
			return `{"ok":true,"how":"execute(sitekey)","err":""}`, nil
		}
		return defaultEval(kind)
	}

	_, err := NewSolver(fp).Solve(context.Background(), SolveOptions{Timeout: 800 * time.Millisecond})
	if err == nil {
		t.Fatal("v3 solve reported success without a token")
	}
	var se *SolveError
	if !errors.As(err, &se) {
		t.Fatalf("error is %T, want *SolveError", err)
	}
	if se.Family != FamRecaptchaV3 {
		t.Errorf("family = %q, want recaptcha-v3", se.Family)
	}
	if p := fp.evalKinds(); len(p) > 0 {
		for _, k := range p {
			if k == "anchor" {
				t.Error("v3 path tried to locate a checkbox anchor")
			}
		}
	}
}

func TestSolveNilPage(t *testing.T) {
	if _, err := NewSolver(nil).Solve(context.Background(), SolveOptions{}); err == nil {
		t.Fatal("Solve accepted a nil page")
	}
}

func TestSolveHonoursCancelledContext(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{
		"detect": v2DetectionJSON(),
		"anchor": anchorJSON(10, 10, 300, 70),
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := NewSolver(fp).Solve(ctx, SolveOptions{Humanize: true}); err == nil {
		t.Fatal("Solve ignored an already-cancelled context")
	}
}

// TestSolveRespectsDeadlineOnNestedPolls pins the bound bug where the final token
// poll used a flat 15s budget and let a 2s Timeout return after 17s.
func TestSolveRespectsDeadlineOnNestedPolls(t *testing.T) {
	fastPacing(t)
	fp := newFakePage()
	fp.handler = func(kind, _ string) (string, error) {
		switch kind {
		case "detect":
			return v2DetectionJSON(), nil
		case "anchor":
			return anchorJSON(50, 50, 304, 78), nil
		case "execute":
			return `{"ok":false,"how":"","err":"no grecaptcha"}`, nil
		case "layout":
			// A challenge is on screen, so solveChallenge will run and then want
			// a flat 15s recheck poll.
			return `{"question":"Select all images with buses","cells":[
				{"x":0,"y":0,"w":50,"h":50},{"x":50,"y":0,"w":50,"h":50},
				{"x":0,"y":50,"w":50,"h":50},{"x":50,"y":50,"w":50,"h":50}],
				"kind":"grid","canvas":null,"handle":null,"errs":[]}`, nil
		}
		return defaultEval(kind)
	}

	const budget = 2 * time.Second
	start := time.Now()
	_, err := NewSolver(fp).Solve(context.Background(), SolveOptions{
		Timeout: budget,
		Retry:   1,
		// No vision: the grid cannot be answered, so the run must end near the
		// deadline rather than after a nested 15s poll.
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Solve reported success with an unsolvable grid")
	}
	// Generous slack for CI, but far under the 15s a flat nested poll would add.
	if limit := budget + 3*time.Second; elapsed > limit {
		t.Fatalf("Solve took %v, exceeding %v for a %v budget", elapsed, limit, budget)
	}
}

// TestPollBudgetClamps proves the helper itself, including the outside-Solve case.
func TestPollBudgetClamps(t *testing.T) {
	s := NewSolver(newFakePage())
	// Outside a run the deadline is zero: the full cap is honoured.
	if got := s.pollBudget(15 * time.Second); got != 15*time.Second {
		t.Errorf("outside Solve pollBudget = %v, want the full 15s", got)
	}
	// Inside a run, the remaining deadline wins.
	s.deadline = time.Now().Add(400 * time.Millisecond)
	if got := s.pollBudget(15 * time.Second); got > 600*time.Millisecond {
		t.Errorf("pollBudget = %v, want it clamped near the 400ms remaining", got)
	}
	// Never below one poll interval.
	s.deadline = time.Now().Add(-time.Second)
	if got := s.pollBudget(15 * time.Second); got != pollInterval {
		t.Errorf("pollBudget = %v, want the %v floor", got, pollInterval)
	}
}

// TestPaceDivisorDefaultsToProduction guards the pacing knob: it must be 1 unless
// a test raises it, or every real solve would type impossibly fast.
func TestPaceDivisorDefaultsToProduction(t *testing.T) {
	if got := paceDivisor.Load(); got != 1 {
		t.Fatalf("paceDivisor = %d outside a test override, want 1", got)
	}
}
