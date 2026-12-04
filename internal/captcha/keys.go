package captcha

// keySpec describes the CDP key parameters for one ASCII rune.
//
// This is a reimplementation of the table internal/browser uses, kept inside this
// package on purpose: SolveOptions.Mouse lets a caller supply its own pointer, but
// keystrokes are always dispatched here, and importing internal/browser would drag
// the whole page/process graph into a package whose tests must run without
// Chromium.
type keySpec struct {
	Key        string
	Code       string
	Text       string
	Unmodified string
	VK         int
	Shift      bool
}

// shiftedSymbols maps a Shift-required punctuation rune to its physical key.
var shiftedSymbols = map[rune]struct {
	code       string
	unmodified string
	vk         int
}{
	'!': {"Digit1", "1", 49},
	'@': {"Digit2", "2", 50},
	'#': {"Digit3", "3", 51},
	'$': {"Digit4", "4", 52},
	'%': {"Digit5", "5", 53},
	'^': {"Digit6", "6", 54},
	'&': {"Digit7", "7", 55},
	'*': {"Digit8", "8", 56},
	'(': {"Digit9", "9", 57},
	')': {"Digit0", "0", 48},
	'_': {"Minus", "-", 189},
	'+': {"Equal", "=", 187},
	'{': {"BracketLeft", "[", 219},
	'}': {"BracketRight", "]", 221},
	'|': {"Backslash", `\`, 220},
	':': {"Semicolon", ";", 186},
	'"': {"Quote", "'", 222},
	'<': {"Comma", ",", 188},
	'>': {"Period", ".", 190},
	'?': {"Slash", "/", 191},
	'~': {"Backquote", "`", 192},
}

// unshiftedSymbols maps punctuation that needs no modifier.
var unshiftedSymbols = map[rune]struct {
	code string
	vk   int
}{
	'-':  {"Minus", 189},
	'=':  {"Equal", 187},
	'[':  {"BracketLeft", 219},
	']':  {"BracketRight", 221},
	'\\': {"Backslash", 220},
	';':  {"Semicolon", 186},
	'\'': {"Quote", 222},
	',':  {"Comma", 188},
	'.':  {"Period", 190},
	'/':  {"Slash", 191},
	'`':  {"Backquote", 192},
}

// lookupKeySpec resolves one rune to its CDP key parameters. Non-ASCII runes
// report false and must be delivered with Input.insertText.
func lookupKeySpec(r rune) (keySpec, bool) {
	switch {
	case r >= 'a' && r <= 'z':
		ch := string(r)
		upper := r - 'a' + 'A'
		return keySpec{Key: ch, Code: "Key" + string(upper), Text: ch, Unmodified: ch, VK: int(upper)}, true
	case r >= 'A' && r <= 'Z':
		ch := string(r)
		return keySpec{Key: ch, Code: "Key" + ch, Text: ch, Unmodified: string(r - 'A' + 'a'), VK: int(r), Shift: true}, true
	case r >= '0' && r <= '9':
		ch := string(r)
		return keySpec{Key: ch, Code: "Digit" + ch, Text: ch, Unmodified: ch, VK: int(r)}, true
	case r == ' ':
		return keySpec{Key: " ", Code: "Space", Text: " ", Unmodified: " ", VK: 32}, true
	}
	if sym, ok := unshiftedSymbols[r]; ok {
		ch := string(r)
		return keySpec{Key: ch, Code: sym.code, Text: ch, Unmodified: ch, VK: sym.vk}, true
	}
	if sym, ok := shiftedSymbols[r]; ok {
		ch := string(r)
		return keySpec{Key: ch, Code: sym.code, Text: ch, Unmodified: sym.unmodified, VK: sym.vk, Shift: true}, true
	}
	return keySpec{}, false
}
