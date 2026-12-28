package redfish

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Defaults of the client and the crawl. A BMC's web server is small and
// often single-threaded: one connection, one request at a time.
const (
	DefaultRequestTimeout = 30 * time.Second
	DefaultMaxBody        = 8 << 20
	DefaultMaxResources   = 4000
	DefaultCallTimeout    = 5 * time.Minute
	maxRetryAfter         = 10 * time.Second
)

// TLS verdicts, as the report states them.
const (
	TLSVerified   = "verified"   // chains to the roots and names the address
	TLSPinned     = "pinned"     // the leaf certificate's SHA-256 is one the caller gave
	TLSUnverified = "unverified" // --insecure: nothing was checked
)

// Credentials are the BMC account. The zero value reads without
// authentication (what a BMC serves to anyone: the service root, usually).
type Credentials struct {
	User     string
	Password string
}

// IsZero reports whether no account was given.
func (c Credentials) IsZero() bool { return c.User == "" && c.Password == "" }

// ParseCredentials reads the first non-empty line of r as `user:password`,
// split at the first colon (RFC 7617 forbids a colon in the user-id). The
// error never quotes the input.
func ParseCredentials(r io.Reader) (Credentials, error) {
	sc := bufio.NewScanner(io.LimitReader(r, 64<<10))
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		user, pass, ok := strings.Cut(line, ":")
		if !ok || user == "" {
			return Credentials{}, errors.New("credentials: the first line must be user:password")
		}
		return Credentials{User: user, Password: pass}, nil
	}
	if err := sc.Err(); err != nil {
		return Credentials{}, fmt.Errorf("credentials: %w", err)
	}
	return Credentials{}, errors.New("credentials: empty input (want one line user:password)")
}

// Options configure a Client.
type Options struct {
	Creds          Credentials
	Pins           []string // "sha256:<hex>" of acceptable leaf certificates (DER)
	CAFile         string   // extra PEM roots
	Insecure       bool     // no verification at all
	RequestTimeout time.Duration
	MaxBody        int64
}

// Endpoint is a BMC address reduced to scheme https and host[:port].
type Endpoint struct {
	Host string // as dialled: host or host:port
	Name string // the host part, for certificate verification
}

// ParseEndpoint accepts `host`, `host:port`, `[v6]:port` or
// `https://host[:port][/]`. http:// is refused: the credentials would
// travel in clear. A path, a query or a user-info part is refused too.
func ParseEndpoint(s string) (Endpoint, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Endpoint{}, errors.New("empty BMC address")
	}
	q := quoteAddr(s) // every message quotes the address without a user-info part
	raw := s
	if !strings.Contains(s, "://") {
		raw = "https://" + s
	}
	u, err := url.Parse(raw)
	if err != nil {
		// url.Error repeats the input, user-info and all: not quoted.
		return Endpoint{}, fmt.Errorf("BMC address %s is not a valid host or URL", q)
	}
	switch {
	case u.Scheme == "http":
		return Endpoint{}, fmt.Errorf("BMC address %s: http:// is refused (the credentials would travel in clear); use https", q)
	case u.Scheme != "https":
		return Endpoint{}, fmt.Errorf("BMC address %s: scheme %q is not https", q, u.Scheme)
	case u.User != nil:
		return Endpoint{}, fmt.Errorf("BMC address %s: credentials do not go in the address; use --stdin-file", q)
	case u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "":
		return Endpoint{}, fmt.Errorf("BMC address %s: give the host only, not a path", q)
	case u.Hostname() == "":
		return Endpoint{}, fmt.Errorf("BMC address %s: no host", q)
	}
	return Endpoint{Host: u.Host, Name: u.Hostname()}, nil
}

// quoteAddr quotes an address as typed, with anything before an '@' (a
// user-info part, which may hold a password) replaced by "…".
func quoteAddr(s string) string {
	if i := strings.LastIndex(s, "@"); i >= 0 {
		pre := ""
		if j := strings.Index(s, "://"); j >= 0 && j < i {
			pre = s[:j+3]
		}
		s = pre + "…@" + s[i+1:]
	}
	return strconv.Quote(s)
}

// Client is a GET-only Redfish client for one BMC.
type Client struct {
	ep    Endpoint
	creds Credentials
	http  *http.Client
	max   int64

	mu   sync.Mutex
	seen string // the leaf fingerprint the BMC presented, "sha256:<hex>"
	mode string // the TLS verdict of the last handshake
}

// TLSError is a certificate the client did not accept. Fingerprint is what
// the BMC presented, so that the operator can pin it by their own act.
type TLSError struct {
	Fingerprint string
	Reason      string
}

func (e *TLSError) Error() string {
	return fmt.Sprintf("the BMC's certificate is not trusted (%s); it presented %s", e.Reason, e.Fingerprint)
}

// NewClient builds a client. It sends nothing.
func NewClient(ep Endpoint, o Options) (*Client, error) {
	c := &Client{ep: ep, creds: o.Creds, max: o.MaxBody}
	if c.max <= 0 {
		c.max = DefaultMaxBody
	}
	rt := o.RequestTimeout
	if rt <= 0 {
		rt = DefaultRequestTimeout
	}
	pins := map[string]bool{}
	for _, p := range o.Pins {
		n, err := NormalizePin(p)
		if err != nil {
			return nil, err
		}
		pins[n] = true
	}
	var roots *x509.CertPool
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, fmt.Errorf("--ca-file: %w", err)
		}
		roots = x509.NewCertPool()
		if sys, err := x509.SystemCertPool(); err == nil {
			roots = sys
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("--ca-file %s: no PEM certificate in it", o.CAFile)
		}
	}
	tc := &tls.Config{
		MinVersion: tls.VersionTLS12,
		// Verification is done in VerifyConnection, by this code, so that
		// the presented fingerprint is known whatever the verdict and a pin
		// can stand in for a chain.
		InsecureSkipVerify: true, //nolint:gosec // verified in VerifyConnection below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return &TLSError{Reason: "no certificate presented"}
			}
			leaf := cs.PeerCertificates[0]
			sum := sha256.Sum256(leaf.Raw)
			fp := "sha256:" + hex.EncodeToString(sum[:])
			c.mu.Lock()
			c.seen = fp
			c.mu.Unlock()
			mode, err := verdict(leaf, cs.PeerCertificates[1:], fp, ep.Name, pins, roots, o.Insecure)
			if err != nil {
				return err
			}
			c.mu.Lock()
			c.mode = mode
			c.mu.Unlock()
			return nil
		},
	}
	tr := &http.Transport{
		TLSClientConfig:       tc,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: rt,
		MaxIdleConns:          1,
		MaxIdleConnsPerHost:   1,
		MaxConnsPerHost:       1,
		IdleConnTimeout:       30 * time.Second,
		DisableCompression:    false,
		Proxy:                 nil, // a BMC is reached directly: the credentials go nowhere else
	}
	c.http = &http.Client{
		Transport: getOnlyTransport{tr},
		Timeout:   rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" || req.URL.Host != ep.Host {
				return fmt.Errorf("redirect to %s://%s refused: the credentials go only to %s", req.URL.Scheme, req.URL.Host, ep.Host)
			}
			return nil
		},
	}
	return c, nil
}

// verdict decides whether a presented certificate is accepted, and how.
func verdict(leaf *x509.Certificate, inter []*x509.Certificate, fp, name string, pins map[string]bool, roots *x509.CertPool, insecure bool) (string, error) {
	if len(pins) > 0 {
		if pins[fp] {
			return TLSPinned, nil
		}
		return "", &TLSError{Fingerprint: fp, Reason: "it is not the pinned certificate"}
	}
	if insecure {
		return TLSUnverified, nil
	}
	pool := x509.NewCertPool()
	for _, c := range inter {
		pool.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: pool, DNSName: name}); err != nil {
		return "", &TLSError{Fingerprint: fp, Reason: shortX509(err)}
	}
	return TLSVerified, nil
}

func shortX509(err error) string {
	var ua x509.UnknownAuthorityError
	var hn x509.HostnameError
	var ci x509.CertificateInvalidError
	switch {
	case errors.As(err, &ua):
		return "signed by an unknown authority, or self-signed"
	case errors.As(err, &hn):
		return "it does not name this address"
	case errors.As(err, &ci):
		return "invalid: " + ci.Error()
	}
	return err.Error()
}

// NormalizePin accepts "sha256:<hex>", "<hex>" or a colon-separated hex
// digest, and returns "sha256:<lowercase hex>".
func NormalizePin(p string) (string, error) {
	h := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(p)), "sha256:")
	h = strings.ReplaceAll(h, ":", "")
	if b, err := hex.DecodeString(h); err != nil || len(b) != sha256.Size {
		return "", fmt.Errorf("--pin %q: want sha256:<64 hex digits>", p)
	}
	return "sha256:" + h, nil
}

// TLSState is the verdict and the fingerprint of the last handshake.
func (c *Client) TLSState() (mode, fingerprint string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mode, c.seen
}

// Response is one GET's outcome. Status 0 means no HTTP answer (Err says
// why).
type Response struct {
	Status     int
	Body       []byte
	Truncated  bool // the body passed MaxBody and was cut
	RetryAfter time.Duration
	Err        error
}

// Get requests one path ("/redfish/v1/…", query allowed) with GET.
func (c *Client) Get(ctx context.Context, path string) Response {
	u := &url.URL{Scheme: "https", Host: c.ep.Host}
	p, q, _ := strings.Cut(path, "?")
	u.Path, u.RawQuery = p, q
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Response{Err: err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OData-Version", "4.0")
	if !c.creds.IsZero() {
		req.SetBasicAuth(c.creds.User, c.creds.Password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Response{Err: scrubErr(err)}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, c.max+1))
	r := Response{Status: resp.StatusCode}
	if err != nil {
		r.Err = scrubErr(err)
	}
	if int64(len(b)) > c.max {
		b, r.Truncated = b[:c.max], true
	}
	r.Body = bytes.TrimSpace(b)
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		var s int
		if _, err := fmt.Sscanf(ra, "%d", &s); err == nil && s >= 0 {
			r.RetryAfter = time.Duration(s) * time.Second
		}
	}
	return r
}

// scrubErr keeps a transport error readable and free of the request URL's
// details beyond the address (the URL never carries credentials: Basic auth
// is a header).
func scrubErr(err error) error {
	var te *TLSError
	if errors.As(err, &te) {
		return te
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// getOnlyTransport refuses every method but GET before anything is sent.
// It is the package's read-only guarantee in code: whatever a caller builds,
// no other method leaves this process.
type getOnlyTransport struct{ next http.RoundTripper }

// ErrNotGet is what a non-GET request gets from the transport.
var ErrNotGet = errors.New("redfish: only GET is ever sent to a BMC")

func (t getOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		return nil, ErrNotGet
	}
	if lp := strings.ToLower(req.URL.Path); strings.Contains(lp, "/actions/") || strings.HasSuffix(lp, "/actions") {
		return nil, fmt.Errorf("redfish: %s is an action target; actions are never requested", req.URL.Path)
	}
	return t.next.RoundTrip(req)
}
