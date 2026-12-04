package captcha

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Sidecar environment variable names.
const (
	// EnvVisionURL points at the local classification sidecar. Unset disables
	// vision, and challenges then fail with ErrNoVision instead of being guessed.
	EnvVisionURL = "CAPTCHA_VISION_URL"
	// EnvAudioURL overrides the audio endpoint. Default: EnvVisionURL+"/audio".
	EnvAudioURL = "CAPTCHA_AUDIO_URL"
	// EnvDebugDir is the default directory for debug frames.
	EnvDebugDir = "CAPTCHA_DEBUG_DIR"
)

// sidecarTimeout bounds one classification or transcription request.
const sidecarTimeout = 60 * time.Second

// sidecarMaxBytes bounds a sidecar response so a misbehaving local model cannot
// exhaust memory.
const sidecarMaxBytes = 4 << 20

// visionRequest is the documented POST body for classification.
type visionRequest struct {
	Question string   `json:"question"`
	Cells    []string `json:"cells"`
}

// visionResponse accepts the three shapes described in the package comment.
type visionResponse struct {
	Indices []int `json:"indices"`
	Cells   []struct {
		Index      int     `json:"index"`
		Match      bool    `json:"match"`
		Confidence float64 `json:"confidence"`
	} `json:"cells"`
	Error string `json:"error"`
}

// audioRequest is the documented POST body for transcription.
type audioRequest struct {
	Audio  string `json:"audio"`
	Format string `json:"format"`
}

// audioResponse accepts {"text":...} or {"answer":...}.
type audioResponse struct {
	Text   string `json:"text"`
	Answer string `json:"answer"`
	Error  string `json:"error"`
}

// sidecarVision is the default VisionSolver: a plain JSON POST to a local
// model. It is the only network egress this package performs and it is confined
// to the URL the operator configured.
type sidecarVision struct {
	url    string
	client *http.Client
}

// NewSidecarVision builds a VisionSolver posting to url. An empty url yields
// ErrNoVision on use, which is how "vision disabled" is expressed.
func NewSidecarVision(url string) VisionSolver {
	return &sidecarVision{url: strings.TrimSpace(url), client: &http.Client{Timeout: sidecarTimeout}}
}

// defaultVision returns the configured sidecar, or nil when unset.
func defaultVision() VisionSolver {
	if u := strings.TrimSpace(os.Getenv(EnvVisionURL)); u != "" {
		return NewSidecarVision(u)
	}
	return nil
}

// Classify posts the cells and decodes the model's selected indices.
func (v *sidecarVision) Classify(ctx context.Context, question string, cells [][]byte) ([]int, error) {
	if v.url == "" {
		return nil, ErrNoVision
	}
	req := visionRequest{Question: question, Cells: make([]string, 0, len(cells))}
	for _, c := range cells {
		req.Cells = append(req.Cells, base64.StdEncoding.EncodeToString(c))
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("captcha: encoding the vision request: %w", err)
	}
	raw, err := v.post(ctx, v.url, body)
	if err != nil {
		return nil, err
	}
	return parseVisionResponse(raw, len(cells))
}

// parseVisionResponse tolerates all documented response shapes.
func parseVisionResponse(raw []byte, ncells int) ([]int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("captcha: vision sidecar returned an empty body")
	}
	// Shape 3: a bare JSON array of indices.
	if trimmed[0] == '[' {
		var indices []int
		if err := json.Unmarshal(trimmed, &indices); err != nil {
			return nil, fmt.Errorf("captcha: vision sidecar returned an unparseable index array: %w", err)
		}
		return sanitizeIndices(indices, ncells), nil
	}
	var resp visionResponse
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, fmt.Errorf("captcha: vision sidecar returned unparseable JSON: %w", err)
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("captcha: vision sidecar error: %s", resp.Error)
	}
	indices := resp.Indices
	if len(indices) == 0 && len(resp.Cells) > 0 {
		for _, c := range resp.Cells {
			if c.Match {
				indices = append(indices, c.Index)
			}
		}
	}
	return sanitizeIndices(indices, ncells), nil
}

// sanitizeIndices drops out-of-range and duplicate indices, preserving the
// order the model returned (a "select in this order" prompt cares about order).
func sanitizeIndices(in []int, ncells int) []int {
	seen := make(map[int]bool, len(in))
	out := make([]int, 0, len(in))
	for _, idx := range in {
		if idx < 0 || idx >= ncells || seen[idx] {
			continue
		}
		seen[idx] = true
		out = append(out, idx)
	}
	return out
}

// sidecarAudio is the default AudioSolver.
type sidecarAudio struct {
	url    string
	client *http.Client
}

// NewSidecarAudio builds an AudioSolver posting to url.
func NewSidecarAudio(url string) AudioSolver {
	return &sidecarAudio{url: strings.TrimSpace(url), client: &http.Client{Timeout: sidecarTimeout}}
}

// defaultAudio returns the configured audio sidecar, or nil.
func defaultAudio() AudioSolver {
	if u := strings.TrimSpace(os.Getenv(EnvAudioURL)); u != "" {
		return NewSidecarAudio(u)
	}
	if base := strings.TrimSpace(os.Getenv(EnvVisionURL)); base != "" {
		return NewSidecarAudio(strings.TrimSuffix(base, "/") + "/audio")
	}
	return nil
}

// Transcribe posts the audio and returns the answer text.
func (a *sidecarAudio) Transcribe(ctx context.Context, wav []byte) (string, error) {
	if a.url == "" {
		return "", ErrNoAudio
	}
	if len(wav) == 0 {
		return "", fmt.Errorf("captcha: no audio bytes to transcribe")
	}
	body, err := json.Marshal(audioRequest{Audio: base64.StdEncoding.EncodeToString(wav), Format: "wav"})
	if err != nil {
		return "", fmt.Errorf("captcha: encoding the audio request: %w", err)
	}
	raw, err := a.post(ctx, a.url, body)
	if err != nil {
		return "", err
	}
	var resp audioResponse
	if err := json.Unmarshal(bytes.TrimSpace(raw), &resp); err != nil {
		return "", fmt.Errorf("captcha: audio sidecar returned unparseable JSON: %w", err)
	}
	if resp.Error != "" {
		return "", fmt.Errorf("captcha: audio sidecar error: %s", resp.Error)
	}
	out := strings.TrimSpace(resp.Text)
	if out == "" {
		out = strings.TrimSpace(resp.Answer)
	}
	if out == "" {
		return "", fmt.Errorf("captcha: audio sidecar returned no text")
	}
	return out, nil
}

// post performs the JSON POST with a size-bounded response read.
func (v *sidecarVision) post(ctx context.Context, url string, body []byte) ([]byte, error) {
	return sidecarPost(ctx, v.client, url, body)
}

func (a *sidecarAudio) post(ctx context.Context, url string, body []byte) ([]byte, error) {
	return sidecarPost(ctx, a.client, url, body)
}

func sidecarPost(ctx context.Context, client *http.Client, url string, body []byte) ([]byte, error) {
	if client == nil {
		client = &http.Client{Timeout: sidecarTimeout}
	}
	reqCtx, cancel := context.WithTimeout(ctx, sidecarTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("captcha: building the sidecar request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("captcha: sidecar request to %s failed: %w", redactURL(url), err)
	}
	defer func() { _ = resp.Body.Close() }()
	limited := io.LimitReader(resp.Body, sidecarMaxBytes)
	raw, readErr := io.ReadAll(limited)
	if readErr != nil {
		return nil, fmt.Errorf("captcha: reading the sidecar response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("captcha: sidecar returned HTTP %d: %s", resp.StatusCode, firstLineOf(string(raw)))
	}
	return raw, nil
}

// redactURL strips query and userinfo so a misconfigured URL with a token in it
// never lands in a log or an error string.
func redactURL(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	if i := strings.Index(raw, "://"); i >= 0 {
		rest := raw[i+3:]
		if at := strings.IndexByte(rest, '@'); at >= 0 {
			return raw[:i+3] + "***@" + rest[at+1:]
		}
	}
	return raw
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// visionFor resolves the effective VisionSolver for a run.
func visionFor(opts SolveOptions) VisionSolver {
	if opts.Vision != nil {
		return opts.Vision
	}
	return defaultVision()
}

// audioFor resolves the effective AudioSolver for a run.
func audioFor(opts SolveOptions) AudioSolver {
	if opts.Audio != nil {
		return opts.Audio
	}
	return defaultAudio()
}

var _ = errors.Is
