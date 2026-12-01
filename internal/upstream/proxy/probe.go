package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// ErrUnsupportedScheme means the proxy parses but is outside our three implemented schemes.
var ErrUnsupportedScheme = errors.New("proxy: unsupported scheme")

// Parse normalizes and validates a proxy string.
//
// A real pitfall (2026-11-22): stored egresses are `host:port` (**no scheme**),
// and `url.Parse` treats `host` as the scheme (dots are legal in schemes),
// leaving `u.Host` empty and `transport.Proxy` unset — **per-account egress silently broken** —
// all accounts fell back to the global env proxy. This adds `http://` and, on parse failure,
// errors clearly so callers use the global egress rather than pretending a dedicated one.
func Parse(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("proxy: empty")
	}
	if !strings.Contains(s, "://") {
		// Most proxy gateways (including bringyour / proxylane) use HTTP CONNECT.
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("proxy: %w", err)
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedScheme, u.Scheme)
	}
	if u.Host == "" || u.Port() == "" {
		return nil, fmt.Errorf("proxy: missing host:port (%q)", raw)
	}
	return u, nil
}

// Probe verifies the proxy can reach target (host:port): send HTTP CONNECT and check 2xx.
//
// Only http / https (CONNECT) implemented. socks5 and unsupported schemes return ErrUnsupportedScheme,
// which callers treat as "unknown" not "usable" — prefer the global egress over guessing.
func Probe(ctx context.Context, raw, target string) error {
	u, err := Parse(raw)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "http", "https":
	case "socks5", "socks5h":
		return ErrUnsupportedScheme
	}

	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return fmt.Errorf("proxy: cannot connect to egress: %w", err)
	}
	defer conn.Close()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(5 * time.Second)
	}
	_ = conn.SetDeadline(deadline)

	if u.Scheme == "https" {
		host := u.Hostname()
		tc := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			return fmt.Errorf("proxy: TLS handshake failed: %w", err)
		}
		// Subsequent reads/writes go over TLS; Close is the outer conn (tc is a wrapper).
		conn = tc
	}

	var req strings.Builder
	req.WriteString("CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n")
	if u.User != nil {
		pw, _ := u.User.Password()
		token := base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + pw))
		req.WriteString("Proxy-Authorization: Basic " + token + "\r\n")
	}
	req.WriteString("\r\n")
	if _, err := conn.Write([]byte(req.String())); err != nil {
		return fmt.Errorf("proxy: failed to write CONNECT: %w", err)
	}

	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("proxy: failed to read CONNECT response: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 2 || !strings.HasPrefix(fields[1], "2") {
		return fmt.Errorf("proxy: CONNECT rejected (%s)", strings.TrimSpace(line))
	}
	return nil
}
