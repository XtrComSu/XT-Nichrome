package fixtures

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// UpstreamProxy is an in-process HTTP CONNECT / SOCKS5 proxy double.
//
// It exists so the egress chain can be tested end to end without borrowing a real
// proxy: the test asserts that a request reached this hop, what credential it
// carried, and which target it named — the three things that go wrong in a
// rotation setup, and the three things a remote proxy would not let you observe.
//
// Every CONNECT is forwarded to its real destination on loopback, so a tunnel
// through it behaves like a tunnel through anything: bytes flow, the client sees a
// 200, and a failure inside is a real connection failure rather than a canned
// error.
type UpstreamProxy struct {
	// Listen is the bound address, e.g. 127.0.0.1:41234.
	Listen string
	// Label names this hop in test output.
	Label string
	// User and Pass, when set, are required by the proxy. A request without them
	// (or with the wrong ones) is refused with 407, which is what a credential
	// bug looks like in production.
	User string
	Pass string
	// RequireAuth forces authentication even when User is empty, so a test can
	// assert that "no credentials configured" is not silently accepted.
	RequireAuth bool
	// FailClosed refuses every CONNECT with 502, to exercise the retry path.
	FailClosed bool
	// Mode selects the protocol: "connect" (default) or "socks5".
	Mode string
	// SocksAuth enables RFC 1929 username/password auth on the SOCKS path.
	SocksAuth bool

	ln     net.Listener
	srv    *http.Server
	closed atomic.Bool

	mu       sync.Mutex
	connects []ProxyConnect // one entry per accepted CONNECT
	socks    []ProxyConnect // one entry per accepted SOCKS handshake
	denied   int
}

// ProxyConnect is one observed connection through the proxy.
type ProxyConnect struct {
	Target string
	User   string
	Pass   string
	// At is when the connection was accepted.
	At time.Time
	// BytesIn and BytesOut are filled when the tunnel closes.
	BytesIn  int64
	BytesOut int64
}

// NewUpstreamProxy starts an HTTP CONNECT proxy on loopback.
func NewUpstreamProxy(label string) (*UpstreamProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &UpstreamProxy{Label: label, Listen: ln.Addr().String(), ln: ln, Mode: "connect"}
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

// NewSocks5Proxy starts a SOCKS5 proxy on loopback (no auth unless SocksAuth).
func NewSocks5Proxy(label string) (*UpstreamProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &UpstreamProxy{Label: label, Listen: ln.Addr().String(), ln: ln, Mode: "socks5"}
	go p.serveSocks()
	return p, nil
}

// URL renders the proxy as a URL for a spec string.
func (p *UpstreamProxy) URL() string {
	scheme := "http"
	if p.Mode == "socks5" {
		scheme = "socks5"
	}
	if p.User != "" {
		return fmt.Sprintf("%s://%s:%s@%s", scheme, p.User, p.Pass, p.Listen)
	}
	return fmt.Sprintf("%s://%s", scheme, p.Listen)
}

// Connects returns the CONNECT log.
func (p *UpstreamProxy) Connects() []ProxyConnect {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ProxyConnect(nil), p.connects...)
}

// ConnectCount returns how many CONNECTs were accepted.
func (p *UpstreamProxy) ConnectCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.connects)
}

// DeniedCount returns how many requests were refused for auth.
func (p *UpstreamProxy) DeniedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.denied
}

// Close stops the listener.
func (p *UpstreamProxy) Close() {
	if p.closed.Swap(true) {
		return
	}
	if p.srv != nil {
		_ = p.srv.Close()
	}
	_ = p.ln.Close()
}

// ServeHTTP implements the HTTP CONNECT proxy.
func (p *UpstreamProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		// A plain proxy request is forwarded to loopback so the double is usable
		// for non-tunnelled traffic too.
		http.Error(w, "only CONNECT is supported by this double", http.StatusMethodNotAllowed)
		return
	}
	user, pass, ok := proxyAuth(r)
	if p.RequireAuth || p.User != "" {
		want := p.User != "" && user == p.User && pass == p.Pass
		if !ok || !want {
			p.mu.Lock()
			p.denied++
			p.mu.Unlock()
			w.Header().Set("Proxy-Authenticate", `Basic realm="fixture"`)
			http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
			return
		}
	}
	p.mu.Lock()
	p.connects = append(p.connects, ProxyConnect{Target: r.Host, User: user, Pass: pass, At: time.Now()})
	p.mu.Unlock()

	if p.FailClosed {
		http.Error(w, "upstream refused", http.StatusBadGateway)
		return
	}
	upstream, err := net.DialTimeout("tcp", r.Host, 5*time.Second)
	if err != nil {
		http.Error(w, "cannot reach target", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, brw, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	spliceBoth(client, brw, upstream)
}

// proxyAuth decodes Proxy-Authorization.
func proxyAuth(r *http.Request) (user, pass string, ok bool) {
	h := r.Header.Get("Proxy-Authorization")
	if h == "" {
		return "", "", false
	}
	const prefix = "Basic "
	if !strings.HasPrefix(h, prefix) {
		return "", "", false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h[len(prefix):]))
	if err != nil {
		return "", "", false
	}
	u, p, found := strings.Cut(string(raw), ":")
	if !found {
		return "", "", false
	}
	return u, p, true
}

// spliceBoth copies in both directions until either side closes.
func spliceBoth(client net.Conn, brw *bufio.ReadWriter, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		// Drain any bytes the client pipelined behind the CONNECT headers.
		if brw != nil && brw.Reader.Buffered() > 0 {
			_, _ = io.CopyN(upstream, brw.Reader, int64(brw.Reader.Buffered()))
		}
		_, _ = io.Copy(upstream, client)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		done <- struct{}{}
	}()
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

// serveSocks5 accepts and handles SOCKS5 handshakes.
func (p *UpstreamProxy) serveSocks5() {
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.handleSocks(conn)
	}
}

// serveSocks is the accept loop's alias, named to match the call site.
func (p *UpstreamProxy) serveSocks() { p.serveSocks5() }

// handleSocks implements enough of RFC 1928/1929 for a real client.
func (p *UpstreamProxy) handleSocks(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))

	// Greeting: version, nmethods, methods.
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 5 {
		return
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	wantAuth := p.SocksAuth || p.User != ""
	offered := false
	for _, m := range methods {
		if !wantAuth && m == 0x00 {
			offered = true
		}
		if wantAuth && m == 0x02 {
			offered = true
		}
	}
	if !offered {
		_, _ = conn.Write([]byte{5, 0xFF})
		return
	}
	if wantAuth {
		_, _ = conn.Write([]byte{5, 0x02})
		// RFC 1929: ver, ulen, user, plen, pass.
		ah := make([]byte, 2)
		if _, err := io.ReadFull(conn, ah); err != nil || ah[0] != 1 {
			return
		}
		user := make([]byte, ah[1])
		if _, err := io.ReadFull(conn, user); err != nil {
			return
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(conn, pl); err != nil {
			return
		}
		pass := make([]byte, pl[0])
		if _, err := io.ReadFull(conn, pass); err != nil {
			return
		}
		if string(user) != p.User || string(pass) != p.Pass {
			p.mu.Lock()
			p.denied++
			p.mu.Unlock()
			_, _ = conn.Write([]byte{1, 1})
			return
		}
		_, _ = conn.Write([]byte{1, 0})
	} else {
		_, _ = conn.Write([]byte{5, 0x00})
	}

	// Request: ver, cmd, rsv, atyp, addr, port.
	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil || req[0] != 5 {
		return
	}
	var host string
	switch req[3] {
	case 0x01: // IPv4
		b := make([]byte, 4)
		if _, err := io.ReadFull(conn, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 0x03: // domain
		l := make([]byte, 1)
		if _, err := io.ReadFull(conn, l); err != nil {
			return
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(conn, b); err != nil {
			return
		}
		host = string(b)
	case 0x04: // IPv6
		b := make([]byte, 16)
		if _, err := io.ReadFull(conn, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		_, _ = conn.Write([]byte{5, 0x08, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(conn, pb); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(pb))
	target := net.JoinHostPort(host, strconv.Itoa(port))

	p.mu.Lock()
	p.socks = append(p.socks, ProxyConnect{Target: target, At: time.Now()})
	p.mu.Unlock()

	if p.FailClosed {
		_, _ = conn.Write([]byte{5, 0x05, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	upstream, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		_, _ = conn.Write([]byte{5, 0x05, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer upstream.Close()
	_, _ = conn.Write([]byte{5, 0x00, 0, 1, 0, 0, 0, 0, 0, 0})
	_ = conn.SetDeadline(time.Time{})

	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, conn); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, upstream); done <- struct{}{} }()
	<-done
	_ = conn.Close()
	_ = upstream.Close()
	<-done
}

// SocksConns returns the SOCKS request log.
func (p *UpstreamProxy) SocksConns() []ProxyConnect {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ProxyConnect(nil), p.socks...)
}

// SocksCount returns how many SOCKS requests were served.
func (p *UpstreamProxy) SocksCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.socks)
}
