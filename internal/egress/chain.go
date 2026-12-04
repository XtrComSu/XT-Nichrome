package egress

// Wire-up between the admission path and the upstream pool.
//
// Order is fixed and must not be reordered by a future change:
//
//  1. policy.CheckEgress on the destination name,
//  2. resolve the name here, in Go,
//  3. policy.CheckIPs on EVERY resolved address,
//  4. dial an address taken from that checked set, either directly or through
//     an upstream proxy.
//
// An upstream never shortens that path. It cannot: the target it is given is
// always an IP literal from step 3, so even a socks5h hop that advertises
// remote resolution is handed an address the Go side already admitted. That is
// also why a socks5h upstream is safe to combine with the origin list — the
// remote resolver never gets to choose the destination.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/xtrcom/xt-nichrome/internal/policy"
)

// egressKeyHeader carries the per-request sticky key. It is consumed by the
// proxy and stripped before the request is forwarded to the origin; it is never
// written to an Event.
const egressKeyHeader = "X-Xtn-Egress-Key"

// maxKeyLen caps a caller-supplied sticky key so an oversized header cannot turn
// into unbounded rotator map growth.
const maxKeyLen = 256

// errNoHealthyUpstream means every pool member is benched. The caller refuses
// the connection with 403 rather than falling back to a direct dial: silently
// going direct would defeat the purpose of the pool (a different exit IP).
var errNoHealthyUpstream = errors.New("no healthy upstream exit")

// dialTarget performs step 4. It returns the dialed conn (already registered for
// teardown), the address that was dialed for logging, and the upstream label
// ("" when the proxy dialed direct).
//
// On an upstream failure the rotator is told, and exactly one retry is made
// through a rotated upstream. Two attempts is the whole budget: a pool that is
// failing everywhere should surface as an error, not as silent latency.
func (p *Proxy) dialTarget(ctx context.Context, port int, ips []net.IP, key string) (net.Conn, string, string, error) {
	if p.rotator == nil {
		conn, addr, err := p.dialChecked(port, ips)
		return conn, addr, "", err
	}

	d := &net.Dialer{Timeout: p.dialTimeout, Resolver: p.resolver}
	u, err := p.rotator.Acquire(key)
	if err != nil {
		return nil, "", "", err
	}
	if u == nil {
		return nil, "", "", errNoHealthyUpstream
	}
	label := u.Label
	conn, addr, err := p.dialThroughUpstream(ctx, d, *u, port, ips)
	if err == nil {
		p.rotator.Report(key, *u, true)
		return conn, addr, label, nil
	}
	if ctx.Err() != nil {
		p.rotator.Report(key, *u, false)
		return nil, "", label, err
	}

	// Rotate BEFORE reporting the failure. Report drops the key's pin when the
	// failing member is the pinned one, so rotating afterwards would have no
	// record of what just failed and could hand back the same hop. Rotate reads
	// the pin, excludes it, and writes the new pin; Report then updates the
	// bench counters for the failed member without touching the new pin.
	next, rerr := p.rotator.Rotate(key)
	p.rotator.Report(key, *u, false)
	if rerr != nil || next == nil {
		return nil, "", label, err
	}
	label = next.Label
	conn, addr, err = p.dialThroughUpstream(ctx, d, *next, port, ips)
	if err != nil {
		p.rotator.Report(key, *next, false)
		return nil, "", label, err
	}
	p.rotator.Report(key, *next, true)
	return conn, addr, label, nil
}

// dialThroughUpstream dials each checked address in order until one tunnelling
// attempt succeeds. Addresses come from the checked slice verbatim, so no name
// is resolved here and the DNS answer that was validated is the one dialed.
func (p *Proxy) dialThroughUpstream(ctx context.Context, d *net.Dialer, u Upstream, port int, ips []net.IP) (net.Conn, string, error) {
	var lastErr error
	for _, ip := range ips {
		norm := policy.NormalizeIP(ip)
		if norm == nil {
			continue
		}
		addr := net.JoinHostPort(norm.String(), strconv.Itoa(port))
		conn, err := DialThrough(ctx, d, u, addr)
		if err == nil {
			mc := &managedConn{Conn: conn, p: p}
			if !p.track(mc) {
				_ = conn.Close()
				return nil, "", net.ErrClosed
			}
			return mc, addr, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, "", lastErr
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no address to dial")
	}
	return nil, "", lastErr
}

// rotationKey resolves the sticky key for one request. Precedence is the
// per-request header, then Options.Key (one proxy per session), then the
// normalized destination host.
//
// The header exists because a single browser process multiplexes many targets
// through one CONNECT tunnel; the configured Key exists because an ephemeral
// session cannot inject a header into a tunnelled HTTPS request at all.
func (p *Proxy) rotationKey(headerValue, host string) string {
	if v := clipKey(headerValue); v != "" {
		return v
	}
	if p.key != "" {
		return p.key
	}
	return normalizeHost(host)
}

// clipKey sanitizes a caller-supplied sticky key: trimmed, length-capped, and
// stripped of control characters so it can never forge a log line.
func clipKey(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if len(v) > maxKeyLen {
		v = v[:maxKeyLen]
	}
	clean := make([]rune, 0, len(v))
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			continue
		}
		clean = append(clean, r)
	}
	return string(clean)
}

// stripEgressKey removes the sticky-key header so it can never reach the origin.
// It is called on every request, before any forwarding decision.
func stripEgressKey(h map[string][]string) {
	if h == nil {
		return
	}
	delete(h, http.CanonicalHeaderKey(egressKeyHeader))
}

// ctxForDial is the per-connection dial budget. The request context is not used
// because a hijacked CONNECT outlives the request, and the caller's cancellation
// must not abort a handshake that already counts against the dial timeout.
func (p *Proxy) ctxForDial() (context.Context, context.CancelFunc) {
	return contextWithTimeout(p.dialTimeout)
}
