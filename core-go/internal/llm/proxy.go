package llm

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ValidateProxyURL verifies that proxyURL is empty or uses http, https, socks5, or socks5h.
func ValidateProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy_url: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (expected http, https, socks5, or socks5h)", u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" {
		return nil, fmt.Errorf("invalid proxy_url: host is required")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	return u, nil
}

// NewHTTPClient returns an *http.Client configured with timeout and optional http/https/socks5/socks5h proxy.
func NewHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	u, err := ValidateProxyURL(proxyURL)
	if err != nil {
		return nil, err
	}

	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}

	if u != nil {
		switch u.Scheme {
		case "http", "https":
			tr.Proxy = http.ProxyURL(u)
		case "socks5", "socks5h":
			tr.Proxy = nil
			tr.DialContext = newSOCKS5Dialer(u, u.Scheme == "socks5h")
		}
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}, nil
}

func newHTTPClientBestEffort(proxyURL string, timeout time.Duration) *http.Client {
	client, err := NewHTTPClient(proxyURL, timeout)
	if err == nil && client != nil {
		return client
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return &http.Client{Timeout: timeout}
}

func newSOCKS5Dialer(proxyURL *url.URL, remoteDNS bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	proxyAddr := proxyURL.Host
	if _, _, err := net.SplitHostPort(proxyAddr); err != nil {
		proxyAddr = net.JoinHostPort(proxyAddr, "1080")
	}
	var username, password string
	hasAuth := false
	if proxyURL.User != nil {
		username = proxyURL.User.Username()
		password, _ = proxyURL.User.Password()
		hasAuth = true
	}

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" && network != "tcp4" && network != "tcp6" {
			return nil, fmt.Errorf("socks5 unsupported network %q", network)
		}
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("socks5 invalid target %q: %w", addr, err)
		}
		portNum, err := strconv.Atoi(portStr)
		if err != nil || portNum < 1 || portNum > 65535 {
			return nil, fmt.Errorf("socks5 invalid port %q", portStr)
		}

		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", proxyAddr)
		if err != nil {
			return nil, fmt.Errorf("dial socks5 proxy %s: %w", proxyAddr, err)
		}

		if dl, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(dl)
		}
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				_ = conn.Close()
			case <-done:
			}
		}()

		if err := socks5Handshake(ctx, conn, hasAuth, username, password, host, uint16(portNum), remoteDNS); err != nil {
			_ = conn.Close()
			return nil, err
		}
		_ = conn.SetDeadline(time.Time{})
		return conn, nil
	}
}

func socks5Handshake(ctx context.Context, conn net.Conn, hasAuth bool, user, pass, host string, port uint16, remoteDNS bool) error {
	methods := []byte{0x05, 0x01, 0x00}
	if hasAuth {
		methods = []byte{0x05, 0x02, 0x00, 0x02}
	}
	if _, err := conn.Write(methods); err != nil {
		return fmt.Errorf("socks5 write greeting: %w", err)
	}
	var choice [2]byte
	if _, err := io.ReadFull(conn, choice[:]); err != nil {
		return fmt.Errorf("socks5 read greeting: %w", err)
	}
	if choice[0] != 0x05 {
		return fmt.Errorf("socks5 unexpected version %d", choice[0])
	}
	switch choice[1] {
	case 0x00:
	case 0x02:
		if !hasAuth || len(user) > 255 || len(pass) > 255 {
			return fmt.Errorf("socks5 username/password auth rejected")
		}
		authReq := make([]byte, 0, 3+len(user)+len(pass))
		authReq = append(authReq, 0x01, byte(len(user)))
		authReq = append(authReq, user...)
		authReq = append(authReq, byte(len(pass)))
		authReq = append(authReq, pass...)
		if _, err := conn.Write(authReq); err != nil {
			return fmt.Errorf("socks5 write auth: %w", err)
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			return fmt.Errorf("socks5 read auth: %w", err)
		}
		if authResp[1] != 0x00 {
			return fmt.Errorf("socks5 auth failed (status %d)", authResp[1])
		}
	default:
		return fmt.Errorf("socks5 no acceptable auth method (%d)", choice[1])
	}

	req := make([]byte, 0, 10+len(host))
	req = append(req, 0x05, 0x01, 0x00)

	ip := net.ParseIP(host)
	if ip == nil && !remoteDNS {
		if ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host); err == nil && len(ips) > 0 {
			ip = ips[0]
		}
	}

	if ip4 := ip.To4(); ip4 != nil {
		req = append(req, 0x01)
		req = append(req, ip4...)
	} else if ip16 := ip.To16(); ip16 != nil {
		req = append(req, 0x04)
		req = append(req, ip16...)
	} else {
		if len(host) > 255 {
			return fmt.Errorf("socks5 hostname too long")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}

	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], port)
	req = append(req, portBuf[:]...)

	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("socks5 write connect: %w", err)
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fmt.Errorf("socks5 read connect reply: %w", err)
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		return fmt.Errorf("socks5 connect failed (reply %d)", hdr[1])
	}

	var discardLen int
	switch hdr[3] {
	case 0x01:
		discardLen = 4 + 2
	case 0x04:
		discardLen = 16 + 2
	case 0x03:
		var ln [1]byte
		if _, err := io.ReadFull(conn, ln[:]); err != nil {
			return fmt.Errorf("socks5 read bound domain len: %w", err)
		}
		discardLen = int(ln[0]) + 2
	default:
		return fmt.Errorf("socks5 unknown bound address type %d", hdr[3])
	}
	if discardLen > 0 {
		buf := make([]byte, discardLen)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return fmt.Errorf("socks5 read bound address: %w", err)
		}
	}
	return nil
}

// AppendProxyEnv replaces or appends standard HTTP/HTTPS/ALL proxy environment variables.
func AppendProxyEnv(env []string, proxyURL string) []string {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" {
		return env
	}
	proxyKeys := map[string]bool{
		"HTTP_PROXY":  true,
		"HTTPS_PROXY": true,
		"ALL_PROXY":   true,
		"http_proxy":  true,
		"https_proxy": true,
		"all_proxy":   true,
	}
	out := make([]string, 0, len(env)+6)
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if ok && proxyKeys[key] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"HTTP_PROXY="+trimmed,
		"HTTPS_PROXY="+trimmed,
		"ALL_PROXY="+trimmed,
		"http_proxy="+trimmed,
		"https_proxy="+trimmed,
		"all_proxy="+trimmed,
	)
	return out
}

func applyExtraHeaders(req *http.Request, headers map[string]string) {
	for k, v := range headers {
		key := strings.TrimSpace(k)
		if key == "" || strings.EqualFold(key, "Host") {
			continue
		}
		req.Header.Set(key, v)
	}
}
