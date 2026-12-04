package sessions

import (
	"context"
	"time"

	"github.com/xtrcom/xt-nichrome/internal/captchactl"
	"github.com/xtrcom/xt-nichrome/internal/types"
)

// Human-verification solve path.
//
// A solve holds the tab's operation queue for its whole duration, exactly like a
// click does. That is deliberate: the solver dispatches real pointer events and
// reads the challenge DOM across dozens of round trips, so letting another
// action interleave inside the same document would corrupt both the challenge
// state and the other action's assumptions. A caller that wants concurrency
// should use a second tab, not a second operation on this one.
//
// The solver adapter itself is stateless per call (it is handed the live page),
// so it cannot go stale when a navigation replaces the document under it.

// solver builds the adapter from the manager's configuration.
//
// Built once behind a once-guard: the adapter is stateless, so one instance is
// enough, and lazy construction under a plain field write would be a data race
// the moment two tabs solved at the same time.
func (m *Manager) solver() *captchactl.Solver {
	m.captchaOnce.Do(func() {
		m.captchaSolver = captchactl.New(captchactl.Options{
			VisionURL:      m.cfg.CaptchaVisionURL,
			AudioURL:       m.cfg.CaptchaAudioURL,
			DebugDir:       m.cfg.CaptchaDebugDir,
			DefaultTimeout: m.cfg.CaptchaTimeout,
		})
	})
	return m.captchaSolver
}

// CaptchaDetect reports which widget the tab's document mounts.
func (m *Manager) CaptchaDetect(ctx context.Context, sessionID, tabID string) (*types.CaptchaDetectResult, *types.APIError) {
	s, t, apiErr := m.lookup(sessionID, tabID)
	if apiErr != nil {
		return nil, apiErr
	}
	leave, apiErr := t.enter(ctx, m.cfg.Limits)
	if apiErr != nil {
		return nil, apiErr
	}
	defer leave()

	res, apiErr := m.solver().Detect(ctx, t.page)
	if apiErr != nil {
		return nil, apiErr
	}
	s.touch(m.cfg.Now())
	return res, nil
}

// CaptchaHints reports the live challenge state for an agent loop.
func (m *Manager) CaptchaHints(ctx context.Context, sessionID, tabID string, req types.CaptchaHintsRequest) (*types.CaptchaState, *types.APIError) {
	s, t, apiErr := m.lookup(sessionID, tabID)
	if apiErr != nil {
		return nil, apiErr
	}
	leave, apiErr := t.enter(ctx, m.cfg.Limits)
	if apiErr != nil {
		return nil, apiErr
	}
	defer leave()

	res, apiErr := m.solver().Hints(ctx, t.page, req.Screenshot)
	if apiErr != nil {
		return nil, apiErr
	}
	s.touch(m.cfg.Now())
	return res, nil
}

// CaptchaSolve runs the solve pipeline on one tab.
//
// The tab queue timeout is deliberately not the operation timeout: a solve may
// legitimately take a minute, and a queue wait of that length would starve every
// other caller. The wait stays bounded by Limits.OperationTimeout; once the
// queue is held, the solve owns its own deadline.
func (m *Manager) CaptchaSolve(ctx context.Context, sessionID, tabID string, req types.CaptchaSolveRequest) (*types.CaptchaSolveResult, *types.APIError) {
	s, t, apiErr := m.lookup(sessionID, tabID)
	if apiErr != nil {
		return nil, apiErr
	}
	leave, apiErr := t.enter(ctx, m.cfg.Limits)
	if apiErr != nil {
		return nil, apiErr
	}
	defer leave()

	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = m.cfg.CaptchaTimeout
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, apiErr := m.solver().Solve(sctx, t.page, req)
	if apiErr != nil {
		// The partial result still carries the challenge state and the elapsed
		// time, so the caller can continue rather than restart. Returning it
		// alongside the error is the point.
		return res, apiErr
	}
	s.touch(m.cfg.Now())
	return res, nil
}
