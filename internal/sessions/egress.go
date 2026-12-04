package sessions

import (
	"github.com/xtrcom/xt-nichrome/internal/types"
)

// Per-session egress control.
//
// The daemon needs two things the plain ProxyURL string cannot express:
//
//  1. a distinct exit IP per session, so two concurrent sessions are not one
//     fingerprint wearing two hats; and
//  2. the ability to move one session to a different exit without disturbing the
//     others, which means the tunnels of one session must be droppable on their
//     own.
//
// Both are supplied through EgressController. The interface lives here, in
// sessions, rather than as an import of internal/egress, so the session manager
// keeps no dependency on how the boundary is implemented: the daemon passes an
// adapter, tests pass nil and keep the single-proxy behaviour unchanged.
//
// A nil controller is not a degraded mode that leaks traffic. The browser is
// still launched against Config.ProxyURL with name resolution disabled, exactly
// as before; only the per-session override is absent.
type EgressController interface {
	// Open allocates the egress path for a new session and returns the proxy URL
	// that session's browser context must use. The handle is released when the
	// session closes.
	Open(sessionID string) (string, SessionEgressHandle, error)
	// State reports the session's current exit and pool counters.
	State(sessionID, key string) (*types.EgressState, *types.APIError)
	// Rotate forces a new exit for the session, optionally draining live tunnels
	// so the change takes effect on the next request rather than whenever
	// Chromium happens to reopen a socket.
	Rotate(sessionID, key string, noDrain bool) (*types.RotateResult, *types.APIError)
}

// SessionEgressHandle is the per-session half of EgressController.
type SessionEgressHandle interface {
	// ProxyURL is the URL the session's browser context was configured with.
	ProxyURL() string
	// DrainConns closes the session's live proxied connections and reports how
	// many were closed.
	DrainConns() int
	// Close releases the proxy's listener and every connection it owns.
	Close() error
}

// egressRecord pairs the wire view of a session's egress with its handle.
type egressRecord struct {
	proxyURL string
	handle   SessionEgressHandle
}

// openSessionEgress allocates the session's egress path. A nil controller keeps
// the daemon-wide proxy and returns no handle.
func (m *Manager) openSessionEgress(sessionID string) (*egressRecord, *types.APIError) {
	if m.cfg.Egress == nil {
		return nil, nil
	}
	url, handle, err := m.cfg.Egress.Open(sessionID)
	if err != nil {
		return nil, &types.APIError{Code: types.CodeInternal, Message: "could not open the session's egress proxy: " + err.Error()}
	}
	if url == "" {
		return nil, nil
	}
	return &egressRecord{proxyURL: url, handle: handle}, nil
}

// closeSessionEgress tears the session's proxy down. It is nil-safe and
// idempotent so every teardown path can call it without bookkeeping.
func closeSessionEgress(rec *egressRecord) {
	if rec == nil || rec.handle == nil {
		return
	}
	_ = rec.handle.Close()
}

// EgressState reports one session's exit selection and pool counters.
//
// The sticky key defaults to the session ID because that is the key the session's
// proxy was configured with (Options.Key); passing a different key reports the
// assignment for that key inside the same pool without changing the session.
func (m *Manager) EgressState(sessionID, key string) (*types.EgressState, *types.APIError) {
	s, apiErr := m.Session(sessionID)
	if apiErr != nil {
		return nil, apiErr
	}
	if m.cfg.Egress == nil {
		return &types.EgressState{
			SessionID: sessionID,
			Mode:      "shared",
			StickyKey: "",
		}, nil
	}
	state, apiErr := m.cfg.Egress.State(sessionID, key)
	if apiErr != nil {
		return nil, apiErr
	}
	if state.StickyKey == "" {
		state.StickyKey = s.id
	}
	return state, nil
}

// RotateEgress moves one session to a different exit.
func (m *Manager) RotateEgress(sessionID, key string, noDrain bool) (*types.RotateResult, *types.APIError) {
	if _, apiErr := m.Session(sessionID); apiErr != nil {
		return nil, apiErr
	}
	if m.cfg.Egress == nil {
		return nil, &types.APIError{
			Code:    types.CodeUnsupported,
			Message: "no upstream pool is configured; the daemon is using a single direct egress",
			Detail:  map[string]any{"sessionId": sessionID},
		}
	}
	res, apiErr := m.cfg.Egress.Rotate(sessionID, key, noDrain)
	if apiErr != nil {
		return nil, apiErr
	}
	if res.SessionID == "" {
		res.SessionID = sessionID
	}
	return res, nil
}
