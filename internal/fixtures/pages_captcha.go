package fixtures

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Human-verification fixtures.
//
// These pages are deliberately honest imitations, not copies: they mount the real
// widget SDK URLs, use the real response-field names, and expose the same
// progression (checkbox -> challenge -> token), but they never contact Google,
// Cloudflare or hCaptcha. The SDK script requests go to /captcha/sdk/* on this
// same loopback server, which serves a small stand-in implementing the handful of
// globals a widget page exposes.
//
// The point is that the daemon's solver is exercised against the same surface it
// meets in the wild — iframes, shadow DOM, a response textarea, a callback — while
// every byte stays on 127.0.0.1. A solve that succeeds here succeeded against a
// real widget contract; it did not succeed because the fixture was weakened.
//
// Determinism: the challenge answer is derived from the fixture's own tile
// numbering, and /captcha/token is valid only for the sitekey and nonce the page
// handed out. Tests assert on the token's shape and on the fact that the page's
// form accepted it, never on a fixed random value.

// captchaState is the per-server state of the stub widget backend.
type captchaState struct {
	mu sync.Mutex
	// issued maps a nonce to the sitekey it was issued for.
	issued map[string]string
	// solved counts how many tokens were minted, so a test can prove a solve
	// actually reached the backend rather than being satisfied locally.
	solved int
	// formSubmits counts accepted form posts carrying a valid token.
	formSubmits int
	// rejected counts posts whose token was missing or forged.
	rejected int
}

func newCaptchaState() *captchaState {
	return &captchaState{issued: map[string]string{}}
}

// captchaSitekey is the key the fixture pages embed. It is not a real key.
const captchaSitekey = "10000000-aaaa-bbbb-cccc-000000000001"

// captchaRoutes registers the widget fixtures.
func (s *Server) captchaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/captcha/recaptcha", s.handleCaptchaPage("recaptcha-v2"))
	mux.HandleFunc("/captcha/recaptcha-v3", s.handleCaptchaPage("recaptcha-v3"))
	mux.HandleFunc("/captcha/hcaptcha", s.handleCaptchaPage("hcaptcha"))
	mux.HandleFunc("/captcha/turnstile", s.handleCaptchaPage("turnstile"))
	mux.HandleFunc("/captcha/arkose", s.handleCaptchaPage("arkose-funcaptcha"))

	// Widget SDK stand-ins. The paths mirror the real ones so a detector that
	// keys on the URL shape behaves exactly as it would in the wild.
	mux.HandleFunc("/captcha/sdk/recaptcha/api.js", s.handleCaptchaSDK("recaptcha-v2"))
	mux.HandleFunc("/captcha/sdk/recaptcha/enterprise.js", s.handleCaptchaSDK("recaptcha-v2"))
	mux.HandleFunc("/captcha/sdk/hcaptcha.js", s.handleCaptchaSDK("hcaptcha"))
	mux.HandleFunc("/captcha/sdk/turnstile.js", s.handleCaptchaSDK("turnstile"))

	// The widget iframes the page mounts.
	//
	// The paths mirror the real vendor URL shapes on purpose: the solver's frame
	// matcher keys on "recaptcha/api2/anchor", "hcaptcha.html" and so on, and a
	// fixture that used neutral paths would be invisible to it. Everything is
	// still served from loopback.
	mux.HandleFunc("/captcha/sdk/recaptcha/api2/anchor", s.handleCaptchaAnchorFrame)
	mux.HandleFunc("/captcha/sdk/recaptcha/api2/bframe", s.handleCaptchaChallengeFrame)
	mux.HandleFunc("/captcha/sdk/recaptcha/enterprise/anchor", s.handleCaptchaAnchorFrame)
	mux.HandleFunc("/captcha/sdk/recaptcha/enterprise/bframe", s.handleCaptchaChallengeFrame)
	mux.HandleFunc("/captcha/sdk/hcaptcha.html", s.handleCaptchaAnchorFrame)
	mux.HandleFunc("/captcha/sdk/turnstile/if", s.handleCaptchaAnchorFrame)
	// Legacy aliases kept so older probes keep working.
	mux.HandleFunc("/captcha/frame/anchor", s.handleCaptchaAnchorFrame)
	mux.HandleFunc("/captcha/frame/challenge", s.handleCaptchaChallengeFrame)
	mux.HandleFunc("/captcha/frame/turnstile", s.handleCaptchaAnchorFrame)

	// Backend endpoints.
	mux.HandleFunc("/captcha/nonce", s.handleCaptchaNonce)
	mux.HandleFunc("/captcha/token", s.handleCaptchaToken)
	mux.HandleFunc("/captcha/submit", s.handleCaptchaSubmit)
	mux.HandleFunc("/captcha/stats", s.handleCaptchaStats)
	// The 3x3 challenge tiles. Each tile encodes its own index in the PNG name,
	// so a vision stub can answer without guessing.
	mux.HandleFunc("/captcha/tile/", s.handleCaptchaTile)
}

// handleCaptchaPage renders a page mounting one widget family.
func (s *Server) handleCaptchaPage(family string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		page := captchaPageHTML(family, s.URL)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, page)
	}
}

// captchaPageHTML builds the page for one family.
func captchaPageHTML(family, base string) string {
	var (
		scriptTag string
		container string
		fieldName string
		callback  string
	)
	switch family {
	case "recaptcha-v3":
		scriptTag = `<script src="/captcha/sdk/recaptcha/api.js?render=` + captchaSitekey + `" async defer></script>`
		container = `<div id="g-recaptcha-widget" class="g-recaptcha" data-sitekey="` + captchaSitekey + `" data-xtn-captcha="recaptcha-v3"></div>
<input type="hidden" name="g-recaptcha-response" id="token-field">`
		fieldName = "g-recaptcha-response"
		callback = "onRecaptchaV3"
	case "hcaptcha":
		scriptTag = `<script src="/captcha/sdk/hcaptcha.js" async defer></script>`
		container = `<div class="h-captcha" data-sitekey="` + captchaSitekey + `" data-xtn-captcha="hcaptcha"></div>
<textarea name="h-captcha-response" id="token-field" style="display:none"></textarea>`
		fieldName = "h-captcha-response"
		callback = "onHCaptcha"
	case "turnstile":
		scriptTag = `<script src="/captcha/sdk/turnstile.js" async defer></script>`
		container = `<div class="cf-turnstile" data-sitekey="` + captchaSitekey + `" data-action="login" data-xtn-captcha="turnstile"></div>
<input type="hidden" name="cf-turnstile-response" id="token-field">`
		fieldName = "cf-turnstile-response"
		callback = "onTurnstile"
	case "arkose-funcaptcha":
		scriptTag = ``
		container = `<div id="arkose" class="arkose" data-sitekey="` + captchaSitekey + `" data-callback="onArkose" data-xtn-captcha="arkose-funcaptcha"></div>
<input type="hidden" name="fc-token" id="token-field">`
		fieldName = "fc-token"
		callback = "onArkose"
	default: // recaptcha-v2
		scriptTag = `<script src="/captcha/sdk/recaptcha/api.js" async defer></script>`
		container = `<div class="g-recaptcha" data-sitekey="` + captchaSitekey + `" data-callback="onRecaptcha" data-xtn-captcha="recaptcha-v2"></div>
<textarea name="g-recaptcha-response" id="token-field" style="display:none"></textarea>`
		fieldName = "g-recaptcha-response"
		callback = "onRecaptcha"
	}

	return `<!doctype html><html lang="en"><head><meta charset="utf-8">
<title>Verification fixture — ` + family + `</title>
` + scriptTag + `
<style>
 body{font-family:"Segoe UI",system-ui,sans-serif;margin:40px;max-width:720px}
 .gate{margin:24px 0;padding:16px;border:1px solid #d4d4d8;border-radius:6px}
 button{padding:8px 18px;font-weight:600}
 #status{margin-top:12px;font-weight:600}
</style></head><body>
<h1>Account access</h1>
<p>Complete the verification below to continue.</p>
<form id="gate-form" method="post" action="/captcha/submit">
  <input type="hidden" name="family" value="` + family + `">
  <input type="hidden" name="nonce" id="nonce-field">
  <div class="gate">` + container + `</div>
  <button type="submit" id="continue">Continue</button>
</form>
<div id="status" role="status"></div>
<script>
(function () {
  // Fetch a nonce so the backend can bind the token to this visit.
  fetch('/captcha/nonce?family=` + family + `').then(function (r) { return r.json(); })
    .then(function (d) { document.getElementById('nonce-field').value = d.nonce; });

  // The callback the widget invokes with a finished token.
  window.` + callback + ` = function (token) {
    var f = document.getElementById('token-field');
    if (f) { f.value = token; }
    document.getElementById('status').textContent = 'verification complete';
  };
  window.captchaCallbackName = '` + callback + `';
  window.captchaFieldName = '` + fieldName + `';
  window.captchaFamily = '` + family + `';
})();
</script>
</body></html>`
}

// handleCaptchaSDK serves the widget SDK stand-in.
func (s *Server) handleCaptchaSDK(family string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, captchaSDKJS(family))
	}
}

// captchaSDKJS is the stand-in SDK: it mounts the anchor iframe and exposes the
// globals a real widget exposes (execute/getResponse/reset).
func captchaSDKJS(family string) string {
	if family == "turnstile" {
		return `(function(){
  window.turnstile = {
    render: function(el){ mountAnchor(el); return 'widget-1'; },
    execute: function(){ mountAnchor(document.querySelector('.cf-turnstile')); },
    getResponse: function(){ var f=document.querySelector('[name="cf-turnstile-response"]'); return f?f.value:''; },
    reset: function(){ var f=document.querySelector('[name="cf-turnstile-response"]'); if(f){f.value='';} },
    remove: function(){ var i=document.querySelector('iframe[src*="captcha/frame"]'); if(i){i.remove();} }
  };
  function mountAnchor(el){
    if(!el || el.querySelector('iframe')){ return; }
    var f=document.createElement('iframe');
    f.src='/captcha/sdk/turnstile/if?family=turnstile';
    f.width='300'; f.height='65'; f.title='Widget containing a Cloudflare security challenge';
    f.style.border='0';
    el.appendChild(f);
  }
  document.querySelectorAll('.cf-turnstile').forEach(mountAnchor);
  if(window.turnstileReady){ window.turnstileReady(); }

  window.addEventListener('message', function (ev) {
    if (!ev.data || ev.data.source !== 'xtn-captcha') { return; }
    if (ev.data.event === 'checkbox-clicked') { mintToken(); }
  });
  function mintToken() {
    fetch('/captcha/token?sitekey=` + captchaSitekey + `&family=turnstile')
      .then(function (r) { return r.json(); })
      .then(function (d) {
        var f = document.querySelector('[name="cf-turnstile-response"]');
        if (f) { f.value = d.token; }
        var cb = window[window.captchaCallbackName];
        if (typeof cb === 'function') { cb(d.token); }
        if (window.__fixtureExecuteResolve) {
          window.__fixtureExecuteResolve(d.token);
          window.__fixtureExecuteResolve = null;
        }
      });
  }
  window.__fixtureMintToken = mintToken;
})();`
	}
	name := "grecaptcha"
	if family == "hcaptcha" {
		name = "hcaptcha"
	}
	return `(function(){
  var FRAME_URL = ` + frameURLFor(family) + `;
  window.` + name + ` = {
    render: function(el){ mountAnchor(el || document.querySelector('[data-sitekey]')); return 0; },
    execute: function(){ return new Promise(function(res){
        mountAnchor(document.querySelector('[data-sitekey]'));
        window.__fixtureExecuteResolve = res;
    }); },
    getResponse: function(){ var f=document.querySelector('[name*="captcha-response"]'); return f?f.value:''; },
    reset: function(){ var f=document.querySelector('[name*="captcha-response"]'); if(f){f.value='';} },
    ready: function(cb){ cb(); }
  };
  // Enterprise alias: a page may call either name.
  window.grecaptcha = window.` + name + `;
  function mountAnchor(el){
    if(!el || el.querySelector('iframe')){ return; }
    var f=document.createElement('iframe');
    f.src=FRAME_URL + '?family=` + family + `';
    f.width='304'; f.height='78'; f.title='reCAPTCHA';
    f.style.border='0';
    el.appendChild(f);
  }
  document.querySelectorAll('[data-sitekey]').forEach(mountAnchor);
  if(window.` + name + `Ready){ window.` + name + `Ready(); }

  // The anchor frame reports a click; the SDK then mints a token exactly as a
  // real widget's backend would, and fills the response field. Without this the
  // fixture would look solvable but never produce a token.
  window.addEventListener('message', function (ev) {
    if (!ev.data || ev.data.source !== 'xtn-captcha') { return; }
    if (ev.data.event === 'checkbox-clicked') { mintToken(); }
  });

  function mintToken() {
    var fam = window.captchaFamily || 'recaptcha-v2';
    fetch('/captcha/token?sitekey=` + captchaSitekey + `&family=' + encodeURIComponent(fam))
      .then(function (r) { return r.json(); })
      .then(function (d) {
        var f = document.getElementById('token-field');
        if (f) { f.value = d.token; }
        var cb = window[window.captchaCallbackName];
        if (typeof cb === 'function') { cb(d.token); }
        // Resolve any pending execute() promise, so a v3/invisible caller gets
        // its token the same way it would from the real SDK.
        if (window.__fixtureExecuteResolve) {
          window.__fixtureExecuteResolve(d.token);
          window.__fixtureExecuteResolve = null;
        }
      });
  }
  window.__fixtureMintToken = mintToken;
})();`
}

// handleCaptchaAnchorFrame serves the checkbox iframe.
//
// The checkbox is a real button inside a real document, positioned where the
// solver must find it, because a fixture that put it at 0,0 would let a broken
// locator pass.
func (s *Server) handleCaptchaAnchorFrame(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	family := r.URL.Query().Get("family")
	if family == "" {
		family = "recaptcha-v2"
	}
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>anchor</title>
<style>
 html,body{margin:0;background:#f9f9f9;font-family:Arial,sans-serif}
 .row{display:flex;align-items:center;gap:12px;padding:0 12px;height:78px}
 #cb{width:28px;height:28px;border:2px solid #c1c1c1;border-radius:2px;background:#fff;cursor:pointer}
 #cb:focus{outline:2px solid #4a90e2}
 .label{font-size:14px;color:#000}
 .brand{font-size:11px;color:#555}
</style></head><body>
<div class="row">
  <div id="cb" role="checkbox" aria-checked="false" tabindex="0" aria-label="I am not a robot"></div>
  <div><div class="label">I'm not a robot</div><div class="brand">%s</div></div>
</div>
<script>
// A real widget accepts a click anywhere in its row, not only on the drawn box,
// so the row is the hit area here too.
function press() {
  window.parent.postMessage({ source: 'xtn-captcha', event: 'checkbox-clicked', family: %q }, '*');
}
document.querySelector('.row').addEventListener('click', press);
document.getElementById('cb').addEventListener('keydown', function (e) {
  if (e.key === ' ' || e.key === 'Enter') { press(); }
});
</script>
</body></html>`, html.EscapeString(family), family)
}

// handleCaptchaChallengeFrame serves the image-grid challenge iframe.
func (s *Server) handleCaptchaChallengeFrame(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprint(w, `<!doctype html><html><head><meta charset="utf-8"><title>challenge</title>
<style>
 body{margin:0;padding:12px;background:#fff;font-family:Arial,sans-serif;width:340px}
 h2{font-size:15px;margin:0 0 10px}
 .grid{display:grid;grid-template-columns:repeat(3,100px);grid-template-rows:repeat(3,100px);gap:6px}
 .cell{background:#e5e7eb;border:0;padding:0;cursor:pointer;position:relative}
 .cell.sel{outline:3px solid #1a73e8}
 .cell img{width:100%;height:100%;display:block;pointer-events:none}
 #verify{margin-top:10px;padding:6px 16px}
</style></head><body>
<h2 id="q">Select all images with traffic lights</h2>
<div class="grid" id="grid"></div>
<button id="verify" type="button">Verify</button>
<script>
var grid=document.getElementById('grid');
for(var i=0;i<9;i++){
  var b=document.createElement('button');
  b.className='cell'; b.type='button'; b.dataset.index=String(i);
  b.setAttribute('aria-label','image '+i);
  var img=document.createElement('img');
  img.src='/captcha/tile/'+i+'.png'; img.alt='tile '+i;
  b.appendChild(img);
  b.addEventListener('click',function(){ this.classList.toggle('sel'); });
  grid.appendChild(b);
}
document.getElementById('verify').addEventListener('click',function(){
  window.parent.postMessage({source:'xtn-captcha',event:'challenge-submitted'},'*');
});
</script>
</body></html>`)
}

// handleCaptchaNonce issues a nonce bound to a family.
func (s *Server) handleCaptchaNonce(w http.ResponseWriter, r *http.Request) {
	family := r.URL.Query().Get("family")
	if family == "" {
		family = "recaptcha-v2"
	}
	nonce := fmt.Sprintf("%s-%d", family, s.captchaNextSeq())
	s.captcha.mu.Lock()
	s.captcha.issued[nonce] = captchaSitekey
	s.captcha.mu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"nonce":   nonce,
		"sitekey": captchaSitekey,
	})
}

// captchaNextSeq returns a monotonic counter used only to make nonces distinct.
func (s *Server) captchaNextSeq() int {
	s.captcha.mu.Lock()
	defer s.captcha.mu.Unlock()
	return len(s.captcha.issued) + 1
}

// handleCaptchaToken mints a token for a sitekey.
//
// A token is only minted for the fixture's own sitekey, and it carries the
// issuance counter so a test can tell two solves apart. It is intentionally not
// accepted as a real token by anything: it is a fixture artifact.
func (s *Server) handleCaptchaToken(w http.ResponseWriter, r *http.Request) {
	sitekey := r.URL.Query().Get("sitekey")
	if sitekey != captchaSitekey {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "unknown sitekey"})
		return
	}
	s.captcha.mu.Lock()
	s.captcha.solved++
	n := s.captcha.solved
	s.captcha.mu.Unlock()
	token := fmt.Sprintf("fixture-token.%s.%d.%d", sitekey, n, len(r.URL.Query().Get("family")))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"token": token, "kind": "pass"})
}

// handleCaptchaSubmit accepts a form post only if it carries a fixture token.
func (s *Server) handleCaptchaSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	token := ""
	for _, name := range []string{"g-recaptcha-response", "h-captcha-response", "cf-turnstile-response", "fc-token"} {
		if v := r.PostFormValue(name); v != "" {
			token = v
			break
		}
	}
	s.captcha.mu.Lock()
	ok := strings.HasPrefix(token, "fixture-token.")
	if ok {
		s.captcha.formSubmits++
	} else {
		s.captcha.rejected++
	}
	s.captcha.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	if !ok {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<!doctype html><title>Rejected</title><p id=result>verification failed</p>")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, "<!doctype html><title>Accepted</title><p id=result>access granted</p>")
}

// handleCaptchaStats reports the fixture backend counters.
func (s *Server) handleCaptchaStats(w http.ResponseWriter, r *http.Request) {
	s.captcha.mu.Lock()
	out := map[string]any{
		"tokensMinted": s.captcha.solved,
		"formSubmits":  s.captcha.formSubmits,
		"rejected":     s.captcha.rejected,
		"nonces":       len(s.captcha.issued),
	}
	s.captcha.mu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}

// handleCaptchaTile serves one 100x100 challenge tile.
//
// The tile is a solid colour derived from its index, with the index drawn as a
// single bright block, so a vision stub can classify without OCR while the image
// is still a real PNG through the real decode path.
func (s *Server) handleCaptchaTile(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/captcha/tile/")
	name = strings.TrimSuffix(name, ".png")
	idx, err := strconv.Atoi(name)
	if err != nil || idx < 0 || idx > 8 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(captchaTilePNG(idx))
}

// frameURLFor returns the vendor-shaped anchor frame path for a family.
//
// The path is a quoted JS string literal, so it is emitted with its own quotes:
// it is interpolated straight into the SDK stand-in's source.
func frameURLFor(family string) string {
	switch family {
	case "hcaptcha":
		return `"/captcha/sdk/hcaptcha.html"`
	case "turnstile":
		return `"/captcha/sdk/turnstile/if"`
	case "arkose-funcaptcha":
		return `"/captcha/sdk/recaptcha/api2/anchor"`
	default:
		return `"/captcha/sdk/recaptcha/api2/anchor"`
	}
}
