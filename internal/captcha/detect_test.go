package captcha

import (
	"context"
	"encoding/json"
	"testing"
)

// emptyProbeJSON is the payload an in-page detect probe returns on a page with
// no widget: every collection empty and no grecaptcha config. It is the answer
// for a nil fixture, so a helper called without arguments yields the "not
// detected" shape instead of a nil dereference.
const emptyProbeJSON = `{"title":"","url":"","iframes":[],"divs":[],"textareas":[],"scripts":[],"shadow":[],"cfg":null,"errs":[]}`

// detectProbeJSON builds a probe payload the way the in-page expression would.
//
// It takes no *testing.T on purpose: an earlier version did and panicked when a
// fixture helper called it with nil, which aborted the whole package before any
// assertion ran. A nil or empty fixture now yields emptyProbeJSON, so the helper
// is total and cannot take the test binary down.
func detectProbeJSON(p map[string]any) string {
	if len(p) == 0 {
		return emptyProbeJSON
	}
	b, err := json.Marshal(p)
	if err != nil {
		panic("captcha test: unmarshalable probe fixture: " + err.Error())
	}
	return string(b)
}

func iframe(src, class string) map[string]any {
	return map[string]any{"tag": "IFRAME", "attrs": map[string]string{"src": src, "class": class}, "w": 304, "h": 78}
}

func div(class string, attrs map[string]string) map[string]any {
	a := map[string]string{"class": class}
	for k, v := range attrs {
		a[k] = v
	}
	return map[string]any{"tag": "DIV", "attrs": a, "w": 304, "h": 78}
}

func TestDetectFamilies(t *testing.T) {
	const (
		v2key  = "6LeIxAcTAAAAAJcZVRqyHh71UMIEGNQ_MXjiZKhI"
		v3key  = "6Lc_aCMTAAAAABx7u2W0WPXnVbI_v6ZdbM6rYf16"
		hkey   = "10000000-ffff-ffff-ffff-000000000001"
		cfkey  = "0x4AAAAAAABkMYinukE8nzY0"
		arkKey = "DEADBEEF-1111-2222-3333-444455556666"
	)

	tests := []struct {
		name    string
		probe   map[string]any
		wantFam Family
		wantKey string
		wantEnt bool
		wantInv bool
	}{
		{
			name: "recaptcha v2 anchor iframe",
			probe: map[string]any{
				"iframes": []any{iframe("https://www.google.com/recaptcha/api2/anchor?ar=1&k="+v2key+"&co=aHR0cHM6", "")},
			},
			wantFam: FamRecaptchaV2,
			wantKey: v2key,
		},
		{
			name: "recaptcha v2 enterprise anchor",
			probe: map[string]any{
				"iframes": []any{iframe("https://www.google.com/recaptcha/enterprise/anchor?ar=1&k="+v2key, "")},
			},
			wantFam: FamRecaptchaV2,
			wantKey: v2key,
			wantEnt: true,
		},
		{
			name: "recaptcha v2 invisible container",
			probe: map[string]any{
				"divs": []any{div("g-recaptcha", map[string]string{"data-sitekey": v2key, "data-size": "invisible"})},
			},
			wantFam: FamRecaptchaV2,
			wantKey: v2key,
			wantInv: true,
		},
		{
			name: "recaptcha v3 render config only",
			probe: map[string]any{
				"scripts": []any{"https://www.google.com/recaptcha/api.js?render=" + v3key},
				"cfg":     map[string]any{"clients": 1, "sitekey": v3key, "action": "login"},
			},
			wantFam: FamRecaptchaV3,
			wantKey: v3key,
		},
		{
			name: "hcaptcha container",
			probe: map[string]any{
				"divs": []any{div("h-captcha", map[string]string{"data-sitekey": hkey, "data-cdata": "abc123"})},
			},
			wantFam: FamHCaptcha,
			wantKey: hkey,
		},
		{
			name: "turnstile inside shadow root",
			probe: map[string]any{
				"shadow": []any{
					map[string]any{"tag": "DIV", "attrs": map[string]string{"class": "cf-turnstile-wrapper"}, "w": 300, "h": 65},
				},
				"divs": []any{div("cf-turnstile", map[string]string{"data-sitekey": cfkey, "data-action": "signup"})},
			},
			wantFam: FamTurnstile,
			wantKey: cfkey,
		},
		{
			name: "turnstile shadow only, no div",
			probe: map[string]any{
				"shadow": []any{
					map[string]any{"tag": "IFRAME", "attrs": map[string]string{"src": "https://challenges.cloudflare.com/cdn-cgi/challenge-platform/h/b/turnstile/if/ov2/av0"}, "w": 300, "h": 65},
				},
			},
			wantFam: FamTurnstile,
		},
		{
			name: "arkose funcaptcha",
			probe: map[string]any{
				"iframes": []any{iframe("https://x.arkoselabs.com/fc/gc/?pk="+arkKey, "")},
			},
			wantFam: FamArkose,
			wantKey: arkKey,
		},
		{
			name:    "no widget at all",
			probe:   map[string]any{"iframes": []any{}, "divs": []any{}},
			wantFam: FamUnknown,
		},
		{
			name: "unrelated iframe is ignored",
			probe: map[string]any{
				"iframes": []any{iframe("https://www.youtube.com/embed/abc", "")},
			},
			wantFam: FamUnknown,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePage()
			fp.handler = scripted(map[string]string{"detect": detectProbeJSON(tc.probe)})

			det, err := Detect(context.Background(), fp)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if det.Family != tc.wantFam {
				t.Fatalf("family = %q, want %q", det.Family, tc.wantFam)
			}
			if tc.wantKey != "" && det.Sitekey != tc.wantKey {
				t.Errorf("sitekey = %q, want %q", det.Sitekey, tc.wantKey)
			}
			if det.Enterprise != tc.wantEnt {
				t.Errorf("enterprise = %v, want %v", det.Enterprise, tc.wantEnt)
			}
			if det.Invisible != tc.wantInv {
				t.Errorf("invisible = %v, want %v", det.Invisible, tc.wantInv)
			}
			if tc.wantFam == FamUnknown {
				// "No widget here" is a certain answer, expressed as zero
				// confidence in any particular family.
				if det.Confidence != 0 {
					t.Errorf("unknown family carried confidence %v, want 0", det.Confidence)
				}
			} else if det.Confidence <= 0 {
				t.Errorf("confidence = %v, want > 0", det.Confidence)
			}
			if fp.evalCount() != 1 {
				t.Errorf("Detect used %d evaluate round trips, want exactly 1", fp.evalCount())
			}
		})
	}
}

func TestDetectTurnstileCarriesAction(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
		"divs": []any{div("cf-turnstile", map[string]string{
			"data-sitekey": "0x4AAAAAAABkMYinukE8nzY0",
			"data-action":  "checkout",
			"data-cdata":   "order-42",
		})},
	})})

	det, err := Detect(context.Background(), fp)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if det.Action != "checkout" {
		t.Errorf("action = %q, want checkout", det.Action)
	}
	if det.CData != "order-42" {
		t.Errorf("cdata = %q, want order-42", det.CData)
	}
}

func TestDetectBadJSONIsAnError(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"detect": "not json at all"})

	if _, err := Detect(context.Background(), fp); err == nil {
		t.Fatal("Detect accepted an unparseable probe result")
	}
}

func TestDetectNilPage(t *testing.T) {
	if _, err := Detect(context.Background(), nil); err == nil {
		t.Fatal("Detect accepted a nil page")
	}
}

// TestDetectProbeHelperNilSafe pins the regression that aborted the suite: the
// fixture helper must yield the "not detected" shape for a nil fixture rather
// than panicking, so a future call site cannot take the test binary down.
func TestDetectProbeHelperNilSafe(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   map[string]any
	}{
		{name: "nil map", in: nil},
		{name: "empty map", in: map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := detectProbeJSON(tc.in)
			if got != emptyProbeJSON {
				t.Fatalf("helper returned %q, want the empty probe shape", got)
			}
			// The shape must decode into the real probe struct and classify as
			// FamUnknown, which is what makes it a meaningful default.
			var probe detectProbe
			if err := json.Unmarshal([]byte(got), &probe); err != nil {
				t.Fatalf("empty probe shape does not decode: %v", err)
			}
			if det := classify(probe); det.Family != FamUnknown {
				t.Fatalf("empty probe classified as %q, want unknown", det.Family)
			}
		})
	}
}

// TestDetectEmptyProbeIsUnknown drives the nil-safe shape through Detect end to
// end, proving the fallback is wired and not just a constant.
func TestDetectEmptyProbeIsUnknown(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"detect": detectProbeJSON(nil)})

	det, err := Detect(context.Background(), fp)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if det.Family != FamUnknown {
		t.Fatalf("family = %q, want unknown", det.Family)
	}
}

// --- container-only evidence, explicit declaration, same-origin frames ---------

// TestDetectContainerOnlyIsPending is the "SDK still loading" state: the widget
// slot is mounted with its sitekey but no vendor asset exists yet. The family is
// reported, but at unconfirmed confidence and flagged Pending so a caller waits
// instead of acting.
func TestDetectContainerOnlyIsPending(t *testing.T) {
	tests := []struct {
		name string
		div  map[string]any
		want Family
		key  string
	}{
		{
			name: "hcaptcha",
			div:  div("h-captcha", map[string]string{"data-sitekey": "10000000-ffff-ffff-ffff-000000000001"}),
			want: FamHCaptcha,
			key:  "10000000-ffff-ffff-ffff-000000000001",
		},
		{
			name: "recaptcha v2",
			div:  div("g-recaptcha", map[string]string{"data-sitekey": "6LeIxAcTAAAAAJcZVRqyHh71UMIEGNQ_MXjiZKhI"}),
			want: FamRecaptchaV2,
			key:  "6LeIxAcTAAAAAJcZVRqyHh71UMIEGNQ_MXjiZKhI",
		},
		{
			name: "turnstile",
			div:  div("cf-turnstile", map[string]string{"data-sitekey": "0x4AAAAAAABkMYinukE8nzY0"}),
			want: FamTurnstile,
			key:  "0x4AAAAAAABkMYinukE8nzY0",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePage()
			fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
				"divs": []any{tc.div},
			})})
			det, err := Detect(context.Background(), fp)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if det.Family != tc.want {
				t.Fatalf("family = %q, want %q", det.Family, tc.want)
			}
			if det.Sitekey != tc.key {
				t.Errorf("sitekey = %q, want %q", det.Sitekey, tc.key)
			}
			if !det.Pending {
				t.Error("Pending = false, want true for container-only evidence")
			}
			if det.Confidence > 0.5 {
				t.Errorf("confidence = %v, want <= 0.5 for unconfirmed evidence", det.Confidence)
			}
			if det.Confidence <= 0 {
				t.Errorf("confidence = %v, want positive", det.Confidence)
			}
		})
	}
}

// TestDetectVendorEvidenceBeatsContainer proves existing confirmed detections are
// untouched: when a vendor asset is present the confidence stays high and Pending
// stays false.
func TestDetectVendorEvidenceBeatsContainer(t *testing.T) {
	v2key := "6LeIxAcTAAAAAJcZVRqyHh71UMIEGNQ_MXjiZKhI"
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
		// Container present, and the vendor iframe also loaded.
		"divs":    []any{div("g-recaptcha", map[string]string{"data-sitekey": v2key})},
		"iframes": []any{iframe("https://www.google.com/recaptcha/api2/anchor?ar=1&k="+v2key, "")},
	})})
	det, err := Detect(context.Background(), fp)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if det.Family != FamRecaptchaV2 {
		t.Fatalf("family = %q, want recaptcha-v2", det.Family)
	}
	if det.Pending {
		t.Error("Pending = true although a vendor asset was loaded")
	}
	if det.Confidence < 0.9 {
		t.Errorf("confidence = %v, want the confirmed >= 0.9, not the container cap", det.Confidence)
	}
}

// TestDetectScriptEvidenceBeatsContainer is the same guarantee for a script-only
// load, which is the other common half-loaded state.
func TestDetectScriptEvidenceBeatsContainer(t *testing.T) {
	hkey := "10000000-ffff-ffff-ffff-000000000001"
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
		"divs":    []any{div("h-captcha", map[string]string{"data-sitekey": hkey})},
		"scripts": []any{"https://js.hcaptcha.com/1/api.js"},
	})})
	det, err := Detect(context.Background(), fp)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if det.Family != FamHCaptcha {
		t.Fatalf("family = %q, want hcaptcha", det.Family)
	}
	if det.Pending {
		t.Error("Pending = true although the vendor script was loaded")
	}
	if det.Confidence < 0.6 {
		t.Errorf("confidence = %v, want the script-level confidence", det.Confidence)
	}
}

// TestDetectExplicitDeclaration covers the opt-in data-xtn-captcha hook: it is the
// only signal that identifies a family with no vendor URL at all, and it must be
// authoritative.
func TestDetectExplicitDeclaration(t *testing.T) {
	tests := []struct {
		value string
		want  Family
	}{
		{value: "recaptcha-v2", want: FamRecaptchaV2},
		{value: "recaptcha-v3", want: FamRecaptchaV3},
		{value: "hcaptcha", want: FamHCaptcha},
		{value: "turnstile", want: FamTurnstile},
		{value: "arkose-funcaptcha", want: FamArkose},
		// Case and whitespace are tolerated.
		{value: "  Turnstile  ", want: FamTurnstile},
	}
	for _, tc := range tests {
		t.Run(tc.value, func(t *testing.T) {
			fp := newFakePage()
			fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
				// A deliberately unhelpful container: no vendor class at all.
				"divs": []any{div("widget-slot", map[string]string{
					"data-xtn-captcha": tc.value,
					"data-sitekey":     "KEY-FROM-DECLARATION",
				})},
			})})
			det, err := Detect(context.Background(), fp)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if det.Family != tc.want {
				t.Fatalf("family = %q, want %q", det.Family, tc.want)
			}
			if det.Confidence < 0.95 {
				t.Errorf("confidence = %v, want >= 0.95 for an explicit declaration", det.Confidence)
			}
			if det.Pending {
				t.Error("Pending = true for an explicit declaration")
			}
			if det.Sitekey != "KEY-FROM-DECLARATION" {
				t.Errorf("sitekey = %q, want it read from the container", det.Sitekey)
			}
		})
	}
}

// TestDetectDeclarationIgnoresGarbage proves a typo cannot reclassify a page.
func TestDetectDeclarationIgnoresGarbage(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
		"divs": []any{div("widget-slot", map[string]string{
			"data-xtn-captcha": "definitely-not-a-family",
			"data-sitekey":     "K",
		})},
	})})
	det, err := Detect(context.Background(), fp)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if det.Family != FamUnknown {
		t.Fatalf("family = %q, want unknown for an unrecognized declaration", det.Family)
	}
}

// TestDetectDeclarationBeatsVendorEvidence pins precedence: an explicit
// declaration is the page telling us what it is, so it wins.
func TestDetectDeclarationBeatsVendorEvidence(t *testing.T) {
	fp := newFakePage()
	fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
		"divs": []any{div("g-recaptcha", map[string]string{
			"data-xtn-captcha": "turnstile",
			"data-sitekey":     "0x4AAAAAAABkMYinukE8nzY0",
		})},
	})})
	det, err := Detect(context.Background(), fp)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if det.Family != FamTurnstile {
		t.Fatalf("family = %q, want turnstile from the declaration", det.Family)
	}
}

// TestDetectSameOriginFrameFamilyParam covers a frame served from the page's own
// origin, which cannot carry a vendor host. The family query parameter is the only
// signal available.
func TestDetectSameOriginFrameFamilyParam(t *testing.T) {
	tests := []struct {
		src  string
		want Family
		// pureHint marks cases where the URL carries no vendor substring, so the
		// family can only have come from the query parameter — and the resulting
		// confidence must therefore stay below the vendor-URL range.
		//
		// "arkose-funcaptcha" is the documented exception: the pre-existing vendor
		// matcher matches the bare substring "funcaptcha" anywhere in a URL, so it
		// legitimately wins at its own 0.88. That is existing behaviour and is
		// deliberately not tightened here.
		pureHint bool
	}{
		{src: "/captcha/frame/anchor?family=recaptcha-v2", want: FamRecaptchaV2, pureHint: true},
		{src: "/captcha/frame/anchor?family=hcaptcha", want: FamHCaptcha, pureHint: true},
		{src: "/captcha/frame/challenge?type=turnstile", want: FamTurnstile, pureHint: true},
		{src: "/frame/challenge?family=arkose-funcaptcha", want: FamArkose},
		{src: "/captcha/frame/anchor?family=recaptcha-v3", want: FamRecaptchaV3, pureHint: true},
		// Absolute same-origin URL too.
		{src: "https://fixture.test/captcha/frame/anchor?family=recaptcha-v2", want: FamRecaptchaV2, pureHint: true},
	}
	for _, tc := range tests {
		t.Run(tc.src, func(t *testing.T) {
			fp := newFakePage()
			fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
				"iframes": []any{map[string]any{
					"tag": "IFRAME", "attrs": map[string]string{"src": tc.src}, "w": 304, "h": 78,
				}},
			})})
			det, err := Detect(context.Background(), fp)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if det.Family != tc.want {
				t.Fatalf("family = %q, want %q", det.Family, tc.want)
			}
			if det.Confidence <= 0 {
				t.Errorf("confidence = %v, want positive", det.Confidence)
			}
			// A same-origin frame hint is weaker than a vendor host.
			if tc.pureHint && det.Confidence >= 0.88 {
				t.Errorf("confidence = %v, want below the vendor-URL range for a bare family hint", det.Confidence)
			}
		})
	}
}

// TestDetectUnrelatedFrameParamIgnored proves the family hint cannot misfire on a
// frame URL that uses the same parameter name for something else.
func TestDetectUnrelatedFrameParamIgnored(t *testing.T) {
	for _, src := range []string{
		"/embed?type=email",
		"/player?kind=video",
		"/widget?family=sans-serif",
	} {
		fp := newFakePage()
		fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
			"iframes": []any{map[string]any{
				"tag": "IFRAME", "attrs": map[string]string{"src": src}, "w": 300, "h": 150,
			}},
		})})
		det, err := Detect(context.Background(), fp)
		if err != nil {
			t.Fatalf("Detect(%q): %v", src, err)
		}
		if det.Family != FamUnknown {
			t.Errorf("frame %q classified as %q, want unknown", src, det.Family)
		}
	}
}

// TestVendorMutationKeepsConfidence is the no-regression guard: every vendor URL
// the Lead verified must keep its established confidence and Pending=false.
func TestVendorMutationKeepsConfidence(t *testing.T) {
	tests := []struct {
		src        string
		want       Family
		minConf    float64
		enterprise bool
	}{
		{src: "https://www.google.com/recaptcha/api2/anchor?k=abc", want: FamRecaptchaV2, minConf: 0.92},
		{src: "https://www.google.com/recaptcha/enterprise/anchor?k=abc", want: FamRecaptchaV2, minConf: 0.92, enterprise: true},
		{src: "https://newassets.hcaptcha.com/captcha/v1/x/static/hcaptcha.html", want: FamHCaptcha, minConf: 0.92},
		{src: "https://challenges.cloudflare.com/turnstile/v0/api.js", want: FamTurnstile, minConf: 0.9},
		{src: "https://client-api.arkoselabs.com/fc/gc/assets/index.html", want: FamArkose, minConf: 0.88},
	}
	for _, tc := range tests {
		t.Run(string(tc.want)+"/"+tc.src, func(t *testing.T) {
			fp := newFakePage()
			fp.handler = scripted(map[string]string{"detect": detectProbeJSON(map[string]any{
				"iframes": []any{map[string]any{
					"tag": "IFRAME", "attrs": map[string]string{"src": tc.src}, "w": 304, "h": 78,
				}},
			})})
			det, err := Detect(context.Background(), fp)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if det.Family != tc.want {
				t.Fatalf("family = %q, want %q", det.Family, tc.want)
			}
			if det.Confidence < tc.minConf {
				t.Errorf("confidence = %v, want >= %v (existing value must not drop)", det.Confidence, tc.minConf)
			}
			if det.Pending {
				t.Error("Pending = true for confirmed vendor evidence")
			}
			if det.Enterprise != tc.enterprise {
				t.Errorf("enterprise = %v, want %v", det.Enterprise, tc.enterprise)
			}
		})
	}
}
