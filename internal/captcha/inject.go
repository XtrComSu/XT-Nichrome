package captcha

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// injectTemplate installs a token into the page for one family.
//
// It always ends in a state a form submission can use:
//   - the family's response field exists  -> value set, input/change dispatched;
//   - the widget exposes a callback        -> callback invoked with the token;
//   - the widget exposes a getter shim     -> getter overridden to return it;
//   - nothing exists                       -> a hidden input with the family's
//     canonical name is created and appended, so a
//     server-side check still finds a value.
//
// Every step is individually guarded: a page that stubbed ___grecaptcha_cfg must
// not prevent the hidden-input fallback from running.
const injectTemplate = `(function(family, field, token){
	var report = {field:field, mode:"", steps:[], fieldFound:false, callbackCalled:false,
		getterPatched:false, fallbackCreated:false, valueSet:false, errs:[]};
	function setField(el){
		if (!el) return false;
		try {
			el.value = token;
			el.dispatchEvent(new Event("input", {bubbles:true}));
			el.dispatchEvent(new Event("change", {bubbles:true}));
			return el.value === token;
		} catch (e) { report.errs.push("setField:" + String(e)); return false; }
	}
	// 1. Existing field(s) for this family.
	try {
		var els = document.querySelectorAll('[name="' + field + '"]');
		for (var i = 0; i < els.length; i++) {
			if (setField(els[i])) { report.fieldFound = true; report.valueSet = true; }
		}
	} catch (e) { report.errs.push("field:" + String(e)); }

	// 2. Family callbacks.
	try {
		if (family === "recaptcha-v2" || family === "recaptcha-v3") {
			var cfg = window.___grecaptcha_cfg;
			if (cfg && cfg.clients) {
				var keys = Object.keys(cfg.clients);
				for (var k = 0; k < keys.length; k++) {
					var client = cfg.clients[keys[k]];
					if (!client) continue;
					var walk = function(obj, depth){
						if (!obj || typeof obj !== "object" || depth > 3) return;
						for (var key in obj) {
							var v;
							try { v = obj[key]; } catch (e) { continue; }
							if (typeof v === "function") {
								// Single-letter keys are the grecaptcha callback slots.
								if (key.length <= 2) {
									try { v(token); report.callbackCalled = true; } catch (e) {}
								}
							} else if (v && typeof v === "object") {
								walk(v, depth + 1);
							}
						}
					};
					walk(client, 0);
				}
			}
			// data-callback attribute names an app-level global.
			var holder = document.querySelector(".g-recaptcha, [data-callback], [data-sitekey]");
			if (holder) {
				var cbName = holder.getAttribute && holder.getAttribute("data-callback");
				if (cbName && typeof window[cbName] === "function") {
					try { window[cbName](token); report.callbackCalled = true; } catch (e) {}
				}
			}
		} else if (family === "hcaptcha") {
			var h = window.hcaptcha;
			if (h) {
				if (typeof h.getResponse === "function") {
					h.getResponse = function(){ return token; };
					report.getterPatched = true;
				}
				var holder2 = document.querySelector(".h-captcha, [data-hcaptcha-widget-id], [data-callback]");
				var cb2 = holder2 && holder2.getAttribute && holder2.getAttribute("data-callback");
				if (cb2 && typeof window[cb2] === "function") {
					try { window[cb2](token); report.callbackCalled = true; } catch (e) {}
				}
			}
		} else if (family === "turnstile") {
			var t = window.turnstile;
			if (t && typeof t.getResponse === "function") {
				t.getResponse = function(){ return token; };
				report.getterPatched = true;
			}
			var holder3 = document.querySelector(".cf-turnstile, [data-turnstile], [data-callback]");
			var cb3 = holder3 && holder3.getAttribute && holder3.getAttribute("data-callback");
			if (cb3 && typeof window[cb3] === "function") {
				try { window[cb3](token); report.callbackCalled = true; } catch (e) {}
			}
		} else if (family === "arkose-funcaptcha") {
			var holder4 = document.querySelector("[data-callback], .funcaptcha");
			var cb4 = holder4 && holder4.getAttribute && holder4.getAttribute("data-callback");
			if (cb4 && typeof window[cb4] === "function") {
				try { window[cb4](token); report.callbackCalled = true; } catch (e) {}
			}
		}
	} catch (e) { report.errs.push("callback:" + String(e)); }

	// 3. Fallback: the page carried no widget instance at all.
	if (!report.fieldFound) {
		try {
			var input = document.createElement("input");
			input.type = "hidden";
			input.name = field;
			input.value = token;
			(document.body || document.documentElement).appendChild(input);
			report.fallbackCreated = true;
			report.valueSet = true;
		} catch (e) { report.errs.push("fallback:" + String(e)); }
	}
	report.mode = report.fieldFound ? "field" : (report.fallbackCreated ? "hidden-input" : "none");
	return JSON.stringify(report);
})(%s, %s, %s)`

// injectReport mirrors injectTemplate.
type injectReport struct {
	Field           string   `json:"field"`
	Mode            string   `json:"mode"`
	FieldFound      bool     `json:"fieldFound"`
	CallbackCalled  bool     `json:"callbackCalled"`
	GetterPatched   bool     `json:"getterPatched"`
	FallbackCreated bool     `json:"fallbackCreated"`
	ValueSet        bool     `json:"valueSet"`
	Errs            []string `json:"errs"`
}

// InjectToken installs r.Token into the page for r.Family.
//
// The token is placed in the family's response field, the widget's own callback
// and getter shims are invoked or patched, and the input/change events the widget
// listens for are dispatched. When the page has no widget instance at all, a
// hidden input carrying the canonical field name is appended instead.
//
// InjectToken is idempotent: calling it twice with the same Result rewrites the
// same value and re-fires the callback.
func (s *Solver) InjectToken(ctx context.Context, r *Result) error {
	if s.page == nil {
		return fmt.Errorf("captcha: solver has no page")
	}
	if r == nil {
		return fmt.Errorf("captcha: InjectToken needs a result")
	}
	if strings.TrimSpace(r.Token) == "" {
		return fmt.Errorf("captcha: refusing to inject an empty token")
	}
	fam := r.Family
	if fam == "" || fam == FamUnknown {
		det, err := Detect(ctx, s.page)
		if err != nil {
			return err
		}
		fam = det.Family
	}
	field := tokenField(fam)
	if field == "" {
		return fmt.Errorf("captcha: %s has no known response field", fam)
	}

	expr := fmt.Sprintf(injectTemplate, jsonString(string(fam)), jsonString(field), jsonString(r.Token))
	var raw string
	if apiErr := s.page.Evaluate(ctx, expr, &raw); apiErr != nil {
		return apiErr
	}
	var rep injectReport
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &rep); err != nil {
			return fmt.Errorf("captcha: inject probe returned unparseable JSON: %w", err)
		}
	}
	if !rep.ValueSet {
		return fmt.Errorf("captcha: token could not be installed for %s (field %q, errs %v)",
			fam, field, rep.Errs)
	}
	// Record what actually happened on the result so callers can log it.
	r.Notes = append(r.Notes, fmt.Sprintf("injected via %s into %s", rep.Mode, field))
	if rep.CallbackCalled {
		r.Notes = append(r.Notes, "widget callback invoked with the token")
	}
	if rep.GetterPatched {
		r.Notes = append(r.Notes, "widget response getter shimmed")
	}
	return nil
}
