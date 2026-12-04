package types

// Wire contract for the upstream-proxy chain and exit rotation. The daemon
// exposes one egress proxy per session, so every field here is scoped to a
// session: two sessions may leave through different exit IPs at the same time,
// and rotating one must never move the other.

// UpstreamSpec describes one configured upstream proxy without its credentials.
// Passwords are never part of the wire contract.
type UpstreamSpec struct {
	// Kind is "direct", "http", "https", "socks5", or "socks5h".
	Kind string `json:"kind"`
	// Addr is host:port (empty for direct).
	Addr string `json:"addr,omitempty"`
	// Label is the operator-facing name, unique inside one pool.
	Label string `json:"label,omitempty"`
	// Auth reports whether credentials were configured; the secret itself is
	// never returned.
	Auth bool `json:"auth"`
}

// EgressUpstreamStat is one pool member's live counters.
type EgressUpstreamStat struct {
	UpstreamSpec
	Assignments      int64  `json:"assignments"`
	Successes        int64  `json:"successes"`
	Failures         int64  `json:"failures"`
	ConsecutiveFails int    `json:"consecutiveFails"`
	Benched          bool   `json:"benched"`
	LastUsed         string `json:"lastUsed,omitempty"`
}

// RotationInfo describes the active rotation policy.
type RotationInfo struct {
	Mode        string `json:"mode"`
	StickyTTLMS int64  `json:"stickyTtlMs,omitempty"`
	StaleAfter  int    `json:"staleAfter,omitempty"`
	CooldownMS  int64  `json:"cooldownMs,omitempty"`
	PoolSize    int    `json:"poolSize"`
}

// EgressState is GET /v1/sessions/{id}/egress.
type EgressState struct {
	SessionID string `json:"sessionId"`
	// Mode is "proxy" (a policy proxy exists for this session) or "shared".
	Mode string `json:"mode"`
	// ProxyAddr is the loopback listen address of the session's proxy.
	ProxyAddr string `json:"proxyAddr,omitempty"`
	// StickyKey is the key the proxy uses when a request carries no override.
	StickyKey string `json:"stickyKey,omitempty"`
	// Current is the upstream this session is assigned right now.
	Current *EgressUpstreamStat `json:"current,omitempty"`
	// Upstreams is the full pool with counters (nil when the chain is direct).
	Upstreams []EgressUpstreamStat `json:"upstreams,omitempty"`
	// Rotation is the active policy (zero value when no pool is configured).
	Rotation RotationInfo `json:"rotation"`
	// Denials is the admission counter for this session's proxy.
	Denials int64 `json:"denials"`
	// RotationCount is how many forced rotations this session has performed.
	RotationCount int64 `json:"rotationCount"`
	// Generation increments on every forced rotation.
	Generation int64 `json:"generation"`
}

// RotateRequest is POST /v1/sessions/{id}/egress/rotate.
type RotateRequest struct {
	// Key overrides the sticky key (default: the session ID).
	Key string `json:"key,omitempty"`
	// NoDrain keeps existing tunnels alive. Default false: connections are
	// drained so the new exit actually takes effect on the next request.
	NoDrain bool `json:"noDrain,omitempty"`
}

// RotateResult is the response from a forced rotation.
type RotateResult struct {
	SessionID  string              `json:"sessionId"`
	Key        string              `json:"key"`
	Previous   string              `json:"previous,omitempty"`
	Current    *EgressUpstreamStat `json:"current,omitempty"`
	Drains     int                 `json:"drains"`
	Generation int64               `json:"generation"`
	// Note explains what happened when no change was possible.
	Note string `json:"note,omitempty"`
}
