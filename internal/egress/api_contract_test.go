package egress

// Compile-time pins for the frozen upstream API. The Lead wires
// cmd/, internal/mcpserver/, internal/api/ and internal/egressctl/ against
// exactly these names, so a rename or a signature drift must fail the build
// here rather than at the wiring site.

import (
	"context"
	"math/rand"
	"net"
	"net/url"
	"testing"
	"time"
)

// Kind constants and their wire values.
var _ = [...]UpstreamKind{
	UpstreamDirect,
	UpstreamHTTP,
	UpstreamHTTPS,
	UpstreamSOCKS5,
	UpstreamSOCKS5H,
}

func TestUpstreamKindValues(t *testing.T) {
	want := map[UpstreamKind]string{
		UpstreamDirect:  "direct",
		UpstreamHTTP:    "http",
		UpstreamHTTPS:   "https",
		UpstreamSOCKS5:  "socks5",
		UpstreamSOCKS5H: "socks5h",
	}
	for k, v := range want {
		if string(k) != v {
			t.Fatalf("UpstreamKind %v = %q, want %q", k, string(k), v)
		}
	}
	modes := map[RotationMode]string{
		RotationSticky:     "sticky",
		RotationRoundRobin: "round-robin",
		RotationRandom:     "random",
		RotationLeastFails: "least-fails",
	}
	for m, v := range modes {
		if string(m) != v {
			t.Fatalf("RotationMode %v = %q, want %q", m, string(m), v)
		}
	}
}

// Method-expression assignments: these fail to compile if a signature moves.
var (
	_ func(Upstream) string   = Upstream.String
	_ func(Upstream) *url.URL = Upstream.URL

	_ func(string) (Upstream, error)                     = ParseUpstream
	_ func([]string) ([]Upstream, error)                 = ParseUpstreamList
	_ func([]Upstream, RotatorOptions) (*Rotator, error) = NewRotator
	_ func(*Rotator, string) (*Upstream, error)          = (*Rotator).Acquire
	_ func(*Rotator, string, Upstream, bool)             = (*Rotator).Report
	_ func(*Rotator, string) (*Upstream, error)          = (*Rotator).Rotate
	_ func(*Rotator) []UpstreamStat                      = (*Rotator).Stats
	_ func(*Rotator) int                                 = (*Rotator).Len
	_ func(*Rotator, string) (Upstream, bool)            = (*Rotator).Current

	_ func(context.Context, *net.Dialer, Upstream, string) (net.Conn, error) = DialThrough

	_ func(*Proxy) string   = (*Proxy).Key
	_ func(*Proxy) *Rotator = (*Proxy).Rotator
	_ func(*Proxy) int      = (*Proxy).DrainConns
)

// Struct shapes: keyed literal construction must keep compiling.
func TestUpstreamStructShape(t *testing.T) {
	u := Upstream{Kind: UpstreamHTTP, Addr: "127.0.0.1:1", User: "u", Pass: "p", Label: "l"}
	if u.Kind != UpstreamHTTP || u.Addr == "" || u.User == "" || u.Pass == "" || u.Label == "" {
		t.Fatalf("Upstream field set changed: %+v", u)
	}
	pol := RotationPolicy{Mode: RotationSticky, StickyTTL: time.Minute, StaleAfter: 3, Cooldown: time.Second}
	if pol.StickyTTL != time.Minute || pol.StaleAfter != 3 || pol.Cooldown != time.Second {
		t.Fatalf("RotationPolicy field set changed: %+v", pol)
	}
	opts := RotatorOptions{Policy: pol, Now: time.Now, Rand: rand.New(rand.NewSource(1))}
	if opts.Policy.Mode != RotationSticky || opts.Now == nil || opts.Rand == nil {
		t.Fatalf("RotatorOptions field set changed: %+v", opts)
	}
	st := UpstreamStat{
		Label: "l", Kind: UpstreamHTTP, Addr: "a", Assignments: 1,
		Successes: 1, Failures: 0, ConsecutiveFails: 0, Benched: false, LastUsed: time.Now(),
	}
	if st.Label != "l" || st.Assignments != 1 {
		t.Fatalf("UpstreamStat field set changed: %+v", st)
	}
	ev := Event{Upstream: "l"}
	if ev.Upstream != "l" {
		t.Fatalf("Event.Upstream missing: %+v", ev)
	}
	o := Options{Policy: nil, Upstreams: nil, Key: "k"}
	if o.Key != "k" {
		t.Fatalf("Options.Key missing: %+v", o)
	}
}
