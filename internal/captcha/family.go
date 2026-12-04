package captcha

import (
	"errors"
	"fmt"
	"strings"
)

// Family identifies a human-verification widget implementation.
type Family string

// Widget families.
const (
	FamRecaptchaV2 Family = "recaptcha-v2"
	FamRecaptchaV3 Family = "recaptcha-v3"
	FamHCaptcha    Family = "hcaptcha"
	FamTurnstile   Family = "turnstile"
	FamArkose      Family = "arkose-funcaptcha"
	FamUnknown     Family = "unknown"
)

// Token kinds reported in Result.TokenKind.
const (
	// KindPass is a token produced by clearing the widget normally.
	KindPass = "pass"
	// KindUnblock is a token obtained after an "unblock"/audio detour where the
	// widget re-issues a response for the same sitekey.
	KindUnblock = "unblock"
	// KindHSW is a token shaped like the hashed-solution-weight form some
	// integrations emit for invisible/Turnstile widgets (no interactive pass).
	KindHSW = "hsw"
	// KindEmpty means no token was produced.
	KindEmpty = "empty"
)

// Errors returned by the package. Callers match with errors.Is.
var (
	// ErrNoVision is returned when a challenge needs image classification and no
	// local vision sidecar is configured (CAPTCHA_VISION_URL unset).
	ErrNoVision = errors.New("captcha: no vision sidecar configured")
	// ErrNoAudio is returned when the audio path needs transcription and no
	// sidecar is configured.
	ErrNoAudio = errors.New("captcha: no audio sidecar configured")
	// ErrNotFound is returned when a widget, frame, or anchor is absent.
	ErrNotFound = errors.New("captcha: not found")
	// ErrUnsupported is returned for a family the requested path cannot drive.
	ErrUnsupported = errors.New("captcha: unsupported")
)

// SolveError is the structured failure returned by Solve. It always names the
// family and the elapsed time so logs and callers can tell a slow widget from a
// wrong family guess.
type SolveError struct {
	Family  Family
	Stage   string
	Elapsed int64 // milliseconds
	Reason  string
	Err     error
}

func (e *SolveError) Error() string {
	reason := e.Reason
	if reason == "" && e.Err != nil {
		reason = e.Err.Error()
	}
	msg := fmt.Sprintf("captcha: %s solve failed at stage %s after %dms: %s",
		e.Family, e.Stage, e.Elapsed, reason)
	// The wrapped cause is usually the actionable half (a CDP error, a sidecar
	// failure); surfacing only the human-readable reason loses it.
	if e.Err != nil && e.Reason != "" {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *SolveError) Unwrap() error { return e.Err }

// tokenField is the hidden input / textarea name that carries the response.
func tokenField(f Family) string {
	switch f {
	case FamRecaptchaV2, FamRecaptchaV3:
		return "g-recaptcha-response"
	case FamHCaptcha:
		return "h-captcha-response"
	case FamTurnstile:
		return "cf-turnstile-response"
	case FamArkose:
		// Arkose emits a JSON blob into a hidden field keyed by the public key.
		return "fc-token"
	}
	return ""
}

// allTokenFields returns every response field name, most specific first.
func allTokenFields() []string {
	return []string{
		"g-recaptcha-response",
		"h-captcha-response",
		"cf-turnstile-response",
		"fc-token",
		"funcaptcha-token",
	}
}

// tokenKind classifies a token by family and provenance. This is the table used
// by Result.TokenKind; it is exported behaviour and covered by table tests.
//
// Rules:
//   - empty token                 -> KindEmpty
//   - obtained via the audio path -> KindUnblock (the widget re-issued)
//   - Turnstile / v3 invisible    -> KindHSW when the token is not a standard
//     base64url-ish blob, else KindPass
//   - everything else             -> KindPass
func tokenKind(f Family, token string, viaUnblock, invisible bool) string {
	t := strings.TrimSpace(token)
	if t == "" {
		return KindEmpty
	}
	if viaUnblock {
		return KindUnblock
	}
	switch f {
	case FamTurnstile, FamRecaptchaV3:
		if !looksLikeOpaqueToken(t) {
			return KindHSW
		}
		return KindPass
	case FamArkose:
		if looksLikeJSONObject(t) {
			return KindPass
		}
		return KindHSW
	}
	if invisible && !looksLikeOpaqueToken(t) {
		return KindHSW
	}
	return KindPass
}

// looksLikeOpaqueToken reports whether s looks like the usual long URLsafe
// base64 blob these widgets emit. Short human-readable strings are the ones a
// few integrations substitute, and those are labelled HSW.
func looksLikeOpaqueToken(s string) bool {
	if len(s) < 24 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == '~', r == '+', r == '/', r == '=':
		default:
			return false
		}
	}
	return true
}

func looksLikeJSONObject(s string) bool {
	t := strings.TrimSpace(s)
	return strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}")
}

// valid reports whether f is a family this package knows how to drive.
func (f Family) valid() bool {
	switch f {
	case FamRecaptchaV2, FamRecaptchaV3, FamHCaptcha, FamTurnstile, FamArkose:
		return true
	}
	return false
}

// interactive reports whether the family normally presents a checkbox the
// interactive strategy can press.
func (f Family) interactive() bool {
	switch f {
	case FamRecaptchaV2, FamHCaptcha, FamTurnstile, FamArkose:
		return true
	case FamRecaptchaV3:
		// v3 is score-based and has no checkbox; the pass-through execute path is
		// the only legitimate route.
		return false
	}
	return false
}
