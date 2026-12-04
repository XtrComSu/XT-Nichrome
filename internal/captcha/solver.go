package captcha

import (
	"context"
	"fmt"
	"time"
)

// Solver drives a page's captcha widget to a response token.
//
// One Solver is bound to one page. It keeps only the information a run needs to
// resume (last detection and the anchor it found); it holds no tokens between
// runs and is safe to reuse after a navigation, where Detect re-runs.
type Solver struct {
	page CDPPage

	// lastDet caches the most recent detection so Hints can report a family
	// without a second probe; Solve refreshes it.
	lastDet Detection
	// lastAnchor caches the located widget box.
	lastAnchor Anchor
	// lastHints caches the most recent state for Hints after a failed solve.
	lastHints ChallengeState

	// deadline is the absolute end of the current Solve run. Nested stages
	// consult it through pollBudget so no inner poll can outlive the budget the
	// caller set: without this a 5s Timeout could still spend 15s on the final
	// token poll and return after 20s.
	deadline time.Time
}

// NewSolver binds a solver to a page.
func NewSolver(page CDPPage) *Solver { return &Solver{page: page} }

// pollBudget returns how long a nested poll may run: the requested cap, limited
// by whatever is left of the run's overall deadline, floored at one poll interval
// so a single read still happens. A Solver used outside Solve (zero deadline) gets
// the full requested cap.
func (s *Solver) pollBudget(cap time.Duration) time.Duration {
	if s.deadline.IsZero() {
		return cap
	}
	rem := time.Until(s.deadline)
	if rem < cap {
		cap = rem
	}
	if cap < pollInterval {
		cap = pollInterval
	}
	return cap
}

// pollSlice is how long one blind token poll runs before the solver re-checks
// whether a challenge has appeared.
const pollSlice = 1500 * time.Millisecond

// pollUntilChallenge polls for a token in short slices, abandoning the poll as
// soon as a challenge surface is present. It returns the token when one appears
// and an empty string when it is time to drive the challenge instead.
//
// Without this, every click costs the full blind budget even on pages that always
// answer with a grid.
func (s *Solver) pollUntilChallenge(ctx context.Context, det Detection, budget time.Duration) (string, error) {
	deadline := time.Now().Add(budget)
	for {
		slice := pollSlice
		if rem := time.Until(deadline); rem < slice {
			slice = rem
		}
		if slice < pollInterval {
			slice = pollInterval
		}
		tok, err := pollToken(ctx, s.page, det.Family, slice, sleepCtx)
		if err != nil {
			return "", err
		}
		if tok != "" {
			return tok, nil
		}
		if !time.Now().Before(deadline) {
			return "", nil
		}
		if lay, lerr := s.readLayoutFull(ctx); lerr == nil && challengePresent(lay) {
			return "", nil
		}
	}
}

// Solve runs the three strategies in cost order and returns the first token it
// can harvest:
//
//	pass-through → interactive click → challenge/audio
//
// opts zero values are meaningful; see SolveOptions.
func (s *Solver) Solve(ctx context.Context, opts SolveOptions) (*Result, error) {
	start := time.Now()
	logf := opts.Logger
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if s.page == nil {
		return nil, fmt.Errorf("captcha: solver has no page")
	}
	log := func(format string, args ...any) { logf("[captcha] "+format, args...) }

	// --- resolve family ------------------------------------------------------
	det := Detection{Family: opts.Family}
	if det.Family == "" || det.Family == FamUnknown {
		d, err := Detect(ctx, s.page)
		if err != nil {
			return nil, &SolveError{Family: FamUnknown, Stage: StageError, Elapsed: elapsedMS(start),
				Reason: "detection failed", Err: err}
		}
		det = d
	}
	if det.Family == "" || det.Family == FamUnknown {
		return nil, &SolveError{Family: FamUnknown, Stage: StageError, Elapsed: elapsedMS(start),
			Reason: "no recognizable challenge widget on the page", Err: ErrNotFound}
	}
	s.lastDet = det
	log("family=%s sitekey=%s invisible=%v enterprise=%v", det.Family, det.Sitekey, det.Invisible, det.Enterprise)

	// --- budgets -------------------------------------------------------------
	interactive := opts.Timeout
	if interactive <= 0 {
		interactive = defaultInteractive
	}
	// The pass-through stage must never starve the interactive stage. With the
	// default 90s budget a flat 20s pass-through leaves 70s to click; with a
	// caller-supplied 20s budget it would leave nothing at all and the run would
	// report zero click attempts. Cap the pass-through at a quarter of the total,
	// with a 1s floor so the execute path still has a chance to answer.
	passThrough := defaultPassThrough
	if quarter := interactive / 4; quarter < passThrough {
		passThrough = quarter
	}
	if passThrough < time.Second {
		passThrough = time.Second
	}
	if passThrough > interactive {
		passThrough = interactive
	}
	overallDeadline := start.Add(interactive)
	s.deadline = overallDeadline

	retries := opts.Retry
	if retries <= 0 {
		retries = 3
	}

	res := &Result{Family: det.Family, TokenKind: KindEmpty}
	note := func(format string, args ...any) {
		res.Notes = append(res.Notes, fmt.Sprintf(format, args...))
	}

	// --- 1. pass-through -----------------------------------------------------
	// An already-present token is the cheapest possible success and must be
	// returned before any synthetic input is dispatched.
	if tok, err := readToken(ctx, s.page, det.Family); err != nil {
		return nil, &SolveError{Family: det.Family, Stage: StageToken, Elapsed: elapsedMS(start),
			Reason: "could not read the response field", Err: err}
	} else if tok != "" {
		res.Token = tok
		res.TokenKind = tokenKind(det.Family, tok, false, det.Invisible)
		res.Attempts = 1
		res.Duration = time.Since(start)
		note("token was already present in the response field")
		log("pass-through: existing token (%d chars)", len(tok))
		return res, nil
	}

	exec, execErr := triggerExecute(ctx, s.page, det)
	switch {
	case execErr != nil:
		// A transport failure here is not fatal: polling still has a chance if
		// the widget solves itself for another reason, and the interactive path
		// follows regardless.
		log("pass-through: execute call failed: %v", execErr)
		note("programmatic execute failed: %v", execErr)
	case exec.OK:
		log("pass-through: widget execute accepted via %s", exec.How)
		note("programmatic execute accepted (%s)", exec.How)
	case exec.Err != "":
		log("pass-through: execute unavailable: %s", exec.Err)
		note("programmatic execute unavailable: %s", exec.Err)
	}

	// A synchronous execute may have already written the token.
	if tok, rerr := readToken(ctx, s.page, det.Family); rerr == nil && tok != "" {
		res.Token = tok
		res.TokenKind = tokenKind(det.Family, tok, false, det.Invisible)
		res.Attempts = 1
		res.Duration = time.Since(start)
		note("token produced synchronously by the widget's execute path")
		log("pass-through: token immediately after execute (%d chars)", len(tok))
		return res, nil
	}

	passBudget := time.Until(start.Add(passThrough))
	if passBudget < 0 {
		passBudget = 0
	}
	tok, err := pollToken(ctx, s.page, det.Family, passBudget, sleepCtx)
	if err != nil {
		return nil, &SolveError{Family: det.Family, Stage: StageToken, Elapsed: elapsedMS(start),
			Reason: "polling the response field failed", Err: err}
	}
	if tok != "" {
		res.Token = tok
		res.TokenKind = tokenKind(det.Family, tok, false, det.Invisible)
		res.Attempts = 1
		res.Duration = time.Since(start)
		note("token produced by the widget's own execute path")
		log("pass-through: token after execute (%d chars)", len(tok))
		return res, nil
	}

	// v3 is score-based: there is no checkbox and no challenge to click. Having
	// exhausted execute + polling, the honest answer is a structured failure.
	if !det.Family.interactive() {
		return nil, &SolveError{Family: det.Family, Stage: StageBlocked, Elapsed: elapsedMS(start),
			Reason: "invisible/score-based widget produced no token from the execute path; " +
				"the origin's risk score refused it", Err: ErrUnsupported}
	}

	// --- 2. interactive click ------------------------------------------------
	ptr := &pointer{page: s.page, driver: opts.Mouse, human: opts.Humanize, logf: logf}
	anchor := opts.Anchor
	if !anchor.Found {
		a, how, aerr := locateAnchor(ctx, s.page, det.Family)
		if aerr != nil {
			return nil, &SolveError{Family: det.Family, Stage: StageCheckbox, Elapsed: elapsedMS(start),
				Reason: "could not locate the widget box", Err: aerr}
		}
		anchor = a
		if anchor.Found {
			log("anchor found via %s at %d,%d %dx%d", how, anchor.X, anchor.Y, anchor.W, anchor.H)
			note("anchor located via %s", how)
		}
	}
	s.lastAnchor = anchor
	if !anchor.Found && !opts.ProxyUnblock {
		return nil, &SolveError{Family: det.Family, Stage: StageCheckbox, Elapsed: elapsedMS(start),
			Reason: "the widget has no visible checkbox to press (invisible variant) and no token appeared", Err: ErrNotFound}
	}

	for attempt := 1; attempt <= retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, &SolveError{Family: det.Family, Stage: StageCheckbox, Elapsed: elapsedMS(start),
				Reason: "cancelled", Err: err}
		}
		if time.Now().After(overallDeadline) {
			break
		}
		res.Attempts = attempt
		log("interactive attempt %d/%d", attempt, retries)

		if anchor.Found {
			target := pickTarget(anchor.Rect(), opts.Humanize)
			if _, err := ptr.moveTo(ctx, target.X, target.Y); err != nil {
				return nil, &SolveError{Family: det.Family, Stage: StageCheckbox, Elapsed: elapsedMS(start),
					Reason: "pointer movement failed", Err: browserErr(err)}
			}
			if err := ptr.click(ctx); err != nil {
				return nil, &SolveError{Family: det.Family, Stage: StageCheckbox, Elapsed: elapsedMS(start),
					Reason: "pointer press failed", Err: browserErr(err)}
			}
		}

		// The widget answers within a few seconds or not at all. Poll in short
		// slices and stop the moment a challenge surface appears: once a grid is
		// on screen no token can arrive without interaction, so waiting out a
		// flat multi-second budget only adds latency to every solve.
		budget := time.Until(overallDeadline)
		if budget > 12*time.Second {
			budget = 12 * time.Second
		}
		if budget < pollInterval {
			budget = pollInterval
		}
		tok, err := s.pollUntilChallenge(ctx, det, budget)
		if err != nil {
			return nil, &SolveError{Family: det.Family, Stage: StageToken, Elapsed: elapsedMS(start),
				Reason: "polling after the click failed", Err: err}
		}
		if tok != "" {
			res.Token = tok
			res.TokenKind = tokenKind(det.Family, tok, false, det.Invisible)
			res.Duration = time.Since(start)
			note("token produced after %d interactive attempt(s)", attempt)
			log("interactive: token after attempt %d (%d chars)", attempt, len(tok))
			return res, nil
		}

		// --- 3. challenge ---------------------------------------------------
		// A challenge is NOT always a cross-origin iframe: the same-origin
		// fixture pages in this repo render the grid directly in the top
		// document, and a real widget can too. The frame tree is therefore
		// advisory — it tells us where the challenge is, not whether one exists.
		// The authoritative test is the layout probe, so ask it first and fall
		// back to the frame tree for context.
		frames, ferr := getFrameTree(ctx, s.page)
		if ferr != nil {
			log("frame tree unavailable: %v", ferr)
			note("Page.getFrameTree failed: %v", ferr)
		}
		challengeFrame, haveFrame := findChallengeFrame(frames, det.Family)
		if haveFrame {
			log("challenge frame present: %s", challengeFrame.URL)
			note("challenge frame %s", challengeFrame.URL)
		}
		if lay, lerr := s.readLayoutFull(ctx); lerr == nil && challengePresent(lay) {
			if !haveFrame {
				note("challenge rendered in the top document (no challenge frame)")
			}
			out := s.solveChallenge(ctx, det, opts, res, ptr, lay, start, log)
			if out.token != "" {
				res.Token = out.token
				res.TokenKind = tokenKind(det.Family, out.token, out.unblocked, det.Invisible)
				res.PuzzleSolved = out.solved
				res.Duration = time.Since(start)
				return res, nil
			}
		} else if opts.ProxyUnblock {
			// No challenge surface, but the audio button may still exist on a
			// bframe that has not navigated yet; try the unblock path directly.
			if tok := s.tryUnblock(ctx, det, opts, res, start, log); tok != "" {
				res.Token = tok
				res.TokenKind = tokenKind(det.Family, tok, true, det.Invisible)
				res.Duration = time.Since(start)
				return res, nil
			}
		}

		// Re-locate on the next attempt: the widget may have moved, resized, or
		// re-parented itself into a different container after a failed pass.
		if attempt < retries {
			if a, how, aerr := locateAnchor(ctx, s.page, det.Family); aerr == nil && a.Found {
				anchor = a
				s.lastAnchor = a
				log("re-located anchor via %s", how)
			}
		}
	}

	// --- audio/unblock last chance -------------------------------------------
	if opts.ProxyUnblock {
		if tok := s.tryUnblock(ctx, det, opts, res, start, log); tok != "" {
			res.Token = tok
			res.TokenKind = tokenKind(det.Family, tok, true, det.Invisible)
			res.Duration = time.Since(start)
			return res, nil
		}
	}

	res.Duration = time.Since(start)
	res.TokenKind = KindEmpty
	s.lastHints = ChallengeState{Family: det.Family, Stage: StageError, TokenPresent: false}
	return nil, &SolveError{
		Family:  det.Family,
		Stage:   StageChallenge,
		Elapsed: elapsedMS(start),
		Reason:  fmt.Sprintf("no token after %d interactive attempt(s) within the %s budget", res.Attempts, interactive),
	}
}

// tryUnblock runs the audio/unblock detour and returns any token it yields.
func (s *Solver) tryUnblock(ctx context.Context, det Detection, opts SolveOptions, res *Result, start time.Time, log noteFn) string {
	log("attempting audio/unblock detour")
	if tok, err := s.solveAudio(ctx, det, opts, res); err != nil {
		log("audio detour failed: %v", err)
		res.Notes = append(res.Notes, "audio detour failed: "+err.Error())
		return ""
	} else if tok != "" {
		res.Attempts++
		res.Notes = append(res.Notes, "token obtained via the audio/unblock path")
		log("audio detour produced a response token")
		return tok
	}
	// The unblock may re-render the checkbox; give the response field a last
	// chance before declaring failure.
	if tok, err := pollToken(ctx, s.page, det.Family, 3*time.Second, sleepCtx); err == nil && tok != "" {
		return tok
	}
	return ""
}

func elapsedMS(start time.Time) int64 { return time.Since(start).Milliseconds() }

// Hints returns a compact description of the live widget/challenge state so an
// agent loop can choose the next action.
func (s *Solver) Hints(ctx context.Context) (ChallengeState, error) {
	det, err := Detect(ctx, s.page)
	if err != nil {
		return ChallengeState{Family: FamUnknown, Stage: StageError}, err
	}
	s.lastDet = det
	st := ChallengeState{Family: det.Family, Stage: StageIdle}

	if tok, terr := readToken(ctx, s.page, det.Family); terr == nil && tok != "" {
		st.TokenPresent = true
		st.Stage = StageToken
	}

	frames, ferr := getFrameTree(ctx, s.page)
	if ferr == nil {
		st.Iframes = frameIframeSrcs(frames)
		if _, ok := findChallengeFrame(frames, det.Family); ok {
			st.Stage = StageChallenge
		}
	}

	if anchor, _, aerr := locateAnchor(ctx, s.page, det.Family); aerr == nil && anchor.Found {
		if st.Stage == StageIdle {
			st.Stage = StageCheckbox
		}
		s.lastAnchor = anchor
	}

	if st.Stage == StageChallenge {
		q, cells, instr, herr := s.readChallengeLayout(ctx, det)
		if herr == nil {
			st.Question = q
			st.Instructions = instr
			if len(cells) > 0 {
				st.Cells = rectsOf(cells)
			}
		}
	}
	if st.Stage == StageIdle && det.Family == FamUnknown {
		st.Stage = StageIdle
	}
	return st, nil
}

func rectsOf(rs []Rect) []Rect { return append([]Rect(nil), rs...) }
