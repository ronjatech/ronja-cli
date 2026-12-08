package outpost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Client talks to the server's outpost routes. It carries no credential: the
// link is authorized by its code, a report by its signature.
type Client struct {
	base *url.URL
	http *http.Client
	now  func() time.Time
}

// NewClient checks serverURL and builds a client that follows HTTPS_PROXY (or
// proxy, when install recorded one), the Windows system proxy, and trusts
// caFile's certificates beside the system's, for a proxy that inspects TLS.
func NewClient(serverURL, caFile, proxy string) (*Client, error) {
	base, err := CheckServerURL(serverURL)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.Proxy = proxyFunc(proxy)
	if caFile != "" {
		pool, err := certPool(caFile)
		if err != nil {
			return nil, err
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &Client{base: base, http: &http.Client{Transport: tr, CheckRedirect: noRedirect}, now: time.Now}, nil
}

// CheckServerURL refuses anything but HTTPS, except plain HTTP to this
// machine itself, which a local development server uses.
func CheckServerURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("--url %q is not a server address such as %s", raw, DefaultURL)
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopbackHost(u.Hostname()):
	default:
		return nil, fmt.Errorf("--url %q: an outpost talks to Ronja only over https", raw)
	}
	return u, nil
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// noRedirect keeps a signed request on the host it was signed for.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func proxyFunc(proxy string) func(*http.Request) (*url.URL, error) {
	if proxy != "" {
		if u, err := url.Parse(proxy); err == nil && u.Host != "" {
			return http.ProxyURL(u)
		}
	}
	return func(r *http.Request) (*url.URL, error) {
		if u, err := http.ProxyFromEnvironment(r); u != nil || err != nil {
			return u, err
		}
		return systemProxy(r)
	}
}

// bypassed reports whether host matches an entry of a WinHTTP bypass list,
// lower-cased: <local> (a name without a dot), or a name or address where *
// stands for any run of characters (*.corp.example, 10.*, 192.168.*.5).
func bypassed(host string, bypass []string) bool {
	host = strings.ToLower(host)
	for _, b := range bypass {
		if b == "<local>" && !strings.Contains(host, ".") || wildcardMatch(b, host) {
			return true
		}
	}
	return false
}

func wildcardMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return len(s) >= len(last) && strings.HasSuffix(s, last)
}

func certPool(caFile string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("--ca-file: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("--ca-file %s holds no PEM certificate", caFile)
	}
	return pool, nil
}

// APIError is a refusal from the server, with its code when it sent one.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("Ronja refused (HTTP %d): %s", e.Status, e.Message)
	}
	return fmt.Sprintf("Ronja answered HTTP %d", e.Status)
}

// post sends body to path, signed with key for outpostID (empty for the
// link), and decodes a 200 answer into out.
func (c *Client) post(ctx context.Context, path string, key ed25519.PrivateKey, outpostID string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ronja-outpost/"+Version)
	signRequest(req, key, outpostID, raw, c.now())
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("reach %s: %w", c.base.Host, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read the answer from %s: %w", c.base.Host, err)
	}
	if resp.StatusCode != http.StatusOK {
		e := &APIError{Status: resp.StatusCode}
		var msg struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if json.Unmarshal(b, &msg) == nil {
			e.Code, e.Message = msg.Code, msg.Error
		}
		return e
	}
	return json.Unmarshal(b, out)
}

// LinkAnswer is the server's answer to a link.
type LinkAnswer struct {
	OutpostID string `json:"outpostId"`
	Name      string `json:"name"`
	Confirmed bool   `json:"confirmed"`
}

// Link spends code with the keys' public halves, signed with the outpost key.
func (c *Client) Link(ctx context.Context, code string, k *Keys, m machineInfo) (LinkAnswer, error) {
	var ans LinkAnswer
	err := c.post(ctx, "/api/v2/outpost/link", k.Outpost, "", map[string]any{
		"code": code, "publicKey": k.PublicKey(), "wgPublicKey": k.NetworkPublicKey(), "machine": m,
	}, &ans)
	if err != nil {
		return LinkAnswer{}, err
	}
	if ans.OutpostID == "" {
		return LinkAnswer{}, errors.New("the answer to the link names no outpost")
	}
	return ans, nil
}

// Report is what the worker sends every 5 minutes (api/v2/outpost.ReportInput).
type Report struct {
	Version   string  `json:"version"`
	System    string  `json:"system,omitempty"`
	MachineID string  `json:"machineId"`
	Reach     Reach   `json:"reach"`
	Checks    []Check `json:"checks,omitempty"`
	// SelfUpdate is false when IT turned updates off at install, or for a
	// development build; the server then names no wanted version.
	SelfUpdate bool `json:"selfUpdate"`
	// FailedVersion is the last release refused or rolled back, which the
	// server stops asking for.
	FailedVersion string `json:"failedVersion,omitempty"`
	// Tunnels is how many relay connections the outpost holds now.
	Tunnels int `json:"tunnels"`
}

// ReportAnswer is the server's answer to a report.
type ReportAnswer struct {
	Confirmed bool `json:"confirmed"`
	Revoked   bool `json:"revoked"`
	// WantedVersion is the release the server asks this outpost to run,
	// when it runs another.
	WantedVersion string `json:"wantedVersion,omitempty"`
	// Relays are the relay hosts to hold a connection to, once the outpost
	// is confirmed; PassKey is the key the server signs network passes with.
	Relays  []string `json:"relays,omitempty"`
	PassKey string   `json:"passKey,omitempty"`
}

// Report sends r signed with the outpost key.
func (c *Client) Report(ctx context.Context, outpostID string, key ed25519.PrivateKey, r Report) (ReportAnswer, error) {
	var ans ReportAnswer
	err := c.post(ctx, "/api/v2/outpost/report", key, outpostID, r, &ans)
	return ans, err
}
