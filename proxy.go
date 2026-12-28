package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Proxy schemes we accept. "socks5s"/"socks4s" are treated as plain SOCKS
// because no standard TLS-over-SOCKS scheme exists.
const (
	SchemeHTTP   = "http"
	SchemeHTTPS  = "https"
	SchemeSOCKS4 = "socks4"
	SchemeSOCKS5 = "socks5"
)

func normalizeScheme(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "http":
		return SchemeHTTP, true
	case "https":
		return SchemeHTTPS, true
	case "socks4", "socks4a", "socks4s", "sock4", "sock4a", "sock4s":
		return SchemeSOCKS4, true
	case "socks5", "socks5h", "socks5s", "sock5", "sock5h", "sock5s":
		return SchemeSOCKS5, true
	}
	return "", false
}

// NormalizeProxy parses many common proxy input formats into a canonical URL
// string (scheme://[user:pass@]host:port). Supported inputs:
//
//	http://host:port          https://user:pass@host:port
//	socks5://user:pass@host:port   socks5h://host:port
//	socks4://host:port        socks4a://user@host:port
//	host:port                 user:pass@host:port
//	host:port:user:pass       socks5://host:port
func NormalizeProxy(line string) (string, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", errors.New("empty proxy")
	}
	// Drop inline comments.
	if i := strings.IndexAny(line, "#"); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if line == "" {
		return "", errors.New("empty proxy")
	}

	scheme := SchemeHTTP
	rest := line
	if idx := strings.Index(line, "://"); idx > 0 {
		s, ok := normalizeScheme(line[:idx])
		if !ok {
			return "", fmt.Errorf("unsupported scheme %q", line[:idx])
		}
		scheme = s
		rest = line[idx+3:]
	} else if strings.HasPrefix(line, "//") {
		rest = line[2:]
	}
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		return "", errors.New("missing host")
	}

	var user, pass, hostport string
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		cred := rest[:at]
		hostport = rest[at+1:]
		if c := strings.Index(cred, ":"); c >= 0 {
			user, pass = cred[:c], cred[c+1:]
		} else {
			user = cred
		}
	} else if scheme == SchemeHTTP || scheme == SchemeHTTPS {
		// host:port:user:pass (common in sold proxy lists)
		parts := strings.Split(rest, ":")
		if len(parts) == 4 && isPort(parts[1]) {
			hostport = parts[0] + ":" + parts[1]
			user, pass = parts[2], parts[3]
		} else {
			hostport = rest
		}
	} else {
		hostport = rest
	}

	if hostport == "" {
		return "", errors.New("missing host")
	}
	if !strings.Contains(hostport, ":") {
		return "", fmt.Errorf("missing port in %q", hostport)
	}
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", fmt.Errorf("bad address %q", hostport)
	}
	if host == "" || !isPort(port) {
		return "", fmt.Errorf("bad address %q", hostport)
	}
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port)}
	if user != "" || pass != "" {
		if pass == "" {
			u.User = url.User(user)
		} else {
			u.User = url.UserPassword(user, pass)
		}
	}
	return u.String(), nil
}

func isPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && n <= 65535
}

// Dialer opens a TCP connection to the target through one proxy.
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

func newDialer(proxyURL *url.URL, timeout time.Duration) (Dialer, error) {
	switch proxyURL.Scheme {
	case SchemeSOCKS5:
		return &socks5Dialer{proxy: proxyURL, timeout: timeout}, nil
	case SchemeSOCKS4:
		return &socks4Dialer{proxy: proxyURL, timeout: timeout}, nil
	case SchemeHTTP, SchemeHTTPS:
		// HTTP(S) proxies are handled by net/http Transport itself.
		return nil, nil
	}
	return nil, fmt.Errorf("unsupported scheme %q", proxyURL.Scheme)
}

func dialTimeout(ctx context.Context, network, addr string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	return d.DialContext(ctx, network, addr)
}

// ---------- SOCKS5 ----------

type socks5Dialer struct {
	proxy   *url.URL
	timeout time.Duration
}

func (d *socks5Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if !strings.HasPrefix(network, "tcp") {
		return nil, fmt.Errorf("socks5: unsupported network %s", network)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("socks5: bad port %q", portStr)
	}
	conn, err := dialTimeout(ctx, "tcp", d.proxy.Host, d.timeout)
	if err != nil {
		return nil, fmt.Errorf("socks5 connect: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	deadline := time.Now().Add(d.timeout)
	if dl, okd := ctx.Deadline(); okd && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	var user, pass string
	if d.proxy.User != nil {
		user = d.proxy.User.Username()
		pass, _ = d.proxy.User.Password()
	}
	methods := []byte{0x00}
	if user != "" || pass != "" {
		methods = append(methods, 0x02)
	}
	greet := append([]byte{0x05, byte(len(methods))}, methods...)
	if _, err := conn.Write(greet); err != nil {
		return nil, fmt.Errorf("socks5 greeting: %w", err)
	}
	br := bufio.NewReader(conn)
	sel := make([]byte, 2)
	if _, err := io.ReadFull(br, sel); err != nil {
		return nil, fmt.Errorf("socks5 greeting reply: %w", err)
	}
	if sel[0] != 0x05 {
		return nil, fmt.Errorf("socks5: bad version %d", sel[0])
	}
	switch sel[1] {
	case 0x00:
	case 0x02:
		if len(user) > 255 || len(pass) > 255 {
			return nil, errors.New("socks5: credentials too long")
		}
		auth := []byte{0x01, byte(len(user))}
		auth = append(auth, user...)
		auth = append(auth, byte(len(pass)))
		auth = append(auth, pass...)
		if _, err := conn.Write(auth); err != nil {
			return nil, fmt.Errorf("socks5 auth: %w", err)
		}
		resp := make([]byte, 2)
		if _, err := io.ReadFull(br, resp); err != nil {
			return nil, fmt.Errorf("socks5 auth reply: %w", err)
		}
		if resp[1] != 0x00 {
			return nil, errors.New("socks5: authentication failed")
		}
	case 0xff:
		return nil, errors.New("socks5: no acceptable auth method")
	default:
		return nil, fmt.Errorf("socks5: unsupported auth method %d", sel[1])
	}

	req := []byte{0x05, 0x01, 0x00}
	ip := net.ParseIP(host)
	switch {
	case ip != nil && ip.To4() != nil:
		req = append(req, 0x01)
		req = append(req, ip.To4()...)
	case ip != nil && ip.To16() != nil:
		req = append(req, 0x04)
		req = append(req, ip.To16()...)
	default:
		if len(host) > 255 {
			return nil, errors.New("socks5: hostname too long")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port&0xff))
	if _, err := conn.Write(req); err != nil {
		return nil, fmt.Errorf("socks5 connect req: %w", err)
	}
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(br, hdr); err != nil {
		return nil, fmt.Errorf("socks5 connect reply: %w", err)
	}
	if hdr[0] != 0x05 {
		return nil, fmt.Errorf("socks5: bad reply version %d", hdr[0])
	}
	if hdr[1] != 0x00 {
		return nil, fmt.Errorf("socks5: connect failed (code %d)", hdr[1])
	}
	// Consume bound address.
	var skip int
	switch hdr[3] {
	case 0x01:
		skip = 4
	case 0x04:
		skip = 16
	case 0x03:
		l, err := br.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("socks5: bad bind address: %w", err)
		}
		skip = int(l)
	default:
		return nil, fmt.Errorf("socks5: bad address type %d", hdr[3])
	}
	if _, err := io.CopyN(io.Discard, br, int64(skip+2)); err != nil {
		return nil, fmt.Errorf("socks5: truncated bind address: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	ok = true
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// ---------- SOCKS4 / 4a ----------

type socks4Dialer struct {
	proxy   *url.URL
	timeout time.Duration
}

func (d *socks4Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if !strings.HasPrefix(network, "tcp") {
		return nil, fmt.Errorf("socks4: unsupported network %s", network)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("socks4: bad port %q", portStr)
	}
	conn, err := dialTimeout(ctx, "tcp", d.proxy.Host, d.timeout)
	if err != nil {
		return nil, fmt.Errorf("socks4 connect: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	deadline := time.Now().Add(d.timeout)
	if dl, okd := ctx.Deadline(); okd && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	var userid string
	if d.proxy.User != nil {
		userid = d.proxy.User.Username()
	}
	req := []byte{0x04, 0x01, byte(port >> 8), byte(port & 0xff)}
	ip := net.ParseIP(host)
	if ip4 := ip.To4(); ip4 != nil {
		req = append(req, ip4...)
		req = append(req, []byte(userid)...)
		req = append(req, 0x00)
	} else {
		// SOCKS4a: let the proxy resolve the hostname.
		req = append(req, 0x00, 0x00, 0x00, 0x01)
		req = append(req, []byte(userid)...)
		req = append(req, 0x00)
		req = append(req, []byte(host)...)
		req = append(req, 0x00)
	}
	if _, err := conn.Write(req); err != nil {
		return nil, fmt.Errorf("socks4 request: %w", err)
	}
	reply := make([]byte, 8)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return nil, fmt.Errorf("socks4 reply: %w", err)
	}
	if reply[1] != 0x5a {
		return nil, fmt.Errorf("socks4: request rejected (code %d)", reply[1])
	}
	_ = conn.SetDeadline(time.Time{})
	ok = true
	return conn, nil
}

// ---------- HTTP client per egress ----------

type clientEntry struct {
	client    *http.Client
	transport *http.Transport
	key       string
}

type clientPool struct {
	mu      sync.Mutex
	entries map[string]*clientEntry
}

func newClientPool() *clientPool {
	return &clientPool{entries: make(map[string]*clientEntry)}
}

// clientForProxy builds (or reuses) an HTTP client that sends all traffic
// through the given proxy URL. The key must change when the proxy URL changes.
func (cp *clientPool) clientForProxy(id, rawURL string) (*http.Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	cp.mu.Lock()
	if e, ok := cp.entries[id]; ok && e.key == rawURL {
		cp.mu.Unlock()
		return e.client, nil
	}
	if old, ok := cp.entries[id]; ok {
		old.transport.CloseIdleConnections()
		delete(cp.entries, id)
	}
	cp.mu.Unlock()

	tr := &http.Transport{
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 180 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	dialer, err := newDialer(u, 15*time.Second)
	if err != nil {
		return nil, err
	}
	if dialer != nil {
		tr.DialContext = dialer.DialContext
	} else {
		tr.Proxy = http.ProxyURL(u)
	}
	e := &clientEntry{
		client: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		transport: tr,
		key:       rawURL,
	}
	cp.mu.Lock()
	if old, ok := cp.entries[id]; ok {
		old.transport.CloseIdleConnections()
	}
	cp.entries[id] = e
	cp.mu.Unlock()
	return e.client, nil
}

func (cp *clientPool) remove(id string) {
	cp.mu.Lock()
	if e, ok := cp.entries[id]; ok {
		e.transport.CloseIdleConnections()
		delete(cp.entries, id)
	}
	cp.mu.Unlock()
}

func (cp *clientPool) closeAllIdle() {
	cp.mu.Lock()
	for _, e := range cp.entries {
		e.transport.CloseIdleConnections()
	}
	cp.mu.Unlock()
}

// directTransport is used for the local (no proxy) egress.
func newDirectClient() *http.Client {
	tr := &http.Transport{
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 180 * time.Second,
		ExpectContinueTimeout: time.Second,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// torClient builds an HTTP client that dials through the local Tor SOCKS5 port.
func torClient(addr string) (*http.Client, *http.Transport, error) {
	u, err := url.Parse("socks5://" + addr)
	if err != nil {
		return nil, nil, err
	}
	if u.Host == "" {
		return nil, nil, fmt.Errorf("bad tor address %q", addr)
	}
	tr := &http.Transport{
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 180 * time.Second,
		DialContext:           (&socks5Dialer{proxy: u, timeout: 30 * time.Second}).DialContext,
	}
	cl := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return cl, tr, nil
}

// tidyURL removes trailing slashes.
func tidyURL(s string) string {
	return strings.TrimRight(strings.TrimSpace(s), "/")
}

var _ = binary.BigEndian
