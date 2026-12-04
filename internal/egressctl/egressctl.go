// Package egressctl wires the policy-enforcing egress proxy to the session
// manager: one proxy per session, all backed by one shared upstream rotator.
//
// Why one proxy per session and one rotator shared:
//
//   - Chromium's per-context proxyServer setting makes a session's traffic use
//     its own listener. That is the only way two concurrent sessions can leave
//     through two different exit IPs while sharing a single browser process, and
//     the only way one session's forced rotation can avoid tearing down another
//     session's tunnels.
//   - The rotator is shared so round-robin and least-fails spread sessions
//     across the pool instead of every session independently landing on pool[0].
//     Sticky keys are session IDs, so a shared rotator plus distinct keys is
//     exactly per-session pinning with pool-wide balancing.
//
// The egress policy itself is never delegated: every proxy gets the same
// *policy.Policy, so admitting a destination is decided in one place regardless
// of which upstream the bytes eventually traverse.
package egressctl

import (
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtrcom/xt-nichrome/internal/egress"
	"github.com/xtrcom/xt-nichrome/internal/policy"
	"github.com/xtrcom/xt-nichrome/internal/sessions"
	"github.com/xtrcom/xt-nichrome/internal/types"
)

// Config configures the controller.
type Config struct {
	// Policy is the shared admission policy. Required.
	Policy *policy.Policy
	// Specs are upstream proxy specs, e.g. "http://user:pass@host:8080",
	// "socks5h://host:1080", or "direct". Empty means one direct upstream, which
	// keeps the daemon working with no pool configured.
	Specs []string
	// Rotation selects the exit policy. Zero value means sticky.
	Rotation egress.RotationPolicy
	// Log receives sanitized proxy decisions.
	Log func(egress.Event)
	// DialTimeout bounds resolution and dialing per connection.
	DialTimeout time.Duration
}

// Controller implements sessions.EgressController.
type Controller struct {
	pol     *policy.Policy
	rotator *egress.Rotator
	// list is the parsed pool, kept for credential-presence reporting.
	list []egress.Upstream
	// rotation is the effective policy, kept here because the wire report needs
	// the values the rotator normalised (zero input means sticky/10m/60s) and
	// asking the rotator for them would put presentation logic in the pool.
	rotation egress.RotationPolicy
	log      func(egress.Event)
	timeout  time.Duration

	mu      sync.Mutex
	proxies map[string]*sessionProxy

	rotationCount atomic.Int64
}

// sessionProxy is one session's proxy plus its own counters.
type sessionProxy struct {
	owner     *Controller
	sessionID string
	key       string
	proxy     *egress.Proxy
	rotations atomic.Int64
	closeOnce sync.Once
}

// New builds the controller and its rotator. It does not bind any listener: a
// proxy is created when a session opens, so an idle daemon holds no sockets.
func New(cfg Config) (*Controller, error) {
	if cfg.Policy == nil {
		return nil, fmt.Errorf("egressctl: a policy is required")
	}
	specs := cfg.Specs
	if len(specs) == 0 {
		specs = []string{"direct"}
	}
	list, err := egress.ParseUpstreamList(specs)
	if err != nil {
		return nil, err
	}
	rot, err := egress.NewRotator(list, egress.RotatorOptions{Policy: cfg.Rotation})
	if err != nil {
		return nil, err
	}
	rotation := cfg.Rotation
	// Mirror the rotator's defaults so a status report states the policy that is
	// actually in force rather than the zero value the caller passed.
	if rotation.Mode == "" {
		rotation.Mode = egress.RotationSticky
	}
	if rotation.StickyTTL <= 0 {
		rotation.StickyTTL = 10 * time.Minute
	}
	if rotation.Cooldown <= 0 {
		rotation.Cooldown = 60 * time.Second
	}
	return &Controller{
		pol:      cfg.Policy,
		rotator:  rot,
		list:     list,
		rotation: rotation,
		log:      cfg.Log,
		timeout:  cfg.DialTimeout,
		proxies:  map[string]*sessionProxy{},
	}, nil
}

// Rotator exposes the shared pool for readiness reporting.
func (c *Controller) Rotator() *egress.Rotator { return c.rotator }

// Open implements sessions.EgressController.
func (c *Controller) Open(sessionID string) (string, sessions.SessionEgressHandle, error) {
	px, err := egress.New(egress.Options{
		Policy:      c.pol,
		Addr:        "127.0.0.1:0",
		Log:         c.log,
		DialTimeout: c.timeout,
		Upstreams:   c.rotator,
		// The session ID is the sticky key: no request header is needed, which
		// matters because an HTTPS request is a CONNECT tunnel and cannot carry
		// a per-request key.
		Key: sessionID,
	})
	if err != nil {
		return "", nil, err
	}
	px.Start()
	sp := &sessionProxy{owner: c, sessionID: sessionID, key: sessionID, proxy: px}
	c.mu.Lock()
	// A session ID is unique, but a defensive overwrite keeps Close/Open
	// idempotent if a caller retries after a failure.
	if old, ok := c.proxies[sessionID]; ok {
		_ = old.proxy.Close()
	}
	c.proxies[sessionID] = sp
	c.mu.Unlock()
	return px.URL(), sp, nil
}

// get returns a session's proxy.
func (c *Controller) get(sessionID string) (*sessionProxy, *types.APIError) {
	c.mu.Lock()
	sp, ok := c.proxies[sessionID]
	c.mu.Unlock()
	if !ok {
		return nil, &types.APIError{
			Code:    types.CodeNotFound,
			Message: "no egress proxy is open for this session",
			Detail:  map[string]any{"sessionId": sessionID},
		}
	}
	return sp, nil
}

// State implements sessions.EgressController.
func (c *Controller) State(sessionID, key string) (*types.EgressState, *types.APIError) {
	sp, apiErr := c.get(sessionID)
	if apiErr != nil {
		return nil, apiErr
	}
	if key == "" {
		key = sp.key
	}
	state := &types.EgressState{
		SessionID:     sessionID,
		Mode:          "proxy",
		ProxyAddr:     sp.proxy.Addr(),
		StickyKey:     key,
		Denials:       sp.proxy.Stats().Denied,
		RotationCount: sp.rotations.Load(),
		Generation:    sp.rotations.Load(),
		Rotation: types.RotationInfo{
			Mode:     string(c.rotation.Mode),
			PoolSize: c.rotator.Len(),
		},
	}
	if ttl, stale, cool := c.rotationTimings(); true {
		if ttl > 0 {
			state.Rotation.StickyTTLMS = ttl.Milliseconds()
		}
		state.Rotation.StaleAfter = stale
		if cool > 0 {
			state.Rotation.CooldownMS = cool.Milliseconds()
		}
	}
	if cur, ok := c.rotator.Current(key); ok {
		spec := upstreamSpec(cur)
		state.Current = &types.EgressUpstreamStat{UpstreamSpec: spec}
	}
	for _, st := range c.rotator.Stats() {
		spec := types.UpstreamSpec{Kind: string(st.Kind), Addr: st.Addr, Label: st.Label}
		// UpstreamStat deliberately carries no credentials, so "was auth
		// configured" is answered from the parsed pool instead.
		if u, ok := c.lookupUpstream(st.Label, st.Addr); ok {
			spec = upstreamSpec(u)
		}
		if spec.Label == "" {
			spec.Label = st.Label
		}
		state.Upstreams = append(state.Upstreams, types.EgressUpstreamStat{
			UpstreamSpec:     spec,
			Assignments:      st.Assignments,
			Successes:        st.Successes,
			Failures:         st.Failures,
			ConsecutiveFails: st.ConsecutiveFails,
			Benched:          st.Benched,
			LastUsed:         formatTime(st.LastUsed),
		})
	}
	return state, nil
}

// Rotate implements sessions.EgressController.
func (c *Controller) Rotate(sessionID, key string, noDrain bool) (*types.RotateResult, *types.APIError) {
	sp, apiErr := c.get(sessionID)
	if apiErr != nil {
		return nil, apiErr
	}
	if key == "" {
		key = sp.key
	}
	prevLabel := ""
	if prev, ok := c.rotator.Current(key); ok {
		prevLabel = labelOf(prev)
	}
	next, err := c.rotator.Rotate(key)
	if err != nil {
		return nil, &types.APIError{Code: types.CodeInternal, Message: "rotation failed: " + err.Error()}
	}
	res := &types.RotateResult{SessionID: sessionID, Key: key, Previous: prevLabel}
	if next != nil {
		spec := upstreamSpec(*next)
		res.Current = &types.EgressUpstreamStat{UpstreamSpec: spec}
	}
	if !noDrain {
		// Draining is what makes the rotation observable on the next request:
		// Chromium's socket pool would otherwise keep riding the previous
		// upstream until it decided to reconnect.
		res.Drains = sp.proxy.DrainConns()
	}
	gen := sp.rotations.Add(1)
	c.rotationCount.Add(1)
	res.Generation = gen
	if next != nil && labelOf(*next) == prevLabel {
		// Report the observable outcome, not a guess. The pool may hold several
		// members while only one is healthy right now, so the honest statement is
		// that the exit did not change plus why that can happen.
		switch {
		case c.rotator.Len() == 1:
			res.Note = "the pool has a single upstream; the exit IP cannot change"
		default:
			res.Note = "rotation landed on the same upstream; the others are benched or the policy picked it again"
		}
	}
	if res.Current == nil {
		res.Note = "no healthy upstream is available; the next dial will be refused"
	}
	return res, nil
}

// CloseSession releases a session's proxy.
func (c *Controller) CloseSession(sessionID string) {
	c.mu.Lock()
	sp, ok := c.proxies[sessionID]
	if ok {
		delete(c.proxies, sessionID)
	}
	c.mu.Unlock()
	if ok {
		_ = sp.proxy.Close()
	}
}

// Close releases every proxy.
func (c *Controller) Close() {
	c.mu.Lock()
	list := make([]*sessionProxy, 0, len(c.proxies))
	for _, sp := range c.proxies {
		list = append(list, sp)
	}
	c.proxies = map[string]*sessionProxy{}
	c.mu.Unlock()
	for _, sp := range list {
		_ = sp.proxy.Close()
	}
}

// ProxyURL is the handle half of sessions.SessionEgressHandle.
func (sp *sessionProxy) ProxyURL() string { return sp.proxy.URL() }

// DrainConns closes this session's live proxied connections.
func (sp *sessionProxy) DrainConns() int { return sp.proxy.DrainConns() }

// Close releases the listener, its connections, and the controller's reference.
//
// Deregistration matters: the session manager calls Close through the handle, so
// without it the map would grow with one dead entry per closed session while the
// proxy's own goroutine and listener are already gone.
func (sp *sessionProxy) Close() error {
	var err error
	sp.closeOnce.Do(func() {
		err = sp.proxy.Close()
		if sp.owner != nil {
			sp.owner.forget(sp.sessionID, sp)
		}
	})
	return err
}

// forget removes a session's proxy, but only if it is still the registered one.
// A session that was closed and immediately recreated must keep the new proxy.
func (c *Controller) forget(sessionID string, sp *sessionProxy) {
	c.mu.Lock()
	if cur, ok := c.proxies[sessionID]; ok && cur == sp {
		delete(c.proxies, sessionID)
	}
	c.mu.Unlock()
}

// upstreamSpec renders an Upstream without credentials.
func upstreamSpec(u egress.Upstream) types.UpstreamSpec {
	spec := types.UpstreamSpec{
		Kind: string(u.Kind),
		Addr: u.Addr,
		Auth: u.User != "",
	}
	if spec.Kind == string(egress.UpstreamDirect) {
		return spec
	}
	spec.Label = labelOf(u)
	return spec
}

// lookupUpstream finds the configured upstream behind a pool stat, so a report
// can state whether credentials are configured without storing them twice.
func (c *Controller) lookupUpstream(label, addr string) (egress.Upstream, bool) {
	for _, u := range c.list {
		if label != "" && labelOf(u) == label {
			return u, true
		}
		if label == "" && u.Addr == addr {
			return u, true
		}
	}
	return egress.Upstream{}, false
}

// labelOf returns the operator-facing name, falling back to a redacted URL so a
// pool configured without labels is still distinguishable in reports.
func labelOf(u egress.Upstream) string {
	if u.Label != "" {
		return u.Label
	}
	if u.Kind == egress.UpstreamDirect {
		return "direct"
	}
	if parsed := u.URL(); parsed != nil {
		parsed.User = nil
		return (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host}).String()
	}
	return string(u.Kind)
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (c *Controller) rotationTimings() (ttl time.Duration, stale int, cooldown time.Duration) {
	return c.rotation.StickyTTL, c.rotation.StaleAfter, c.rotation.Cooldown
}

// compile-time proof the adapter satisfies the manager's interface.
var _ sessions.EgressController = (*Controller)(nil)
