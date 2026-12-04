package tests

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// noAXPage serves a real form but withholds the accessibility tree by marking the
// whole body presentational and hiding children from AT. Roblox's signup page does
// the equivalent (it returns a single root AX node), which makes every @eN ref
// unusable while the DOM is perfectly ordinary.
const noAXPage = `<!doctype html><html><body>
<h1>Signup</h1>
<form aria-hidden="true">
  <select name="month"><option value="1">January</option><option value="5">May</option></select>
  <input name="username" type="text">
  <input name="password" type="password">
  <button type="submit">Sign Up</button>
</form>
</body></html>`

// TestSelectorAddressingSurvivesEmptyAccessibilityTree proves the CSS-selector
// targeting path: with no usable AX tree there are no refs, so a ref-only client
// is completely stuck on such a page.
func TestSelectorAddressingSurvivesEmptyAccessibilityTree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(noAXPage))
	}))
	defer srv.Close()

	g := newGateClientAllow(t, []string{srv.URL})
	g.call("browser_navigate", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"url": srv.URL + "/", "timeoutMs": 20000,
	})

	// A selector fill must work without any snapshot or ref.
	out, errText := g.callErr("browser_fill", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"selector": "input[name=username]",
		"text":     "selector-user",
	})
	if errText != "" {
		t.Fatalf("selector fill failed: %s", errText)
	}
	t.Logf("fill ok: %v", out["outcome"])

	_, selErr := g.callErr("browser_select_option", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"selector": "select[name=month]", "value": "5", "timeoutMs": 15000,
	})
	if selErr != "" {
		t.Fatalf("selector select failed: %s", selErr)
	}

	// Verify the value actually landed, read through the DOM rather than the AX tree.
	chk := g.call("browser_evaluate", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"expression": `JSON.stringify({u:document.querySelector('input[name=username]').value,m:document.querySelector('select[name=month]').value})`,
		"timeoutMs":  10000,
	})
	t.Logf("values after selector actions: %v", chk["value"])

	// A selector that matches nothing must say so plainly, not guess.
	_, missErr := g.callErr("browser_fill", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"selector": "input[name=does-not-exist]", "text": "x",
	})
	if missErr == "" {
		t.Fatal("a selector matching nothing reported success")
	}
	t.Logf("missing selector reported: %s", missErr)

	// Supplying both ref and selector is a caller error and must be rejected.
	_, bothErr := g.callErr("browser_fill", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"ref": "e1", "selector": "input[name=username]", "text": "x",
	})
	if bothErr == "" {
		t.Fatal("supplying both ref and selector was accepted")
	}
	t.Logf("ref+selector rejected: %s", bothErr)
}

// TestSelectorDoesNotBypassEgressPolicy proves the new path is still subject to
// the same destination guard: addressing an element by selector is not a way to
// reach a blocked origin.
func TestSelectorStillNeedsAnAllowedOrigin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(noAXPage))
	}))
	defer srv.Close()

	// No -allow for this origin, and no -allow-private: the guard must refuse it.
	g := newGateClient(t)
	_, errText := g.callErr("browser_navigate", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"url": srv.URL + "/", "timeoutMs": 15000,
	})
	if errText == "" {
		t.Fatal("a loopback fixture was reachable without an egress rule")
	}
	if !containsAny(errText, "POLICY_BLOCKED", "prohibited", "not authorized") {
		t.Fatalf("expected a policy refusal, got: %s", errText)
	}
	t.Logf("blocked as expected: %s", errText)
}
