package captcha

import (
	"context"
	"strings"
	"testing"
)

// TestInjectTokenPerFamily pins the exact response field each family uses and
// proves the callback JS actually ran, not just that a string was written.
func TestInjectTokenPerFamily(t *testing.T) {
	tests := []struct {
		family    Family
		wantField string
		mode      string
		callback  bool
		getter    bool
	}{
		{family: FamRecaptchaV2, wantField: "g-recaptcha-response", mode: "field", callback: true},
		{family: FamRecaptchaV3, wantField: "g-recaptcha-response", mode: "field", callback: true},
		{family: FamHCaptcha, wantField: "h-captcha-response", mode: "field", getter: true},
		{family: FamTurnstile, wantField: "cf-turnstile-response", mode: "field", getter: true},
		{family: FamArkose, wantField: "fc-token", mode: "field"},
	}

	for _, tc := range tests {
		t.Run(string(tc.family), func(t *testing.T) {
			fp := newFakePage()
			var sawExpr string
			fp.handler = func(kind, expr string) (string, error) {
				if kind != "inject" {
					return defaultEval(kind)
				}
				sawExpr = expr
				return `{"field":"` + tc.wantField + `","mode":"` + tc.mode +
					`","fieldFound":true,"callbackCalled":` + boolStr(tc.callback) +
					`,"getterPatched":` + boolStr(tc.getter) +
					`,"fallbackCreated":false,"valueSet":true}`, nil
			}

			res := &Result{Family: tc.family, Token: testToken, TokenKind: KindPass}
			if err := NewSolver(fp).InjectToken(context.Background(), res); err != nil {
				t.Fatalf("InjectToken: %v", err)
			}
			if !fp.sawEvalKind("inject") {
				t.Fatal("no inject expression was evaluated")
			}
			// The field name must appear in the evaluated JS as a literal.
			if !strings.Contains(sawExpr, `"`+tc.wantField+`"`) {
				t.Errorf("injected JS does not use field %q", tc.wantField)
			}
			// And the token itself must be carried through.
			if !strings.Contains(sawExpr, testToken) {
				t.Error("injected JS does not carry the token")
			}
			// The callback/getter assertions must be reflected in the notes.
			joined := strings.Join(res.Notes, " | ")
			if tc.callback && !strings.Contains(joined, "callback invoked") {
				t.Errorf("callback was not reported as invoked; notes: %s", joined)
			}
			if tc.getter && !strings.Contains(joined, "getter shimmed") {
				t.Errorf("getter shim was not reported; notes: %s", joined)
			}
		})
	}
}

// TestInjectTokenFallbackCreatesHiddenInput covers the page-with-no-widget path:
// injection must still land a usable field.
func TestInjectTokenFallbackCreatesHiddenInput(t *testing.T) {
	fp := newFakePage()
	fp.handler = func(kind, _ string) (string, error) {
		if kind != "inject" {
			return defaultEval(kind)
		}
		return `{"field":"g-recaptcha-response","mode":"hidden-input","fieldFound":false,
			"callbackCalled":false,"getterPatched":false,"fallbackCreated":true,"valueSet":true}`, nil
	}

	res := &Result{Family: FamRecaptchaV2, Token: testToken}
	if err := NewSolver(fp).InjectToken(context.Background(), res); err != nil {
		t.Fatalf("InjectToken: %v", err)
	}
	if !strings.Contains(strings.Join(res.Notes, " "), "hidden-input") {
		t.Errorf("fallback creation not recorded; notes: %v", res.Notes)
	}
}

func TestInjectTokenRejectsEmptyToken(t *testing.T) {
	fp := newFakePage()
	if err := NewSolver(fp).InjectToken(context.Background(), &Result{Family: FamRecaptchaV2}); err == nil {
		t.Fatal("InjectToken accepted an empty token")
	}
	if err := NewSolver(fp).InjectToken(context.Background(), nil); err == nil {
		t.Fatal("InjectToken accepted a nil result")
	}
	// Nothing must have been evaluated for a rejected input.
	if fp.evalCount() != 0 {
		t.Errorf("rejected injection still ran %d evaluations", fp.evalCount())
	}
}

func TestInjectTokenDetectsWhenFamilyUnknown(t *testing.T) {
	fp := newFakePage()
	fp.handler = func(kind, expr string) (string, error) {
		switch kind {
		case "detect":
			return detectProbeJSON(map[string]any{
				"divs": []any{div("h-captcha", map[string]string{"data-sitekey": "10000000-ffff-ffff-ffff-000000000001"})},
			}), nil
		case "inject":
			return `{"field":"h-captcha-response","mode":"field","fieldFound":true,
				"callbackCalled":false,"getterPatched":true,"fallbackCreated":false,"valueSet":true}`, nil
		}
		return defaultEval(kind)
	}

	res := &Result{Token: testToken} // Family deliberately empty.
	if err := NewSolver(fp).InjectToken(context.Background(), res); err != nil {
		t.Fatalf("InjectToken: %v", err)
	}
	if !fp.sawEvalKind("detect") {
		t.Error("InjectToken did not detect the family before injecting")
	}
}

// TestInjectTokenFailureIsReported proves a page that refuses the value yields an
// error rather than silent success.
func TestInjectTokenFailureIsReported(t *testing.T) {
	fp := newFakePage()
	fp.handler = func(kind, _ string) (string, error) {
		if kind != "inject" {
			return defaultEval(kind)
		}
		return `{"field":"g-recaptcha-response","mode":"none","fieldFound":false,
			"callbackCalled":false,"getterPatched":false,"fallbackCreated":false,
			"valueSet":false,"errs":["fallback:SecurityError"]}`, nil
	}

	err := NewSolver(fp).InjectToken(context.Background(), &Result{Family: FamRecaptchaV2, Token: testToken})
	if err == nil {
		t.Fatal("InjectToken reported success although valueSet was false")
	}
	if !strings.Contains(err.Error(), "SecurityError") {
		t.Errorf("error lost the page-side reason: %v", err)
	}
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// TestTokenFieldPerFamily pins the wire field names; a typo here would silently
// produce a token no server reads.
func TestTokenFieldPerFamily(t *testing.T) {
	want := map[Family]string{
		FamRecaptchaV2: "g-recaptcha-response",
		FamRecaptchaV3: "g-recaptcha-response",
		FamHCaptcha:    "h-captcha-response",
		FamTurnstile:   "cf-turnstile-response",
		FamArkose:      "fc-token",
	}
	for fam, field := range want {
		if got := tokenField(fam); got != field {
			t.Errorf("tokenField(%s) = %q, want %q", fam, got, field)
		}
	}
	if got := tokenField(FamUnknown); got != "" {
		t.Errorf("tokenField(unknown) = %q, want empty", got)
	}
}

// TestTokenKindTable is the rotator-style table test for TokenKind.
func TestTokenKindTable(t *testing.T) {
	const opaque = "03AGdBq26VeryLongLookinGT0kenValueForTests_abcdefghijklmnop"
	const short = "ok"

	tests := []struct {
		name      string
		family    Family
		token     string
		unblock   bool
		invisible bool
		want      string
	}{
		{name: "empty token is empty", family: FamRecaptchaV2, token: "", want: KindEmpty},
		{name: "whitespace token is empty", family: FamRecaptchaV2, token: "   ", want: KindEmpty},
		{name: "normal v2 pass", family: FamRecaptchaV2, token: opaque, want: KindPass},
		{name: "unblock wins over family", family: FamRecaptchaV2, token: opaque, unblock: true, want: KindUnblock},
		{name: "unblock with short token", family: FamHCaptcha, token: short, unblock: true, want: KindUnblock},
		{name: "hcaptcha pass", family: FamHCaptcha, token: opaque, want: KindPass},
		{name: "turnstile opaque is pass", family: FamTurnstile, token: opaque, want: KindPass},
		{name: "turnstile short is hsw", family: FamTurnstile, token: short, want: KindHSW},
		{name: "v3 opaque is pass", family: FamRecaptchaV3, token: opaque, want: KindPass},
		{name: "v3 short is hsw", family: FamRecaptchaV3, token: short, want: KindHSW},
		{name: "arkose json is pass", family: FamArkose, token: `{"token":"abc","r":"1"}`, want: KindPass},
		{name: "arkose opaque is hsw", family: FamArkose, token: opaque, want: KindHSW},
		{name: "invisible short is hsw", family: FamRecaptchaV2, token: short, invisible: true, want: KindHSW},
		{name: "invisible opaque is pass", family: FamRecaptchaV2, token: opaque, invisible: true, want: KindPass},
		{name: "unknown family with token is pass", family: FamUnknown, token: opaque, want: KindPass},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tokenKind(tc.family, tc.token, tc.unblock, tc.invisible); got != tc.want {
				t.Fatalf("tokenKind = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTokenKindNeverReportsEmptyForRealToken guards the failure mode where a real
// token is mislabelled as empty and the caller discards it.
func TestTokenKindNeverReportsEmptyForRealToken(t *testing.T) {
	for _, fam := range []Family{FamRecaptchaV2, FamRecaptchaV3, FamHCaptcha, FamTurnstile, FamArkose, FamUnknown} {
		if got := tokenKind(fam, testToken, false, false); got == KindEmpty {
			t.Errorf("family %s mislabelled a real token as empty", fam)
		}
	}
}
