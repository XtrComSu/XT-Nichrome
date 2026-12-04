package captcha

import (
	"encoding/json"
)

// jsonUnmarshal decodes a JSON document carried in a JS-string probe result.
// An empty string is a no-op so a probe that returns "" leaves v untouched.
func jsonUnmarshal(s string, v any) error {
	if s == "" {
		return nil
	}
	return json.Unmarshal([]byte(s), v)
}

// noteFn is the progress sink threaded through the solve stages.
type noteFn func(string, ...any)
