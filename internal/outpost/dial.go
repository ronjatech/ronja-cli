package outpost

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

// relayTCPDial opens a relay's connection; a test replaces it.
var relayTCPDial = (&net.Dialer{}).DialContext

// relayDialer dials a relay on port 443 as the outpost's reports reach the
// server: through the same proxy, trusting the CA file beside the system's.
// It makes the TLS connection itself because tailscale.com v1.96's dialer
// verifies only against the system's roots.
func relayDialer(cfg *Config) (func(context.Context, string) (net.Conn, error), error) {
	var pool *x509.CertPool
	if cfg.CAFile != "" {
		p, err := certPool(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		pool = p
	}
	proxy := proxyFunc(cfg.Proxy)
	return func(ctx context.Context, host string) (net.Conn, error) {
		target := net.JoinHostPort(host, "443")
		pu, err := proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: host}})
		if err != nil {
			return nil, err
		}
		var c net.Conn
		if pu == nil {
			c, err = relayTCPDial(ctx, "tcp", target)
		} else {
			c, err = dialThroughProxy(ctx, pu, target, pool)
		}
		if err != nil {
			return nil, err
		}
		tc := tls.Client(c, &tls.Config{ServerName: host, RootCAs: pool, MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			c.Close()
			return nil, err
		}
		return tc, nil
	}, nil
}

// dialThroughProxy opens a tunnel to target with CONNECT.
func dialThroughProxy(ctx context.Context, pu *url.URL, target string, pool *x509.CertPool) (net.Conn, error) {
	var c net.Conn
	var err error
	switch pu.Scheme {
	case "http", "":
		c, err = (&net.Dialer{}).DialContext(ctx, "tcp", hostPort(pu, "80"))
	case "https":
		d := &tls.Dialer{Config: &tls.Config{ServerName: pu.Hostname(), RootCAs: pool, MinVersion: tls.VersionTLS12}}
		c, err = d.DialContext(ctx, "tcp", hostPort(pu, "443"))
	default:
		return nil, fmt.Errorf("proxy %s: only http and https proxies carry the relay connection", pu.Redacted())
	}
	if err != nil {
		return nil, fmt.Errorf("reach the proxy %s: %w", pu.Host, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: http.Header{}}
	if u := pu.User; u != nil {
		pw, _ := u.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.Username()+":"+pw)))
	}
	if err := req.Write(c); err != nil {
		c.Close()
		return nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("the proxy %s: %w", pu.Host, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.Close()
		return nil, fmt.Errorf("the proxy %s refused the connection to %s: %s", pu.Host, target, resp.Status)
	}
	_ = c.SetDeadline(time.Time{})
	return c, nil
}

func hostPort(u *url.URL, def string) string {
	if u.Port() != "" {
		return u.Host
	}
	return net.JoinHostPort(u.Hostname(), def)
}
