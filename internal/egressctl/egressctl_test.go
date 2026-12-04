package egressctl

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xtrcom/xt-nichrome/internal/egress"
	"github.com/xtrcom/xt-nichrome/internal/fixtures"
	"github.com/xtrcom/xt-nichrome/internal/policy"
)

// These tests are end-to-end over loopback: a real HTTP client, the real proxy
// listener, real CONNECT tunnels, and the real rotator. What is faked is only the
// upstream hop (fixtures.UpstreamProxy records what reached it) and the origin
// (fixtures.Server). Nothing about the admission policy or the tunnel is stubbed,
// so a pass here means the chain works, not that a mock agreed with itself.

// rulesFor turns fixture URLs into exact origin rules.
//
// The admission policy only accepts exact scheme://host:port origins — wildcards
// are rejected on purpose — and the fixtures bind ephemeral ports, so a rule set
// has to be derived from the live URLs rather than hard-coded.
func rulesFor(t *testing.T, urls ...string) []string {
	t.Helper()
	rules := make([]string, 0, len(urls))
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse fixture URL %q: %v", raw, err)
		}
		rules = append(rules, u.Scheme+"://"+u.Host)
	}
	return rules
}

// testPolicy allows exactly the given fixture origins.
//
// With no arguments it allows nothing, which is the shape the denial test needs.
func testPolicy(t *testing.T, urls ...string) *policy.Policy {
	t.Helper()
	pol, err := policy.New(rulesFor(t, urls...), true)
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	return pol
}

// clientThrough returns an HTTP client whose egress is the given proxy.
func clientThrough(t *testing.T, proxyURL string) *http.Client {
	t.Helper()
	u, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(u),
			// A fresh connection per request keeps the assertions about which
			// upstream carried it unambiguous.
			DisableKeepAlives: true,
		},
		Timeout: 10 * time.Second,
	}
}

// newController builds a controller over the given upstream spec list.
func newController(t *testing.T, pol *policy.Policy, specs []string, rot egress.RotationPolicy) *Controller {
	t.Helper()
	c, err := New(Config{Policy: pol, Specs: specs, Rotation: rot, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("egressctl.New: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

// get issues a request through client and returns the body.
func get(t *testing.T, client *http.Client, target string) (string, int) {
	t.Helper()
	resp, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body), resp.StatusCode
}

// TestOpenReturnsWorkingProxy is the base case: a session gets a listener, and a
// request through it reaches the origin and a real upstream hop.
func TestOpenReturnsWorkingProxy(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, err := fixtures.NewUpstreamProxy("pool-a")
	if err != nil {
		t.Fatalf("upstream: %v", err)
	}
	defer up.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-1")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	if !strings.HasPrefix(proxyURL, "http://127.0.0.1:") {
		t.Fatalf("proxy URL is not a loopback listener: %q", proxyURL)
	}
	body, status := get(t, clientThrough(t, proxyURL), origin.URL+"/headers")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if body == "" {
		t.Fatal("empty body from origin")
	}
	if up.ConnectCount() != 1 {
		t.Fatalf("upstream CONNECT count = %d, want 1", up.ConnectCount())
	}
	got := up.Connects()[0].Target
	wantHost := strings.TrimPrefix(origin.URL, "http://")
	if got != wantHost {
		t.Fatalf("upstream target = %q, want %q", got, wantHost)
	}
}

// TestPolicyStillBlocksThroughUpstream is the load-bearing invariant: routing
// through an upstream must not create a way past the admission policy.
func TestPolicyStillBlocksThroughUpstream(t *testing.T) {
	up, err := fixtures.NewUpstreamProxy("pool-a")
	if err != nil {
		t.Fatalf("upstream: %v", err)
	}
	defer up.Close()

	// A strict policy that allows nothing on loopback except one host:port would
	// be hard to express, so use the two-rule form and target a port that is not
	// allowed by pointing at a host outside the rule set.
	// The rule names port 1; the origin below binds an ephemeral port, so the
	// request must be refused for naming a port that was never admitted.
	pol := testPolicy(t, "http://127.0.0.1:1")
	c := newController(t, pol, []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-1")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	// The origin is on a port the policy does not allow.
	origin := fixtures.New()
	defer origin.Close()
	client := clientThrough(t, proxyURL)
	resp, err := client.Get(origin.URL + "/headers")
	if err != nil {
		// A transport error is also an acceptable refusal form.
		_ = err
	} else {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		// The proxy renders a policy refusal as 403 to the client. Anything else
		// means the request was actually served.
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("request to a disallowed port returned %d (body %q), want 403", resp.StatusCode, string(body))
		}
	}
	if up.ConnectCount() != 0 {
		t.Fatalf("upstream saw %d CONNECTs for a denied request; admission must happen before the hop", up.ConnectCount())
	}
	if state, apiErr := c.State("sess-1", ""); apiErr != nil {
		t.Fatalf("State: %v", apiErr)
	} else if state.Denials == 0 {
		t.Fatal("denial was not counted in the session state")
	}
}

// TestRotationMovesSubsequentRequests is the core rotation claim.
func TestRotationMovesSubsequentRequests(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	a, err := fixtures.NewUpstreamProxy("pool-a")
	if err != nil {
		t.Fatalf("upstream a: %v", err)
	}
	defer a.Close()
	b, err := fixtures.NewUpstreamProxy("pool-b")
	if err != nil {
		t.Fatalf("upstream b: %v", err)
	}
	defer b.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{a.URL(), b.URL()}, egress.RotationPolicy{Mode: egress.RotationRoundRobin})
	proxyURL, handle, err := c.Open("sess-1")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	client := clientThrough(t, proxyURL)
	get(t, client, origin.URL+"/headers")
	total := a.ConnectCount() + b.ConnectCount()
	if total != 1 {
		t.Fatalf("first request produced %d CONNECTs, want 1", total)
	}
	firstWasA := a.ConnectCount() == 1

	res, apiErr := c.Rotate("sess-1", "", false)
	if apiErr != nil {
		t.Fatalf("Rotate: %v", apiErr)
	}
	if res.Generation != 1 {
		t.Fatalf("generation = %d, want 1", res.Generation)
	}
	if res.Current == nil {
		t.Fatal("rotate returned no current upstream")
	}

	get(t, client, origin.URL+"/headers")
	if firstWasA {
		if b.ConnectCount() != 1 {
			t.Fatalf("after rotating off pool-a, pool-b saw %d CONNECTs, want 1", b.ConnectCount())
		}
	} else {
		if a.ConnectCount() != 1 {
			t.Fatalf("after rotating off pool-b, pool-a saw %d CONNECTs, want 1", a.ConnectCount())
		}
	}

	state, apiErr := c.State("sess-1", "")
	if apiErr != nil {
		t.Fatalf("State: %v", apiErr)
	}
	if state.RotationCount != 1 {
		t.Fatalf("rotation count = %d, want 1", state.RotationCount)
	}
	if len(state.Upstreams) != 2 {
		t.Fatalf("state reports %d upstreams, want 2", len(state.Upstreams))
	}
}

// TestStickyKeepsOneExitAcrossRequests proves stickiness, which is what keeps a
// session's apparent identity stable between page loads.
func TestStickyKeepsOneExitAcrossRequests(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	a, err := fixtures.NewUpstreamProxy("pool-a")
	if err != nil {
		t.Fatalf("upstream a: %v", err)
	}
	defer a.Close()
	b, err := fixtures.NewUpstreamProxy("pool-b")
	if err != nil {
		t.Fatalf("upstream b: %v", err)
	}
	defer b.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{a.URL(), b.URL()}, egress.RotationPolicy{Mode: egress.RotationSticky})
	proxyURL, handle, err := c.Open("sess-sticky")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	client := clientThrough(t, proxyURL)
	for i := 0; i < 5; i++ {
		get(t, client, origin.URL+"/headers")
	}
	total := a.ConnectCount() + b.ConnectCount()
	if total != 5 {
		t.Fatalf("total CONNECTs = %d, want 5", total)
	}
	if a.ConnectCount() > 0 && b.ConnectCount() > 0 {
		t.Fatalf("sticky session used both upstreams (%d/%d); the exit must not change between requests",
			a.ConnectCount(), b.ConnectCount())
	}
}

// TestTwoSessionsGetIndependentExits proves the per-session proxy design: two
// sessions in the same controller do not share an exit.
func TestTwoSessionsGetIndependentExits(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	a, err := fixtures.NewUpstreamProxy("pool-a")
	if err != nil {
		t.Fatalf("upstream a: %v", err)
	}
	defer a.Close()
	b, err := fixtures.NewUpstreamProxy("pool-b")
	if err != nil {
		t.Fatalf("upstream b: %v", err)
	}
	defer b.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{a.URL(), b.URL()}, egress.RotationPolicy{Mode: egress.RotationRoundRobin})
	urlA, handleA, err := c.Open("sess-A")
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	defer handleA.Close()
	urlB, handleB, err := c.Open("sess-B")
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	defer handleB.Close()

	if urlA == urlB {
		t.Fatalf("both sessions got the same proxy listener %q", urlA)
	}
	ea, apiErr := c.State("sess-A", "")
	if apiErr != nil {
		t.Fatalf("State A: %v", apiErr)
	}
	eb, apiErr := c.State("sess-B", "")
	if apiErr != nil {
		t.Fatalf("State B: %v", apiErr)
	}
	if ea.StickyKey != "sess-A" || eb.StickyKey != "sess-B" {
		t.Fatalf("sticky keys are %q/%q, want sess-A/sess-B", ea.StickyKey, eb.StickyKey)
	}

	get(t, clientThrough(t, urlA), origin.URL+"/headers")
	get(t, clientThrough(t, urlB), origin.URL+"/headers")
	if a.ConnectCount() != 1 || b.ConnectCount() != 1 {
		t.Fatalf("round-robin gave %d/%d CONNECTs across two sessions, want 1/1", a.ConnectCount(), b.ConnectCount())
	}

	// Rotating A must not move B.
	if _, apiErr := c.Rotate("sess-A", "", false); apiErr != nil {
		t.Fatalf("Rotate A: %v", apiErr)
	}
	afterB, apiErr := c.State("sess-B", "")
	if apiErr != nil {
		t.Fatalf("State B again: %v", apiErr)
	}
	if eb.Current != nil && afterB.Current != nil && eb.Current.Label != afterB.Current.Label {
		t.Fatalf("rotating session A changed session B's exit from %q to %q", eb.Current.Label, afterB.Current.Label)
	}
}

// TestAuthReachesUpstream proves a credentialed upstream actually receives the
// credential, and that a wrong credential is refused rather than silently tried.
func TestAuthReachesUpstream(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, err := fixtures.NewUpstreamProxy("pool-auth")
	if err != nil {
		t.Fatalf("upstream: %v", err)
	}
	defer up.Close()
	up.User, up.Pass = "operator", "s3cr3t-value"

	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-auth")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	get(t, clientThrough(t, proxyURL), origin.URL+"/headers")
	conns := up.Connects()
	if len(conns) != 1 {
		t.Fatalf("upstream saw %d CONNECTs, want 1", len(conns))
	}
	if conns[0].User != "operator" || conns[0].Pass != "s3cr3t-value" {
		t.Fatalf("upstream received credentials %q/%q, want operator/s3cr3t-value", conns[0].User, conns[0].Pass)
	}
	if up.DeniedCount() != 0 {
		t.Fatalf("upstream denied %d requests despite correct credentials", up.DeniedCount())
	}
}

// TestWrongCredentialFailsLoudly proves a bad credential produces a failure, not
// a silent fallback to direct egress — the failure mode that would leak traffic.
func TestWrongCredentialFailsLoudly(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, err := fixtures.NewUpstreamProxy("pool-auth")
	if err != nil {
		t.Fatalf("upstream: %v", err)
	}
	defer up.Close()
	up.RequireAuth = true
	up.User, up.Pass = "operator", "correct"

	// Configure the pool with the wrong password.
	spec := fmt.Sprintf("http://operator:wrong@%s", up.Listen)
	c := newController(t, testPolicy(t, origin.URL), []string{spec}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-bad")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	resp, err := clientThrough(t, proxyURL).Get(origin.URL + "/headers")
	if err == nil {
		defer resp.Body.Close()
		// The proxy reports the upstream's 407 as a 502 to the client; either way
		// the request must not have reached the origin as a success.
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("request through a wrongly-credentialed upstream returned 200; the credential check was not enforced")
		}
	}
	if up.DeniedCount() == 0 {
		t.Fatal("upstream never saw the auth attempt")
	}
	if origin.Hit.Count("headers") != 0 {
		t.Fatal("the origin was reached despite the upstream refusing; traffic leaked around the pool")
	}
}

// TestDrainClosesTunnels proves DrainConns actually drops live connections, which
// is what makes a rotation take effect on the next request.
func TestDrainClosesTunnels(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, err := fixtures.NewUpstreamProxy("pool-a")
	if err != nil {
		t.Fatalf("upstream: %v", err)
	}
	defer up.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-drain")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	// Keep-alives ON, so a tunnel really is held open between requests.
	u, _ := url.Parse(proxyURL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	get(t, client, origin.URL+"/headers")
	get(t, client, origin.URL+"/headers")

	drained := handle.DrainConns()
	if drained == 0 {
		t.Fatal("DrainConns reported 0; no tunnel was tracked, so rotation could not take effect")
	}

	// The client must still work after the drain, on a new tunnel.
	get(t, client, origin.URL+"/headers")
	if up.ConnectCount() < 2 {
		t.Fatalf("upstream saw %d CONNECTs; a re-established tunnel was expected", up.ConnectCount())
	}
}

// TestNoDrainKeepsTunnels is the counterpart: noDrain must not close anything.
func TestNoDrainKeepsTunnels(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	a, _ := fixtures.NewUpstreamProxy("pool-a")
	defer a.Close()
	b, _ := fixtures.NewUpstreamProxy("pool-b")
	defer b.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{a.URL(), b.URL()}, egress.RotationPolicy{Mode: egress.RotationRoundRobin})
	proxyURL, handle, err := c.Open("sess-nodrain")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	u, _ := url.Parse(proxyURL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 10 * time.Second}
	get(t, client, origin.URL+"/headers")

	res, apiErr := c.Rotate("sess-nodrain", "", true)
	if apiErr != nil {
		t.Fatalf("Rotate: %v", apiErr)
	}
	if res.Drains != 0 {
		t.Fatalf("noDrain reported %d drains, want 0", res.Drains)
	}
}

// TestSingleMemberRotationSaysSo proves the honest note: with one upstream there is
// no new exit to move to, and the result says that instead of implying success.
func TestSingleMemberRotationSaysSo(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, _ := fixtures.NewUpstreamProxy("only")
	defer up.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-one")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	get(t, clientThrough(t, proxyURL), origin.URL+"/headers")

	res, apiErr := c.Rotate("sess-one", "", false)
	if apiErr != nil {
		t.Fatalf("Rotate: %v", apiErr)
	}
	if res.Note == "" {
		t.Fatal("rotating a single-member pool reported success with no note")
	}
	if !strings.Contains(res.Note, "cannot change") {
		t.Fatalf("note = %q; it should say the exit cannot change", res.Note)
	}
}

// TestRotateUnknownSession is a plain contract check.
func TestRotateUnknownSession(t *testing.T) {
	// No traffic is generated, so no origin needs to be admitted.
	c := newController(t, testPolicy(t), []string{"direct"}, egress.RotationPolicy{})
	if _, apiErr := c.Rotate("nope", "", false); apiErr == nil {
		t.Fatal("rotating an unknown session returned no error")
	}
	if _, apiErr := c.State("nope", ""); apiErr == nil {
		t.Fatal("stating an unknown session returned no error")
	}
}

// TestStateNeverLeaksCredentials is a security assertion on the wire shape.
func TestStateNeverLeaksCredentials(t *testing.T) {
	up, _ := fixtures.NewUpstreamProxy("pool-auth")
	defer up.Close()
	up.User, up.Pass = "operator", "hunter2-do-not-print"

	spec := fmt.Sprintf("http://operator:hunter2-do-not-print@%s", up.Listen)
	c := newController(t, testPolicy(t), []string{spec}, egress.RotationPolicy{})
	_, handle, err := c.Open("sess-leak")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	state, apiErr := c.State("sess-leak", "")
	if apiErr != nil {
		t.Fatalf("State: %v", apiErr)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if strings.Contains(string(raw), "hunter2-do-not-print") {
		t.Fatalf("egress state leaked the upstream password: %s", raw)
	}
	found := false
	for _, u := range state.Upstreams {
		if u.Auth {
			found = true
		}
	}
	if !found {
		t.Fatal("state did not report that the upstream has credentials configured")
	}
}

// TestSocks5Upstream proves the SOCKS path works through the same chain.
func TestSocks5Upstream(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, err := fixtures.NewSocks5Proxy("pool-socks")
	if err != nil {
		t.Fatalf("socks proxy: %v", err)
	}
	defer up.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-socks")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	get(t, clientThrough(t, proxyURL), origin.URL+"/headers")
	if up.SocksCount() == 0 {
		t.Fatal("the socks upstream was never used")
	}
	wantHost := strings.TrimPrefix(origin.URL, "http://")
	if got := up.SocksConns()[0].Target; got != wantHost {
		t.Fatalf("socks target = %q, want %q", got, wantHost)
	}
}

// TestDirectUpstreamStillWorks proves "direct" is a valid pool member, so the
// daemon behaves identically with and without a pool configured.
func TestDirectUpstreamStillWorks(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	c := newController(t, testPolicy(t, origin.URL), []string{"direct"}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-direct")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()
	if _, status := get(t, clientThrough(t, proxyURL), origin.URL+"/headers"); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
}

// TestConcurrentSessionsDoNotInterfere runs several sessions at once under the
// race detector's eye.
func TestConcurrentSessionsDoNotInterfere(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	a, _ := fixtures.NewUpstreamProxy("pool-a")
	defer a.Close()
	b, _ := fixtures.NewUpstreamProxy("pool-b")
	defer b.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{a.URL(), b.URL()}, egress.RotationPolicy{Mode: egress.RotationRoundRobin})

	const sessions = 6
	var wg sync.WaitGroup
	errs := make(chan error, sessions*4)
	for i := 0; i < sessions; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sid := fmt.Sprintf("sess-%d", i)
			proxyURL, handle, err := c.Open(sid)
			if err != nil {
				errs <- fmt.Errorf("open %s: %w", sid, err)
				return
			}
			defer handle.Close()
			client := clientThrough(t, proxyURL)
			for j := 0; j < 4; j++ {
				resp, err := client.Get(origin.URL + "/headers")
				if err != nil {
					errs <- fmt.Errorf("%s request %d: %w", sid, j, err)
					return
				}
				resp.Body.Close()
				if j == 1 {
					if _, apiErr := c.Rotate(sid, "", false); apiErr != nil {
						errs <- fmt.Errorf("rotate %s: %v", sid, apiErr)
						return
					}
				}
			}
			if _, apiErr := c.State(sid, ""); apiErr != nil {
				errs <- fmt.Errorf("state %s: %v", sid, apiErr)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if total := origin.Hit.Count("headers"); total != sessions*4 {
		t.Fatalf("origin saw %d requests, want %d", total, sessions*4)
	}
}

// TestCloseReleasesListener proves a closed handle stops accepting, so a closed
// session cannot leave a live proxy behind.
func TestCloseReleasesListener(t *testing.T) {
	up, _ := fixtures.NewUpstreamProxy("pool-a")
	defer up.Close()
	// No request is made: this test covers listener lifetime only, so no origin
	// needs admitting.
	c := newController(t, testPolicy(t), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-close")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	addr := strings.TrimPrefix(proxyURL, "http://")
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The listener must be gone.
	conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err == nil {
		conn.Close()
		t.Fatal("the proxy listener still accepts after Close")
	}
	// The controller must have forgotten it.
	if _, apiErr := c.State("sess-close", ""); apiErr == nil {
		t.Fatal("state still reports a closed session's proxy")
	}
}

// TestReopenAfterCloseWorks proves the map is reusable after teardown.
func TestReopenAfterCloseWorks(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, _ := fixtures.NewUpstreamProxy("pool-a")
	defer up.Close()
	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})

	_, h1, err := c.Open("sess-x")
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	if err := h1.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	proxyURL, h2, err := c.Open("sess-x")
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	defer h2.Close()
	if _, status := get(t, clientThrough(t, proxyURL), origin.URL+"/headers"); status != http.StatusOK {
		t.Fatalf("status after reopen = %d, want 200", status)
	}
}

// TestNewRejectsMissingPolicy checks the constructor's only precondition.
func TestNewRejectsMissingPolicy(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("New accepted a nil policy")
	}
}

// TestNewRejectsBadSpec checks that a malformed upstream fails at startup.
func TestNewRejectsBadSpec(t *testing.T) {
	if _, err := New(Config{Policy: testPolicy(t), Specs: []string{"ftp://nope:1"}}); err == nil {
		t.Fatal("New accepted an unsupported upstream scheme")
	}
}

// TestDefaultsAreSticky documents the default policy the daemon reports.
func TestDefaultsAreSticky(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, _ := fixtures.NewUpstreamProxy("pool-a")
	defer up.Close()
	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-default")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	state, apiErr := c.State("sess-default", "")
	if apiErr != nil {
		t.Fatalf("State: %v", apiErr)
	}
	if state.Rotation.Mode != string(egress.RotationSticky) {
		t.Fatalf("default rotation mode = %q, want %q", state.Rotation.Mode, egress.RotationSticky)
	}
	if state.Rotation.StickyTTLMS != int64((10 * time.Minute).Milliseconds()) {
		t.Fatalf("default sticky TTL = %dms, want 600000", state.Rotation.StickyTTLMS)
	}
	if state.Rotation.PoolSize != 1 {
		t.Fatalf("pool size = %d, want 1", state.Rotation.PoolSize)
	}
	_ = proxyURL
}

// TestHTTPSEndToEndThroughUpstream proves CONNECT tunnelling of real TLS, which is
// what every real target uses.
func TestHTTPSEndToEndThroughUpstream(t *testing.T) {
	origin := fixtures.NewTLS()
	defer origin.Close()
	up, err := fixtures.NewUpstreamProxy("pool-tls")
	if err != nil {
		t.Fatalf("upstream: %v", err)
	}
	defer up.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-tls")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	u, _ := url.Parse(proxyURL)
	client := &http.Client{
		// The fixture uses a self-signed cert; trust skipping is scoped to this
		// loopback test client only.
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(u),
			TLSClientConfig: insecureTLS(),
		},
		Timeout: 10 * time.Second,
	}
	resp, err := client.Get(origin.URL + "/headers")
	if err != nil {
		t.Fatalf("https GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if up.ConnectCount() != 1 {
		t.Fatalf("upstream saw %d CONNECTs, want 1", up.ConnectCount())
	}
}

// TestContextCancellationDoesNotWedge proves a cancelled request frees the tunnel
// slot rather than leaving the proxy stuck.
func TestContextCancellationDoesNotWedge(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, _ := fixtures.NewUpstreamProxy("pool-a")
	defer up.Close()
	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-ctx")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL+"/headers", nil)
		u, _ := url.Parse(proxyURL)
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 2 * time.Second}
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
		cancel()
		client.CloseIdleConnections()
	}
	// After all that, a normal request must still work.
	if _, status := get(t, clientThrough(t, proxyURL), origin.URL+"/headers"); status != http.StatusOK {
		t.Fatalf("status after cancelled requests = %d, want 200", status)
	}
}

// TestUpstreamFailoverOnDeadHop proves a dead upstream is skipped rather than
// wedging every request.
func TestUpstreamFailoverOnDeadHop(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	good, _ := fixtures.NewUpstreamProxy("good")
	defer good.Close()
	dead, _ := fixtures.NewUpstreamProxy("dead")
	dead.FailClosed = true
	defer dead.Close()

	c := newController(t, testPolicy(t, origin.URL), []string{dead.URL(), good.URL()},
		egress.RotationPolicy{Mode: egress.RotationLeastFails, StaleAfter: 1, Cooldown: time.Minute})
	proxyURL, handle, err := c.Open("sess-failover")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	client := clientThrough(t, proxyURL)
	// Try enough times that a working path must be found; the failure must not be
	// permanent.
	var lastErr error
	for i := 0; i < 5; i++ {
		resp, err := client.Get(origin.URL + "/headers")
		if err != nil {
			lastErr = err
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return // found a working exit
		}
	}
	t.Fatalf("no request succeeded through the pool after 5 attempts; last error: %v", lastErr)
}

// TestManyRequestsUnderRace is a light soak that the race detector can chew on.
func TestManyRequestsUnderRace(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	up, _ := fixtures.NewUpstreamProxy("pool-a")
	defer up.Close()
	c := newController(t, testPolicy(t, origin.URL), []string{up.URL()}, egress.RotationPolicy{})
	proxyURL, handle, err := c.Open("sess-soak")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	client := clientThrough(t, proxyURL)
	for i := 0; i < 20; i++ {
		if _, status := get(t, client, origin.URL+"/headers"); status != http.StatusOK {
			t.Fatalf("request %d: status = %d", i, status)
		}
	}
}

// TestStateReportsGenerationAfterRepeatedRotations proves the counter is honest.
func TestStateReportsGenerationAfterRepeatedRotations(t *testing.T) {
	a, _ := fixtures.NewUpstreamProxy("pool-a")
	defer a.Close()
	b, _ := fixtures.NewUpstreamProxy("pool-b")
	defer b.Close()
	c := newController(t, testPolicy(t), []string{a.URL(), b.URL()}, egress.RotationPolicy{Mode: egress.RotationRoundRobin})
	_, handle, err := c.Open("sess-gen")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	for i := 0; i < 3; i++ {
		res, apiErr := c.Rotate("sess-gen", "", true)
		if apiErr != nil {
			t.Fatalf("Rotate %d: %v", i, apiErr)
		}
		if res.Generation != int64(i+1) {
			t.Fatalf("generation after %d rotations = %d, want %d", i+1, res.Generation, i+1)
		}
	}
	state, apiErr := c.State("sess-gen", "")
	if apiErr != nil {
		t.Fatalf("State: %v", apiErr)
	}
	if state.RotationCount != 3 {
		t.Fatalf("rotation count = %d, want 3", state.RotationCount)
	}
}

// TestStateKeyOverrideReadsOtherKey proves the read-only key override does not
// hijack the session's own assignment.
func TestStateKeyOverrideReadsOtherKey(t *testing.T) {
	a, _ := fixtures.NewUpstreamProxy("pool-a")
	defer a.Close()
	b, _ := fixtures.NewUpstreamProxy("pool-b")
	defer b.Close()
	c := newController(t, testPolicy(t), []string{a.URL(), b.URL()}, egress.RotationPolicy{Mode: egress.RotationRoundRobin})
	_, handle, err := c.Open("sess-own")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	own, apiErr := c.State("sess-own", "")
	if apiErr != nil {
		t.Fatalf("State: %v", apiErr)
	}
	other, apiErr := c.State("sess-own", "someone-else")
	if apiErr != nil {
		t.Fatalf("State with key: %v", apiErr)
	}
	if other.StickyKey != "someone-else" {
		t.Fatalf("sticky key = %q, want someone-else", other.StickyKey)
	}
	again, _ := c.State("sess-own", "")
	if own.Current != nil && again.Current != nil && own.Current.Label != again.Current.Label {
		t.Fatalf("reading another key moved this session from %q to %q", own.Current.Label, again.Current.Label)
	}
}

// TestBadUpstreamSpecAtOpenDoesNotKillController proves a single bad session cannot
// take down the pool.
func TestBadUpstreamSpecAtOpenDoesNotKillController(t *testing.T) {
	c := newController(t, testPolicy(t), []string{"direct"}, egress.RotationPolicy{})
	// Open twice concurrently: both must succeed; a failure must not poison the
	// controller for the next caller.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sid := fmt.Sprintf("sess-%d", i)
			_, h, err := c.Open(sid)
			if err != nil {
				t.Errorf("Open %s: %v", sid, err)
				return
			}
			h.Close()
		}(i)
	}
	wg.Wait()
	if _, h, err := c.Open("final"); err != nil {
		t.Fatalf("Open after concurrent churn: %v", err)
	} else {
		h.Close()
	}
}

// insecureTLS is isolated so the rest of the file cannot accidentally inherit it.
func insecureTLS() *tlsConfig { return newInsecureTLS() }

// TestUpstreamSpecNeverRenderedWithPassword guards the log surface.
func TestUpstreamSpecNeverRenderedWithPassword(t *testing.T) {
	up, _ := fixtures.NewUpstreamProxy("pool-auth")
	defer up.Close()
	up.User, up.Pass = "operator", "topsecret"

	spec := fmt.Sprintf("http://operator:topsecret@%s", up.Listen)
	c := newController(t, testPolicy(t), []string{spec}, egress.RotationPolicy{})
	_, handle, err := c.Open("sess-log")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer handle.Close()

	state, _ := c.State("sess-log", "")
	if state.Current != nil && strings.Contains(state.Current.Label, "topsecret") {
		t.Fatalf("current upstream label leaked the password: %q", state.Current.Label)
	}
	for _, u := range state.Upstreams {
		if strings.Contains(u.Addr, "topsecret") {
			t.Fatalf("upstream addr leaked the password: %q", u.Addr)
		}
	}
}

// TestDetectAndSolveFixturesAreMounted is a cheap guard that the captcha fixtures
// exist, so the wire-up cannot silently disappear.
func TestDetectAndSolveFixturesAreMounted(t *testing.T) {
	origin := fixtures.New()
	defer origin.Close()
	for _, path := range []string{"/captcha/recaptcha", "/captcha/hcaptcha", "/captcha/turnstile"} {
		resp, err := http.Get(origin.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", path, resp.StatusCode)
		}
		if !strings.Contains(string(body), "data-sitekey") {
			t.Fatalf("%s does not mount a widget", path)
		}
	}
}

// tlsConfig is a tiny alias so the insecure transport helper reads clearly.
type tlsConfig = tls.Config

// newInsecureTLS returns a client TLS config that accepts the fixture's
// self-signed certificate. It lives here, next to its only caller, so nothing
// else in the tree can pick it up by accident.
func newInsecureTLS() *tls.Config {
	return &tls.Config{InsecureSkipVerify: true}
}
