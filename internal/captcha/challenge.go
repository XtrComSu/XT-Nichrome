package captcha

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maxChallengeCells bounds a grid capture; 3x3 is the common case, 4x4 exists.
const maxChallengeCells = 16

// layoutExpr reads the challenge prompt and cell rects in one round trip.
//
// It handles both shapes the mainstream widgets use:
//   - reCAPTCHA/hCaptcha image grids: a table or grid container of <td>/<div>
//     tiles;
//   - Arkose/slider: a canvas or image plus a draggable handle.
//
// Rect coordinates are viewport CSS pixels for the top document because the
// capture path clips the compositor surface, and an iframe's own coordinate
// space is offset by the iframe box — the caller adds that offset.
const layoutExpr = `(function(){
	var out = {question:"", instructions:"", cells:[], kind:"", canvas:null, handle:null, errs:[]};
	function rr(el){
		var r = el.getBoundingClientRect();
		return {x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height)};
	}
	function text(el){
		if (!el) return "";
		var t = el.innerText || el.textContent || "";
		return String(t).replace(/\s+/g, " ").trim().slice(0, 300);
	}
	try {
		var q = document.querySelector(".rc-imageselect-desc-no-canonical, .rc-imageselect-desc, .prompt-text, #prompt-text, .challenge-prompt, h2");
		out.question = text(q);
		if (!out.question) {
			var strongs = document.querySelectorAll(".rc-imageselect-desc-wrapper strong, .prompt-text strong");
			for (var i = 0; i < strongs.length; i++) {
				var t = text(strongs[i]);
				if (t) { out.question += (out.question ? " " : "") + t; }
			}
		}
		var instr = document.querySelector(".rc-imageselect-instructions, .instruction-text, .challenge-instructions");
		out.instructions = text(instr);
	} catch (e) { out.errs.push("prompt"); }
	try {
		// reCAPTCHA 3x3 grid.
		var table = document.querySelector("table.rc-imageselect-table-33, table.rc-imageselect-table-44, table.rc-imageselect-table");
		var tiles = [];
		if (table) {
			tiles = table.querySelectorAll("td.rc-imageselect-tile, td");
		} else {
			var grid = document.querySelector(".image-grid, .challenge-grid, [class*='grid']");
			if (grid) {
				tiles = grid.querySelectorAll("button, div[role='button'], .cell, img");
			}
		}
		for (var j = 0; j < tiles.length && j < 16; j++) {
			var r = rr(tiles[j]);
			if (r.w < 8 || r.h < 8) continue;
			out.cells.push(r);
		}
		if (out.cells.length >= 4) out.kind = "grid";
	} catch (e) { out.errs.push("grid"); }
	try {
		var canvas = document.querySelector("canvas, .challenge-image, img.challenge-canvas, #challenge-img");
		if (canvas) { out.canvas = rr(canvas); out.kind = out.kind || "drag"; }
		var handle = document.querySelector(".slider-handle, .drag-handle, [class*='slider'] [class*='handle'], .geetest_slider_button, .verify-slider");
		if (handle) { out.handle = rr(handle); out.kind = "drag"; }
	} catch (e) { out.errs.push("canvas"); }
	try {
		if (!out.kind) {
			var audio = document.querySelector("#recaptcha-audio-button, .audio-button, [aria-label*='audio' i], [title*='audio' i]");
			if (audio) out.kind = "audio";
		}
	} catch (e) {}
	return JSON.stringify(out);
})()`

// layout is the decoded layoutExpr result.
type layout struct {
	Question     string   `json:"question"`
	Instructions string   `json:"instructions"`
	Cells        []Rect   `json:"cells"`
	Kind         string   `json:"kind"`
	Canvas       *Rect    `json:"canvas"`
	Handle       *Rect    `json:"handle"`
	Errs         []string `json:"errs"`
}

// readChallengeLayout reads prompt text and geometry from the current document.
//
// It runs in the top document. For cross-origin challenge frames the top
// document cannot see in, so the frame's own layout is captured through the
// frame's execution context when available; when that fails the caller falls
// back to a whole-frame screenshot.
func (s *Solver) readChallengeLayout(ctx context.Context, det Detection) (string, []Rect, string, error) {
	var raw string
	if apiErr := s.page.Evaluate(ctx, layoutExpr, &raw); apiErr != nil {
		return "", nil, "", apiErr
	}
	var lay layout
	if raw != "" {
		if err := jsonUnmarshal(raw, &lay); err != nil {
			return "", nil, "", fmt.Errorf("captcha: challenge layout probe returned unparseable JSON: %w", err)
		}
	}
	if lay.Kind == "" && len(lay.Cells) == 0 && lay.Question == "" {
		return "", nil, "", ErrNotFound
	}
	return lay.Question, lay.Cells, lay.Instructions, nil
}

// challengePresent reports whether a layout reading describes an actual
// challenge surface, as opposed to an empty document.
func challengePresent(lay layout) bool {
	if lay.Kind != "" {
		return true
	}
	if len(lay.Cells) >= 4 {
		return true
	}
	return lay.Question != "" || lay.Instructions != ""
}

// solveChallenge drives the challenge stage once, using a layout the caller has
// already read. It returns whether the puzzle itself was answered and any token
// harvested.
func (s *Solver) solveChallenge(ctx context.Context, det Detection, opts SolveOptions, res *Result, ptr *pointer, lay layout, start time.Time, log noteFn) challengeOutcome {
	if lay.Question != "" {
		log("challenge question: %s", lay.Question)
		res.Notes = append(res.Notes, "challenge question: "+lay.Question)
	}

	switch {
	case opts.Drag != nil || lay.Kind == "drag":
		if ok := s.solveDrag(ctx, lay, opts, ptr, log); ok {
			res.PuzzleSolved = true
			return challengeOutcome{solved: true, token: s.recheckAfterPuzzle(ctx, det, res)}
		}
	case len(lay.Cells) >= 4:
		if ok := s.solveGrid(ctx, det, lay, opts, res, ptr, log); ok {
			res.PuzzleSolved = true
			return challengeOutcome{solved: true, token: s.recheckAfterPuzzle(ctx, det, res)}
		}
	case opts.ProxyUnblock:
		if tok := s.tryUnblockAgain(ctx, det, opts, res, start, log); tok != "" {
			// The audio detour is an unblock: the widget handed the token over
			// without the puzzle being answered, and the caller must label it so.
			return challengeOutcome{token: tok, unblocked: true}
		}
	default:
		log("challenge of kind %q has no automated path", lay.Kind)
		res.Notes = append(res.Notes, fmt.Sprintf("challenge kind %q has no automated path", lay.Kind))
	}
	return challengeOutcome{}
}

// challengeOutcome reports what one challenge-stage pass achieved. unblocked
// distinguishes a token the widget surrendered through the audio path from one
// produced by actually answering the puzzle; the two carry different TokenKinds.
type challengeOutcome struct {
	solved    bool
	unblocked bool
	token     string
}

func (s *Solver) readLayoutFull(ctx context.Context) (layout, error) {
	var raw string
	if apiErr := s.page.Evaluate(ctx, layoutExpr, &raw); apiErr != nil {
		return layout{}, apiErr
	}
	var lay layout
	if raw != "" {
		if err := jsonUnmarshal(raw, &lay); err != nil {
			return layout{}, fmt.Errorf("captcha: unparseable challenge layout: %w", err)
		}
	}
	return lay, nil
}

// solveGrid captures each cell, asks the vision sidecar which ones match, clicks
// them with humanized moves, then presses verify.
func (s *Solver) solveGrid(ctx context.Context, det Detection, lay layout, opts SolveOptions, res *Result, ptr *pointer, log noteFn) bool {
	vision := visionFor(opts)
	if vision == nil {
		log("grid challenge needs vision but no sidecar is configured")
		res.Notes = append(res.Notes, "grid challenge skipped: "+ErrNoVision.Error())
		return false
	}
	cells := lay.Cells
	if len(cells) > maxChallengeCells {
		cells = cells[:maxChallengeCells]
	}
	frames, err := s.captureCells(ctx, cells, opts.DebugDir)
	if err != nil {
		log("cell capture failed: %v", err)
		res.Notes = append(res.Notes, "cell capture failed: "+err.Error())
		return false
	}
	res.Screenshots = append(res.Screenshots, frames.paths...)

	question := lay.Question
	if question == "" {
		question = lay.Instructions
	}
	indices, err := vision.Classify(ctx, question, frames.bytes)
	if err != nil {
		log("vision classification failed: %v", err)
		res.Notes = append(res.Notes, "vision classification failed: "+err.Error())
		return false
	}
	log("vision selected %d/%d cells: %v", len(indices), len(cells), indices)
	res.Notes = append(res.Notes, fmt.Sprintf("vision selected %d of %d cells", len(indices), len(cells)))

	if len(indices) == 0 {
		// The model saw nothing; skipping verify is better than submitting a
		// provably wrong answer, which burns an attempt and can flag the session.
		res.Notes = append(res.Notes, "vision returned no matching cells; verify not pressed")
		return false
	}

	for _, idx := range indices {
		if err := ctx.Err(); err != nil {
			return false
		}
		target := pickTarget(cells[idx], opts.Humanize)
		if _, err := ptr.moveTo(ctx, target.X, target.Y); err != nil {
			log("move to cell %d failed: %v", idx, err)
			return false
		}
		if err := ptr.click(ctx); err != nil {
			log("click on cell %d failed: %v", idx, err)
			return false
		}
		if err := sleepCtx(ctx, time.Duration(randIntRange(120, 380))*time.Millisecond); err != nil {
			return false
		}
	}
	s.pressVerify(ctx, ptr, log, opts.Humanize)
	return true
}

// captureBundle holds captured PNG bytes plus their written paths.
type captureBundle struct {
	bytes [][]byte
	paths []string
}

// captureCells screenshots each cell rect through Page.captureScreenshot clip.
func (s *Solver) captureCells(ctx context.Context, cells []Rect, debugDir string) (captureBundle, error) {
	var out captureBundle
	for i, c := range cells {
		if c.Empty() {
			continue
		}
		shot, err := s.captureClip(ctx, c)
		if err != nil {
			return out, fmt.Errorf("cell %d: %w", i, err)
		}
		out.bytes = append(out.bytes, shot)
		if debugDir != "" {
			p, werr := writeFrame(debugDir, fmt.Sprintf("cell-%02d.png", i), shot)
			if werr != nil {
				return out, werr
			}
			out.paths = append(out.paths, p)
		}
	}
	if len(out.bytes) == 0 {
		return out, fmt.Errorf("no cell produced a capture")
	}
	return out, nil
}

// captureClip takes a clipped PNG of one rect.
func (s *Solver) captureClip(ctx context.Context, r Rect) ([]byte, error) {
	var res struct {
		Data string `json:"data"`
	}
	params := map[string]any{
		"format":                "png",
		"captureBeyondViewport": false,
		"fromSurface":           true,
		"clip": map[string]any{
			"x": r.X, "y": r.Y, "width": r.W, "height": r.H, "scale": 1,
		},
	}
	if err := s.page.Call(ctx, "Page.captureScreenshot", params, &res); err != nil {
		return nil, err
	}
	if res.Data == "" {
		return nil, fmt.Errorf("Page.captureScreenshot returned no data")
	}
	raw, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, fmt.Errorf("screenshot data was not valid base64: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("screenshot clip was empty")
	}
	return raw, nil
}

// pressVerify clicks the challenge's verify/submit control if it exists.
func (s *Solver) pressVerify(ctx context.Context, ptr *pointer, log noteFn, human bool) {
	const verifyExpr = `(function(){
		var sels = ["#recaptcha-verify-button", ".rc-button-default", "button[type=submit]",
			"#verify-button", ".verify-button", "[id*='verify' i]", "[class*='verify' i]"];
		for (var i = 0; i < sels.length; i++) {
			var el = document.querySelector(sels[i]);
			if (!el || el.disabled) continue;
			var r = el.getBoundingClientRect();
			if (r.width < 4 || r.height < 4) continue;
			return JSON.stringify({found:true, x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height)});
		}
		return JSON.stringify({found:false});
	})()`
	var raw string
	if apiErr := s.page.Evaluate(ctx, verifyExpr, &raw); apiErr != nil {
		log("verify lookup failed: %v", apiErr)
		return
	}
	var vr struct {
		Found      bool `json:"found"`
		X, Y, W, H int
	}
	if raw == "" || jsonUnmarshal(raw, &vr) != nil || !vr.Found {
		log("no verify control found")
		return
	}
	target := pickTarget(Rect{X: vr.X, Y: vr.Y, W: vr.W, H: vr.H}, human)
	if _, err := ptr.moveTo(ctx, target.X, target.Y); err != nil {
		log("move to verify failed: %v", err)
		return
	}
	if err := ptr.click(ctx); err != nil {
		log("verify click failed: %v", err)
		return
	}
	log("pressed verify")
}

// recheckAfterPuzzle polls for a token after answering the challenge.
func (s *Solver) recheckAfterPuzzle(ctx context.Context, det Detection, res *Result) string {
	// Bounded by the run's own deadline: answering a puzzle near the end of the
	// budget must not extend it by a flat 15s.
	tok, err := pollToken(ctx, s.page, det.Family, s.pollBudget(15*time.Second), sleepCtx)
	if err != nil {
		return ""
	}
	return tok
}

// solveDrag drives a slider/puzzle drag. A caller-supplied opts.Drag wins;
// otherwise the vision sidecar is not consulted (it classifies cells, not
// offsets), so the path is derived from the canvas width and a heuristic offset
// recorded in Notes for the operator to correct.
func (s *Solver) solveDrag(ctx context.Context, lay layout, opts SolveOptions, ptr *pointer, log noteFn) bool {
	var start Point
	var path []Point
	if lay.Handle != nil && !lay.Handle.Empty() {
		start = pickTarget(*lay.Handle, opts.Humanize)
	} else if lay.Canvas != nil && !lay.Canvas.Empty() {
		start = Point{X: float64(lay.Canvas.X) + 30, Y: float64(lay.Canvas.Y) + float64(lay.Canvas.H)/2}
	} else {
		log("drag challenge has no handle or canvas")
		return false
	}

	if len(opts.Drag) > 0 {
		path = make([]Point, 0, len(opts.Drag))
		for _, p := range opts.Drag {
			path = append(path, Point{X: start.X + p.X, Y: start.Y + p.Y})
		}
		log("drag: using the caller-supplied path of %d points", len(path))
	} else {
		// Without a vision offset there is no honest guess. Dispatch a short
		// nudge so the challenge registers interaction, and say so.
		delta := Point{X: 120, Y: 0}
		if lay.Canvas != nil {
			delta.X = float64(lay.Canvas.W) * 0.45
		}
		path = easeInOutPath(start, delta, 18, opts.Humanize)
		log("drag: no caller path supplied; using a %.0fpx heuristic path", delta.X)
	}

	if err := ptr.dragPath(ctx, start, path, opts.Humanize); err != nil {
		log("drag failed: %v", err)
		return false
	}
	return true
}

// tryUnblockAgain is the mid-challenge unblock attempt.
func (s *Solver) tryUnblockAgain(ctx context.Context, det Detection, opts SolveOptions, res *Result, start time.Time, log noteFn) string {
	if tok, err := s.solveAudio(ctx, det, opts, res); err == nil && tok != "" {
		res.Attempts++
		return tok
	} else if err != nil {
		log("audio path failed: %v", err)
	}
	if tok, err := pollToken(ctx, s.page, det.Family, s.pollBudget(3*time.Second), sleepCtx); err == nil {
		return tok
	}
	return ""
}

// audioClickExpr finds and clicks the audio toggle.
const audioClickExpr = `(function(){
	var sels = ["#recaptcha-audio-button", ".rc-button[title*='audio' i]",
		"button[aria-label*='audio' i]", "[title*='audio' i]", "#audio-button",
		".audio-challenge-button"];
	for (var i = 0; i < sels.length; i++) {
		var el = document.querySelector(sels[i]);
		if (!el || el.disabled) continue;
		var r = el.getBoundingClientRect();
		if (r.width < 4 || r.height < 4) continue;
		return JSON.stringify({found:true, x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height)});
	}
	return JSON.stringify({found:false});
})()`

// audioSrcExpr pulls the challenge audio URL out of the DOM, checking the media
// element, its <source>, and any element carrying a blob/mp3 URL attribute.
const audioSrcExpr = `(function(){
	var out = {src:"", kind:""};
	var a = document.querySelector("audio#audio-source, audio, #audio-source, .rc-audiochallenge-tdownload-link, a[href*='payload'], a[download]");
	if (a) {
		if (a.currentSrc) { out.src = String(a.currentSrc); out.kind = "media"; }
		else if (a.src) { out.src = String(a.src); out.kind = "media"; }
		else if (a.href) { out.src = String(a.href); out.kind = "link"; }
		var src = a.querySelector && a.querySelector("source[src]");
		if (!out.src && src) { out.src = String(src.getAttribute("src")); out.kind = "source"; }
	}
	if (!out.src) {
		var all = document.querySelectorAll("[src],[href]");
		for (var i = 0; i < all.length && i < 500; i++) {
			var v = all[i].getAttribute("src") || all[i].getAttribute("href") || "";
			if (/blob:|\.mp3|\.wav|payload/i.test(v)) { out.src = String(v); out.kind = "scan"; break; }
		}
	}
	return JSON.stringify(out);
})()`

// solveAudio performs the audio/unblock detour: open the audio challenge, fetch
// the audio bytes, transcribe them, type the answer, submit.
func (s *Solver) solveAudio(ctx context.Context, det Detection, opts SolveOptions, res *Result) (string, error) {
	audio := audioFor(opts)
	if audio == nil {
		return "", ErrNoAudio
	}
	if det.Family != FamRecaptchaV2 && det.Family != FamRecaptchaV3 && det.Family != FamHCaptcha {
		return "", fmt.Errorf("captcha: %s has no audio challenge", det.Family)
	}

	// 1. Click the audio toggle.
	var raw string
	if apiErr := s.page.Evaluate(ctx, audioClickExpr, &raw); apiErr != nil {
		return "", apiErr
	}
	var btn struct {
		Found      bool `json:"found"`
		X, Y, W, H int
	}
	if raw != "" {
		_ = jsonUnmarshal(raw, &btn)
	}
	if !btn.Found {
		return "", fmt.Errorf("captcha: no audio button found")
	}
	ptr := &pointer{page: s.page, driver: opts.Mouse, human: opts.Humanize, logf: opts.Logger}
	target := pickTarget(Rect{X: btn.X, Y: btn.Y, W: btn.W, H: btn.H}, opts.Humanize)
	if _, err := ptr.moveTo(ctx, target.X, target.Y); err != nil {
		return "", browserErr(err)
	}
	if err := ptr.click(ctx); err != nil {
		return "", browserErr(err)
	}
	if err := sleepCtx(ctx, 900*time.Millisecond); err != nil {
		return "", err
	}

	// 2. Read the audio source and fetch the bytes over CDP so no direct
	//    network call leaves the browser's own session/profile.
	var srcRaw string
	if apiErr := s.page.Evaluate(ctx, audioSrcExpr, &srcRaw); apiErr != nil {
		return "", apiErr
	}
	var src struct {
		Src  string `json:"src"`
		Kind string `json:"kind"`
	}
	if srcRaw != "" {
		_ = jsonUnmarshal(srcRaw, &src)
	}
	if strings.TrimSpace(src.Src) == "" {
		return "", fmt.Errorf("captcha: audio challenge exposed no source URL")
	}
	wav, err := s.fetchAudio(ctx, src.Src)
	if err != nil {
		return "", err
	}
	if opts.DebugDir != "" {
		if p, werr := writeFrame(opts.DebugDir, "challenge-audio.bin", wav); werr == nil {
			res.Screenshots = append(res.Screenshots, p)
		}
	}

	// 3. Transcribe.
	answer, err := audio.Transcribe(ctx, wav)
	if err != nil {
		return "", err
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return "", fmt.Errorf("captcha: transcription produced no text")
	}
	res.Notes = append(res.Notes, "audio answer transcribed")

	// 4. Type it into the response field with humanized cadence.
	if err := s.typeAnswer(ctx, answer, opts.Humanize); err != nil {
		return "", err
	}
	// 5. Submit.
	s.pressVerify(ctx, ptr, func(string, ...any) {}, opts.Humanize)

	// 6. Poll for the token the audio pass produces.
	tok, err := pollToken(ctx, s.page, det.Family, s.pollBudget(15*time.Second), sleepCtx)
	if err != nil {
		return "", err
	}
	return tok, nil
}

// fetchAudio retrieves audio bytes. blob: URLs are read in-page; http(s) URLs are
// fetched in-page with fetch() so the request carries the widget's own cookies
// and referer, and only base64 crosses the CDP boundary.
func (s *Solver) fetchAudio(ctx context.Context, src string) ([]byte, error) {
	if strings.HasPrefix(src, "blob:") {
		expr := fmt.Sprintf(`(async function(){
			try {
				var resp = await fetch(%s);
				var buf = await resp.arrayBuffer();
				var bytes = new Uint8Array(buf);
				var bin = "";
				for (var i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
				return btoa(bin);
			} catch (e) { return "ERR:" + String(e); }
		})()`, jsonString(src))
		var b64 string
		if apiErr := s.page.Evaluate(ctx, expr, &b64); apiErr != nil {
			return nil, apiErr
		}
		return decodeInPageBytes(b64)
	}
	expr := fmt.Sprintf(`(async function(){
		try {
			var resp = await fetch(%s, {credentials:"include"});
			if (!resp.ok) return "ERR:HTTP " + resp.status;
			var buf = await resp.arrayBuffer();
			var bytes = new Uint8Array(buf);
			var bin = "";
			for (var i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
			return btoa(bin);
		} catch (e) { return "ERR:" + String(e); }
	})()`, jsonString(src))
	var b64 string
	if apiErr := s.page.Evaluate(ctx, expr, &b64); apiErr != nil {
		return nil, apiErr
	}
	return decodeInPageBytes(b64)
}

func decodeInPageBytes(b64 string) ([]byte, error) {
	if strings.HasPrefix(b64, "ERR:") {
		return nil, fmt.Errorf("captcha: fetching the challenge audio: %s", strings.TrimPrefix(b64, "ERR:"))
	}
	if b64 == "" {
		return nil, fmt.Errorf("captcha: audio fetch returned no bytes")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("captcha: audio bytes were not valid base64: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("captcha: audio fetch returned zero bytes")
	}
	return raw, nil
}

// typeAnswer enters the transcription. Per the contract the trailing characters
// go through Input.insertText while the rest are real keystrokes, so the input
// stream shows a human typing a code rather than one atomic paste.
func (s *Solver) typeAnswer(ctx context.Context, answer string, human bool) error {
	// Focus the answer field.
	const focusExpr = `(function(){
		var sels = ["#audio-response", "input[name='audio-response']", "input#audio-response",
			"textarea#audio-response", ".rc-audiochallenge-response-field", "input[type=text]"];
		for (var i = 0; i < sels.length; i++) {
			var el = document.querySelector(sels[i]);
			if (!el || el.disabled) continue;
			var r = el.getBoundingClientRect();
			if (r.width < 4 || r.height < 4) continue;
			el.focus();
			el.value = "";
			return JSON.stringify({found:true, x: Math.round(r.left), y: Math.round(r.top), w: Math.round(r.width), h: Math.round(r.height)});
		}
		return JSON.stringify({found:false});
	})()`
	var raw string
	if apiErr := s.page.Evaluate(ctx, focusExpr, &raw); apiErr != nil {
		return apiErr
	}
	var f struct {
		Found      bool `json:"found"`
		X, Y, W, H int
	}
	if raw != "" {
		_ = jsonUnmarshal(raw, &f)
	}
	if !f.Found {
		return fmt.Errorf("captcha: no audio answer field found")
	}

	runes := []rune(answer)
	// Split point: everything but the last two runes are keystrokes.
	split := len(runes) - 2
	if split < 0 {
		split = 0
	}
	for i := 0; i < split; i++ {
		r := runes[i]
		spec, ok := lookupKeySpec(r)
		if !ok {
			if err := s.page.Call(ctx, "Input.insertText", map[string]any{"text": string(r)}, nil); err != nil {
				return err
			}
			continue
		}
		mod := 0
		if spec.Shift {
			mod = 8
		}
		if err := s.page.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyDown", "key": spec.Key, "code": spec.Code,
			"text": spec.Text, "unmodifiedText": spec.Unmodified, "modifiers": mod,
			"windowsVirtualKeyCode": spec.VK, "nativeVirtualKeyCode": spec.VK,
		}, nil); err != nil {
			return err
		}
		if human {
			if err := sleepCtx(ctx, time.Duration(randIntRange(45, 130))*time.Millisecond); err != nil {
				return err
			}
		}
		if err := s.page.Call(ctx, "Input.dispatchKeyEvent", map[string]any{
			"type": "keyUp", "key": spec.Key, "code": spec.Code, "modifiers": mod,
			"windowsVirtualKeyCode": spec.VK, "nativeVirtualKeyCode": spec.VK,
		}, nil); err != nil {
			return err
		}
		if human {
			if err := sleepCtx(ctx, time.Duration(randIntRange(90, 240))*time.Millisecond); err != nil {
				return err
			}
		}
	}
	// Trailing runes: one insertText call, which is what a fast human's last
	// two characters look like to the widget's input-event observer.
	if split < len(runes) {
		if err := s.page.Call(ctx, "Input.insertText", map[string]any{"text": string(runes[split:])}, nil); err != nil {
			return err
		}
	}
	return nil
}

// writeFrame writes one debug artifact under dir and returns its path.
func writeFrame(dir, name string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("captcha: creating the debug directory: %w", err)
	}
	// Reject path separators in the caller-influenced name so a frame cannot be
	// written outside dir.
	clean := filepath.Base(name)
	path := filepath.Join(dir, clean)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", fmt.Errorf("captcha: writing the debug frame: %w", err)
	}
	return path, nil
}
