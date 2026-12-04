package egress

// Upstream chains: the enforcing proxy can hand an admitted connection to an
// upstream HTTP(S) CONNECT proxy or SOCKS5 proxy instead of dialing direct, and
// rotate which upstream is used per sticky key.
//
// The admission invariants do not move. policy.CheckEgress runs on the
// destination name and policy.CheckIPs runs on every resolved address before
// this file is reached, and the target handed to DialThrough is always an
// IP literal taken from that checked set. DialThrough therefore never resolves
// on the caller's behalf when the proxy path drives it, which keeps the
// DNS-rebinding window closed at the upstream hop too.

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xtrcom/xt-nichrome/internal/policy"
)

// UpstreamKind names how a hop out of the proxy is made.
type UpstreamKind string

const (
	// UpstreamDirect dials the checked address with no intermediary.
	UpstreamDirect UpstreamKind = "direct"
	// UpstreamHTTP sends CONNECT to an HTTP proxy (RFC 9110 §9.3.6).
	UpstreamHTTP UpstreamKind = "http"
	// UpstreamHTTPS sends CONNECT over TLS to an HTTP proxy.
	UpstreamHTTPS UpstreamKind = "https"
	// UpstreamSOCKS5 uses RFC 1928 with a locally resolved IP literal.
	UpstreamSOCKS5 UpstreamKind = "socks5"
	// UpstreamSOCKS5H uses RFC 1928 with the name handed to the proxy
	// (remote resolution). DialThrough honours that; the Proxy layer has
	// already resolved and checked the name, so it hands an IP literal and the
	// remote resolver never decides where the bytes land.
	UpstreamSOCKS5H UpstreamKind = "socks5h"
)

// Upstream is one hop out of the proxy. Addr is host:port for every kind except
// UpstreamDirect, which has none. Label is the log identifier: it is what lands
// in Event.Upstream, so it must never be built from a password.
type Upstream struct {
	Kind  UpstreamKind
	Addr  string // host:port
	User  string
	Pass  string
	Label string
}

// defaultUpstreamPorts are used when a spec omits the port.
var defaultUpstreamPorts = map[UpstreamKind]string{
	UpstreamHTTP:    "8080",
	UpstreamHTTPS:   "443",
	UpstreamSOCKS5:  "1080",
	UpstreamSOCKS5H: "1080",
}

// effectiveKind normalizes an empty kind to plain HTTP, which is what a bare
// host:port spec means.
func (u Upstream) effectiveKind() UpstreamKind {
	if u.Kind == "" {
		return UpstreamHTTP
	}
	return u.Kind
}

// String renders the hop for logs. It never includes the password: the user
// name is kept (it is not a secret) and the password is dropped entirely rather
// than masked, so no substring of the secret can leak through formatting.
func (u Upstream) String() string {
	spec := u.redacted()
	if label := strings.TrimSpace(u.Label); label != "" && label != spec {
		return label + " (" + spec + ")"
	}
	return spec
}

// redacted is the credential-free scheme://[user@]host:port form.
func (u Upstream) redacted() string {
	kind := u.effectiveKind()
	if kind == UpstreamDirect {
		return string(UpstreamDirect)
	}
	if u.User != "" {
		return string(kind) + "://" + u.User + "@" + u.Addr
	}
	return string(kind) + "://" + u.Addr
}

// URL returns the upstream as a url.URL, suitable for http.Transport.Proxy or
// for handing to a caller that wants the standard proxy form. The returned URL
// carries the password when one is configured; String() is what to log.
func (u Upstream) URL() *url.URL {
	kind := u.effectiveKind()
	out := &url.URL{Scheme: string(kind), Host: u.Addr}
	if kind == UpstreamDirect {
		out.Host = ""
		return out
	}
	switch {
	case u.User != "" && u.Pass != "":
		out.User = url.UserPassword(u.User, u.Pass)
	case u.User != "":
		out.User = url.User(u.User)
	}
	return out
}

// safeAddr is the dial target without credentials.
func (u Upstream) safeAddr() string {
	if u.Addr == "" {
		return string(u.effectiveKind())
	}
	return u.Addr
}

// redactSpec strips any userinfo password from a raw spec before it reaches an
// error message.
func redactSpec(spec string) string {
	if i := strings.Index(spec, "://"); i >= 0 {
		rest := spec[i+3:]
		if at := strings.LastIndex(rest, "@"); at >= 0 {
			user := rest[:at]
			if c := strings.Index(user, ":"); c >= 0 {
				user = user[:c]
			}
			return spec[:i+3] + user + "@" + rest[at+1:]
		}
	}
	return spec
}

// ParseUpstream parses one upstream spec. Accepted schemes are http, https,
// socks5, socks5h and direct; a spec without a scheme is a bare host:port and
// defaults to http.
func ParseUpstream(spec string) (Upstream, error) {
	raw := strings.TrimSpace(spec)
	if raw == "" {
		return Upstream{}, errors.New("egress: empty upstream spec")
	}
	if !strings.Contains(raw, "://") {
		if strings.EqualFold(raw, string(UpstreamDirect)) {
			return Upstream{Kind: UpstreamDirect, Label: string(UpstreamDirect)}, nil
		}
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Upstream{}, fmt.Errorf("egress: bad upstream %q: %w", redactSpec(spec), err)
	}
	kind := UpstreamKind(strings.ToLower(u.Scheme))
	switch kind {
	case UpstreamDirect:
		if u.Host != "" {
			return Upstream{}, fmt.Errorf("egress: upstream %q: direct takes no address", redactSpec(spec))
		}
		if u.User != nil {
			return Upstream{}, fmt.Errorf("egress: upstream %q: direct takes no credentials", redactSpec(spec))
		}
		return Upstream{Kind: UpstreamDirect, Label: string(UpstreamDirect)}, nil
	case UpstreamHTTP, UpstreamHTTPS, UpstreamSOCKS5, UpstreamSOCKS5H:
		// handled below
	default:
		return Upstream{}, fmt.Errorf("egress: upstream %q uses unsupported scheme %q", redactSpec(spec), u.Scheme)
	}
	if u.Path != "" && u.Path != "/" {
		return Upstream{}, fmt.Errorf("egress: upstream %q must not contain a path", redactSpec(spec))
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return Upstream{}, fmt.Errorf("egress: upstream %q must be a bare proxy address", redactSpec(spec))
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return Upstream{}, fmt.Errorf("egress: upstream %q is missing a host", redactSpec(spec))
	}
	port := u.Port()
	if port == "" {
		port = defaultUpstreamPorts[kind]
	} else {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return Upstream{}, fmt.Errorf("egress: upstream %q has an invalid port", redactSpec(spec))
		}
		port = strconv.Itoa(n)
	}
	up := Upstream{
		Kind:  kind,
		Addr:  net.JoinHostPort(host, port),
		Label: string(kind) + "://" + net.JoinHostPort(host, port),
	}
	if u.User != nil {
		up.User = u.User.Username()
		if pass, ok := u.User.Password(); ok {
			up.Pass = pass
		}
	}
	return up, nil
}

// ParseUpstreamList parses specs and drops duplicates, preserving the first
// occurrence order. Two specs that differ only by credentials are not
// duplicates: they reach the same host as different principals.
func ParseUpstreamList(specs []string) ([]Upstream, error) {
	out := make([]Upstream, 0, len(specs))
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		u, err := ParseUpstream(spec)
		if err != nil {
			return nil, err
		}
		key := u.dedupeKey()
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, u)
	}
	return out, nil
}

// dedupeKey identifies an upstream for list deduplication.
func (u Upstream) dedupeKey() string {
	return strings.Join([]string{string(u.effectiveKind()), u.Addr, u.User, u.Pass}, "\x00")
}

// RotationMode selects how Acquire picks an upstream.
type RotationMode string

const (
	// RotationSticky keeps one upstream per key until the TTL expires.
	RotationSticky RotationMode = "sticky"
	// RotationRoundRobin cycles through the pool in order.
	RotationRoundRobin RotationMode = "round-robin"
	// RotationRandom picks uniformly at random among healthy upstreams.
	RotationRandom RotationMode = "random"
	// RotationLeastFails prefers the upstream with the fewest failures.
	RotationLeastFails RotationMode = "least-fails"
)

// RotationPolicy tunes the rotator. Zero values take the documented defaults;
// StaleAfter <= 0 disables benching entirely.
type RotationPolicy struct {
	Mode       RotationMode
	StickyTTL  time.Duration // default 10m
	StaleAfter int           // consecutive failures before benching; 0 = never bench
	Cooldown   time.Duration // default 60s
}

const (
	defaultStickyTTL = 10 * time.Minute
	defaultCooldown  = 60 * time.Second
)

// RotatorOptions injects the clock and randomness source, both for tests.
type RotatorOptions struct {
	Policy RotationPolicy
	Now    func() time.Time
	Rand   *rand.Rand
}

// UpstreamStat is one pool member's counters, safe to render in a status page.
type UpstreamStat struct {
	Label            string
	Kind             UpstreamKind
	Addr             string
	Assignments      int64
	Successes        int64
	Failures         int64
	ConsecutiveFails int
	Benched          bool
	LastUsed         time.Time
}

// poolEntry is the mutable state of one upstream.
type poolEntry struct {
	u           Upstream
	assignments int64
	successes   int64
	failures    int64
	consecutive int
	benchUntil  time.Time
	lastUsed    time.Time
}

// available reports whether the entry may be picked now. An expired bench is
// cleared here, together with the consecutive-failure count, so a cooled-down
// upstream gets a clean slate rather than being re-benched by one failure.
// Callers hold the rotator lock.
func (e *poolEntry) available(now time.Time) bool {
	if e.benchUntil.IsZero() {
		return true
	}
	if now.Before(e.benchUntil) {
		return false
	}
	e.benchUntil = time.Time{}
	e.consecutive = 0
	return true
}

// benchedNow reports bench state without mutating it (for Stats).
func (e *poolEntry) benchedNow(now time.Time) bool {
	return !e.benchUntil.IsZero() && now.Before(e.benchUntil)
}

// maxStickyKeys bounds the per-key assignment map. The sticky key can come from
// a client-supplied header, so the map needs a ceiling: without one a client
// could spray unique keys and grow the rotator without limit. Past the ceiling
// expired records are pruned first; if the map is still full, the oldest
// insertion is evicted and the key simply gets re-picked on its next request.
const maxStickyKeys = 4096

// recordAssign stores a key's assignment, pruning when the map is full. Callers
// hold the lock.
func (r *Rotator) recordAssign(key string, a stickyAssign, now time.Time) {
	if len(r.sticky) >= maxStickyKeys {
		for k, v := range r.sticky {
			if !v.expires.IsZero() && !now.Before(v.expires) {
				delete(r.sticky, k)
			}
		}
	}
	if len(r.sticky) >= maxStickyKeys {
		// Still full: evict one arbitrary live record. Losing a pin is a
		// re-pick, not a correctness problem.
		for k := range r.sticky {
			delete(r.sticky, k)
			break
		}
	}
	r.sticky[key] = a
}

// stickyAssign is one key's last assigned upstream. In RotationSticky mode the
// record is a pin and expires at the TTL; other modes record the most recent
// hand-out so Current can still answer "where is this key right now".
type stickyAssign struct {
	idx     int
	gen     uint64
	expires time.Time // zero = no expiry (non-sticky mode)
}

// Rotator hands out upstreams and records their outcomes. It is safe for
// concurrent use.
type Rotator struct {
	mu         sync.Mutex
	entries    []*poolEntry
	index      map[string]int
	mode       RotationMode
	ttl        time.Duration
	cooldown   time.Duration
	staleAfter int
	now        func() time.Time
	rnd        *rand.Rand
	cursor     int
	sticky     map[string]stickyAssign
}

// NewRotator validates the pool and returns a rotator. An empty pool is an
// error: a rotator that can never answer is a configuration bug, not a runtime
// condition.
func NewRotator(list []Upstream, opts RotatorOptions) (*Rotator, error) {
	if len(list) == 0 {
		return nil, errors.New("egress: rotator needs at least one upstream")
	}
	r := &Rotator{
		mode:       opts.Policy.Mode,
		ttl:        opts.Policy.StickyTTL,
		cooldown:   opts.Policy.Cooldown,
		staleAfter: opts.Policy.StaleAfter,
		now:        opts.Now,
		rnd:        opts.Rand,
		index:      make(map[string]int, len(list)),
		sticky:     make(map[string]stickyAssign, 8),
	}
	if r.mode == "" {
		r.mode = RotationSticky
	}
	switch r.mode {
	case RotationSticky, RotationRoundRobin, RotationRandom, RotationLeastFails:
	default:
		return nil, fmt.Errorf("egress: unknown rotation mode %q", r.mode)
	}
	if r.ttl <= 0 {
		r.ttl = defaultStickyTTL
	}
	if r.cooldown <= 0 {
		r.cooldown = defaultCooldown
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.rnd == nil {
		r.rnd = rand.New(rand.NewSource(time.Now().UnixNano()))
	}
	for i, u := range list {
		kind := u.effectiveKind()
		switch kind {
		case UpstreamDirect:
		case UpstreamHTTP, UpstreamHTTPS, UpstreamSOCKS5, UpstreamSOCKS5H:
			if _, _, err := net.SplitHostPort(u.Addr); err != nil {
				return nil, fmt.Errorf("egress: upstream %d has bad address %q", i, u.Addr)
			}
		default:
			return nil, fmt.Errorf("egress: upstream %d has unknown kind %q", i, u.Kind)
		}
		u.Kind = kind
		if strings.TrimSpace(u.Label) == "" {
			u.Label = u.redacted()
		}
		e := &poolEntry{u: u}
		r.entries = append(r.entries, e)
		if _, ok := r.index[u.dedupeKey()]; !ok {
			r.index[u.dedupeKey()] = i
		}
	}
	return r, nil
}

// Len reports the pool size.
func (r *Rotator) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// pinned returns the pool position recorded for key when that record is still
// live: present, in range, unexpired, and pointing at a member that is not
// benched. Callers hold the lock.
//
// Acquire and Current both resolve the pin through this one predicate. That is
// deliberate and load-bearing: if the two ever read the record differently they
// disagree about where the next connection goes, and a status endpoint that
// reports a different exit than the datapath uses is worse than no status at
// all. Keep every liveness rule inside this function.
//
// It uses benchedNow rather than available so it never mutates: Current must be
// side-effect free, and an expired bench is still "not benched" here, which is
// the same verdict available would give.
func (r *Rotator) pinned(key string, now time.Time) (int, bool) {
	if key == "" {
		return -1, false
	}
	a, ok := r.sticky[key]
	if !ok || a.idx < 0 || a.idx >= len(r.entries) {
		return -1, false
	}
	if !a.expires.IsZero() && !now.Before(a.expires) {
		return -1, false
	}
	if r.entries[a.idx].benchedNow(now) {
		return -1, false
	}
	return a.idx, true
}

// Acquire returns the upstream that key should use. A nil (or empty) key means
// no stickiness: the mode decides every time. When every member is benched the
// result is (nil, nil), which tells the caller to refuse the connection rather
// than invent an exit.
//
// A live record for key is authoritative in EVERY mode, not just sticky: Rotate
// writes the pin, so honouring it only in sticky mode made Rotate a no-op on the
// datapath while Current still reported the rotated member. What the mode
// controls is only what happens once there is no live pin — sticky additionally
// expires the record at the TTL, the other modes keep it until it is superseded.
func (r *Rotator) Acquire(key string) (*Upstream, error) {
	if r == nil {
		return nil, errors.New("egress: nil rotator")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	prevGen := uint64(0)
	if a, ok := r.sticky[key]; ok && key != "" {
		prevGen = a.gen
	}
	if idx, ok := r.pinned(key, now); ok {
		e := r.entries[idx]
		// Clear a lapsed bench on the way through; pinned already established
		// that this member is not benched.
		e.available(now)
		e.assignments++
		e.lastUsed = now
		u := e.u
		return &u, nil
	}
	if key != "" {
		// Stale record: expired, benched, or out of range. Drop it before
		// re-picking, otherwise a later Acquire could resurrect a pin the
		// datapath has already abandoned.
		delete(r.sticky, key)
	}
	idx := r.pick(now, -1)
	if idx < 0 {
		return nil, nil
	}
	e := r.entries[idx]
	e.assignments++
	e.lastUsed = now
	if key != "" {
		// Sticky pins with a TTL; every other mode records the last hand-out
		// (no expiry) so the record survives until Rotate supersedes it or the
		// member becomes unusable — which is what makes Rotate observable on the
		// very next Acquire in every mode.
		a := stickyAssign{idx: idx, gen: prevGen}
		if r.mode == RotationSticky {
			a.expires = now.Add(r.ttl)
		}
		r.recordAssign(key, a, now)
	}
	u := e.u
	return &u, nil
}

// Rotate forces a new exit for key regardless of the remaining sticky TTL and
// bumps that key's generation so any assignment held elsewhere goes stale.
// With a single-member pool it returns that member (a retry on the same hop is
// still better than dropping the connection).
//
// The member to move away from is taken from the raw record, not from pinned:
// even a record that has expired or gone benched is the exit the caller believes
// it is on, and rotating away from it is the whole point of the call.
func (r *Rotator) Rotate(key string) (*Upstream, error) {
	if r == nil {
		return nil, errors.New("egress: nil rotator")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	cur, gen := -1, uint64(0)
	if key != "" {
		if a, ok := r.sticky[key]; ok {
			cur, gen = a.idx, a.gen
		}
	}
	idx := r.pick(now, cur)
	if idx < 0 {
		idx = r.pick(now, -1)
	}
	if idx < 0 {
		delete(r.sticky, key)
		return nil, nil
	}
	e := r.entries[idx]
	e.assignments++
	e.lastUsed = now
	if key != "" {
		a := stickyAssign{idx: idx, gen: gen + 1}
		if r.mode == RotationSticky {
			a.expires = now.Add(r.ttl)
		}
		r.recordAssign(key, a, now)
	}
	u := e.u
	return &u, nil
}

// Current reports the upstream currently pinned to key without side effects: no
// assignment, no round-robin advance, no counter or last-used update. It is the
// read-only peek for a status endpoint, which is why it does not fall back to a
// fresh pick — ok=false simply means "no live assignment for this key".
//
// It resolves the record through the same pinned predicate Acquire uses, so the
// two can never disagree: whatever Current reports is what the next Acquire will
// actually do. An expired assignment is not live, and a benched member is not
// live either.
func (r *Rotator) Current(key string) (Upstream, bool) {
	if r == nil || key == "" {
		return Upstream{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	idx, ok := r.pinned(key, r.now())
	if !ok {
		return Upstream{}, false
	}
	return r.entries[idx].u, true
}

// Report records the outcome of a dial through u for key.
func (r *Rotator) Report(key string, u Upstream, ok bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := r.lookup(u)
	if idx < 0 {
		return
	}
	now := r.now()
	e := r.entries[idx]
	e.lastUsed = now
	if ok {
		e.successes++
		e.consecutive = 0
		e.benchUntil = time.Time{}
		return
	}
	e.failures++
	e.consecutive++
	if r.staleAfter > 0 && e.consecutive >= r.staleAfter {
		e.benchUntil = now.Add(r.cooldown)
	}
	// A failing pin must not keep sending the same key at the same hop.
	if key != "" {
		if a, ok := r.sticky[key]; ok && a.idx == idx {
			delete(r.sticky, key)
		}
	}
}

// Stats snapshots the pool in configuration order.
func (r *Rotator) Stats() []UpstreamStat {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := make([]UpstreamStat, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, UpstreamStat{
			Label:            e.u.Label,
			Kind:             e.u.effectiveKind(),
			Addr:             e.u.Addr,
			Assignments:      e.assignments,
			Successes:        e.successes,
			Failures:         e.failures,
			ConsecutiveFails: e.consecutive,
			Benched:          e.benchedNow(now),
			LastUsed:         e.lastUsed,
		})
	}
	return out
}

// lookup finds the pool position of u by full credential identity, then by
// label, then by kind+address. Callers hold the lock.
func (r *Rotator) lookup(u Upstream) int {
	if i, ok := r.index[u.dedupeKey()]; ok {
		return i
	}
	kind := u.effectiveKind()
	for i, e := range r.entries {
		if e.u.dedupeKey() == u.dedupeKey() {
			return i
		}
	}
	if label := strings.TrimSpace(u.Label); label != "" {
		for i, e := range r.entries {
			if e.u.Label == label {
				return i
			}
		}
	}
	for i, e := range r.entries {
		if e.u.effectiveKind() == kind && e.u.Addr == u.Addr {
			return i
		}
	}
	return -1
}

// pick chooses a healthy upstream, skipping exclude. It returns -1 when the
// pool has nothing usable. Callers hold the lock.
//
// RotationLeastFails ranks by CURRENT health (consecutive failures), not by
// lifetime failures: a member that failed twice an hour ago and has been clean
// since must not be starved forever. Ties go to the member that has gone longest
// unused, which is what makes a cooled-down upstream actually recover traffic.
func (r *Rotator) pick(now time.Time, exclude int) int {
	n := len(r.entries)
	switch r.mode {
	case RotationRandom:
		cand := make([]int, 0, n)
		for i := 0; i < n; i++ {
			if i == exclude || !r.entries[i].available(now) {
				continue
			}
			cand = append(cand, i)
		}
		if len(cand) == 0 {
			return -1
		}
		return cand[r.rnd.Intn(len(cand))]
	case RotationLeastFails:
		best := -1
		for i := 0; i < n; i++ {
			if i == exclude || !r.entries[i].available(now) {
				continue
			}
			if best < 0 {
				best = i
				continue
			}
			cur, cand := r.entries[i], r.entries[best]
			switch {
			case cand.consecutive != cur.consecutive:
				if cur.consecutive < cand.consecutive {
					best = i
				}
			case !cand.lastUsed.Equal(cur.lastUsed):
				if cur.lastUsed.Before(cand.lastUsed) {
					best = i
				}
			case cur.failures < cand.failures:
				best = i
			}
		}
		return best
	default: // sticky and round-robin share the ordered walk
		for k := 0; k < n; k++ {
			i := (r.cursor + k) % n
			if i == exclude || !r.entries[i].available(now) {
				continue
			}
			r.cursor = (i + 1) % n
			return i
		}
		return -1
	}
}

// handshakeDeadline derives the deadline for an upstream handshake from the
// dialer's timeout and, when it is sooner, the context deadline.
func handshakeDeadline(ctx context.Context, d *net.Dialer) (time.Time, bool) {
	var dl time.Time
	if d != nil && d.Timeout > 0 {
		dl = time.Now().Add(d.Timeout)
	}
	if ctx != nil {
		if cdl, ok := ctx.Deadline(); ok && (dl.IsZero() || cdl.Before(dl)) {
			dl = cdl
		}
	}
	return dl, !dl.IsZero()
}

// tunnelConn is a conn whose read side may already hold tunnel bytes buffered
// behind a CONNECT response header block.
type tunnelConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *tunnelConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// CloseWrite forwards a half-close to the transport so the peer sees EOF rather
// than a reset; it falls back to a full close when the transport cannot
// half-close.
func (c *tunnelConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

// DialThrough opens a connection to targetAddr (host:port) through u. A direct
// upstream is the dialer itself; http/https perform a CONNECT handshake with
// Proxy-Authorization basic when credentials are configured; socks5/socks5h
// perform the RFC 1928 handshake with RFC 1929 auth when credentials are set.
//
// socks5h hands the name to the proxy (remote resolution) as the protocol
// allows; the Proxy layer never relies on that, it resolves and checks locally
// and passes an IP literal.
func DialThrough(ctx context.Context, d *net.Dialer, u Upstream, targetAddr string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil {
		d = &net.Dialer{}
	}
	if strings.TrimSpace(targetAddr) == "" {
		return nil, errors.New("egress: empty dial target")
	}
	switch kind := u.effectiveKind(); kind {
	case UpstreamDirect:
		return d.DialContext(ctx, "tcp", targetAddr)
	case UpstreamHTTP, UpstreamHTTPS:
		return dialHTTPUpstream(ctx, d, u, kind, targetAddr)
	case UpstreamSOCKS5, UpstreamSOCKS5H:
		return dialSOCKSUpstream(ctx, d, u, targetAddr, kind == UpstreamSOCKS5H)
	default:
		return nil, fmt.Errorf("egress: unsupported upstream kind %q", u.Kind)
	}
}

// dialHTTPUpstream dials the proxy, optionally wraps it in TLS, then sends
// CONNECT and verifies a 2xx answer.
func dialHTTPUpstream(ctx context.Context, d *net.Dialer, u Upstream, kind UpstreamKind, targetAddr string) (net.Conn, error) {
	if u.Addr == "" {
		return nil, errors.New("egress: http upstream has no address")
	}
	c, err := d.DialContext(ctx, "tcp", u.Addr)
	if err != nil {
		return nil, fmt.Errorf("egress: dial upstream %s: %w", u.safeAddr(), err)
	}
	dl, hasDL := handshakeDeadline(ctx, d)
	if hasDL {
		_ = c.SetDeadline(dl)
	}
	conn := net.Conn(c)
	if kind == UpstreamHTTPS {
		serverName := u.Addr
		if host, _, err := net.SplitHostPort(u.Addr); err == nil {
			serverName = host
		}
		tc := tls.Client(c, &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("egress: tls handshake with upstream %s: %w", u.safeAddr(), err)
		}
		conn = tc
	}
	tunneled, err := httpConnectHandshake(conn, targetAddr, u)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if hasDL {
		_ = tunneled.SetDeadline(time.Time{})
	}
	return tunneled, nil
}

// httpConnectHandshake writes the CONNECT request and parses the response. Any
// non-2xx answer is an error; the proxy's status text is included, headers and
// bodies are not, because they can carry proxy-side diagnostics the caller does
// not need and the tunnel cannot use.
func httpConnectHandshake(c net.Conn, targetAddr string, u Upstream) (net.Conn, error) {
	var b strings.Builder
	b.WriteString("CONNECT " + targetAddr + " HTTP/1.1\r\n")
	b.WriteString("Host: " + targetAddr + "\r\n")
	b.WriteString("User-Agent: xt-nichrome\r\n")
	if u.User != "" {
		cred := base64.StdEncoding.EncodeToString([]byte(u.User + ":" + u.Pass))
		b.WriteString("Proxy-Authorization: Basic " + cred + "\r\n")
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(c, b.String()); err != nil {
		return nil, fmt.Errorf("egress: upstream %s: write CONNECT: %w", u.safeAddr(), err)
	}
	br := bufio.NewReader(c)
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: targetAddr}, Host: targetAddr}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("egress: upstream %s: read CONNECT response: %w", u.safeAddr(), err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("egress: upstream %s refused CONNECT to %s: %s", u.safeAddr(), targetAddr, resp.Status)
	}
	return &tunnelConn{Conn: c, r: br}, nil
}

// socksReplyText names the RFC 1928 reply codes.
var socksReplyText = map[byte]string{
	0x01: "general SOCKS server failure",
	0x02: "connection not allowed by ruleset",
	0x03: "network unreachable",
	0x04: "host unreachable",
	0x05: "connection refused",
	0x06: "TTL expired",
	0x07: "command not supported",
	0x08: "address type not supported",
}

const (
	socksVersion  = 0x05
	socksNoAuth   = 0x00
	socksUserPass = 0x02
	socksNoAccept = 0xFF
	socksCmdConn  = 0x01
	socksAtypIPv4 = 0x01
	socksAtypName = 0x03
	socksAtypIPv6 = 0x04
)

// dialSOCKSUpstream performs the RFC 1928 handshake. remoteResolve hands the
// name to the proxy (socks5h); otherwise the name is resolved locally, so the
// proxy never chooses the address.
func dialSOCKSUpstream(ctx context.Context, d *net.Dialer, u Upstream, targetAddr string, remoteResolve bool) (net.Conn, error) {
	if u.Addr == "" {
		return nil, errors.New("egress: socks5 upstream has no address")
	}
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, fmt.Errorf("egress: bad socks5 target %q: %w", targetAddr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("egress: bad socks5 target port %q", portStr)
	}
	c, err := d.DialContext(ctx, "tcp", u.Addr)
	if err != nil {
		return nil, fmt.Errorf("egress: dial upstream %s: %w", u.safeAddr(), err)
	}
	dl, hasDL := handshakeDeadline(ctx, d)
	if hasDL {
		_ = c.SetDeadline(dl)
	}
	fail := func(err error) (net.Conn, error) {
		_ = c.Close()
		return nil, err
	}

	// Greeting: offer no-auth always, and username/password when configured.
	methods := []byte{socksNoAuth}
	if u.User != "" {
		methods = []byte{socksNoAuth, socksUserPass}
	}
	greet := append([]byte{socksVersion, byte(len(methods))}, methods...)
	if _, err := c.Write(greet); err != nil {
		return fail(fmt.Errorf("egress: socks5 %s: write greeting: %w", u.safeAddr(), err))
	}
	hdr, err := socksReadFull(c, 2)
	if err != nil {
		return fail(fmt.Errorf("egress: socks5 %s: %w", u.safeAddr(), err))
	}
	if hdr[0] != socksVersion {
		return fail(fmt.Errorf("egress: socks5 %s: unexpected version %d", u.safeAddr(), hdr[0]))
	}
	switch hdr[1] {
	case socksNoAuth:
	case socksUserPass:
		if u.User == "" {
			return fail(fmt.Errorf("egress: socks5 %s requires credentials", u.safeAddr()))
		}
		if err := socksAuth(c, u); err != nil {
			return fail(fmt.Errorf("egress: socks5 %s: %w", u.safeAddr(), err))
		}
	case socksNoAccept:
		return fail(fmt.Errorf("egress: socks5 %s: no acceptable authentication method", u.safeAddr()))
	default:
		return fail(fmt.Errorf("egress: socks5 %s: unsupported method %d", u.safeAddr(), hdr[1]))
	}

	addr, err := socksEncodeTarget(ctx, d, host, remoteResolve)
	if err != nil {
		return fail(err)
	}
	req := append([]byte{socksVersion, socksCmdConn, 0x00}, addr...)
	req = append(req, byte(port>>8), byte(port))
	if _, err := c.Write(req); err != nil {
		return fail(fmt.Errorf("egress: socks5 %s: write request: %w", u.safeAddr(), err))
	}
	rep, err := socksReadFull(c, 4)
	if err != nil {
		return fail(fmt.Errorf("egress: socks5 %s: %w", u.safeAddr(), err))
	}
	if rep[0] != socksVersion {
		return fail(fmt.Errorf("egress: socks5 %s: unexpected reply version %d", u.safeAddr(), rep[0]))
	}
	if rep[1] != 0x00 {
		reason := socksReplyText[rep[1]]
		if reason == "" {
			reason = fmt.Sprintf("reply code %d", rep[1])
		}
		return fail(fmt.Errorf("egress: socks5 %s refused CONNECT to %s: %s", u.safeAddr(), targetAddr, reason))
	}
	// Consume the bound address so tunnel bytes start at a clean boundary.
	if err := socksDiscardAddr(c, rep[3]); err != nil {
		return fail(fmt.Errorf("egress: socks5 %s: %w", u.safeAddr(), err))
	}
	if hasDL {
		_ = c.SetDeadline(time.Time{})
	}
	return c, nil
}

// socksAuth performs RFC 1929 username/password authentication.
func socksAuth(c net.Conn, u Upstream) error {
	if len(u.User) > 255 || len(u.Pass) > 255 {
		return errors.New("credentials exceed 255 bytes")
	}
	msg := []byte{0x01, byte(len(u.User))}
	msg = append(msg, u.User...)
	msg = append(msg, byte(len(u.Pass)))
	msg = append(msg, u.Pass...)
	if _, err := c.Write(msg); err != nil {
		return fmt.Errorf("write auth: %w", err)
	}
	rep, err := socksReadFull(c, 2)
	if err != nil {
		return err
	}
	if rep[1] != 0x00 {
		return errors.New("authentication rejected")
	}
	return nil
}

// socksEncodeTarget renders ATYP+address for the CONNECT request.
func socksEncodeTarget(ctx context.Context, d *net.Dialer, host string, remoteResolve bool) ([]byte, error) {
	if ip := net.ParseIP(host); ip != nil {
		return socksAddrBytes(policy.NormalizeIP(ip)), nil
	}
	if remoteResolve {
		if len(host) > 255 {
			return nil, fmt.Errorf("egress: socks5h name %q exceeds 255 bytes", host)
		}
		out := []byte{socksAtypName, byte(len(host))}
		return append(out, host...), nil
	}
	ip, err := resolveLocal(ctx, d, host)
	if err != nil {
		return nil, err
	}
	return socksAddrBytes(ip), nil
}

// socksAddrBytes renders one address with its ATYP byte.
func socksAddrBytes(ip net.IP) []byte {
	if v4 := ip.To4(); v4 != nil {
		return append([]byte{socksAtypIPv4}, v4...)
	}
	if v6 := ip.To16(); v6 != nil {
		return append([]byte{socksAtypIPv6}, v6...)
	}
	return append([]byte{socksAtypIPv4}, 0, 0, 0, 0)
}

// resolveLocal resolves a name for the local-resolution socks5 mode, honouring
// the dialer's resolver when one is injected.
func resolveLocal(ctx context.Context, d *net.Dialer, host string) (net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return policy.NormalizeIP(ip), nil
	}
	res := d.Resolver
	if res == nil {
		res = net.DefaultResolver
	}
	addrs, err := res.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("egress: resolve %q for socks5: %w", host, err)
	}
	for _, a := range addrs {
		if norm := policy.NormalizeIP(a.IP); norm != nil {
			return norm, nil
		}
	}
	return nil, fmt.Errorf("egress: resolve %q for socks5: no address", host)
}

// socksReadFull reads exactly n handshake bytes.
func socksReadFull(c net.Conn, n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	return b, nil
}

// socksDiscardAddr consumes the bound address of a reply.
func socksDiscardAddr(c net.Conn, atyp byte) error {
	switch atyp {
	case socksAtypIPv4:
		_, err := socksReadFull(c, net.IPv4len+2)
		return err
	case socksAtypIPv6:
		_, err := socksReadFull(c, net.IPv6len+2)
		return err
	case socksAtypName:
		l, err := socksReadFull(c, 1)
		if err != nil {
			return err
		}
		_, err = socksReadFull(c, int(l[0])+2)
		return err
	default:
		return fmt.Errorf("handshake: unknown address type %d", atyp)
	}
}
