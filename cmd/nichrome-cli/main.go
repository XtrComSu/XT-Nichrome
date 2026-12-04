// Command nichrome-cli drives a running nichrome service from a shell or a
// script. It is a thin client: every decision about what is allowed lives in the
// daemon, so the CLI can never be more permissive than the API.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xtrcom/xt-nichrome/internal/browser"
	"github.com/xtrcom/xt-nichrome/internal/types"
)

func main() {
	if err := run(flag.CommandLine, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "nichrome-cli: %v\n", err)
		os.Exit(1)
	}
}

type client struct {
	base  string
	token string
	http  *http.Client
	json  bool
}

func run(flags *flag.FlagSet, args []string) error {
	var (
		base      = flags.String("url", envOr("XT_NICHROME_URL", "http://127.0.0.1:7788"), "service base URL")
		tokenFile = flags.String("token-file", "", "file holding the bearer token")
		stateDir  = flags.String("state-dir", defaultStateDir(), "state directory holding the token")
		timeout   = flags.Duration("timeout", 120*time.Second, "per-request timeout")
		asJSON    = flags.Bool("json", false, "print raw JSON")
	)
	flags.Usage = usage
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		usage()
		return errors.New("a command is required")
	}

	command := flags.Arg(0)
	c := &client{
		base: strings.TrimRight(*base, "/"),
		http: &http.Client{Timeout: *timeout},
		json: *asJSON,
	}
	if command != "health" && command != "ready" {
		token, err := loadToken(*tokenFile, *stateDir)
		if err != nil {
			return err
		}
		c.token = token
	}
	return dispatch(c, command, flags.Args()[1:])
}

// cmdFlags holds the flags every resource command accepts. Registering them per
// subcommand rather than only globally means "snapshot -json" works, which is
// how people actually type it.
type cmdFlags struct {
	fs       *flag.FlagSet
	session  string
	tab      string
	json     bool
	maxChars int
	maxRefs  int
	values   bool
	mode     string
	profile  string
	persona  string
}

func newCmd(cmd string, args []string, opts cmdOpts) (*cmdFlags, error) {
	cf := &cmdFlags{fs: flag.NewFlagSet(cmd, flag.ContinueOnError)}
	cf.fs.SetOutput(os.Stderr)
	cf.fs.BoolVar(&cf.json, "json", false, "print raw JSON")
	if opts.session || opts.tab {
		cf.fs.StringVar(&cf.session, "session", "", "session id")
	}
	if opts.tab {
		cf.fs.StringVar(&cf.tab, "tab", "", "tab id")
	}
	if opts.snapshot {
		cf.fs.IntVar(&cf.maxChars, "max-chars", 0, "character budget")
		cf.fs.IntVar(&cf.maxRefs, "max-refs", 0, "reference budget")
		cf.fs.BoolVar(&cf.values, "values", false, "include field values")
	}
	if opts.newSession {
		cf.fs.StringVar(&cf.mode, "mode", "ephemeral", "ephemeral or persistent")
		cf.fs.StringVar(&cf.profile, "profile", "", "profile id (persistent only)")
		cf.fs.StringVar(&cf.persona, "persona", "", "persona name")
	}
	if err := cf.fs.Parse(splitFlags(args)); err != nil {
		return nil, err
	}
	if cf.fs.NArg() > 0 && !opts.wantArgs {
		return nil, fmt.Errorf("%s takes no positional arguments, got %q", cmd, cf.fs.Args())
	}
	if (opts.session || opts.tab) && cf.session == "" {
		return nil, errors.New("-session is required")
	}
	if opts.tab && cf.tab == "" {
		return nil, errors.New("-tab is required")
	}
	return cf, nil
}

// splitFlags moves flags ahead of positional arguments.
//
// Go's flag package stops at the first non-flag argument, so "go URL -json"
// would silently treat -json as a second URL. Reordering here keeps the natural
// "verb then object then options" order working. A literal argument that begins
// with "-" is still expressible by putting it after "--".
func splitFlags(args []string) []string {
	var flags, positional []string
	terminated := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if terminated {
			positional = append(positional, a)
			continue
		}
		if a == "--" {
			terminated = true
			continue
		}
		if len(a) > 1 && a[0] == '-' {
			flags = append(flags, a)
			// A flag written as "-name value" needs its value kept adjacent.
			if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				if knownValueFlag(strings.TrimLeft(a, "-")) {
					flags = append(flags, args[i+1])
					i++
				}
			}
			continue
		}
		positional = append(positional, a)
	}
	return append(flags, positional...)
}

// knownValueFlag reports whether a flag takes a separate value, so the value is
// not mistaken for a positional argument.
func knownValueFlag(name string) bool {
	switch name {
	case "session", "tab", "max-chars", "max-refs", "mode", "profile", "persona",
		"url", "token-file", "state-dir", "timeout":
		return true
	}
	return false
}

type cmdOpts struct {
	session, tab, snapshot, newSession, wantArgs bool
}

func dispatch(c *client, cmd string, args []string) error {
	switch cmd {
	case "version":
		cf, err := newCmd(cmd, args, cmdOpts{})
		if err != nil {
			return err
		}
		if c.json || cf.json {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"version": types.Version})
		}
		fmt.Printf("xt-nichrome %s\n", types.Version)
		return nil

	case "doctor":
		cf, err := newCmd(cmd, args, cmdOpts{})
		if err != nil {
			return err
		}
		info := browser.InspectChromium()
		home, _ := os.UserHomeDir()
		fontsDir := filepath.Join(home, ".local", "share", "xt-nichrome", "fonts", "w11")
		_, fontErr := os.Stat(fontsDir)
		report := map[string]any{
			"version":       types.Version,
			"chromiumPath":  info.Path,
			"chromiumSrc":   info.Source,
			"vivaldiBypass": info.Path != "" && !strings.Contains(strings.ToLower(info.Path), "vivaldi"),
			"fontsReady":    fontErr == nil,
			"fontsDir":      fontsDir,
		}
		if c.json || cf.json {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(report)
		}
		fmt.Printf("version:  %s\nchromium: %s (%s)\nfonts:    %v (%s)\n",
			types.Version, info.Path, info.Source, fontErr == nil, fontsDir)
		return nil

	case "health", "ready", "sessions":
		cf, err := newCmd(cmd, args, cmdOpts{})
		if err != nil {
			return err
		}
		c.json = c.json || cf.json
		return c.get(map[string]string{
			"health": "/healthz", "ready": "/readyz", "sessions": "/v1/sessions",
		}[cmd])

	case "new-session":
		cf, err := newCmd(cmd, args, cmdOpts{newSession: true})
		if err != nil {
			return err
		}
		body := map[string]any{"mode": cf.mode}
		if cf.profile != "" {
			body["profileId"] = cf.profile
		}
		if cf.persona != "" {
			body["persona"] = cf.persona
		}
		c.json = c.json || cf.json
		return c.post("/v1/sessions", body)

	case "kill-session":
		cf, err := newCmd(cmd, args, cmdOpts{session: true})
		if err != nil {
			return err
		}
		c.json = c.json || cf.json
		return c.delete("/v1/sessions/" + cf.session)

	case "tabs":
		cf, err := newCmd(cmd, args, cmdOpts{session: true})
		if err != nil {
			return err
		}
		c.json = c.json || cf.json
		return c.get("/v1/sessions/" + cf.session + "/tabs")

	case "new-tab":
		cf, err := newCmd(cmd, args, cmdOpts{session: true, wantArgs: true})
		if err != nil {
			return err
		}
		body := map[string]any{}
		if rest := cf.fs.Args(); len(rest) > 0 {
			body["url"] = rest[0]
		}
		c.json = c.json || cf.json
		return c.post("/v1/sessions/"+cf.session+"/tabs", body)

	case "snapshot":
		cf, err := newCmd(cmd, args, cmdOpts{session: true, tab: true, snapshot: true})
		if err != nil {
			return err
		}
		var q []string
		if cf.maxChars > 0 {
			q = append(q, "maxChars="+strconv.Itoa(cf.maxChars))
		}
		if cf.maxRefs > 0 {
			q = append(q, "maxRefs="+strconv.Itoa(cf.maxRefs))
		}
		if cf.values {
			q = append(q, "includeValues=true")
		}
		path := tabPath(cf) + "/snapshot"
		if len(q) > 0 {
			path += "?" + strings.Join(q, "&")
		}
		c.json = c.json || cf.json
		return c.get(path)

	case "close-tab", "persona", "screenshot", "pdf", "go", "click", "fill",
		"hover", "scroll", "press", "select", "check", "uncheck", "drag", "upload",
		"back", "forward", "reload", "wait", "extract", "telemetry", "cookies",
		"eval", "storage", "dialogs", "find", "emulate":
		cf, err := newCmd(cmd, args, cmdOpts{session: true, tab: true, wantArgs: true})
		if err != nil {
			return err
		}
		c.json = c.json || cf.json
		rest := cf.fs.Args()
		base := tabPath(cf)
		switch cmd {
		case "close-tab":
			if len(rest) != 0 {
				return errors.New("close-tab takes no positional arguments")
			}
			return c.delete(base)
		case "persona":
			return c.get(base + "/persona")
		case "extract":
			return c.get(base + "/extract")
		case "telemetry":
			return c.get(base + "/telemetry")
		case "find":
			q := ""
			if len(rest) > 0 {
				q = strings.Join(rest, " ")
			}
			return c.post(base+"/find", map[string]any{"query": q})
		case "emulate":
			if len(rest) == 1 && (rest[0] == "dark" || rest[0] == "light" || rest[0] == "no-preference") {
				return c.post(base+"/emulate", map[string]any{"colorScheme": rest[0]})
			}
			if len(rest) >= 2 {
				w, err1 := strconv.Atoi(rest[0])
				h, err2 := strconv.Atoi(rest[1])
				if err1 == nil && err2 == nil {
					return c.post(base+"/emulate", map[string]any{"viewportWidth": w, "viewportHeight": h})
				}
			}
			return errors.New("usage: emulate -session S -tab T (dark|light | WIDTH HEIGHT)")
		case "dialogs":
			if len(rest) > 0 && (rest[0] == "accept" || rest[0] == "dismiss") {
				acc := rest[0] == "accept"
				body := map[string]any{"accept": acc}
				if len(rest) > 1 {
					body["promptText"] = rest[1]
				}
				return c.post(base+"/dialogs", body)
			}
			return c.get(base + "/dialogs")
		case "storage":
			if len(rest) > 0 && rest[0] == "clear" {
				return c.delete(base + "/storage")
			}
			return c.get(base + "/storage")
		case "eval":
			if len(rest) == 1 {
				return c.post(base+"/evaluate", map[string]any{"expression": rest[0]})
			}
			if len(rest) == 3 {
				return c.post(base+"/evaluate", map[string]any{
					"snapshotId": rest[0], "ref": rest[1], "expression": rest[2],
				})
			}
			return errors.New("usage: eval -session S -tab T [SNAPSHOT_ID REF] EXPRESSION")
		case "cookies":
			if len(rest) > 0 && rest[0] == "clear" {
				return c.delete(base + "/cookies")
			}
			return c.get(base + "/cookies")
		case "screenshot":
			out := "screenshot.png"
			if len(rest) > 0 {
				out = rest[0]
			}
			return c.screenshot(base+"/screenshot", out)
		case "pdf":
			out := "page.pdf"
			if len(rest) > 0 {
				out = rest[0]
			}
			return c.screenshot(base+"/pdf", out)
		case "go":
			if len(rest) != 1 {
				return errors.New("usage: go -session S -tab T URL")
			}
			return c.post(base+"/navigate", map[string]any{"url": rest[0]})
		case "back", "forward", "reload":
			return c.post(base+"/history", map[string]any{"action": cmd})
		case "wait":
			if len(rest) == 0 {
				return errors.New("usage: wait -session S -tab T TEXT")
			}
			return c.post(base+"/wait", map[string]any{"text": rest[0]})
		case "click":
			if len(rest) != 2 {
				return errors.New("usage: click -session S -tab T SNAPSHOT_ID REF")
			}
			return c.post(base+"/actions", map[string]any{
				"kind": "click", "snapshotId": rest[0], "ref": rest[1],
			})
		case "hover":
			if len(rest) != 2 {
				return errors.New("usage: hover -session S -tab T SNAPSHOT_ID REF")
			}
			return c.post(base+"/actions", map[string]any{
				"kind": "hover", "snapshotId": rest[0], "ref": rest[1],
			})
		case "check", "uncheck":
			if len(rest) != 2 {
				return fmt.Errorf("usage: %s -session S -tab T SNAPSHOT_ID REF", cmd)
			}
			return c.post(base+"/actions", map[string]any{
				"kind": cmd, "snapshotId": rest[0], "ref": rest[1],
			})
		case "fill":
			if len(rest) != 3 {
				return errors.New("usage: fill -session S -tab T SNAPSHOT_ID REF TEXT")
			}
			return c.post(base+"/actions", map[string]any{
				"kind": "fill", "snapshotId": rest[0], "ref": rest[1], "text": rest[2],
			})
		case "select":
			if len(rest) != 3 {
				return errors.New("usage: select -session S -tab T SNAPSHOT_ID REF VALUE_OR_LABEL")
			}
			return c.post(base+"/actions", map[string]any{
				"kind": "select", "snapshotId": rest[0], "ref": rest[1], "value": rest[2],
			})
		case "drag":
			if len(rest) != 3 {
				return errors.New("usage: drag -session S -tab T SNAPSHOT_ID SRC_REF DST_REF")
			}
			return c.post(base+"/actions", map[string]any{
				"kind": "drag", "snapshotId": rest[0], "ref": rest[1], "targetRef": rest[2],
			})
		case "upload":
			if len(rest) < 3 {
				return errors.New("usage: upload -session S -tab T SNAPSHOT_ID REF FILE [FILE...]")
			}
			return c.post(base+"/actions", map[string]any{
				"kind": "upload", "snapshotId": rest[0], "ref": rest[1], "files": rest[2:],
			})
		case "scroll":
			dir := "down"
			amt := 480
			if len(rest) >= 1 {
				dir = rest[0]
			}
			if len(rest) >= 2 {
				if n, err := strconv.Atoi(rest[1]); err == nil {
					amt = n
				}
			}
			return c.post(base+"/actions", map[string]any{
				"kind": "scroll", "direction": dir, "amount": amt,
			})
		case "press":
			if len(rest) == 1 {
				return c.post(base+"/actions", map[string]any{
					"kind": "press", "key": rest[0],
				})
			}
			if len(rest) == 3 {
				return c.post(base+"/actions", map[string]any{
					"kind": "press", "snapshotId": rest[0], "ref": rest[1], "key": rest[2],
				})
			}
			return errors.New("usage: press -session S -tab T [SNAPSHOT_ID REF] KEY")
		}

	case "companion":
		cf, err := newCmd(cmd, args, cmdOpts{wantArgs: true})
		if err != nil {
			return err
		}
		c.json = c.json || cf.json
		rest := cf.fs.Args()
		if len(rest) == 0 || rest[0] == "status" {
			return c.get("/v1/companion")
		}
		if rest[0] == "hide" || rest[0] == "show" || rest[0] == "clear" {
			return c.post("/v1/companion", map[string]any{"action": rest[0]})
		}
		return c.post("/v1/companion", map[string]any{
			"action":  "guide",
			"message": strings.Join(rest, " "),
		})

	case "companion-select":
		cf, err := newCmd(cmd, args, cmdOpts{wantArgs: true})
		if err != nil {
			return err
		}
		c.json = c.json || cf.json
		rest := cf.fs.Args()
		if len(rest) == 0 {
			return c.post("/v1/companion/selection", map[string]any{
				"readPrimary": true,
			})
		}
		return c.post("/v1/companion/selection", map[string]any{
			"text": strings.Join(rest, " "),
		})
	}
	usage()
	return fmt.Errorf("unknown command %q", cmd)
}

func tabPath(cf *cmdFlags) string {
	return "/v1/sessions/" + cf.session + "/tabs/" + cf.tab
}

func (c *client) do(method, path string, body any) (*http.Response, error) {
	var rdr io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, c.base+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s: %w", c.base, err)
	}
	return resp, nil
}

// fail turns a non-2xx response into an error carrying the service's own code,
// so a script can branch on the reason instead of parsing prose.
func fail(resp *http.Response, data []byte) error {
	var e struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Detail  map[string]any `json:"detail"`
	}
	if err := json.Unmarshal(data, &e); err == nil && e.Code != "" {
		msg := e.Code + ": " + e.Message
		if len(e.Detail) > 0 {
			if b, err := json.Marshal(e.Detail); err == nil {
				msg += " " + string(b)
			}
		}
		return fmt.Errorf("%s (HTTP %d)", msg, resp.StatusCode)
	}
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
}

// roundTrip is the shared body handling for the JSON verbs.
func (c *client) roundTrip(method, path string, body any, expectBody bool) error {
	resp, err := c.do(method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fail(resp, data)
	}
	if !expectBody || len(bytes.TrimSpace(data)) == 0 {
		fmt.Println("ok")
		return nil
	}
	return c.printBody(data)
}

func (c *client) get(path string) error { return c.roundTrip("GET", path, nil, true) }
func (c *client) post(path string, b any) error {
	return c.roundTrip("POST", path, b, true)
}
func (c *client) delete(path string) error { return c.roundTrip("DELETE", path, nil, false) }

func (c *client) screenshot(path, out string) error {
	resp, err := c.do("GET", path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fail(resp, data)
	}
	if err := os.WriteFile(out, data, 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote %s (%d bytes)\n", out, len(data))
	return nil
}

// printBody renders JSON readably. A snapshot's text is the point of the call,
// so it is printed as text rather than escaped through a JSON encoder.
func (c *client) printBody(data []byte) error {
	if c.json {
		fmt.Println(strings.TrimSpace(string(data)))
		return nil
	}
	var generic any
	if err := json.Unmarshal(data, &generic); err != nil {
		fmt.Println(strings.TrimSpace(string(data)))
		return nil
	}
	if m, ok := generic.(map[string]any); ok {
		if text, ok := m["text"].(string); ok {
			for _, key := range []string{"snapshotId", "generation", "url", "refCount", "truncated"} {
				if v, ok := m[key]; ok {
					fmt.Printf("%s: %v\n", key, v)
				}
			}
			if v, ok := m["unsupportedFrames"]; ok {
				fmt.Printf("unsupportedFrames: %v\n", v)
			}
			fmt.Println("---")
			fmt.Print(text)
			if !strings.HasSuffix(text, "\n") {
				fmt.Println()
			}
			return nil
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(generic)
}

func loadToken(tokenFile, stateDir string) (string, error) {
	if v := os.Getenv("XT_NICHROME_TOKEN"); v != "" {
		return v, nil
	}
	if tokenFile == "" {
		tokenFile = filepath.Join(stateDir, "token")
	}
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		return "", fmt.Errorf("no bearer token: set XT_NICHROME_TOKEN or pass -token-file (%w)", err)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("%s is empty", tokenFile)
	}
	return tok, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func defaultStateDir() string {
	if v := os.Getenv("XT_NICHROME_STATE"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".xt-nichrome"
	}
	return filepath.Join(home, ".local", "share", "xt-nichrome")
}

func usage() {
	fmt.Fprintf(os.Stderr, `nichrome-cli - drive a running nichrome browser service

Usage:
  nichrome-cli [global flags] COMMAND [flags] [args]

Global flags (place before the command, except -json may also follow it):
  -url URL           service base URL (default %s)
  -token-file PATH   bearer token file
  -state-dir DIR     state directory holding the token
  -timeout DURATION  per-request timeout
  -json              print raw JSON

Commands:
  health                                        liveness
  ready                                         readiness, capacity and egress state
  sessions                                      list sessions
  new-session [-mode m] [-profile p] [-persona] create a session
  kill-session -session S                       destroy a session
  tabs -session S                               list tabs
  new-tab -session S [URL]                      open a tab
  close-tab -session S -tab T                   close a tab
  go -session S -tab T URL                      navigate to allowlisted URL
  back|forward|reload -session S -tab T         session history navigation
  wait -session S -tab T TEXT                   wait for visible text
  snapshot -session S -tab T [-max-chars n] [-max-refs n] [-values]
  find -session S -tab T [QUERY]                find @eN elements by query
  extract -session S -tab T                     extract clean text, headings & links
  click -session S -tab T SNAPSHOT REF          humanized click on @eN
  fill -session S -tab T SNAPSHOT REF TXT       humanized per-key typing into @eN
  hover -session S -tab T SNAPSHOT REF          humanized hover on @eN
  scroll -session S -tab T [DIR] [AMOUNT]       momentum mouse-wheel scroll
  press -session S -tab T [SNAPSHOT REF] KEY    press key or chord (Enter, Control+a)
  select -session S -tab T SNAPSHOT REF VAL     select option in <select>
  check|uncheck -session S -tab T SNAPSHOT REF  idempotent checkbox/switch toggle
  drag -session S -tab T SNAPSHOT SRC DST       humanized drag-and-drop
  upload -session S -tab T SNAPSHOT REF FILE..  attach file(s) to <input type=file>
  eval -session S -tab T [SNAPSHOT REF] EXPR    evaluate JS expression or el => ...
  storage -session S -tab T [clear]             inspect or clear localStorage
  cookies -session S -tab T [clear]             inspect or clear cookies
  dialogs -session S -tab T [accept|dismiss]    inspect or configure JS dialogs
  emulate -session S -tab T (dark|light|W H)    emulate viewport or color scheme
  telemetry -session S -tab T                   console, network & dialog ring buffers
  persona -session S -tab T                     report observed stealth identity
  screenshot -session S -tab T [FILE]           save viewport PNG
  pdf -session S -tab T [FILE]                  save rendered PDF
  companion [status|show|hide|clear|MSG]        control or guide Ni-Cursor
  companion-select [TEXT]                       analyze highlighted text / primary selection

Environment:
  XT_NICHROME_URL      base URL
  XT_NICHROME_TOKEN    bearer token
  XT_NICHROME_STATE    state directory

Example:
  nichrome-cli new-session -mode persistent -profile agent-a
  nichrome-cli go -session sess_1 -tab tab_1 https://example.test/form
  nichrome-cli snapshot -session sess_1 -tab tab_1
  nichrome-cli fill -session sess_1 -tab tab_1 s1a2b3c4d5 e3 "Ada Lovelace"
`, envOr("XT_NICHROME_URL", "http://127.0.0.1:7788"))
}
