package captcha

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// decodePNG fails the test unless b is a real PNG of the given size.
func decodePNG(t *testing.T, b []byte, wantW, wantH int) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("captured bytes are not a PNG: %v", err)
	}
	bounds := img.Bounds()
	if bounds.Dx() != wantW || bounds.Dy() != wantH {
		t.Fatalf("PNG is %dx%d, want %dx%d", bounds.Dx(), bounds.Dy(), wantW, wantH)
	}
}

func TestSidecarVisionContract(t *testing.T) {
	// The fake sidecar asserts the documented request shape and answers with
	// the preferred {"indices":[...]} form.
	var gotBody visionRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("sidecar method = %s, want POST", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("content type = %q, want application/json", ct)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decoding the sidecar request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"indices":[0,4,7]}`))
	}))
	defer srv.Close()

	question := "Select all images with traffic lights"
	cells := [][]byte{generatePNG(8, 8), generatePNG(8, 8), generatePNG(8, 8),
		generatePNG(8, 8), generatePNG(8, 8), generatePNG(8, 8),
		generatePNG(8, 8), generatePNG(8, 8), generatePNG(8, 8)}

	got, err := NewSidecarVision(srv.URL).Classify(context.Background(), question, cells)
	if err != nil {
		t.Fatalf("Classify: %v", err)
	}
	if len(got) != 3 || got[0] != 0 || got[1] != 4 || got[2] != 7 {
		t.Fatalf("indices = %v, want [0 4 7]", got)
	}
	if gotBody.Question != question {
		t.Errorf("question sent = %q, want %q", gotBody.Question, question)
	}
	if len(gotBody.Cells) != len(cells) {
		t.Fatalf("cells sent = %d, want %d", len(gotBody.Cells), len(cells))
	}
	// Cells must be base64-encoded PNG bytes.
	raw, derr := base64.StdEncoding.DecodeString(gotBody.Cells[0])
	if derr != nil {
		t.Fatalf("cell 0 was not base64: %v", derr)
	}
	decodePNG(t, raw, 8, 8)
}

func TestParseVisionResponseShapes(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		ncells  int
		want    []int
		wantErr bool
	}{
		{name: "preferred indices", body: `{"indices":[0,2]}`, ncells: 9, want: []int{0, 2}},
		{name: "cells form", body: `{"cells":[{"index":1,"match":true},{"index":3,"match":false},{"index":4,"match":true}]}`, ncells: 9, want: []int{1, 4}},
		{name: "bare array", body: `[2,5]`, ncells: 9, want: []int{2, 5}},
		{name: "out of range dropped", body: `{"indices":[0,99,-1]}`, ncells: 9, want: []int{0}},
		{name: "duplicates dropped", body: `{"indices":[2,2,3]}`, ncells: 9, want: []int{2, 3}},
		{name: "none matched", body: `{"indices":[]}`, ncells: 9, want: nil},
		{name: "error field", body: `{"error":"model offline"}`, ncells: 9, wantErr: true},
		{name: "garbage", body: `not json`, ncells: 9, wantErr: true},
		{name: "empty body", body: ``, ncells: 9, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseVisionResponse([]byte(tc.body), tc.ncells)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseVisionResponse: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("indices = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("indices = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestSidecarVisionNoURLIsErrNoVision(t *testing.T) {
	_, err := NewSidecarVision("").Classify(context.Background(), "q", nil)
	if !errors.Is(err, ErrNoVision) {
		t.Fatalf("error = %v, want ErrNoVision", err)
	}
}

func TestSidecarHTTPErrorIsSurfaced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "model crashed", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := NewSidecarVision(srv.URL).Classify(context.Background(), "q", [][]byte{generatePNG(4, 4)})
	if err == nil {
		t.Fatal("expected an error for HTTP 500")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error does not carry the status: %v", err)
	}
	if !strings.Contains(err.Error(), "model crashed") {
		t.Errorf("error does not carry the body: %v", err)
	}
}

func TestSidecarAudioContract(t *testing.T) {
	var got audioRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decoding the audio request: %v", err)
		}
		_, _ = w.Write([]byte(`{"text":"a5f2d1"}`))
	}))
	defer srv.Close()

	text, err := NewSidecarAudio(srv.URL).Transcribe(context.Background(), []byte("RIFF....WAVE"))
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "a5f2d1" {
		t.Fatalf("text = %q, want a5f2d1", text)
	}
	if got.Audio == "" {
		t.Error("audio bytes were not sent")
	}
	if got.Format != "wav" {
		t.Errorf("format = %q, want wav", got.Format)
	}
}

func TestSidecarAudioAnswerShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"answer":"zz9"}`))
	}))
	defer srv.Close()

	text, err := NewSidecarAudio(srv.URL).Transcribe(context.Background(), []byte("x"))
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "zz9" {
		t.Fatalf("text = %q, want zz9", text)
	}
}

func TestRedactURLNeverLeaksCredentials(t *testing.T) {
	tests := []struct{ in, want string }{
		{"http://user:secret@127.0.0.1:9000/vision", "http://***@127.0.0.1:9000/vision"},
		{"http://127.0.0.1:9000/vision?token=abc", "http://127.0.0.1:9000/vision"},
		{"http://127.0.0.1:9000/vision", "http://127.0.0.1:9000/vision"},
	}
	for _, tc := range tests {
		got := redactURL(tc.in)
		if got != tc.want {
			t.Errorf("redactURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if strings.Contains(got, "secret") || strings.Contains(got, "abc") {
			t.Errorf("redactURL leaked a credential: %q", got)
		}
	}
}

// TestGridChallengeSolvesWithVision drives the full grid path: layout read, cell
// capture, sidecar call, humanized cell clicks, verify press, token.
func TestGridChallengeSolvesWithVision(t *testing.T) {
	fastPacing(t)
	debugDir := t.TempDir()
	fp := newFakePage()

	cellsJSON := `{"question":"Select all images with traffic lights","instructions":"Click verify once there are none left",` +
		`"cells":[` +
		`{"x":10,"y":10,"w":100,"h":100},{"x":115,"y":10,"w":100,"h":100},{"x":220,"y":10,"w":100,"h":100},` +
		`{"x":10,"y":115,"w":100,"h":100},{"x":115,"y":115,"w":100,"h":100},{"x":220,"y":115,"w":100,"h":100},` +
		`{"x":10,"y":220,"w":100,"h":100},{"x":115,"y":220,"w":100,"h":100},{"x":220,"y":220,"w":100,"h":100}],` +
		`"kind":"grid","canvas":null,"handle":null,"errs":[]}`

	var solvedAfterVerify bool
	fp.callHook = func(method string, params any) error {
		// Once verify has been pressed, the token appears.
		if method == "Input.dispatchMouseEvent" {
			if m, ok := params.(map[string]any); ok && m["type"] == "mouseReleased" {
				if y, ok := toFloat(m["y"]); ok && y > 300 {
					solvedAfterVerify = true
				}
			}
		}
		return nil
	}
	fp.handler = func(kind, _ string) (string, error) {
		switch kind {
		case "detect":
			return v2DetectionJSON(), nil
		case "anchor":
			return anchorJSON(100, 50, 304, 78), nil
		case "execute":
			return `{"ok":false,"how":"","err":"no grecaptcha"}`, nil
		case "layout":
			return cellsJSON, nil
		case "verify":
			return `{"found":true,"x":180,"y":340,"w":90,"h":40}`, nil
		case "token":
			if solvedAfterVerify {
				return testToken, nil
			}
			return "", nil
		}
		return defaultEval(kind)
	}

	visionCalls := 0
	vision := &fakeVision{fn: func(_ context.Context, q string, cells [][]byte) ([]int, error) {
		visionCalls++
		if q != "Select all images with traffic lights" {
			t.Errorf("question = %q", q)
		}
		if len(cells) != 9 {
			t.Errorf("vision got %d cells, want 9", len(cells))
		}
		for i, c := range cells {
			decodePNG(t, c, 100, 100)
			_ = i
		}
		return []int{0, 4, 8}, nil
	}}

	res, err := NewSolver(fp).Solve(context.Background(), SolveOptions{
		Humanize: true,
		Timeout:  40 * time.Second,
		Vision:   vision,
		DebugDir: debugDir,
	})
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	if res.Token != testToken {
		t.Fatalf("token = %q, want %q", res.Token, testToken)
	}
	if !res.PuzzleSolved {
		t.Error("PuzzleSolved = false, want true for a solved grid")
	}
	if visionCalls == 0 {
		t.Error("the vision sidecar was never consulted")
	}
	// Screenshots: 9 cells captured, all written under the debug dir.
	if len(res.Screenshots) != 9 {
		t.Errorf("recorded %d frames, want 9", len(res.Screenshots))
	}
	for _, p := range res.Screenshots {
		if _, statErr := os.Stat(p); statErr != nil {
			t.Errorf("recorded frame %s does not exist: %v", p, statErr)
		}
		if !strings.HasPrefix(p, debugDir) {
			t.Errorf("frame %s escaped the debug dir", p)
		}
	}
	// Classify every press by where it landed: the widget's checkbox, the grid
	// cells the vision sidecar selected, or the verify button.
	selected := []Rect{{X: 10, Y: 10, W: 100, H: 100}, {X: 115, Y: 115, W: 100, H: 100}, {X: 220, Y: 220, W: 100, H: 100}}
	const (
		anchorBox = "anchor" // y 50..128
		verifyBox = "verify" // y 340..380
	)
	hits := map[string]int{}
	cellHits := map[int]int{}
	for _, ev := range fp.mouseEvents() {
		if ev["type"] != "mousePressed" {
			continue
		}
		x, _ := toFloat(ev["x"])
		y, _ := toFloat(ev["y"])
		inside := func(r Rect) bool {
			return x >= float64(r.X) && x <= float64(r.X+r.W) && y >= float64(r.Y) && y <= float64(r.Y+r.H)
		}
		switch {
		case inside(Rect{X: 100, Y: 50, W: 304, H: 78}):
			hits[anchorBox]++
		case inside(Rect{X: 180, Y: 340, W: 90, H: 40}):
			hits[verifyBox]++
		default:
			matched := false
			for i, r := range selected {
				if inside(r) {
					cellHits[i]++
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("press at %.0f,%.0f landed on no known control", x, y)
			}
		}
	}
	// Exactly one checkbox press opens the challenge, three cell presses answer
	// it, and exactly one verify press submits.
	if hits[anchorBox] != 1 {
		t.Errorf("checkbox presses = %d, want 1", hits[anchorBox])
	}
	if hits[verifyBox] != 1 {
		t.Errorf("verify presses = %d, want 1", hits[verifyBox])
	}
	if len(cellHits) != len(selected) {
		t.Errorf("pressed %d distinct cells, want %d (%v)", len(cellHits), len(selected), cellHits)
	}
	for idx, n := range cellHits {
		if n != 1 {
			t.Errorf("cell %d pressed %d times, want 1", idx, n)
		}
	}
	// Humanization: many intermediate moves.
	if moves := movePoints(fp.mouseEvents()); len(moves) < 10 {
		t.Errorf("only %d pointer moves for a 4-click sequence; humanization is too thin", len(moves))
	}
}

// TestGridChallengeWithoutVisionIsHonest proves a grid with no sidecar fails
// with ErrNoVision and never presses a random guess.
func TestGridChallengeWithoutVisionIsHonest(t *testing.T) {
	fastPacing(t)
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
			return `{"question":"Select all squares with crosswalks","cells":[
				{"x":10,"y":10,"w":100,"h":100},{"x":115,"y":10,"w":100,"h":100},
				{"x":10,"y":115,"w":100,"h":100},{"x":115,"y":115,"w":100,"h":100}],
				"kind":"grid","canvas":null,"handle":null,"errs":[]}`, nil
		}
		return defaultEval(kind)
	}

	t.Setenv(EnvVisionURL, "") // no ambient sidecar
	res, err := NewSolver(fp).Solve(context.Background(), SolveOptions{
		Humanize: true,
		Timeout:  6 * time.Second,
		Retry:    1,
	})
	if err == nil {
		t.Fatal("grid solved with no vision sidecar")
	}
	// The failure must be honest: no verify press after a blind guess.
	if res != nil {
		joined := strings.Join(res.Notes, " ")
		if strings.Contains(joined, "vision selected") {
			t.Errorf("a guess was reported as a vision result: %s", joined)
		}
	}
	// The only press permitted is the initial checkbox click.
	for _, ev := range fp.mouseEvents() {
		if ev["type"] != "mousePressed" {
			continue
		}
		y, _ := toFloat(ev["y"])
		if y > 300 {
			t.Errorf("a verify press was dispatched at y=%.0f with no vision answer", y)
		}
	}
}

// TestDragChallengeHonoursCallerPath asserts a supplied Drag path is replayed.
func TestDragChallengeHonoursCallerPath(t *testing.T) {
	fastPacing(t)
	fp := newFakePage()
	fp.handler = func(kind, _ string) (string, error) {
		switch kind {
		case "detect":
			return detectProbeJSON(map[string]any{
				"iframes": []any{iframe("https://x.arkoselabs.com/fc/gc/?pk=DEADBEEF-1111-2222-3333-444455556666", "")},
			}), nil
		case "anchor":
			return anchorJSON(100, 100, 300, 70), nil
		case "execute":
			return `{"ok":false,"how":"","err":"no turnstile"}`, nil
		case "layout":
			return `{"question":"Drag the puzzle piece into place","instructions":"","cells":[],
				"kind":"drag","canvas":{"x":50,"y":200,"w":400,"h":250},
				"handle":{"x":60,"y":300,"w":40,"h":40},"errs":[]}`, nil
		case "token":
			return "", nil
		}
		return defaultEval(kind)
	}

	drag := []Point{{X: 20, Y: 0}, {X: 60, Y: 0}, {X: 120, Y: 0}, {X: 180, Y: 0}, {X: 240, Y: 0}}
	_, _ = NewSolver(fp).Solve(context.Background(), SolveOptions{
		Humanize: false,
		Timeout:  5 * time.Second,
		Retry:    1,
		Drag:     drag,
	})

	events := fp.mouseEvents()
	presses := countMouseType(events, "mousePressed")
	releases := countMouseType(events, "mouseReleased")
	if presses == 0 || releases == 0 {
		t.Fatalf("drag dispatched %d presses and %d releases", presses, releases)
	}
	// While the button is held, moves must carry buttons=1.
	heldMoves := 0
	for _, ev := range events {
		if ev["type"] != "mouseMoved" {
			continue
		}
		if b, ok := ev["buttons"]; ok {
			if n, _ := toFloat(b); n == 1 {
				heldMoves++
			}
		}
	}
	if heldMoves < len(drag)-1 {
		t.Errorf("only %d moves carried buttons=1, want at least %d", heldMoves, len(drag)-1)
	}
	// The final drag x must be near start+240.
	moves := movePoints(events)
	if len(moves) == 0 {
		t.Fatal("no moves recorded")
	}
	if last := moves[len(moves)-1]; last.X < 250 {
		t.Errorf("drag ended at x=%.0f, want ~%.0f", last.X, float64(60)+240)
	}
}

// TestHintsReportsStages covers each Hints stage.
func TestHintsReportsStages(t *testing.T) {
	t.Run("token present", func(t *testing.T) {
		fp := newFakePage()
		fp.handler = scripted(map[string]string{
			"detect": v2DetectionJSON(),
			"token":  testToken,
		})
		st, err := NewSolver(fp).Hints(context.Background())
		if err != nil {
			t.Fatalf("Hints: %v", err)
		}
		if !st.TokenPresent {
			t.Error("TokenPresent = false, want true")
		}
		if st.Stage != StageToken {
			t.Errorf("stage = %q, want %q", st.Stage, StageToken)
		}
	})

	t.Run("checkbox", func(t *testing.T) {
		fp := newFakePage()
		fp.handler = scripted(map[string]string{
			"detect": v2DetectionJSON(),
			"anchor": anchorJSON(100, 200, 304, 78),
		})
		st, err := NewSolver(fp).Hints(context.Background())
		if err != nil {
			t.Fatalf("Hints: %v", err)
		}
		if st.Stage != StageCheckbox {
			t.Errorf("stage = %q, want %q", st.Stage, StageCheckbox)
		}
		if st.Family != FamRecaptchaV2 {
			t.Errorf("family = %q", st.Family)
		}
		// Caller-populated fields stay zero from this package.
		if st.SnapshotURL != "" || st.Generation != 0 {
			t.Errorf("caller-populated fields were written: url=%q gen=%d", st.SnapshotURL, st.Generation)
		}
	})

	t.Run("challenge with geometry", func(t *testing.T) {
		fp := newFakePage()
		fp.frameTree = `{"frame":{"id":"ROOT","url":"https://fixture.test/"},
			"childFrames":[{"frame":{"id":"BF","parentId":"ROOT","url":"https://www.google.com/recaptcha/api2/bframe?k=x"}}]}`
		fp.handler = scripted(map[string]string{
			"detect": v2DetectionJSON(),
			"layout": `{"question":"Select all images with buses","instructions":"","cells":[
				{"x":0,"y":0,"w":100,"h":100},{"x":100,"y":0,"w":100,"h":100},
				{"x":0,"y":100,"w":100,"h":100},{"x":100,"y":100,"w":100,"h":100}],
				"kind":"grid","canvas":null,"handle":null,"errs":[]}`,
		})
		st, err := NewSolver(fp).Hints(context.Background())
		if err != nil {
			t.Fatalf("Hints: %v", err)
		}
		if st.Stage != StageChallenge {
			t.Fatalf("stage = %q, want %q", st.Stage, StageChallenge)
		}
		if st.Question != "Select all images with buses" {
			t.Errorf("question = %q", st.Question)
		}
		if len(st.Cells) != 4 {
			t.Errorf("cells = %d, want 4", len(st.Cells))
		}
		if len(st.Iframes) == 0 {
			t.Error("iframe list is empty")
		}
	})

	t.Run("idle when nothing is present", func(t *testing.T) {
		fp := newFakePage()
		fp.handler = scripted(map[string]string{"detect": emptyProbeJSON})
		st, err := NewSolver(fp).Hints(context.Background())
		if err != nil {
			t.Fatalf("Hints: %v", err)
		}
		if st.Stage != StageIdle {
			t.Errorf("stage = %q, want %q", st.Stage, StageIdle)
		}
		if st.Family != FamUnknown {
			t.Errorf("family = %q, want unknown", st.Family)
		}
	})
}

// TestWriteFrameContainment proves a frame name cannot escape the debug dir.
func TestWriteFrameContainment(t *testing.T) {
	dir := t.TempDir()
	p, err := writeFrame(dir, "../../escape.png", generatePNG(2, 2))
	if err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	if filepath.Dir(p) != dir {
		t.Fatalf("frame written to %s, outside %s", p, dir)
	}
}

// fakeVision is a scripted VisionSolver.
type fakeVision struct {
	fn func(context.Context, string, [][]byte) ([]int, error)
}

func (f *fakeVision) Classify(ctx context.Context, q string, cells [][]byte) ([]int, error) {
	return f.fn(ctx, q, cells)
}

// fakeAudio is a scripted AudioSolver.
type fakeAudio struct {
	fn func(context.Context, []byte) (string, error)
}

func (f *fakeAudio) Transcribe(ctx context.Context, wav []byte) (string, error) {
	return f.fn(ctx, wav)
}

var _ = image.Rect
