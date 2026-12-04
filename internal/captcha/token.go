package captcha

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// pollInterval is the response-field polling cadence required by the contract.
const pollInterval = 250 * time.Millisecond

// defaultPassThrough is the budget for the no-input strategies. If an
// already-solved widget or a headless-friendly variant is going to hand us a
// token, it does so quickly; beyond this we move to synthetic input rather than
// burning the interactive budget on polling.
const defaultPassThrough = 20 * time.Second

// defaultInteractive is the full interactive budget.
const defaultInteractive = 90 * time.Second

// tokenExpr reads the strongest response value present anywhere in the document,
// including open shadow roots. It is parameterised by field names so one
// expression serves every family.
const tokenExprTemplate = `(function(names){
	var best = "";
	function consider(v){ if (typeof v === "string" && v.length > best.length) best = v; }
	for (var i = 0; i < names.length; i++) {
		var els = document.querySelectorAll('[name="' + names[i] + '"]');
		for (var j = 0; j < els.length; j++) { consider(els[j].value); }
	}
	// Some integrations keep the field only inside a widget shadow root.
	try {
		var hosts = document.querySelectorAll("body *");
		for (var k = 0; k < hosts.length && k < 2000; k++) {
			var sr = hosts[k].shadowRoot;
			if (!sr) continue;
			for (var i2 = 0; i2 < names.length; i2++) {
				var inner = sr.querySelectorAll('[name="' + names[i2] + '"]');
				for (var j2 = 0; j2 < inner.length; j2++) { consider(inner[j2].value); }
			}
		}
	} catch (e) {}
	// hCaptcha/Turnstile also expose a getter on their global.
	try {
		if (window.hcaptcha && typeof window.hcaptcha.getResponse === "function") {
			consider(window.hcaptcha.getResponse());
		}
	} catch (e) {}
	return best;
})(%s)`

// tokenExpr builds the token reader for the given field names.
func tokenExpr(names []string) string {
	enc, _ := json.Marshal(names)
	return fmt.Sprintf(tokenExprTemplate, string(enc))
}

// readToken returns the current response token for a family, or "".
func readToken(ctx context.Context, page CDPPage, f Family) (string, error) {
	names := allTokenFields()
	if n := tokenField(f); n != "" {
		names = append([]string{n}, names...)
	}
	var tok string
	if apiErr := page.Evaluate(ctx, tokenExpr(names), &tok); apiErr != nil {
		return "", apiErr
	}
	return strings.TrimSpace(tok), nil
}

// pollToken polls the response field every 250ms until it fills, the deadline
// passes, or ctx is cancelled. It returns the last non-empty value seen.
func pollToken(ctx context.Context, page CDPPage, f Family, budget time.Duration, nap func(context.Context, time.Duration) error) (string, error) {
	deadline := time.Now().Add(budget)
	var last string
	for {
		tok, err := readToken(ctx, page, f)
		if err != nil {
			return last, err
		}
		if tok != "" {
			return tok, nil
		}
		last = tok
		if time.Now().After(deadline) {
			return last, nil
		}
		wait := pollInterval
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if wait <= 0 {
			return last, nil
		}
		if err := nap(ctx, wait); err != nil {
			return last, err
		}
	}
}

// executeExprTemplate invokes the widget's own programmatic entry point. Every
// call is wrapped so a site that renamed or stubbed the global yields
// {ok:false, err:...} instead of throwing into the CDP exception channel.
const executeExprTemplate = `(function(family, sitekey, action){
	var res = {ok:false, how:"", err:""};
	try {
		if (family === "recaptcha-v2" || family === "recaptcha-v3") {
			var g = window.grecaptcha;
			if (g && g.enterprise && typeof g.enterprise.execute === "function") { g = g.enterprise; }
			if (!g || typeof g.execute !== "function") { res.err = "no grecaptcha"; return JSON.stringify(res); }
			if (typeof g.ready === "function") {
				try { g.ready(function(){}); } catch (e) {}
			}
			var cfg = window.___grecaptcha_cfg;
			var ids = [];
			if (cfg && cfg.clients) { ids = Object.keys(cfg.clients); }
			if (family === "recaptcha-v3" && sitekey) {
				var pr = action
					? g.execute(sitekey, {action: action})
					: g.execute(sitekey);
				res.ok = true; res.how = "execute(sitekey)";
				if (pr && typeof pr.then === "function") { pr.then(function(t){ res.token = String(t || ""); }); }
				return JSON.stringify(res);
			}
			for (var i = 0; i < ids.length; i++) {
				try { g.execute(ids[i]); res.ok = true; res.how = "execute(id=" + ids[i] + ")"; break; } catch (e) { res.err = String(e); }
			}
			if (!res.ok && sitekey) {
				try { g.execute(sitekey); res.ok = true; res.how = "execute(sitekey)"; } catch (e) { res.err = String(e); }
			}
			return JSON.stringify(res);
		}
		if (family === "hcaptcha") {
			var h = window.hcaptcha;
			if (!h || typeof h.execute !== "function") { res.err = "no hcaptcha"; return JSON.stringify(res); }
			try {
				var p2 = h.execute();
				res.ok = true; res.how = "hcaptcha.execute()";
				if (p2 && typeof p2.then === "function") { p2.then(function(r){ res.token = String((r && r.response) || ""); }); }
				return JSON.stringify(res);
			} catch (e) {
				try {
					var p3 = h.execute(null, {async: true});
					res.ok = true; res.how = "hcaptcha.execute(null,{async})";
					if (p3 && typeof p3.then === "function") { p3.then(function(r){ res.token = String((r && r.response) || ""); }); }
					return JSON.stringify(res);
				} catch (e2) { res.err = String(e2); }
			}
			return JSON.stringify(res);
		}
		if (family === "turnstile") {
			var t = window.turnstile;
			if (!t || typeof t.execute !== "function") { res.err = "no turnstile"; return JSON.stringify(res); }
			var el = document.querySelector("[data-sitekey]") || document.querySelector(".cf-turnstile") || document.querySelector("#cf-turnstile");
			try {
				var p4 = t.execute(el);
				res.ok = true; res.how = "turnstile.execute(el)";
				if (p4 && typeof p4.then === "function") { p4.then(function(tok){ res.token = String(tok || ""); }); }
			} catch (e) {
				try { t.execute(); res.ok = true; res.how = "turnstile.execute()"; } catch (e2) { res.err = String(e2); }
			}
			return JSON.stringify(res);
		}
		res.err = "unknown family";
	} catch (outer) { res.err = String(outer); }
	return JSON.stringify(res);
})(%s, %s, %s)`

// executeOutcome is the decoded result of executeExprTemplate.
type executeOutcome struct {
	OK    bool   `json:"ok"`
	How   string `json:"how"`
	Err   string `json:"err"`
	Token string `json:"token"`
}

// triggerExecute asks the widget to solve itself programmatically.
func triggerExecute(ctx context.Context, page CDPPage, det Detection) (executeOutcome, error) {
	expr := fmt.Sprintf(executeExprTemplate,
		jsonString(string(det.Family)), jsonString(det.Sitekey), jsonString(det.Action))
	var raw string
	var out executeOutcome
	if apiErr := page.Evaluate(ctx, expr, &raw); apiErr != nil {
		return out, apiErr
	}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out, nil
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
