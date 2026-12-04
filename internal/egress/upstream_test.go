package egress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- parse -----------------------------------------------------------------

func TestParseUpstreamSchemes(t *testing.T) {
	cases := []struct {
		spec     string
		wantKind UpstreamKind
		wantAddr string
		wantUser string
		wantPass string
	}{
		{"http://proxy.example:3128", UpstreamHTTP, "proxy.example:3128", "", ""},
		{"https://secure.example:8443", UpstreamHTTPS, "secure.example:8443", "", ""},
		{"socks5://socks.example:1080", UpstreamSOCKS5, "socks.example:1080", "", ""},
		{"socks5h://socks.example:1080", UpstreamSOCKS5H, "socks.example:1080", "", ""},
		{"direct", UpstreamDirect, "", "", ""},
		{"HTTP://Upper.Example:8080", UpstreamHTTP, "upper.example:8080", "", ""},
		{"socks5h://u:p%40ss@h.example:1080", UpstreamSOCKS5H, "h.example:1080", "u", "p@ss"},
		{"http://user:pw@proxy.example:8080", UpstreamHTTP, "proxy.example:8080", "user", "pw"},
		{"http://user@proxy.example:8080", UpstreamHTTP, "proxy.example:8080", "user", ""},
		// Bare host:port defaults to http.
		{"proxy.example:8080", UpstreamHTTP, "proxy.example:8080", "", ""},
		{"127.0.0.1:9", UpstreamHTTP, "127.0.0.1:9", "", ""},
		// Scheme without a port takes the scheme default.
		{"socks5://socks.example", UpstreamSOCKS5, "socks.example:1080", "", ""},
		{"http://proxy.example", UpstreamHTTP, "proxy.example:8080", "", ""},
		// IPv6 literal keeps its brackets in Addr.
		{"http://[::1]:3128", UpstreamHTTP, "[::1]:3128", "", ""},
	}
	for _, c := range cases {
		got, err := ParseUpstream(c.spec)
		if err != nil {
			t.Fatalf("ParseUpstream(%q): %v", c.spec, err)
		}
		if got.Kind != c.wantKind {
			t.Errorf("ParseUpstream(%q).Kind = %q, want %q", c.spec, got.Kind, c.wantKind)
		}
		if got.Addr != c.wantAddr {
			t.Errorf("ParseUpstream(%q).Addr = %q, want %q", c.spec, got.Addr, c.wantAddr)
		}
		if got.User != c.wantUser || got.Pass != c.wantPass {
			t.Errorf("ParseUpstream(%q) creds = %q/%q, want %q/%q", c.spec, got.User, got.Pass, c.wantUser, c.wantPass)
		}
	}
}

func TestParseUpstreamBadInput(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"ftp://proxy.example:21",
		"http://",
		"http://proxy.example:0",
		"http://proxy.example:99999",
		"http://proxy.example:3128/path",
		"http://proxy.example:3128?x=1",
		"direct://proxy.example:8080",
		"http://user:pw@:3128",
	}
	for _, spec := range bad {
		if _, err := ParseUpstream(spec); err == nil {
			t.Errorf("ParseUpstream(%q) = nil error, want error", spec)
		}
	}
}

// A rejected spec must not echo the password back through the error string.
func TestParseUpstreamErrorRedactsPassword(t *testing.T) {
	_, err := ParseUpstream("ftp://user:sup3rsecret@proxy.example:21")
	if err == nil {
		t.Fatal("want an error for an unsupported scheme")
	}
	if strings.Contains(err.Error(), "sup3rsecret") {
		t.Fatalf("error leaks password: %v", err)
	}
	_, err = ParseUpstream("http://user:sup3rsecret@proxy.example:3128/path")
	if err == nil {
		t.Fatal("want an error for a path")
	}
	if strings.Contains(err.Error(), "sup3rsecret") {
		t.Fatalf("error leaks password: %v", err)
	}
}

func TestParseUpstreamListDedupesAndPreservesOrder(t *testing.T) {
	got, err := ParseUpstreamList([]string{
		"http://a.example:3128",
		"socks5://b.example:1080",
		"http://a.example:3128",        // exact duplicate
		"HTTP://A.EXAMPLE:3128",        // same hop, different case in the spec
		"socks5://u:pw@b.example:1080", // same hop, different principal: kept
	})
	if err != nil {
		t.Fatalf("ParseUpstreamList: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d upstreams, want 3: %+v", len(got), got)
	}
	if got[0].Addr != "a.example:3128" || got[1].Addr != "b.example:1080" || got[2].User != "u" {
		t.Fatalf("order/content not preserved: %+v", got)
	}
}

func TestParseUpstreamListPropagatesError(t *testing.T) {
	if _, err := ParseUpstreamList([]string{"http://ok.example:3128", "ftp://bad.example:21"}); err == nil {
		t.Fatal("want an error from the bad element")
	}
}

func TestUpstreamStringAndURLNeverLeakPassword(t *testing.T) {
	u, err := ParseUpstream("socks5h://alice:hunter2@proxy.example:1080")
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	if s := u.String(); strings.Contains(s, "hunter2") {
		t.Fatalf("String() leaks password: %q", s)
	} else if !strings.Contains(s, "alice") || !strings.Contains(s, "proxy.example:1080") {
		t.Fatalf("String() dropped useful context: %q", s)
	}
	parsed := u.URL()
	if parsed.Scheme != string(UpstreamSOCKS5H) || parsed.Host != "proxy.example:1080" {
		t.Fatalf("URL() = %+v", parsed)
	}
	pass, _ := parsed.User.Password()
	if parsed.User.Username() != "alice" || pass != "hunter2" {
		t.Fatalf("URL() must carry credentials for callers that need them: %+v", parsed.User)
	}
	// A labelled upstream reports the label plus the redacted hop.
	u.Label = "pool-eu-1"
	if s := u.String(); strings.Contains(s, "hunter2") || !strings.Contains(s, "pool-eu-1") {
		t.Fatalf("String() with label = %q", s)
	}
}

// --- rotator ---------------------------------------------------------------

// fakeClock is a hand-driven clock so TTL and cooldown tests are deterministic.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func rotatorPool(t *testing.T, n int) []Upstream {
	t.Helper()
	specs := make([]string, 0, n)
	for i := 0; i < n; i++ {
		specs = append(specs, fmt.Sprintf("http://up%d.example:3128", i))
	}
	list, err := ParseUpstreamList(specs)
	if err != nil {
		t.Fatalf("ParseUpstreamList: %v", err)
	}
	return list
}

func TestNewRotatorEmptyPoolIsAnError(t *testing.T) {
	if _, err := NewRotator(nil, RotatorOptions{}); err == nil {
		t.Fatal("want an error for an empty pool")
	}
	if _, err := NewRotator([]Upstream{}, RotatorOptions{}); err == nil {
		t.Fatal("want an error for an empty pool")
	}
}

func TestRotatorStickyHoldsThenRotatesAfterTTL(t *testing.T) {
	clk := newFakeClock()
	list := rotatorPool(t, 3)
	r, err := NewRotator(list, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationSticky, StickyTTL: 10 * time.Minute},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	first, err := r.Acquire("session-a")
	if err != nil || first == nil {
		t.Fatalf("Acquire: %v / %v", first, err)
	}
	for i := 0; i < 5; i++ {
		clk.Advance(time.Minute)
		got, err := r.Acquire("session-a")
		if err != nil || got == nil {
			t.Fatalf("Acquire #%d: %v / %v", i, got, err)
		}
		if got.Addr != first.Addr {
			t.Fatalf("sticky assignment moved within TTL: %q -> %q", first.Addr, got.Addr)
		}
	}
	// A different key is not pinned to the same member by construction, but it
	// must at least be independently assignable.
	if _, err := r.Acquire("session-b"); err != nil {
		t.Fatalf("Acquire(session-b): %v", err)
	}
	// Past the TTL the key is re-picked (round-robin walk, so it advances).
	clk.Advance(6 * time.Minute)
	after, err := r.Acquire("session-a")
	if err != nil || after == nil {
		t.Fatalf("Acquire after TTL: %v / %v", after, err)
	}
	if after.Addr == first.Addr {
		t.Fatalf("assignment did not move after the %v TTL (still %q)", 10*time.Minute, after.Addr)
	}
}

func TestRotatorEmptyKeyTakesNoStickiness(t *testing.T) {
	clk := newFakeClock()
	r, err := NewRotator(rotatorPool(t, 2), RotatorOptions{
		Policy: RotationPolicy{Mode: RotationSticky},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	a, _ := r.Acquire("")
	b, _ := r.Acquire("")
	if a == nil || b == nil {
		t.Fatal("Acquire returned nil with a healthy pool")
	}
	if a.Addr == b.Addr {
		t.Fatalf("empty key was pinned: both acquires returned %q", a.Addr)
	}
	if _, ok := r.Current(""); ok {
		t.Fatal("Current(\"\") must report no assignment")
	}
}

func TestRotatorRoundRobinCycles(t *testing.T) {
	list := rotatorPool(t, 3)
	r, err := NewRotator(list, RotatorOptions{Policy: RotationPolicy{Mode: RotationRoundRobin}})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	seen := make([]string, 0, 7)
	for i := 0; i < 7; i++ {
		u, err := r.Acquire("")
		if err != nil || u == nil {
			t.Fatalf("Acquire #%d: %v / %v", i, u, err)
		}
		seen = append(seen, u.Addr)
	}
	want := []string{list[0].Addr, list[1].Addr, list[2].Addr, list[0].Addr, list[1].Addr, list[2].Addr, list[0].Addr}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("round-robin order = %v, want %v", seen, want)
		}
	}
}

func TestRotatorRandomCoversEveryMember(t *testing.T) {
	list := rotatorPool(t, 3)
	r, err := NewRotator(list, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationRandom},
		Rand:   rand.New(rand.NewSource(1)), // deterministic seed
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	seen := map[string]int{}
	for i := 0; i < 200; i++ {
		u, err := r.Acquire("k" + strconv.Itoa(i))
		if err != nil || u == nil {
			t.Fatalf("Acquire #%d: %v / %v", i, u, err)
		}
		seen[u.Addr]++
	}
	for _, want := range list {
		if seen[want.Addr] == 0 {
			t.Fatalf("random rotation never picked %q: %v", want.Addr, seen)
		}
	}
}

// benchAndCooldown drives one upstream to the bench and then past its cooldown.
func TestRotatorBenchesAfterStaleAfterAndRecoversAfterCooldown(t *testing.T) {
	clk := newFakeClock()
	list := rotatorPool(t, 2)
	r, err := NewRotator(list, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationLeastFails, StaleAfter: 2, Cooldown: 30 * time.Second},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	r.Report("k", list[0], false)
	r.Report("k", list[0], false)
	stats := r.Stats()
	if !stats[0].Benched {
		t.Fatalf("upstream 0 not benched after 2 consecutive failures: %+v", stats[0])
	}
	if stats[0].Failures != 2 || stats[0].ConsecutiveFails != 2 {
		t.Fatalf("failure counters = %d/%d, want 2/2", stats[0].Failures, stats[0].ConsecutiveFails)
	}

	// least-fails must skip the benched member.
	for i := 0; i < 5; i++ {
		u, err := r.Acquire("")
		if err != nil || u == nil {
			t.Fatalf("Acquire while benched: %v / %v", u, err)
		}
		if u.Addr == list[0].Addr {
			t.Fatal("Acquire handed out a benched upstream")
		}
	}

	// Cooldown expiry restores it and clears the failure streak.
	clk.Advance(31 * time.Second)
	if got := r.Stats(); got[0].Benched {
		t.Fatalf("upstream 0 still benched after cooldown: %+v", got[0])
	}
	selectable := map[string]bool{}
	for i := 0; i < 20; i++ {
		u, err := r.Acquire("")
		if err != nil || u == nil {
			t.Fatalf("Acquire after cooldown: %v / %v", u, err)
		}
		selectable[u.Addr] = true
	}
	if !selectable[list[0].Addr] {
		t.Fatal("recovered upstream never selected again")
	}
}

func TestRotatorAllBenchedReturnsNilNil(t *testing.T) {
	clk := newFakeClock()
	list := rotatorPool(t, 2)
	r, err := NewRotator(list, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationRoundRobin, StaleAfter: 1, Cooldown: time.Minute},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	for _, u := range list {
		r.Report("k", u, false)
	}
	got, err := r.Acquire("k")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if got != nil {
		t.Fatalf("Acquire on an entirely benched pool = %+v, want nil", got)
	}
	if n := r.Len(); n != 2 {
		t.Fatalf("Len() = %d, want 2", n)
	}
}

func TestRotatorRotateForcesNewExitAndBumpsGeneration(t *testing.T) {
	clk := newFakeClock()
	r, err := NewRotator(rotatorPool(t, 3), RotatorOptions{
		Policy: RotationPolicy{Mode: RotationSticky, StickyTTL: time.Hour},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	first, err := r.Acquire("s")
	if err != nil || first == nil {
		t.Fatalf("Acquire: %v / %v", first, err)
	}
	next, err := r.Rotate("s")
	if err != nil || next == nil {
		t.Fatalf("Rotate: %v / %v", next, err)
	}
	if next.Addr == first.Addr {
		t.Fatalf("Rotate returned the same exit %q", next.Addr)
	}
	// The rotated assignment is what a later Acquire must honour.
	again, err := r.Acquire("s")
	if err != nil || again == nil {
		t.Fatalf("Acquire after Rotate: %v / %v", again, err)
	}
	if again.Addr != next.Addr {
		t.Fatalf("Acquire after Rotate = %q, want the rotated %q", again.Addr, next.Addr)
	}
	// Single-member pool: Rotate has nothing else to offer and must not fail.
	single, err := NewRotator(rotatorPool(t, 1), RotatorOptions{})
	if err != nil {
		t.Fatalf("NewRotator single: %v", err)
	}
	only, err := single.Rotate("s")
	if err != nil || only == nil {
		t.Fatalf("Rotate on a single-member pool: %v / %v", only, err)
	}
}

func TestRotatorCurrentIsSideEffectFree(t *testing.T) {
	r, err := NewRotator(rotatorPool(t, 3), RotatorOptions{Policy: RotationPolicy{Mode: RotationRoundRobin}})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	if _, ok := r.Current("nobody"); ok {
		t.Fatal("Current on an unassigned key reported ok")
	}
	before := r.Stats()
	for i := 0; i < 3; i++ {
		if _, ok := r.Current("k"); ok {
			t.Fatalf("Current(k) reported ok before any Acquire (iteration %d)", i)
		}
	}
	if after := r.Stats(); !sameStats(before, after) {
		t.Fatalf("Current mutated stats: %+v -> %+v", before, after)
	}

	assigned, err := r.Acquire("k")
	if err != nil || assigned == nil {
		t.Fatalf("Acquire: %v / %v", assigned, err)
	}
	mid := r.Stats()
	got, ok := r.Current("k")
	if !ok {
		t.Fatal("Current(k) = false right after Acquire")
	}
	if got.Addr != assigned.Addr {
		t.Fatalf("Current(k) = %q, want %q", got.Addr, assigned.Addr)
	}
	if after := r.Stats(); !sameStats(mid, after) {
		t.Fatalf("Current mutated stats: %+v -> %+v", mid, after)
	}

	// Sticky mode with a TTL: Current must go false once the TTL lapses.
	clk := newFakeClock()
	rs, err := NewRotator(rotatorPool(t, 2), RotatorOptions{
		Policy: RotationPolicy{Mode: RotationSticky, StickyTTL: time.Minute},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator sticky: %v", err)
	}
	if _, err := rs.Acquire("k"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if _, ok := rs.Current("k"); !ok {
		t.Fatal("Current(k) = false within TTL")
	}
	clk.Advance(2 * time.Minute)
	if _, ok := rs.Current("k"); ok {
		t.Fatal("Current(k) = true after the TTL expired")
	}
}

// sameStats compares two snapshots field by field; LastUsed is included because
// Current must not touch it either.
func sameStats(a, b []UpstreamStat) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRotatorStatsReportsAssignments(t *testing.T) {
	r, err := NewRotator(rotatorPool(t, 2), RotatorOptions{Policy: RotationPolicy{Mode: RotationSticky}})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	if _, err := r.Acquire("a"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if _, err := r.Acquire("a"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	stats := r.Stats()
	var assignments int64
	for _, s := range stats {
		assignments += s.Assignments
	}
	if assignments != 2 {
		t.Fatalf("total assignments = %d, want 2 (sticky Acquire counts each hand-out)", assignments)
	}
	for _, s := range stats {
		if s.Label == "" || s.Kind != UpstreamHTTP || s.Addr == "" {
			t.Fatalf("stat lacks identity fields: %+v", s)
		}
	}
}

// --- DialThrough against fake upstreams ------------------------------------

// fakeHTTPProxy is an in-process CONNECT proxy that records the handshakes it
// saw and tunnels bytes to the requested target.
type fakeHTTPProxy struct {
	ln net.Listener

	mu     sync.Mutex
	conns  []string // "target|authorization" per CONNECT
	deny   bool     // refuse every CONNECT
	status int      // status to answer with when deny is set
}

func newFakeHTTPProxy(t *testing.T) *fakeHTTPProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeHTTPProxy{ln: ln}
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeHTTPProxy) addr() string { return f.ln.Addr().String() }

func (f *fakeHTTPProxy) upstream(t *testing.T) Upstream {
	t.Helper()
	u, err := ParseUpstream("http://" + f.addr())
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	u.Label = "fake-" + f.addr()
	return u
}

func (f *fakeHTTPProxy) handshakes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.conns...)
}

func (f *fakeHTTPProxy) setDeny(v bool, status int) {
	f.mu.Lock()
	f.deny, f.status = v, status
	f.mu.Unlock()
}

func (f *fakeHTTPProxy) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *fakeHTTPProxy) handle(c net.Conn) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	auth := req.Header.Get("Proxy-Authorization")
	f.mu.Lock()
	f.conns = append(f.conns, req.Host+"|"+auth)
	deny, status := f.deny, f.status
	f.mu.Unlock()
	if deny {
		if status == 0 {
			status = http.StatusForbidden
		}
		_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\n\r\n",
			status, http.StatusText(status))
		return
	}
	target, err := net.DialTimeout("tcp", req.Host, 5*time.Second)
	if err != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}
	defer func() { _ = target.Close() }()
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// br may hold tunnelled bytes already; copy from it, not from c.
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(target, br); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, target); done <- struct{}{} }()
	<-done
	<-done
}

// fakeSOCKS5 is an in-process RFC 1928 server supporting no-auth and
// username/password (RFC 1929). It records the target form it was handed
// ("ip" vs "name") so the socks5/socks5h distinction is assertable.
type fakeSOCKS5 struct {
	ln       net.Listener
	user     string
	pass     string
	mu       sync.Mutex
	requests []socksReq
}

type socksReq struct {
	target string
	atyp   byte
	user   string
	pass   string
}

func newFakeSOCKS5(t *testing.T, user, pass string) *fakeSOCKS5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeSOCKS5{ln: ln, user: user, pass: pass}
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeSOCKS5) addr() string { return f.ln.Addr().String() }

func (f *fakeSOCKS5) upstream(t *testing.T, kind UpstreamKind, user, pass string) Upstream {
	t.Helper()
	spec := string(kind) + "://" + f.addr()
	if user != "" {
		spec = string(kind) + "://" + user + ":" + pass + "@" + f.addr()
	}
	u, err := ParseUpstream(spec)
	if err != nil {
		t.Fatalf("ParseUpstream(%q): %v", spec, err)
	}
	return u
}

func (f *fakeSOCKS5) seen() []socksReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]socksReq(nil), f.requests...)
}

func (f *fakeSOCKS5) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *fakeSOCKS5) handle(c net.Conn) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)

	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	offersAuth := false
	for _, m := range methods {
		if m == socksUserPass {
			offersAuth = true
		}
	}
	if f.user != "" {
		if !offersAuth {
			_, _ = c.Write([]byte{socksVersion, socksNoAccept})
			return
		}
		if _, err := c.Write([]byte{socksVersion, socksUserPass}); err != nil {
			return
		}
		ah := make([]byte, 2)
		if _, err := io.ReadFull(br, ah); err != nil {
			return
		}
		user := make([]byte, int(ah[1]))
		if _, err := io.ReadFull(br, user); err != nil {
			return
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(br, pl); err != nil {
			return
		}
		pass := make([]byte, int(pl[0]))
		if _, err := io.ReadFull(br, pass); err != nil {
			return
		}
		if string(user) != f.user || string(pass) != f.pass {
			_, _ = c.Write([]byte{0x01, 0x01})
			return
		}
		if _, err := c.Write([]byte{0x01, 0x00}); err != nil {
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, socksReq{user: string(user), pass: string(pass)})
		f.mu.Unlock()
	} else if _, err := c.Write([]byte{socksVersion, socksNoAuth}); err != nil {
		return
	}

	rh := make([]byte, 4)
	if _, err := io.ReadFull(br, rh); err != nil {
		return
	}
	if rh[0] != socksVersion || rh[1] != socksCmdConn {
		_, _ = c.Write([]byte{socksVersion, 0x07, 0x00, socksAtypIPv4, 0, 0, 0, 0, 0, 0})
		return
	}
	var host string
	switch rh[3] {
	case socksAtypIPv4:
		b := make([]byte, 4)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case socksAtypIPv6:
		b := make([]byte, 16)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case socksAtypName:
		l := make([]byte, 1)
		if _, err := io.ReadFull(br, l); err != nil {
			return
		}
		b := make([]byte, int(l[0]))
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = string(b)
	default:
		_, _ = c.Write([]byte{socksVersion, 0x08, 0x00, socksAtypIPv4, 0, 0, 0, 0, 0, 0})
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(br, pb); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(pb))

	f.mu.Lock()
	f.requests = append(f.requests, socksReq{target: net.JoinHostPort(host, strconv.Itoa(port)), atyp: rh[3]})
	f.mu.Unlock()

	target, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{socksVersion, 0x05, 0x00, socksAtypIPv4, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = target.Close() }()
	if _, err := c.Write([]byte{socksVersion, 0x00, 0x00, socksAtypIPv4, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(target, br); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, target); done <- struct{}{} }()
	<-done
	<-done
}

// echoServer is a raw TCP echo endpoint, so a tunnel test measures bytes rather
// than HTTP semantics.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return ln.Addr().String()
}

// tunnelRoundTrip writes a payload through conn and asserts the exact bytes come
// back, proving the tunnel carries data end to end.
func tunnelRoundTrip(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatalf("write through tunnel: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read through tunnel: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("tunnel echoed %q, want %q", got, payload)
	}
	_ = conn.SetDeadline(time.Time{})
}

func TestDialThroughDirect(t *testing.T) {
	echo := echoServer(t)
	conn, err := DialThrough(context.Background(), &net.Dialer{Timeout: 5 * time.Second}, Upstream{Kind: UpstreamDirect}, echo)
	if err != nil {
		t.Fatalf("DialThrough(direct): %v", err)
	}
	defer func() { _ = conn.Close() }()
	tunnelRoundTrip(t, conn, "direct-hello")
}

func TestDialThroughHTTPConnect(t *testing.T) {
	echo := echoServer(t)
	proxySrv := newFakeHTTPProxy(t)
	u, err := ParseUpstream("http://alice:s3cret@" + proxySrv.addr())
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	conn, err := DialThrough(context.Background(), &net.Dialer{Timeout: 5 * time.Second}, u, echo)
	if err != nil {
		t.Fatalf("DialThrough(http): %v", err)
	}
	defer func() { _ = conn.Close() }()
	tunnelRoundTrip(t, conn, "connect-hello")

	hs := proxySrv.handshakes()
	if len(hs) != 1 {
		t.Fatalf("proxy saw %d CONNECTs, want 1: %v", len(hs), hs)
	}
	target, auth, _ := strings.Cut(hs[0], "|")
	if target != echo {
		t.Fatalf("CONNECT target = %q, want %q", target, echo)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
	if auth != want {
		t.Fatalf("Proxy-Authorization = %q, want %q", auth, want)
	}
}

func TestDialThroughHTTPNoCredentialsSendsNoAuthorization(t *testing.T) {
	echo := echoServer(t)
	proxySrv := newFakeHTTPProxy(t)
	conn, err := DialThrough(context.Background(), &net.Dialer{Timeout: 5 * time.Second}, proxySrv.upstream(t), echo)
	if err != nil {
		t.Fatalf("DialThrough: %v", err)
	}
	defer func() { _ = conn.Close() }()
	tunnelRoundTrip(t, conn, "nohdr")
	hs := proxySrv.handshakes()
	if len(hs) != 1 {
		t.Fatalf("CONNECT count = %d, want 1", len(hs))
	}
	if _, auth, _ := strings.Cut(hs[0], "|"); auth != "" {
		t.Fatalf("sent Proxy-Authorization without credentials: %q", auth)
	}
}

func TestDialThroughHTTPConnectRefused(t *testing.T) {
	echo := echoServer(t)
	proxySrv := newFakeHTTPProxy(t)
	proxySrv.setDeny(true, http.StatusProxyAuthRequired)
	_, err := DialThrough(context.Background(), &net.Dialer{Timeout: 5 * time.Second}, proxySrv.upstream(t), echo)
	if err == nil {
		t.Fatal("want an error when the upstream refuses CONNECT")
	}
	if !strings.Contains(err.Error(), "407") {
		t.Fatalf("error should name the upstream status: %v", err)
	}
	if strings.Contains(err.Error(), proxySrv.addr()) {
		// The address is fine to mention; the credential would not be.
		t.Logf("error names the upstream address (expected): %v", err)
	}
}

func TestDialThroughSOCKS5NoAuth(t *testing.T) {
	echo := echoServer(t)
	socks := newFakeSOCKS5(t, "", "")
	conn, err := DialThrough(context.Background(), &net.Dialer{Timeout: 5 * time.Second}, socks.upstream(t, UpstreamSOCKS5, "", ""), echo)
	if err != nil {
		t.Fatalf("DialThrough(socks5): %v", err)
	}
	defer func() { _ = conn.Close() }()
	tunnelRoundTrip(t, conn, "socks-hello")

	seen := socks.seen()
	if len(seen) == 0 {
		t.Fatal("socks server recorded no request")
	}
	last := seen[len(seen)-1]
	if last.target != echo {
		t.Fatalf("socks target = %q, want %q", last.target, echo)
	}
	// socks5 resolves locally, so the ATYP must be an address type, not a name.
	if last.atyp != socksAtypIPv4 {
		t.Fatalf("socks5 ATYP = %d, want an IP literal (%d)", last.atyp, socksAtypIPv4)
	}
}

func TestDialThroughSOCKS5UserPass(t *testing.T) {
	echo := echoServer(t)
	socks := newFakeSOCKS5(t, "bob", "pw123")
	conn, err := DialThrough(context.Background(), &net.Dialer{Timeout: 5 * time.Second},
		socks.upstream(t, UpstreamSOCKS5, "bob", "pw123"), echo)
	if err != nil {
		t.Fatalf("DialThrough(socks5+auth): %v", err)
	}
	defer func() { _ = conn.Close() }()
	tunnelRoundTrip(t, conn, "auth-hello")

	seen := socks.seen()
	authed := false
	for _, r := range seen {
		if r.user == "bob" && r.pass == "pw123" {
			authed = true
		}
	}
	if !authed {
		t.Fatalf("server never saw the RFC1929 credentials: %+v", seen)
	}
}

func TestDialThroughSOCKS5BadCredentials(t *testing.T) {
	echo := echoServer(t)
	socks := newFakeSOCKS5(t, "bob", "right")
	_, err := DialThrough(context.Background(), &net.Dialer{Timeout: 5 * time.Second},
		socks.upstream(t, UpstreamSOCKS5, "bob", "wrong"), echo)
	if err == nil {
		t.Fatal("want an error for rejected credentials")
	}
	if strings.Contains(err.Error(), "wrong") || strings.Contains(err.Error(), "right") {
		t.Fatalf("error leaks a credential: %v", err)
	}
}

func TestDialThroughSOCKS5HHandsTheNameToTheProxy(t *testing.T) {
	// The proxy resolves "localhost" itself; the test asserts the ATYP is a
	// domain name, which is the whole protocol difference between socks5 and
	// socks5h.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	socks := newFakeSOCKS5(t, "", "")
	conn, err := DialThrough(context.Background(), &net.Dialer{Timeout: 5 * time.Second},
		socks.upstream(t, UpstreamSOCKS5H, "", ""), net.JoinHostPort("localhost", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("DialThrough(socks5h): %v", err)
	}
	defer func() { _ = conn.Close() }()
	tunnelRoundTrip(t, conn, "socks5h-hello")

	seen := socks.seen()
	if len(seen) == 0 {
		t.Fatal("socks server recorded no request")
	}
	last := seen[len(seen)-1]
	if last.atyp != socksAtypName {
		t.Fatalf("socks5h ATYP = %d, want a domain name (%d)", last.atyp, socksAtypName)
	}
	if !strings.HasPrefix(last.target, "localhost:") {
		t.Fatalf("socks5h target = %q, want the name, not an IP", last.target)
	}
}

func TestDialThroughSOCKSErrorIsReported(t *testing.T) {
	// Point at a listener that closes immediately: the handshake must fail with
	// an error that names the upstream, not hang.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	u, err := ParseUpstream("socks5://" + ln.Addr().String())
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	if _, err := DialThrough(context.Background(), &net.Dialer{Timeout: 2 * time.Second}, u, "127.0.0.1:9"); err == nil {
		t.Fatal("want a handshake error")
	}
}

func TestDialThroughBadTarget(t *testing.T) {
	if _, err := DialThrough(context.Background(), &net.Dialer{Timeout: time.Second}, Upstream{Kind: UpstreamDirect}, ""); err == nil {
		t.Fatal("want an error for an empty target")
	}
	u, _ := ParseUpstream("socks5://127.0.0.1:1")
	if _, err := DialThrough(context.Background(), &net.Dialer{Timeout: time.Second}, u, "not-a-hostport"); err == nil {
		t.Fatal("want an error for a malformed socks target")
	}
}

// --- proxy integration -----------------------------------------------------

// countingHTTPProxy counts CONNECT handshakes; serving is delegated to
// fakeHTTPProxy so there is one implementation of the tunnel.
func TestProxyRoutesThroughUpstreamAndRotates(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok-from-origin")
	}))
	t.Cleanup(origin.Close)

	up1 := newFakeHTTPProxy(t)
	up2 := newFakeHTTPProxy(t)
	list := []Upstream{up1.upstream(t), up2.upstream(t)}

	clk := newFakeClock()
	rot, err := NewRotator(list, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationSticky, StickyTTL: time.Hour},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}

	var mu sync.Mutex
	var events []Event
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{originSpec(origin.URL)}, true),
		Upstreams: rot,
		Key:       "session-7",
		Log: func(e Event) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		},
	})

	// #nosec G402 -- local test origin.
	client := &http.Client{
		Transport: &http.Transport{Proxy: proxyFunc(t, p)},
		Timeout:   10 * time.Second,
	}
	doGet := func() string {
		t.Helper()
		resp, err := client.Get(origin.URL + "/hello")
		if err != nil {
			t.Fatalf("GET through proxy: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		return readAll(t, resp.Body)
	}

	if body := doGet(); body != "ok-from-origin" {
		t.Fatalf("body = %q", body)
	}
	first := rot.Stats()
	total := func(s []UpstreamStat, field func(UpstreamStat) int64) int64 {
		var n int64
		for _, st := range s {
			n += field(st)
		}
		return n
	}
	if n := total(first, func(s UpstreamStat) int64 { return s.Successes }); n != 1 {
		t.Fatalf("successes after one request = %d, want 1: %+v", n, first)
	}
	usedFirst := first[0].Successes + first[1].Successes
	if usedFirst != 1 {
		t.Fatalf("exactly one upstream should have served the request: %+v", first)
	}
	// The request landed on exactly one of the two fake proxies.
	if n := len(up1.handshakes()) + len(up2.handshakes()); n != 1 {
		t.Fatalf("fake proxies saw %d CONNECTs in total, want 1", n)
	}

	// The Event carries the label of the upstream, and no credential material.
	mu.Lock()
	var lastEvent Event
	for _, e := range events {
		if e.Kind == "http" || e.Kind == "connect" {
			lastEvent = e
		}
	}
	mu.Unlock()
	if lastEvent.Upstream == "" {
		t.Fatal("Event.Upstream empty for a proxied request")
	}
	if lastEvent.Upstream != list[0].Label && lastEvent.Upstream != list[1].Label {
		t.Fatalf("Event.Upstream = %q, not a pool label", lastEvent.Upstream)
	}
	if _, ok := rot.Current("session-7"); !ok {
		t.Fatal("Options.Key did not pin the session's exit")
	}

	// Force a new exit for the session and drain so the change takes effect.
	pinnedBefore, _ := rot.Current("session-7")
	if _, err := rot.Rotate("session-7"); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	pinnedAfter, ok := rot.Current("session-7")
	if !ok {
		t.Fatal("Rotate left no live assignment")
	}
	if pinnedAfter.Addr == pinnedBefore.Addr {
		t.Fatalf("Rotate did not move the exit off %q", pinnedBefore.Addr)
	}
	if n := p.DrainConns(); n < 0 {
		t.Fatalf("DrainConns = %d", n)
	}
	if body := doGet(); body != "ok-from-origin" {
		t.Fatalf("body after rotate = %q", body)
	}
	// Both proxies have now been used: one before the rotate, one after.
	used := 0
	for _, h := range []*fakeHTTPProxy{up1, up2} {
		if len(h.handshakes()) > 0 {
			used++
		}
	}
	if used != 2 {
		t.Fatalf("rotation did not re-route through the second upstream: up1=%d up2=%d",
			len(up1.handshakes()), len(up2.handshakes()))
	}
}

func TestProxyPerRequestHeaderSelectsExit(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Xtn-Egress-Key"); got != "" {
			w.Header().Set("Leaked-Key", got)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(origin.Close)

	up1 := newFakeHTTPProxy(t)
	up2 := newFakeHTTPProxy(t)
	list := []Upstream{up1.upstream(t), up2.upstream(t)}
	rot, err := NewRotator(list, RotatorOptions{Policy: RotationPolicy{Mode: RotationRoundRobin}})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	var mu sync.Mutex
	var events []Event
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{originSpec(origin.URL)}, true),
		Upstreams: rot,
		Log: func(e Event) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		},
	})
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 10 * time.Second}

	for _, key := range []string{"alpha", "beta"} { //nolint:gocritic // two distinct keys
		req, err := http.NewRequest(http.MethodGet, origin.URL+"/k", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("X-XTN-Egress-Key", key)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET with key %q: %v", key, err)
		}
		if leaked := resp.Header.Get("Leaked-Key"); leaked != "" {
			_ = resp.Body.Close()
			t.Fatalf("sticky-key header reached the origin: %q", leaked)
		}
		_ = resp.Body.Close()
	}
	// Two distinct keys, round-robin: both proxies must have been used.
	if len(up1.handshakes()) == 0 || len(up2.handshakes()) == 0 {
		t.Fatalf("per-request keys did not select distinct exits: up1=%d up2=%d",
			len(up1.handshakes()), len(up2.handshakes()))
	}
	// The key value itself must never be logged in an Event.
	mu.Lock()
	defer mu.Unlock()
	for _, e := range events {
		blob := fmt.Sprintf("%+v", e)
		if strings.Contains(blob, "alpha") || strings.Contains(blob, "beta") {
			t.Fatalf("Event contains the sticky key: %+v", e)
		}
	}
}

func TestProxyRetriesOnceOnUpstreamFailure(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "retry-ok")
	}))
	t.Cleanup(origin.Close)

	broken := newFakeHTTPProxy(t)
	broken.setDeny(true, http.StatusBadGateway)
	good := newFakeHTTPProxy(t)

	list := []Upstream{broken.upstream(t), good.upstream(t)}
	rot, err := NewRotator(list, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationSticky, StickyTTL: time.Hour},
		Now:    newFakeClock().Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{originSpec(origin.URL)}, true),
		Upstreams: rot,
		Key:       "retry-session",
	})
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 10 * time.Second}

	resp, err := client.Get(origin.URL + "/r")
	if err != nil {
		t.Fatalf("GET should have succeeded via the retry: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body := readAll(t, resp.Body); body != "retry-ok" {
		t.Fatalf("body = %q", body)
	}

	stats := rot.Stats()
	var failures int64
	for _, s := range stats {
		failures += s.Failures
	}
	if failures != 1 {
		t.Fatalf("failures = %d, want exactly 1 recorded for the broken upstream: %+v", failures, stats)
	}
	if len(broken.handshakes()) != 1 {
		t.Fatalf("broken upstream saw %d CONNECTs, want 1", len(broken.handshakes()))
	}
	if len(good.handshakes()) != 1 {
		t.Fatalf("good upstream saw %d CONNECTs, want 1", len(good.handshakes()))
	}
}

func TestProxyAllUpstreamsBenchedDenies(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "never")
	}))
	t.Cleanup(origin.Close)

	broken := newFakeHTTPProxy(t)
	broken.setDeny(true, http.StatusBadGateway)
	clk := newFakeClock()
	rot, err := NewRotator([]Upstream{broken.upstream(t)}, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationSticky, StaleAfter: 1, Cooldown: time.Hour},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{originSpec(origin.URL)}, true),
		Upstreams: rot,
		Key:       "s",
	})
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 10 * time.Second}

	// A plain-HTTP GET through the proxy relays the proxy's own error status, so
	// "failed" means 502 here rather than a transport error.
	get := func() int {
		t.Helper()
		resp, err := client.Get(origin.URL)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	// First request: one failure, one retry on the same single member, then 502.
	if got := get(); got != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 when the only upstream refuses", got)
	}
	if s := rot.Stats(); !s[0].Benched {
		t.Fatalf("single upstream not benched after failing: %+v", s[0])
	}
	// Second request: the pool has nothing healthy, so the proxy must refuse
	// rather than fall back to a direct dial.
	before := len(broken.handshakes())
	if got := get(); got != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 when every upstream is benched", got)
	}
	if after := len(broken.handshakes()); after != before {
		t.Fatalf("benched upstream was dialed: %d -> %d", before, after)
	}
}

// Events must never carry upstream credentials.
func TestEventsNeverLeakUpstreamPassword(t *testing.T) {
	const secret = "s3cr3t-passphrase"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(origin.Close)

	up := newFakeHTTPProxy(t)
	spec := "http://carol:" + secret + "@" + up.addr()
	u, err := ParseUpstream(spec)
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	u.Label = "labelled-exit"
	rot, err := NewRotator([]Upstream{u}, RotatorOptions{})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}

	var mu sync.Mutex
	var events []Event
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{originSpec(origin.URL)}, true),
		Upstreams: rot,
		Log: func(e Event) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		},
	})
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 10 * time.Second}
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()

	// The proxy must actually have authenticated (otherwise this test proves
	// nothing about redaction).
	hs := up.handshakes()
	if len(hs) != 1 {
		t.Fatalf("CONNECT count = %d, want 1", len(hs))
	}
	if !strings.Contains(hs[0], "Basic ") {
		t.Fatalf("upstream never received credentials, so the leak test is vacuous: %v", hs)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) == 0 {
		t.Fatal("no events were emitted")
	}
	for _, e := range events {
		blob := fmt.Sprintf("%+v", e)
		if strings.Contains(blob, secret) {
			t.Fatalf("Event leaks the upstream password: %+v", e)
		}
		if strings.Contains(e.Upstream, secret) || strings.Contains(e.Reason, secret) {
			t.Fatalf("Event field leaks the upstream password: %+v", e)
		}
	}
	// Also assert the reported label is the pool label, not a URL.
	if events[0].Upstream != "labelled-exit" {
		t.Fatalf("Event.Upstream = %q, want the pool label", events[0].Upstream)
	}
	// And that the rotator's own string forms are clean.
	if s := u.String(); strings.Contains(s, secret) {
		t.Fatalf("Upstream.String leaks: %q", s)
	}
}

// Policy still runs before any upstream contact: a prohibited destination must
// be denied without a single CONNECT reaching the pool.
func TestUpstreamDoesNotBypassPolicy(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "should-not-be-reached")
	}))
	t.Cleanup(origin.Close)

	up := newFakeHTTPProxy(t)
	rot, err := NewRotator([]Upstream{up.upstream(t)}, RotatorOptions{})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	// A policy that does NOT authorize the origin.
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{"http://elsewhere.example"}, true),
		Upstreams: rot,
	})
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 5 * time.Second}
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if n := len(up.handshakes()); n != 0 {
		t.Fatalf("upstream was contacted for a denied destination: %d CONNECTs", n)
	}
}

// socks5h is remote-resolve by construction, but the Proxy layer must still
// resolve and check locally and hand an IP literal, so a prohibited answer can
// never be reached. A dnsStub makes that provable.
func TestProxySocks5HStillChecksResolvedIPsLocally(t *testing.T) {
	stub := newDNSStub(t)
	stub.add(t, "prohibited.test", dnsTypeA, "10.1.2.3")
	stub.add(t, "prohibited.test", dnsTypeAAAA, "::1")

	socks := newFakeSOCKS5(t, "", "")
	u, err := ParseUpstream("socks5h://" + socks.addr())
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	rot, err := NewRotator([]Upstream{u}, RotatorOptions{})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{"http://prohibited.test:80"}, true),
		Upstreams: rot,
		Resolver:  stub.resolver(),
	})
	resp, conn, _ := rawConnect(t, p, "prohibited.test:80")
	defer func() { _ = conn.Close() }()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (resolved address is prohibited)", resp.StatusCode)
	}
	if n := len(socks.seen()); n != 0 {
		t.Fatalf("socks5h upstream was contacted with a prohibited answer: %+v", socks.seen())
	}
}

// A socks5h upstream that IS authorized gets an IP literal from the Proxy layer,
// never the name — that is the documented guarantee.
func TestProxySocks5HIsHandedAnIPLiteral(t *testing.T) {
	echo := echoServer(t)
	_, portStr, err := net.SplitHostPort(echo)
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	stub := newDNSStub(t)
	stub.add(t, "checked.test", dnsTypeA, "127.0.0.1")

	socks := newFakeSOCKS5(t, "", "")
	u, err := ParseUpstream("socks5h://" + socks.addr())
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	rot, err := NewRotator([]Upstream{u}, RotatorOptions{})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{"http://checked.test:" + strconv.Itoa(port)}, true),
		Upstreams: rot,
		Resolver:  stub.resolver(),
	})
	resp, conn, br := rawConnect(t, p, "checked.test:"+strconv.Itoa(port))
	defer func() { _ = conn.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write through tunnel: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read through tunnel: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("tunnel echoed %q", buf)
	}

	seen := socks.seen()
	if len(seen) == 0 {
		t.Fatal("socks server recorded no request")
	}
	last := seen[len(seen)-1]
	if last.atyp != socksAtypIPv4 {
		t.Fatalf("Proxy handed socks5h ATYP %d, want an IP literal (%d)", last.atyp, socksAtypIPv4)
	}
	if strings.HasPrefix(last.target, "checked.test") {
		t.Fatalf("Proxy handed the NAME to socks5h, defeating local checking: %q", last.target)
	}
	if !strings.HasPrefix(last.target, "127.0.0.1:") {
		t.Fatalf("target = %q, want the checked literal", last.target)
	}
}

// --- DrainConns ------------------------------------------------------------

func TestDrainConnsClosesTunnelsAndKeepsServing(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "after-drain")
	}))
	t.Cleanup(origin.Close)

	p := mustProxy(t, Options{Policy: mustPolicy(t, []string{originSpec(origin.URL)}, true)})

	// First tunnel: prove it carries real traffic, then close it so the
	// registry starts from a known-empty state.
	resp, conn1, br1 := rawConnect(t, p, hostPort(t, origin.URL))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200", resp.StatusCode)
	}
	_ = conn1.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn1, "GET /pre HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", hostPort(t, origin.URL)); err != nil {
		t.Fatalf("write through tunnel: %v", err)
	}
	pre, err := http.ReadResponse(br1, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read pre-drain response: %v", err)
	}
	if body := readAll(t, pre.Body); body != "after-drain" {
		t.Fatalf("pre-drain body = %q", body)
	}
	_ = pre.Body.Close()
	_ = conn1.Close()
	if !waitFor(t, func() bool { return p.connCount() == 0 }, 5*time.Second) {
		t.Fatalf("registry holds %d conns after the first tunnel closed, want 0", p.connCount())
	}

	// Second tunnel: keep it open and drain it.
	resp2, conn2, br2 := rawConnect(t, p, hostPort(t, origin.URL))
	defer func() { _ = conn2.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second CONNECT status = %d", resp2.StatusCode)
	}
	_ = conn2.SetDeadline(time.Now().Add(5 * time.Second))
	if !waitFor(t, func() bool { return p.connCount() == 2 }, 5*time.Second) {
		t.Fatalf("registry holds %d conns, want the one live tunnel's 2", p.connCount())
	}

	if n := p.DrainConns(); n != 1 {
		t.Fatalf("DrainConns = %d, want 1 closed tunnel", n)
	}
	// The drained conn must be closed: a read fails or returns EOF.
	if _, err := br2.ReadByte(); err == nil {
		t.Fatal("drained tunnel still readable")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("drained tunnel timed out instead of closing: %v", err)
	}

	// Idempotent: nothing left to drain.
	if n := p.DrainConns(); n != 0 {
		t.Fatalf("second DrainConns = %d, want 0", n)
	}

	// The listener still serves new requests.
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 10 * time.Second}
	resp3, err := client.Get(origin.URL + "/post")
	if err != nil {
		t.Fatalf("GET after drain: %v", err)
	}
	defer func() { _ = resp3.Body.Close() }()
	if body := readAll(t, resp3.Body); body != "after-drain" {
		t.Fatalf("post-drain body = %q", body)
	}
}

func TestDrainConnsIsRaceSafeAndIdempotent(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(origin.Close)
	p := mustProxy(t, Options{Policy: mustPolicy(t, []string{originSpec(origin.URL)}, true)})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 5 * time.Second}
			resp, err := client.Get(origin.URL)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
		go func() {
			defer wg.Done()
			_ = p.DrainConns()
		}()
	}
	wg.Wait()
	// After the dust settles the proxy still works.
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 10 * time.Second}
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("GET after concurrent drains: %v", err)
	}
	_ = resp.Body.Close()
}

func TestProxyKeyAndRotatorAccessors(t *testing.T) {
	plain := mustProxy(t, Options{Policy: mustPolicy(t, nil, true)})
	if plain.Key() != "" {
		t.Fatalf("Key() = %q, want empty", plain.Key())
	}
	if plain.Rotator() != nil {
		t.Fatal("Rotator() must be nil when no pool is configured")
	}
	// A direct proxy must keep dialing direct: behaviour identical to before.
	if plain.DrainConns() != 0 {
		t.Fatal("DrainConns on an idle proxy should close nothing")
	}

	rot, err := NewRotator(rotatorPool(t, 2), RotatorOptions{})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	withPool := mustProxy(t, Options{
		Policy:    mustPolicy(t, nil, true),
		Upstreams: rot,
		Key:       "  session-42  ",
	})
	if got := withPool.Key(); got != "session-42" {
		t.Fatalf("Key() = %q, want the trimmed configured key", got)
	}
	if withPool.Rotator() != rot {
		t.Fatal("Rotator() must return the configured pointer")
	}
}

// A request with no header and no Options.Key falls back to the destination
// host, which is the pre-existing sticky granularity.
func TestRotationKeyPrecedence(t *testing.T) {
	p := &Proxy{key: ""}
	if got := p.rotationKey("", "Example.COM."); got != "example.com" {
		t.Fatalf("rotationKey fallback = %q, want the normalized host", got)
	}
	if got := p.rotationKey("hdr", "example.com"); got != "hdr" {
		t.Fatalf("rotationKey header precedence = %q", got)
	}
	p2 := &Proxy{key: "session-1"}
	if got := p2.rotationKey("", "example.com"); got != "session-1" {
		t.Fatalf("rotationKey Options.Key precedence = %q", got)
	}
	if got := p2.rotationKey("hdr", "example.com"); got != "hdr" {
		t.Fatalf("header must outrank Options.Key: %q", got)
	}
	// Control characters are stripped and the length is capped.
	if got := p.rotationKey("bad\nkey\x00", ""); got != "badkey" {
		t.Fatalf("rotationKey sanitisation = %q", got)
	}
	long := strings.Repeat("x", maxKeyLen+50)
	if got := p.rotationKey(long, ""); len(got) != maxKeyLen {
		t.Fatalf("rotationKey did not cap length: %d", len(got))
	}
}

func TestStripEgressKey(t *testing.T) {
	h := http.Header{}
	h.Set("X-XTN-Egress-Key", "abc")
	h.Set("Accept", "*/*")
	stripEgressKey(h)
	if _, ok := h["X-Xtn-Egress-Key"]; ok {
		t.Fatalf("header not stripped: %v", h)
	}
	if h.Get("Accept") != "*/*" {
		t.Fatalf("strip removed an unrelated header: %v", h)
	}
	stripEgressKey(nil) // must not panic
}

// TestForwardedRequestDropsTheKeyHeader is the byte-level version of the
// integration assertion: a forwarded (plain HTTP) request must reach the origin
// with the sticky-key header gone, via the copyHeaders path rather than by luck.
func TestForwardedRequestDropsTheKeyHeader(t *testing.T) {
	var mu sync.Mutex
	var got http.Header
	var raw string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Header.Clone()
		var b bytes.Buffer
		_ = r.Write(&b)
		raw = b.String()
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(origin.Close)

	p := mustProxy(t, Options{Policy: mustPolicy(t, []string{originSpec(origin.URL)}, true)})
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, origin.URL+"/x", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-XTN-Egress-Key", "sticky-value-should-vanish")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if v := got.Get("X-Xtn-Egress-Key"); v != "" {
		t.Fatalf("origin received the sticky key header: %q (all=%v)", v, got)
	}
	if strings.Contains(raw, "sticky-value-should-vanish") {
		t.Fatalf("request bytes still contain the sticky key:\n%s", raw)
	}
}

// The sticky map is client-influenced, so it must have a ceiling.
func TestRotatorStickyMapIsBounded(t *testing.T) {
	r, err := NewRotator(rotatorPool(t, 2), RotatorOptions{Policy: RotationPolicy{Mode: RotationSticky}})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	for i := 0; i < maxStickyKeys+500; i++ {
		if _, err := r.Acquire("key-" + strconv.Itoa(i)); err != nil {
			t.Fatalf("Acquire #%d: %v", i, err)
		}
	}
	r.mu.Lock()
	n := len(r.sticky)
	r.mu.Unlock()
	if n > maxStickyKeys {
		t.Fatalf("sticky map grew to %d entries, ceiling is %d", n, maxStickyKeys)
	}
	// The pool still answers after eviction pressure.
	if u, err := r.Acquire("fresh"); err != nil || u == nil {
		t.Fatalf("Acquire after eviction pressure: %v / %v", u, err)
	}
}

// Rotate on a key that was never acquired must still hand out an exit.
func TestRotatorRotateUnassignedKey(t *testing.T) {
	r, err := NewRotator(rotatorPool(t, 2), RotatorOptions{Policy: RotationPolicy{Mode: RotationSticky}})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	u, err := r.Rotate("never-seen")
	if err != nil || u == nil {
		t.Fatalf("Rotate on an unassigned key: %v / %v", u, err)
	}
	if got, ok := r.Current("never-seen"); !ok || got.Addr != u.Addr {
		t.Fatalf("Current after Rotate = %+v/%v, want %q", got, ok, u.Addr)
	}
}

// An https upstream must fail closed (with a TLS error) rather than silently
// fall back to plaintext when the listener does not speak TLS.
func TestDialThroughHTTPSUpstreamRequiresTLS(t *testing.T) {
	echo := echoServer(t)
	plain := newFakeHTTPProxy(t) // speaks plaintext CONNECT only
	u, err := ParseUpstream("https://" + plain.addr())
	if err != nil {
		t.Fatalf("ParseUpstream: %v", err)
	}
	if u.Kind != UpstreamHTTPS {
		t.Fatalf("kind = %q, want https", u.Kind)
	}
	conn, err := DialThrough(context.Background(), &net.Dialer{Timeout: 2 * time.Second}, u, echo)
	if err == nil {
		_ = conn.Close()
		t.Fatal("want a TLS handshake failure against a plaintext listener")
	}
	if !strings.Contains(err.Error(), "tls") {
		t.Fatalf("error should name the TLS handshake: %v", err)
	}
	if n := len(plain.handshakes()); n != 0 {
		t.Fatalf("plaintext CONNECT was sent over an https upstream: %d", n)
	}
}

// A pool may contain a direct member: it must dial the checked address itself.
func TestProxyPoolWithDirectUpstream(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "direct-in-pool")
	}))
	t.Cleanup(origin.Close)

	rot, err := NewRotator([]Upstream{{Kind: UpstreamDirect}}, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationSticky},
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	var mu sync.Mutex
	var events []Event
	p := mustProxy(t, Options{
		Policy:    mustPolicy(t, []string{originSpec(origin.URL)}, true),
		Upstreams: rot,
		Log: func(e Event) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		},
	})
	client := &http.Client{Transport: &http.Transport{Proxy: proxyFunc(t, p)}, Timeout: 10 * time.Second}
	resp, err := client.Get(origin.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body := readAll(t, resp.Body); body != "direct-in-pool" {
		t.Fatalf("body = %q", body)
	}
	if s := rot.Stats(); s[0].Successes != 1 {
		t.Fatalf("direct pool member not credited: %+v", s[0])
	}
	mu.Lock()
	defer mu.Unlock()
	for _, e := range events {
		if e.Allowed && e.Upstream != string(UpstreamDirect) && e.Upstream != "direct" {
			t.Fatalf("Event.Upstream for a direct member = %q, want the direct label", e.Upstream)
		}
	}
}

// --- rotation must be observable on the datapath ---------------------------
//
// Regression suite for the defect where Acquire consulted the recorded
// assignment only in sticky mode. In round-robin/random/least-fails it fell
// straight through to a fresh pick, so Rotate wrote a pin the datapath ignored
// while Current still reported the rotated member — the API said "you are on B"
// and the next connection went out on A.

// TestRotateAffectsNextAcquireInEveryMode is the Lead's probe as a table over
// all four modes: Acquire, Rotate, Acquire, and the second Acquire must honour
// the rotation.
func TestRotateAffectsNextAcquireInEveryMode(t *testing.T) {
	modes := []RotationMode{RotationSticky, RotationRoundRobin, RotationRandom, RotationLeastFails}
	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			list := rotatorPool(t, 2)
			clk := newFakeClock()
			r, err := NewRotator(list, RotatorOptions{
				Policy: RotationPolicy{Mode: mode, StickyTTL: time.Hour, StaleAfter: 3, Cooldown: time.Minute},
				Now:    clk.Now,
				Rand:   rand.New(rand.NewSource(7)),
			})
			if err != nil {
				t.Fatalf("NewRotator: %v", err)
			}
			// Repeat over distinct keys. In random mode a single round would
			// pass half the time by luck with a 2-member pool, so one honoured
			// rotation proves nothing; eight independent ones do not happen by
			// chance (2^-8).
			for i := 0; i < 8; i++ {
				key := "k" + strconv.Itoa(i)
				first, err := r.Acquire(key)
				if err != nil || first == nil {
					t.Fatalf("key %q: Acquire #1: %v / %v", key, first, err)
				}
				rot, err := r.Rotate(key)
				if err != nil || rot == nil {
					t.Fatalf("key %q: Rotate: %v / %v", key, rot, err)
				}
				if rot.Addr == first.Addr {
					t.Fatalf("key %q: Rotate picked the same exit %q in a 2-member pool", key, rot.Addr)
				}
				next, err := r.Acquire(key)
				if err != nil || next == nil {
					t.Fatalf("key %q: Acquire #2: %v / %v", key, next, err)
				}
				if next.Addr != rot.Addr {
					t.Fatalf("key %q: Acquire after Rotate = %q, want the rotated %q (rotation discarded on the datapath)", key, next.Addr, rot.Addr)
				}
				// Current must agree with what Acquire just did, in the same mode.
				cur, ok := r.Current(key)
				if !ok {
					t.Fatalf("key %q: Current = false after a live Acquire", key)
				}
				if cur.Addr != next.Addr {
					t.Fatalf("key %q: Current = %q but Acquire = %q", key, cur.Addr, next.Addr)
				}
			}
		})
	}
}

// TestRepeatedRotateAdvancesEveryTime: three consecutive rotations in a
// 2-member round-robin pool must alternate, never stall on one member.
func TestRepeatedRotateAdvancesEveryTime(t *testing.T) {
	list := rotatorPool(t, 2)
	r, err := NewRotator(list, RotatorOptions{Policy: RotationPolicy{Mode: RotationRoundRobin}})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	first, err := r.Acquire("k")
	if err != nil || first == nil {
		t.Fatalf("Acquire: %v / %v", first, err)
	}
	prev := first.Addr
	visited := []string{prev}
	for i := 0; i < 3; i++ {
		u, err := r.Rotate("k")
		if err != nil || u == nil {
			t.Fatalf("Rotate #%d: %v / %v", i, u, err)
		}
		if u.Addr == prev {
			t.Fatalf("Rotate #%d stalled on %q (visited %v)", i, u.Addr, visited)
		}
		visited = append(visited, u.Addr)
		prev = u.Addr
		// The datapath must land where the rotation said it would.
		got, err := r.Acquire("k")
		if err != nil || got == nil {
			t.Fatalf("Acquire after Rotate #%d: %v / %v", i, got, err)
		}
		if got.Addr != u.Addr {
			t.Fatalf("Acquire after Rotate #%d = %q, want %q", i, got.Addr, u.Addr)
		}
	}
	want := []string{list[0].Addr, list[1].Addr, list[0].Addr, list[1].Addr}
	for i := range want {
		if visited[i] != want[i] {
			t.Fatalf("rotation sequence = %v, want %v", visited, want)
		}
	}
}

// TestPinnedMemberBenchedRepicksAndNeverResurrects: when the pinned member
// becomes unusable, Acquire must re-pick and overwrite the record, and the stale
// pin must not come back once the member is healthy again.
//
// The bench is driven through a DIFFERENT key on purpose: that benches the
// member without Report deleting this key's record, which is exactly the state
// that has to be detected and cleaned up.
func TestPinnedMemberBenchedRepicksAndNeverResurrects(t *testing.T) {
	list := rotatorPool(t, 3)
	clk := newFakeClock()
	r, err := NewRotator(list, RotatorOptions{
		Policy: RotationPolicy{Mode: RotationRoundRobin, StaleAfter: 1, Cooldown: 30 * time.Second},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	pinned, err := r.Acquire("k")
	if err != nil || pinned == nil {
		t.Fatalf("Acquire: %v / %v", pinned, err)
	}
	// Bench the pinned member via another key: "k"'s record survives.
	r.Report("someone-else", *pinned, false)

	// Current must not advertise an exit the datapath will refuse.
	if cur, ok := r.Current("k"); ok {
		t.Fatalf("Current(k) = %q, but that member is benched", cur.Addr)
	}
	next, err := r.Acquire("k")
	if err != nil || next == nil {
		t.Fatalf("Acquire after bench: %v / %v", next, err)
	}
	if next.Addr == pinned.Addr {
		t.Fatalf("Acquire handed back the benched member %q", next.Addr)
	}
	cur, ok := r.Current("k")
	if !ok || cur.Addr != next.Addr {
		t.Fatalf("Current(k) = %q/%v, want the re-picked %q", cur.Addr, ok, next.Addr)
	}

	// Past the cooldown the old member is healthy again. It must not become the
	// answer again just because an old record pointed at it.
	clk.Advance(2 * time.Minute)
	again, err := r.Acquire("k")
	if err != nil || again == nil {
		t.Fatalf("Acquire after cooldown: %v / %v", again, err)
	}
	if again.Addr != next.Addr {
		t.Fatalf("Acquire after cooldown = %q, want the re-picked %q (stale pin resurrected)", again.Addr, next.Addr)
	}
}

// TestPinnedKeyStopsAdvancingRoundRobin: a live pin is authoritative in
// round-robin too, so repeated Acquire for one key is stable — while an empty
// key still cycles. That split is what lets the mode mean "what to do when there
// is no pin".
func TestPinnedKeyStopsAdvancingRoundRobin(t *testing.T) {
	list := rotatorPool(t, 3)
	r, err := NewRotator(list, RotatorOptions{Policy: RotationPolicy{Mode: RotationRoundRobin}})
	if err != nil {
		t.Fatalf("NewRotator: %v", err)
	}
	first, err := r.Acquire("k")
	if err != nil || first == nil {
		t.Fatalf("Acquire: %v / %v", first, err)
	}
	for i := 0; i < 5; i++ {
		got, err := r.Acquire("k")
		if err != nil || got == nil {
			t.Fatalf("Acquire #%d: %v / %v", i, got, err)
		}
		if got.Addr != first.Addr {
			t.Fatalf("round-robin moved a pinned key: %q -> %q", first.Addr, got.Addr)
		}
	}
	// A keyless acquire is not pinned and must still cycle.
	a, _ := r.Acquire("")
	b, _ := r.Acquire("")
	if a == nil || b == nil {
		t.Fatal("Acquire(\"\") returned nil with a healthy pool")
	}
	if a.Addr == b.Addr {
		t.Fatalf("keyless round-robin did not advance: both %q", a.Addr)
	}
}
