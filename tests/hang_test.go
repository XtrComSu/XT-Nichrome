package tests

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// spinPage pins its own event loop for a bounded time, which is exactly what a
// site-side infinite loop looks like to the outside: the renderer keeps running
// but never returns to servicing commands.
const spinPage = `<!doctype html><html><body><h1>spin</h1><script>
window.spin = function (ms) { var t = Date.now(); while (Date.now() - t < (ms || 60000)) {} };
</script></body></html>`

// TestHungPageIsDiagnosedAndSurvived proves two things a stuck page used to break:
//
//  1. the failure is reported as BROWSER_HUNG rather than a bare TIMEOUT, because
//     only one of those is worth retrying; and
//  2. the browser itself stays usable — a new tab can still be created. Before
//     the CDP write deadline, the first hung page blocked the transport while
//     holding the write lock and made every later command queue forever.
func TestHungPageIsDiagnosedAndSurvived(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(spinPage))
	}))
	defer srv.Close()

	g := newGateClientAllow(t, []string{srv.URL})
	g.call("browser_navigate", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"url": srv.URL + "/", "timeoutMs": 20000,
	})

	// Start the spin with a short client deadline so the server-side probe runs.
	out, errText := g.callErr("browser_evaluate", map[string]any{
		"sessionId": g.sid, "tabId": g.tid,
		"expression": "(function(){ window.spin(60000); return 'done'; })()",
		"timeoutMs":  4000,
	})
	if errText == "" {
		t.Fatalf("a page spinning in its own loop reported success: %v", out)
	}
	t.Logf("hung page reported: %s", errText)
	if !containsAny(errText, "BROWSER_HUNG", "stopped responding") {
		t.Fatalf("expected a hung-browser diagnosis, got: %s", errText)
	}

	// The decisive part: the browser must still accept new work.
	nt := g.call("browser_open_tab", map[string]any{"sessionId": g.sid})
	newTab := firstString(nt, "tabId", "id")
	if newTab == "" {
		t.Fatalf("the browser stopped accepting new tabs after a hung page: %v", nt)
	}
	t.Logf("browser survived the hang and opened %s", newTab)

	// And the daemon still reports healthy.
	h := g.call("browser_ready", map[string]any{})
	t.Logf("ready after hang: %v", h)
}

// containsAny reports whether s contains any of the needles, case-insensitively.
func containsAny(s string, needles ...string) bool {
	low := strings.ToLower(s)
	for _, n := range needles {
		if strings.Contains(low, strings.ToLower(n)) {
			return true
		}
	}
	return false
}
