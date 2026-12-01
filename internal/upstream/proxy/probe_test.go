package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// TestParseNormalizesScheme locks in the fix for "add http:// when scheme is missing":
// stored values are `host:port`; url.Parse treats the host as a scheme, silently ignoring the proxy.
func TestParseNormalizesScheme(t *testing.T) {
	cases := []struct {
		raw      string
		wantHost string
		wantErr  bool
	}{
		{"06gvja.example.com:7161", "06gvja.example.com:7161", false},
		{"http://u:p@10.0.0.1:8080", "10.0.0.1:8080", false},
		{"https://proxy.example:443", "proxy.example:443", false},
		{"socks5://127.0.0.1:1080", "127.0.0.1:1080", false},
		{"", "", true},
		{"   ", "", true},
		{"example.com", "", true},   // no port
		{"ftp://host:21", "", true}, // unsupported scheme
	}
	for _, c := range cases {
		u, err := Parse(c.raw)
		if c.wantErr {
			if err == nil {
				t.Fatalf("%q should fail parsing, got %+v", c.raw, u)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q parse failed: %v", c.raw, err)
		}
		if u.Host != c.wantHost {
			t.Fatalf("%q -> host=%q, want %q", c.raw, u.Host, c.wantHost)
		}
	}
}

// fakeConnectProxy starts a fake proxy that only answers CONNECT.
func fakeConnectProxy(t *testing.T, status, wantAuth string) (addr string, gotAuth chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	gotAuth = make(chan string, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				var auth string
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if strings.HasPrefix(strings.ToLower(line), "proxy-authorization:") {
						auth = strings.TrimSpace(strings.SplitN(line, ":", 2)[1])
					}
					if line == "\r\n" {
						break
					}
				}
				select {
				case gotAuth <- auth:
				default:
				}
				_, _ = fmt.Fprintf(c, "HTTP/1.1 %s\r\n\r\n", status)
			}(conn)
		}
	}()
	return ln.Addr().String(), gotAuth
}

// TestProbeAcceptsConnect200 locks in "2xx means egress usable".
func TestProbeAcceptsConnect200(t *testing.T) {
	addr, _ := fakeConnectProxy(t, "200 Connection established", "")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := Probe(ctx, addr, "api.deepai.org:443"); err != nil {
		t.Fatalf("probe should succeed: %v", err)
	}
}

// TestProbeSendsBasicAuth locks in "send Proxy-Authorization when credentials exist":
// residential proxies almost always require auth; without it you only see 407.
func TestProbeSendsBasicAuth(t *testing.T) {
	addr, gotAuth := fakeConnectProxy(t, "200 OK", "")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := Probe(ctx, "http://user:pass@"+addr, "api.deepai.org:443"); err != nil {
		t.Fatalf("probe should succeed: %v", err)
	}
	select {
	case auth := <-gotAuth:
		if auth != "Basic dXNlcjpwYXNz" { // base64("user:pass")
			t.Fatalf("Proxy-Authorization = %q", auth)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake proxy did not receive Proxy-Authorization")
	}
}

// TestProbeRejectsNon2xx locks in "CONNECT rejected means unusable" and separates socks5 (unknown).
func TestProbeRejectsNon2xx(t *testing.T) {
	addr, _ := fakeConnectProxy(t, "407 Proxy Authentication Required", "")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := Probe(ctx, addr, "api.deepai.org:443"); err == nil {
		t.Fatal("407 should fail the probe")
	}

	if err := Probe(ctx, "socks5://127.0.0.1:1080", "api.deepai.org:443"); !errors.Is(err, ErrUnsupportedScheme) {
		t.Fatalf("socks5 should return ErrUnsupportedScheme, got %v", err)
	}
}
