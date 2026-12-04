package captcha

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

// wavBytes is a minimal RIFF/WAVE header; the audio sidecar only forwards bytes,
// so a well-formed prefix is enough to prove they reach it intact.
func wavBytes() []byte {
	b := make([]byte, 44)
	copy(b[0:], "RIFF")
	copy(b[8:], "WAVEfmt ")
	return b
}

// TestSolveAudioPath drives the whole unblock detour: audio toggle click, in-page
// audio fetch, transcription, humanized typing, submit, token.
func TestSolveAudioPath(t *testing.T) {
	fastPacing(t)
	fp := newFakePage()

	audioPayload := base64.StdEncoding.EncodeToString(wavBytes())
	var typed strings.Builder
	fp.callHook = func(method string, params any) error {
		if method == "Input.insertText" {
			if m, ok := params.(map[string]any); ok {
				if s, ok := m["text"].(string); ok {
					typed.WriteString(s)
				}
			}
		}
		return nil
	}

	// The token appears only after the audio answer has been submitted.
	var submitted bool
	fp.handler = func(kind, expr string) (string, error) {
		switch kind {
		case "detect":
			return v2DetectionJSON(), nil
		case "anchor":
			return anchorJSON(100, 50, 304, 78), nil
		case "execute":
			return `{"ok":false,"how":"","err":"no grecaptcha"}`, nil
		case "layout":
			// A real audio-only challenge reports kind "audio", which lets the
			// solver skip the blind token poll instead of waiting it out.
			return `{"question":"","instructions":"","cells":[],"kind":"audio","canvas":null,"handle":null,"errs":[]}`, nil
		case "audio-button":
			return `{"found":true,"x":300,"y":400,"w":44,"h":44}`, nil
		case "audio-src":
			return `{"src":"https://www.google.com/recaptcha/api2/payload?c=abc","kind":"link"}`, nil
		case "audio-field":
			return `{"found":true,"x":200,"y":420,"w":280,"h":36}`, nil
		case "verify":
			// Submitting the answer is what makes the token appear.
			submitted = true
			return `{"found":true,"x":350,"y":470,"w":90,"h":40}`, nil
		case "token":
			if submitted {
				return testToken, nil
			}
			return "", nil
		}
		// The in-page fetch of the audio payload returns base64 bytes.
		if strings.Contains(expr, "fetch(") {
			return audioPayload, nil
		}
		return defaultEval(kind)
	}

	audio := &fakeAudio{fn: func(_ context.Context, wav []byte) (string, error) {
		if len(wav) != len(wavBytes()) {
			t.Errorf("sidecar received %d audio bytes, want %d", len(wav), len(wavBytes()))
		}
		if !strings.HasPrefix(string(wav), "RIFF") {
			t.Errorf("sidecar received %q, want a RIFF header", string(wav[:4]))
		}
		return "a5f2d1", nil
	}}

	res, err := NewSolver(fp).Solve(context.Background(), SolveOptions{
		Humanize:     true,
		Timeout:      20 * time.Second,
		ProxyUnblock: true,
		Audio:        audio,
	})
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	if res.Token != testToken {
		t.Fatalf("token = %q, want %q", res.Token, testToken)
	}
	if res.TokenKind != KindUnblock {
		t.Errorf("token kind = %q, want %q for an audio unblock", res.TokenKind, KindUnblock)
	}
	// The typing split is the contract: leading characters go out as real key
	// events, and only the trailing two use Input.insertText. So insertText must
	// carry exactly "d1" for the answer "a5f2d1", and the keys must carry the rest.
	if got := typed.String(); got != "d1" {
		t.Errorf("insertText carried %q, want %q (the trailing two characters)", got, "d1")
	}
	keys := fp.keyEvents()
	if len(keys) == 0 {
		t.Error("no key events were dispatched for the audio answer")
	}
	var keyed strings.Builder
	for _, ev := range keys {
		if k, ok := ev["type"].(string); ok && k == "keyDown" {
			if txt, ok := ev["text"].(string); ok {
				keyed.WriteString(txt)
			}
		}
	}
	if got := keyed.String(); got != "a5f2" {
		t.Errorf("key events carried %q, want %q (everything but the trailing two)", got, "a5f2")
	}
	// The audio button and the verify control were both pressed.
	if n := countMouseType(fp.mouseEvents(), "mousePressed"); n < 3 {
		t.Errorf("press count = %d, want at least 3 (checkbox, audio, verify)", n)
	}
}

// TestSolveAudioMissingSolverIsHonest proves a page that shows an audio challenge
// with no sidecar reports the reason instead of typing garbage.
func TestSolveAudioMissingSolverIsHonest(t *testing.T) {
	fastPacing(t)
	t.Setenv(EnvAudioURL, "") // no ambient sidecar
	fp := newFakePage()
	fp.handler = func(kind, _ string) (string, error) {
		switch kind {
		case "detect":
			return v2DetectionJSON(), nil
		case "anchor":
			return anchorJSON(100, 50, 304, 78), nil
		case "execute":
			return `{"ok":false,"how":"","err":"no grecaptcha"}`, nil
		case "layout":
			return `{"question":"","instructions":"","cells":[],"kind":"audio","canvas":null,"handle":null,"errs":[]}`, nil
		case "audio-button":
			return `{"found":true,"x":300,"y":400,"w":44,"h":44}`, nil
		}
		return defaultEval(kind)
	}

	_, err := NewSolver(fp).Solve(context.Background(), SolveOptions{
		Timeout:      3 * time.Second,
		Retry:        1,
		ProxyUnblock: true,
	})
	if err == nil {
		t.Fatal("audio path reported success with no transcription backend")
	}
	// No answer field was typed into.
	for _, ev := range fp.keyEvents() {
		if k, _ := ev["key"].(string); k == "a" {
			t.Error("typed into the answer field without a transcription")
		}
	}
}

func TestSolveAudioUnsupportedFamily(t *testing.T) {
	fp := newFakePage()
	s := NewSolver(fp)
	// Turnstile has no audio challenge.
	_, err := s.solveAudio(context.Background(), Detection{Family: FamTurnstile},
		SolveOptions{Audio: &fakeAudio{fn: func(context.Context, []byte) (string, error) { return "x", nil }}},
		&Result{})
	if err == nil {
		t.Fatal("solveAudio accepted a family with no audio challenge")
	}
	if !strings.Contains(err.Error(), "no audio challenge") {
		t.Errorf("error = %v, want it to name the missing audio challenge", err)
	}
}

func TestSolveAudioNoAudioButton(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"audio-button": `{"found":false}`})
	s := NewSolver(fp)
	_, err := s.solveAudio(context.Background(), Detection{Family: FamRecaptchaV2},
		SolveOptions{Audio: &fakeAudio{fn: func(context.Context, []byte) (string, error) { return "x", nil }}},
		&Result{})
	if err == nil {
		t.Fatal("solveAudio proceeded with no audio button")
	}
}

func TestFetchAudioRejectsInPageError(t *testing.T) {
	fp := newFakePage()
	fp.handler = func(kind, expr string) (string, error) {
		if strings.Contains(expr, "fetch(") {
			return "ERR:HTTP 403", nil
		}
		return defaultEval(kind)
	}
	_, err := NewSolver(fp).fetchAudio(context.Background(), "https://example.test/payload")
	if err == nil {
		t.Fatal("fetchAudio accepted an in-page error")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("error = %v, want it to carry the in-page failure", err)
	}
}

func TestFetchAudioBlobUsesBlobPath(t *testing.T) {
	fp := newFakePage()
	payload := base64.StdEncoding.EncodeToString(wavBytes())
	fp.handler = func(kind, expr string) (string, error) {
		if strings.Contains(expr, "fetch(") {
			return payload, nil
		}
		return defaultEval(kind)
	}
	got, err := NewSolver(fp).fetchAudio(context.Background(), "blob:https://fixture.test/abc-123")
	if err != nil {
		t.Fatalf("fetchAudio: %v", err)
	}
	if len(got) != len(wavBytes()) {
		t.Fatalf("got %d bytes, want %d", len(got), len(wavBytes()))
	}
}

func TestDecodeInPageBytes(t *testing.T) {
	if _, err := decodeInPageBytes("ERR:boom"); err == nil {
		t.Error("accepted an ERR: payload")
	}
	if _, err := decodeInPageBytes(""); err == nil {
		t.Error("accepted an empty payload")
	}
	if _, err := decodeInPageBytes("!!!not base64!!!"); err == nil {
		t.Error("accepted invalid base64")
	}
	if _, err := decodeInPageBytes(base64.StdEncoding.EncodeToString(nil)); err == nil {
		t.Error("accepted a zero-length payload")
	}
	got, err := decodeInPageBytes(base64.StdEncoding.EncodeToString([]byte("RIFF")))
	if err != nil {
		t.Fatalf("decodeInPageBytes: %v", err)
	}
	if string(got) != "RIFF" {
		t.Errorf("decoded %q, want RIFF", got)
	}
}

// --- small helpers that had no coverage -------------------------------------

func TestLookupKeySpec(t *testing.T) {
	tests := []struct {
		r       rune
		ok      bool
		wantKey string
		wantVK  int
		shift   bool
	}{
		{r: 'a', ok: true, wantKey: "a", wantVK: 65},
		{r: 'Z', ok: true, wantKey: "Z", wantVK: 90, shift: true},
		{r: '7', ok: true, wantKey: "7", wantVK: 55},
		{r: ' ', ok: true, wantKey: " "},
		{r: '-', ok: true, wantKey: "-", wantVK: 189},
		{r: '!', ok: true, wantKey: "!", wantVK: 49, shift: true},
		{r: '?', ok: true, wantKey: "?", wantVK: 191, shift: true},
		{r: 'é', ok: false},
		{r: '中', ok: false},
	}
	for _, tc := range tests {
		spec, ok := lookupKeySpec(tc.r)
		if ok != tc.ok {
			t.Errorf("lookupKeySpec(%q) ok = %v, want %v", tc.r, ok, tc.ok)
			continue
		}
		if !ok {
			continue
		}
		if spec.Key != tc.wantKey {
			t.Errorf("lookupKeySpec(%q) key = %q, want %q", tc.r, spec.Key, tc.wantKey)
		}
		if tc.wantVK != 0 && spec.VK != tc.wantVK {
			t.Errorf("lookupKeySpec(%q) vk = %d, want %d", tc.r, spec.VK, tc.wantVK)
		}
		if spec.Shift != tc.shift {
			t.Errorf("lookupKeySpec(%q) shift = %v, want %v", tc.r, spec.Shift, tc.shift)
		}
	}
}

func TestFamilyValidAndInteractive(t *testing.T) {
	for _, f := range []Family{FamRecaptchaV2, FamRecaptchaV3, FamHCaptcha, FamTurnstile, FamArkose} {
		if !f.valid() {
			t.Errorf("%s reported invalid", f)
		}
	}
	if FamUnknown.valid() || Family("nope").valid() {
		t.Error("an unknown family reported valid")
	}
	// v3 is score-based: there is no checkbox to press.
	if FamRecaptchaV3.interactive() {
		t.Error("recaptcha-v3 reported interactive")
	}
	for _, f := range []Family{FamRecaptchaV2, FamHCaptcha, FamTurnstile, FamArkose} {
		if !f.interactive() {
			t.Errorf("%s reported non-interactive", f)
		}
	}
}

func TestRectCenterAndEmpty(t *testing.T) {
	r := Rect{X: 10, Y: 20, W: 100, H: 50}
	c := r.Center()
	if c.X != 60 || c.Y != 45 {
		t.Errorf("Center() = %+v, want (60,45)", c)
	}
	if r.Empty() {
		t.Error("a sized rect reported empty")
	}
	if !(Rect{}).Empty() {
		t.Error("a zero rect reported non-empty")
	}
	if !(Rect{W: 0, H: 10}).Empty() {
		t.Error("a zero-width rect reported non-empty")
	}
}

func TestAudioForPrefersExplicitThenEnvThenNil(t *testing.T) {
	t.Setenv(EnvAudioURL, "")
	t.Setenv(EnvVisionURL, "")

	// Explicit wins.
	explicit := &fakeAudio{fn: func(context.Context, []byte) (string, error) { return "x", nil }}
	if got := audioFor(SolveOptions{Audio: explicit}); got != AudioSolver(explicit) {
		t.Error("audioFor ignored the explicit solver")
	}
	// Env is used when nothing is passed explicitly.
	t.Setenv(EnvAudioURL, "http://127.0.0.1:9/audio")
	if got := audioFor(SolveOptions{}); got == nil {
		t.Error("audioFor ignored the environment setting")
	}
	// Nothing at all yields nil so the caller sees ErrNoAudio.
	t.Setenv(EnvAudioURL, "")
	if got := audioFor(SolveOptions{}); got != nil {
		t.Error("audioFor invented a solver with no configuration")
	}
}

func TestVisionForPrefersExplicitThenNil(t *testing.T) {
	t.Setenv(EnvVisionURL, "")
	explicit := &fakeVision{fn: func(context.Context, string, [][]byte) ([]int, error) { return nil, nil }}
	if got := visionFor(SolveOptions{Vision: explicit}); got != VisionSolver(explicit) {
		t.Error("visionFor ignored the explicit solver")
	}
	if got := visionFor(SolveOptions{}); got != nil {
		t.Error("visionFor invented a solver with no configuration")
	}
}

func TestDefaultAudioFallsBackToVisionBase(t *testing.T) {
	t.Setenv(EnvVisionURL, "http://127.0.0.1:9000/")
	t.Setenv(EnvAudioURL, "")
	if got := defaultAudio(); got == nil {
		t.Fatal("defaultAudio returned nil although a vision base was configured")
	}
	t.Setenv(EnvVisionURL, "")
	if got := defaultAudio(); got != nil {
		t.Error("defaultAudio invented a solver with no configuration")
	}
}

func TestEaseInOutPath(t *testing.T) {
	start := Point{X: 0, Y: 0}
	path := easeInOutPath(start, Point{X: 100, Y: 0}, 10, false)
	if len(path) != 10 {
		t.Fatalf("path length = %d, want 10", len(path))
	}
	// Monotonic in x, and ending at the requested delta.
	for i := 1; i < len(path); i++ {
		if path[i].X < path[i-1].X {
			t.Fatalf("path went backwards at %d: %.2f -> %.2f", i, path[i-1].X, path[i].X)
		}
	}
	if got := path[len(path)-1].X; got < 99 || got > 101 {
		t.Errorf("path ended at x=%.2f, want ~100", got)
	}
}

func TestSolveErrorFormatting(t *testing.T) {
	inner := errors.New("inner cause")
	e := &SolveError{Family: FamHCaptcha, Stage: StageChallenge, Elapsed: 1234, Reason: "grid not answered", Err: inner}
	msg := e.Error()
	for _, want := range []string{"hcaptcha", StageChallenge, "1234ms", "grid not answered", "inner cause"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message %q is missing %q", msg, want)
		}
	}
	if !errors.Is(e, inner) {
		t.Error("SolveError does not unwrap to its cause")
	}
	// No cause and no reason must still produce a usable message.
	bare := (&SolveError{Family: FamTurnstile, Stage: StageToken, Elapsed: 5}).Error()
	if !strings.Contains(bare, "turnstile") {
		t.Errorf("bare error message = %q", bare)
	}
}
