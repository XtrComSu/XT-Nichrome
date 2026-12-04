package captcha

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// detectExpr is one round trip: it walks the top document, every iframe src, and
// every open shadow root, and returns a compact JSON snapshot the Go side
// classifies. It is defensive on every property read because third-party widget
// code replaces window.* objects.
const detectExpr = `(function(){
	const out = {title:"", url:"", iframes:[], divs:[], textareas:[], scripts:[], links:[], shadow:[], cfg:null, errs:[]};
	try { out.title = document.title || ""; } catch (e) {}
	try { out.url = String(location.href); } catch (e) {}
	const describe = function(el){
		if (!el || !el.getAttribute) return null;
		const attrs = {};
		const names = ["src","id","name","class","data-sitekey","data-size","data-callback",
			"data-error-callback","data-expired-callback","data-action","data-cdata",
			"data-theme","data-badge","data-type","data-hcaptcha-sitekey","data-public-key",
			"data-xtn-captcha","data-arkose","data-pkey","data-fc-lang"];
		for (let i = 0; i < names.length; i++) {
			const v = el.getAttribute(names[i]);
			if (v !== null && v !== "") attrs[names[i]] = String(v).slice(0, 400);
		}
		let w = 0, h = 0;
		try {
			const r = el.getBoundingClientRect();
			w = Math.round(r.width); h = Math.round(r.height);
		} catch (e) {}
		return {tag: (el.tagName || "").toUpperCase(), attrs: attrs, w: w, h: h};
	};
	try {
		const frames = document.querySelectorAll("iframe");
		for (let i = 0; i < frames.length && i < 32; i++) {
			const d = describe(frames[i]);
			if (d) out.iframes.push(d);
		}
	} catch (e) { out.errs.push("iframe"); }
	try {
		const all = document.querySelectorAll("div,section,form,span,turbo-frame");
		for (let i = 0; i < all.length && i < 4000; i++) {
			const el = all[i];
			if (!el.getAttribute) continue;
			const cls = (el.getAttribute("class") || "") + " " + (el.id || "");
			const declared = el.getAttribute("data-xtn-captcha");
			if (!declared &&
				!/recaptcha|h-captcha|hcaptcha|turnstile|funcaptcha|arkose|geetest|captcha/i.test(cls)) continue;
			const d = describe(el);
			if (d) out.divs.push(d);
		}
	} catch (e) { out.errs.push("divs"); }
	try {
		const areas = document.querySelectorAll("textarea,input[type=hidden]");
		for (let i = 0; i < areas.length && i < 200; i++) {
			const el = areas[i];
			const nm = el.getAttribute && el.getAttribute("name");
			if (!nm) continue;
			if (!/response|token/i.test(nm)) continue;
			out.textareas.push({name: String(nm), filled: !!(el.value && el.value.length)});
		}
	} catch (e) { out.errs.push("areas"); }
	try {
		const scripts = document.querySelectorAll("script[src]");
		for (let i = 0; i < scripts.length && i < 200; i++) {
			const src = scripts[i].getAttribute("src");
			if (!src) continue;
			if (!/recaptcha|hcaptcha|turnstile|arkoselabs|funcaptcha|geetest/i.test(src)) continue;
			out.scripts.push(String(src).slice(0, 600));
		}
	} catch (e) { out.errs.push("scripts"); }
	// Turnstile renders inside a closed-ish shadow root attached to an explicit
	// element; @cf-turnstile-* and the iframe live there. Walk open roots.
	try {
		const hosts = document.querySelectorAll("div,span,section,main,form,body");
		for (let i = 0; i < hosts.length && i < 3000; i++) {
			const sr = hosts[i].shadowRoot;
			if (!sr) continue;
			const inner = sr.querySelectorAll("iframe,div,span");
			for (let j = 0; j < inner.length && j < 64; j++) {
				const d = describe(inner[j]);
				if (!d) continue;
				const blob = JSON.stringify(d.attrs || {});
				if (!/turnstile|challenge|cf-|recaptcha|hcaptcha/i.test(blob)) continue;
				out.shadow.push(d);
			}
			const ta = sr.querySelector("textarea,input");
			if (ta && ta.getAttribute) {
				const nm = ta.getAttribute("name");
				if (nm) out.textareas.push({name: String(nm), filled: !!(ta.value && ta.value.length)});
			}
		}
	} catch (e) { out.errs.push("shadow"); }
	try {
		const cfg = window.___grecaptcha_cfg;
		if (cfg && typeof cfg === "object") {
			const clients = cfg.clients || {};
			const keys = Object.keys(clients);
			out.cfg = {clients: keys.length};
			for (let i = 0; i < keys.length; i++) {
				const c = clients[keys[i]];
				if (!c) continue;
				if (typeof c.sitekey === "string") out.cfg.sitekey = c.sitekey;
				if (typeof c.size === "string") out.cfg.size = c.size;
				if (typeof c.action === "string") out.cfg.action = c.action;
				if (typeof c.callback === "function") out.cfg.hasCallback = true;
				if (c.enterprise === true) out.cfg.enterprise = true;
			}
		}
	} catch (e) {}
	return JSON.stringify(out);
})()`

// detectProbe mirrors detectExpr.
type detectProbe struct {
	Title     string   `json:"title"`
	URL       string   `json:"url"`
	Iframes   []elInfo `json:"iframes"`
	Divs      []elInfo `json:"divs"`
	Textareas []struct {
		Name   string `json:"name"`
		Filled bool   `json:"filled"`
	} `json:"textareas"`
	Scripts []string `json:"scripts"`
	Shadow  []elInfo `json:"shadow"`
	Cfg     *struct {
		Clients     int    `json:"clients"`
		Sitekey     string `json:"sitekey"`
		Size        string `json:"size"`
		Action      string `json:"action"`
		HasCallback bool   `json:"hasCallback"`
		Enterprise  bool   `json:"enterprise"`
	} `json:"cfg"`
	Errs []string `json:"errs"`
}

type elInfo struct {
	Tag   string            `json:"tag"`
	Attrs map[string]string `json:"attrs"`
	W     int               `json:"w"`
	H     int               `json:"h"`
}

func (e elInfo) src() string { return e.Attrs["src"] }
func (e elInfo) cls() string { return e.Attrs["class"] + " " + e.Attrs["id"] }
func (e elInfo) key() string {
	for _, k := range []string{"data-sitekey", "data-hcaptcha-sitekey", "data-public-key"} {
		if v := e.Attrs[k]; v != "" {
			return v
		}
	}
	return ""
}

var (
	reRecaptchaSitekey = regexp.MustCompile(`[?&]k=([A-Za-z0-9_\-]{10,})`)
	reScriptRender     = regexp.MustCompile(`[?&]render=([A-Za-z0-9_\-]{10,})`)
	reArkoseKey        = regexp.MustCompile(`[?&]pk=([A-Za-z0-9_\-]{10,})`)
)

// Detect inspects the live page and reports the widget it carries.
//
// It performs exactly one Evaluate round trip. An unparseable probe result is an
// error; an empty result is (Detection{Family: FamUnknown}, nil) rather than an
// error, because "no captcha here" is a normal answer callers branch on.
func Detect(ctx context.Context, page CDPPage) (Detection, error) {
	if page == nil {
		return Detection{}, fmt.Errorf("captcha: Detect needs a page")
	}
	var raw string
	if apiErr := page.Evaluate(ctx, detectExpr, &raw); apiErr != nil {
		return Detection{}, apiErr
	}
	if raw == "" {
		return Detection{Family: FamUnknown}, nil
	}
	var probe detectProbe
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return Detection{}, fmt.Errorf("captcha: detect probe returned unparseable JSON: %w", err)
	}
	return classify(probe), nil
}

// classify maps a probe snapshot onto a family with a confidence.
//
// Precedence is by evidence strength: an element that declares a sitekey beats
// an iframe URL, which beats a third-party script tag, which beats a bare
// response field left over from a previous mount.
func classify(p detectProbe) Detection {
	// 0. Explicit declaration. A page may label its own widget slot with
	// data-xtn-captcha="<family>"; that is the only signal that is authoritative
	// without a vendor URL, so it wins outright. It never fires on a real page
	// unless the page opts in — no vendor emits this attribute.
	for _, d := range p.Divs {
		if det, ok := fromDeclaration(d); ok {
			return det
		}
	}

	// 1. Explicit container elements.
	containerDet, containerOK := Detection{}, false
	for _, d := range p.Divs {
		det, ok := fromContainer(d)
		if !ok {
			continue
		}
		// A container carrying data-sitekey is real evidence of the family, but
		// until a vendor asset (script/iframe/config) is observed it is
		// present-but-unconfirmed: the checkbox is not clickable yet. Remember it
		// and keep looking for stronger evidence rather than returning early, so
		// vendor evidence always wins when both are present.
		containerDet, containerOK = det, true
		break
	}
	// 2. Anchor/challenge iframes.
	for _, f := range p.Iframes {
		det, ok := fromIframe(f, p)
		if ok {
			return det
		}
	}
	// 3. Shadow-root hosts (Turnstile's normal mount).
	for _, d := range p.Shadow {
		det, ok := fromShadow(d, p)
		if ok {
			return det
		}
	}
	// 4. grecaptcha render config (v3 exposes itself only here).
	if p.Cfg != nil && p.Cfg.Sitekey != "" {
		fam := FamRecaptchaV2
		if p.Cfg.Action != "" || !p.Cfg.HasCallback {
			fam = FamRecaptchaV3
		}
		if p.Cfg.Enterprise {
			return Detection{Family: fam, Sitekey: p.Cfg.Sitekey, Invisible: p.Cfg.Size == "invisible",
				Enterprise: true, Action: p.Cfg.Action, Confidence: 0.8}
		}
		return Detection{Family: fam, Sitekey: p.Cfg.Sitekey, Invisible: p.Cfg.Size == "invisible",
			Action: p.Cfg.Action, Confidence: 0.8}
	}
	// 5. Script tags only.
	for _, s := range p.Scripts {
		if det, ok := fromScript(s); ok {
			if key := renderKey(s); key != "" {
				det.Sitekey = key
			}
			return det
		}
	}
	// 6. Leftover response fields.
	for _, ta := range p.Textareas {
		switch ta.Name {
		case tokenField(FamRecaptchaV2):
			return Detection{Family: FamRecaptchaV2, Confidence: 0.55}
		case tokenField(FamHCaptcha):
			return Detection{Family: FamHCaptcha, Confidence: 0.55}
		case tokenField(FamTurnstile):
			return Detection{Family: FamTurnstile, Confidence: 0.55}
		}
	}
	// 7. A mounted container with no vendor asset anywhere: the widget slot is
	// on the page but its SDK has not loaded. Report the family at reduced
	// confidence and flag it Pending so the caller waits instead of acting.
	if containerOK {
		containerDet.Confidence = containerOnlyConfidence(containerDet.Confidence)
		containerDet.Pending = true
		return containerDet
	}
	return Detection{Family: FamUnknown}
}

// containerOnlyConfidence caps confidence for a container whose vendor asset has
// not been observed. It can only ever lower a value, never raise one, so no
// existing detection gets stronger.
func containerOnlyConfidence(c float64) float64 {
	if c > 0.5 {
		return 0.5
	}
	return c
}

// fromDeclaration honours an explicit data-xtn-captcha="<family>" declaration on
// the widget container.
//
// This is a test and operations affordance: no real vendor emits the attribute,
// so it can only fire on a page that opted in. It exists because a fixture, or a
// deployment whose CDN is blocked, otherwise has no way to name its widget
// family — every other signal in this file is derived from a vendor URL or a
// vendor class name.
//
// Values are the Family strings themselves:
//
//	data-xtn-captcha="recaptcha-v2"        recaptcha-v2
//	data-xtn-captcha="recaptcha-v3"        recaptcha-v3
//	data-xtn-captcha="hcaptcha"            hcaptcha
//	data-xtn-captcha="turnstile"           turnstile
//	data-xtn-captcha="arkose-funcaptcha"   arkose-funcaptcha
//
// An unrecognized value is ignored rather than guessed at, so a typo cannot
// silently reclassify a page.
func fromDeclaration(d elInfo) (Detection, bool) {
	raw := strings.TrimSpace(strings.ToLower(d.Attrs["data-xtn-captcha"]))
	if raw == "" {
		return Detection{}, false
	}
	fam := Family(raw)
	if !fam.valid() {
		return Detection{}, false
	}
	key := d.key()
	if key == "" {
		// Some fixtures put the key on a sibling response field instead.
		for _, alt := range []string{"data-hcaptcha-sitekey", "data-public-key", "data-pkey"} {
			if v := d.Attrs[alt]; v != "" {
				key = v
				break
			}
		}
	}
	return Detection{
		Family:     fam,
		Sitekey:    key,
		Invisible:  d.Attrs["data-size"] == "invisible",
		Action:     d.Attrs["data-action"],
		CData:      d.Attrs["data-cdata"],
		Confidence: 0.97,
	}, true
}

func fromContainer(d elInfo) (Detection, bool) {
	key := d.key()
	cls := strings.ToLower(d.cls())
	attr := d.Attrs
	switch {
	case strings.Contains(cls, "cf-turnstile") || attr["data-turnstile"] != "":
		if key == "" {
			return Detection{Family: FamTurnstile, Confidence: 0.6}, true
		}
		return Detection{
			Family:     FamTurnstile,
			Sitekey:    key,
			Invisible:  attr["data-size"] == "invisible" || attr["data-appearance"] == "interaction-only",
			Action:     attr["data-action"],
			CData:      attr["data-cdata"],
			Confidence: 0.95,
		}, true
	case strings.Contains(cls, "h-captcha") || strings.Contains(cls, "hcaptcha"):
		if key == "" {
			return Detection{Family: FamHCaptcha, Confidence: 0.6}, true
		}
		return Detection{
			Family:     FamHCaptcha,
			Sitekey:    key,
			Invisible:  attr["data-size"] == "invisible",
			CData:      attr["data-cdata"],
			Confidence: 0.95,
		}, true
	case strings.Contains(cls, "g-recaptcha"):
		fam := FamRecaptchaV2
		if strings.Contains(cls, "g-recaptcha-v3") {
			fam = FamRecaptchaV3
		}
		if key == "" {
			return Detection{Family: fam, Confidence: 0.6}, true
		}
		return Detection{
			Family:     fam,
			Sitekey:    key,
			Invisible:  attr["data-size"] == "invisible",
			Action:     attr["data-action"],
			Confidence: 0.95,
		}, true
	case strings.Contains(cls, "funcaptcha"), strings.Contains(cls, "arkose"):
		return Detection{Family: FamArkose, Sitekey: key, Confidence: 0.6}, true
	}
	return Detection{}, false
}

func fromIframe(f elInfo, p detectProbe) (Detection, bool) {
	src := f.src()
	if src == "" {
		return Detection{}, false
	}
	low := strings.ToLower(src)
	key := reRecaptchaSitekey.FindStringSubmatch(src)
	sitekey := ""
	if len(key) > 1 {
		sitekey = key[1]
	}
	switch {
	case strings.Contains(low, "recaptcha/enterprise/anchor"), strings.Contains(low, "recaptcha/enterprise/bframe"):
		return Detection{
			Family: FamRecaptchaV2, Sitekey: sitekey, IframeSrc: src,
			Enterprise: true, Invisible: strings.Contains(low, "size=invisible"),
			Confidence: 0.92,
		}, true
	case strings.Contains(low, "recaptcha/api2/anchor"), strings.Contains(low, "recaptcha/api2/bframe"):
		return Detection{
			Family: FamRecaptchaV2, Sitekey: sitekey, IframeSrc: src,
			Invisible:  strings.Contains(low, "size=invisible"),
			Confidence: 0.92,
		}, true
	case strings.Contains(low, "hcaptcha.html"), strings.Contains(low, "hcaptcha.com"):
		if sitekey == "" {
			sitekey = p.anySitekeyFor("hcaptcha")
		}
		return Detection{Family: FamHCaptcha, Sitekey: sitekey, IframeSrc: src, Confidence: 0.92}, true
	case strings.Contains(low, "challenges.cloudflare.com/turnstile"), strings.Contains(low, "challenges.cloudflare.com/cdn-cgi"):
		return Detection{
			Family: FamTurnstile, Sitekey: sitekey, IframeSrc: src,
			Invisible:  strings.Contains(low, "size=invisible"),
			Confidence: 0.9,
		}, true
	case strings.Contains(low, "arkoselabs"), strings.Contains(low, "funcaptcha"):
		if k := reArkoseKey.FindStringSubmatch(src); len(k) > 1 {
			sitekey = k[1]
		}
		return Detection{Family: FamArkose, Sitekey: sitekey, IframeSrc: src, Confidence: 0.88}, true
	}
	// A frame served from the page's own origin cannot carry a vendor host, so
	// fall back to the family declaration the frame URL may carry. A local
	// fixture, or a deployment fronting the vendor through its own path, both
	// address their frames this way.
	if fam, ok := familyFromSrc(src); ok {
		return Detection{
			Family:     fam,
			Sitekey:    sitekey,
			IframeSrc:  src,
			Invisible:  strings.Contains(low, "size=invisible"),
			Confidence: 0.62,
		}, true
	}
	return Detection{}, false
}

// reFamilyParam matches a family declaration inside a frame URL, in either the
// query string or a path segment: ?family=recaptcha-v2, &type=hcaptcha,
// /turnstile/frame, /captcha/frame/arkose-funcaptcha.
var reFamilyParam = regexp.MustCompile(`(?i)(?:family|type|kind|widget|flavor)[=/]([a-z0-9\-]+)`)

// familyHintAliases maps the terse spellings fixtures and vendors use onto the
// canonical Family values.
var familyHintAliases = map[string]Family{
	"recaptcha-v2":      FamRecaptchaV2,
	"recaptcha-v3":      FamRecaptchaV3,
	"recaptcha":         FamRecaptchaV2,
	"recaptcha2":        FamRecaptchaV2,
	"recaptcha3":        FamRecaptchaV3,
	"grecaptcha":        FamRecaptchaV2,
	"hcaptcha":          FamHCaptcha,
	"h-captcha":         FamHCaptcha,
	"turnstile":         FamTurnstile,
	"cf-turnstile":      FamTurnstile,
	"arkose":            FamArkose,
	"funcaptcha":        FamArkose,
	"arkose-funcaptcha": FamArkose,
}

// familyFromSrc extracts an explicit family declaration from a frame URL.
//
// Only a recognized alias counts: an unrecognized value yields false, so a page
// that happens to use "type=email" is not mistaken for a widget.
func familyFromSrc(src string) (Family, bool) {
	m := reFamilyParam.FindStringSubmatch(src)
	if len(m) < 2 {
		return "", false
	}
	fam, ok := familyHintAliases[strings.ToLower(m[1])]
	return fam, ok
}

func fromShadow(d elInfo, p detectProbe) (Detection, bool) {
	blob := strings.ToLower(JSONAttrs(d.Attrs) + " " + d.Tag)
	if !strings.Contains(blob, "turnstile") && !strings.Contains(blob, "cf-challenge") {
		return Detection{}, false
	}
	sitekey := p.anySitekeyFor("cf-turnstile")
	if sitekey == "" {
		sitekey = p.anySitekeyFor("data-sitekey")
	}
	return Detection{Family: FamTurnstile, Sitekey: sitekey, IframeSrc: d.src(), Confidence: 0.85}, true
}

func fromScript(src string) (Detection, bool) {
	low := strings.ToLower(src)
	switch {
	case strings.Contains(low, "recaptcha/api.js"):
		if strings.Contains(low, "render=") {
			return Detection{Family: FamRecaptchaV3, Confidence: 0.7}, true
		}
		return Detection{Family: FamRecaptchaV2, Confidence: 0.65}, true
	case strings.Contains(low, "recaptcha/enterprise.js"):
		return Detection{Family: FamRecaptchaV2, Enterprise: true, Confidence: 0.7}, true
	case strings.Contains(low, "hcaptcha.com"):
		return Detection{Family: FamHCaptcha, Confidence: 0.65}, true
	case strings.Contains(low, "challenges.cloudflare.com/turnstile"):
		return Detection{Family: FamTurnstile, Confidence: 0.65}, true
	case strings.Contains(low, "arkoselabs"), strings.Contains(low, "funcaptcha"):
		return Detection{Family: FamArkose, Confidence: 0.65}, true
	}
	return Detection{}, false
}

// renderKey extracts the sitekey from an api.js?render=... script URL.
func renderKey(src string) string {
	if m := reScriptRender.FindStringSubmatch(src); len(m) > 1 {
		return m[1]
	}
	return ""
}

// anySitekeyFor finds the first declared sitekey on a container whose class
// matches needle.
func (p detectProbe) anySitekeyFor(needle string) string {
	for _, d := range p.Divs {
		if strings.Contains(strings.ToLower(d.cls()), needle) {
			if k := d.key(); k != "" {
				return k
			}
		}
	}
	for _, d := range p.Shadow {
		if k := d.key(); k != "" {
			return k
		}
	}
	for _, f := range p.Iframes {
		if k := reRecaptchaSitekey.FindStringSubmatch(f.src()); len(k) > 1 {
			return k[1]
		}
	}
	return ""
}

// JSONAttrs renders an attribute map as a stable string for substring matching.
func JSONAttrs(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// Insertion-order independent: sort keys so the string is deterministic.
	sortStrings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(m[k])
		b.WriteByte(' ')
	}
	return b.String()
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
