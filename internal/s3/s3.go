// Package s3 puts, gets and deletes single objects in an S3 compatible bucket
// the user names. The endpoint is a user supplied URL, so HTTPClient refuses
// every address that is not public.
package s3

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/blameharry/hanrel/internal/validate"
)

// MaxObject is the most one PUT may carry in S3.
// ponytail: no multipart upload; add it when a database's dump outgrows 5 GiB.
const MaxObject = 5 << 30

// Target is a bucket and the credentials for it. Endpoint is the https origin
// of the service, such as https://s3.eu-central-1.amazonaws.com.
type Target struct {
	Endpoint, Region, Bucket, Prefix string
	AccessKey, SecretKey             string
}

var (
	bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionRe = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	prefixRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{0,200}$`)
	accessRe = regexp.MustCompile(`^[A-Za-z0-9._+/=-]{1,128}$`)
	hostRe   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	codeRe   = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
)

// Validate checks every field against its allowlist. None may hold a character
// that needs escaping in a URL, so what is signed is what is sent.
func (t Target) Validate() error {
	bad := func(field, why string) error { return fmt.Errorf("%w: %s: %s", validate.ErrInvalid, field, why) }
	u, err := url.Parse(t.Endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		!hostRe.MatchString(u.Hostname()) || strings.Trim(u.Port(), "0123456789") != "" || t.Endpoint != "https://"+u.Host {
		return bad("endpoint", "must be https://host or https://host:port, without a path")
	}
	switch {
	case !regionRe.MatchString(t.Region):
		return bad("region", "must be 1 to 40 of [a-z0-9-]")
	case !bucketRe.MatchString(t.Bucket) || strings.Contains(t.Bucket, ".."):
		return bad("bucket", "must be an S3 bucket name")
	case !prefixRe.MatchString(t.Prefix) || (t.Prefix != "" && path.Clean("/"+t.Prefix) != "/"+t.Prefix):
		return bad("prefix", "must be a clean path of [A-Za-z0-9._/-], without a '/' at either end")
	case !accessRe.MatchString(t.AccessKey):
		return bad("accessKey", "must be 1 to 128 of [A-Za-z0-9._+/=-]")
	case len(t.SecretKey) < 8 || len(t.SecretKey) > 256 || strings.ContainsFunc(t.SecretKey, func(r rune) bool { return r <= ' ' || r > '~' }):
		return bad("secretKey", "must be 8 to 256 printable characters")
	}
	return nil
}

// URL is where the object called name lives: path style, which every S3
// compatible service takes. name must need no escaping.
func (t Target) URL(name string) string {
	return t.Endpoint + "/" + path.Join(t.Bucket, t.Prefix, name)
}

// Why HTTPClient refuses an endpoint.
var (
	ErrRedirect  = errors.New("the endpoint redirects; name the final one")
	ErrNotPublic = errors.New("the endpoint is not a public address")
)

// HTTPClient connects to public addresses only. The check is made on the
// address being dialed, after DNS, so a name cannot resolve to one address
// for a check and to another for the connection. It uses no proxy, and a
// redirect is an error: it could name any other host.
func HTTPClient() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: publicOnly}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: d.DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
			ResponseHeaderTimeout: 5 * time.Minute, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 4,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirect
		},
	}
}

func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return errors.New("the endpoint has no usable address")
	}
	if validate.PublicAddr(ap.Addr()) != nil {
		return ErrNotPublic
	}
	return nil
}

// Client works on one target. HTTP is HTTPClient() outside tests.
type Client struct {
	Target Target
	HTTP   *http.Client
}

// emptySHA256 is the hash of no body.
const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// Put stores size bytes of body, whose hex SHA-256 is sum, as url (from
// Target.URL). The service checks the hash.
func (c Client) Put(ctx context.Context, url string, body io.Reader, size int64, sum string) error {
	if size > MaxObject {
		return fmt.Errorf("%d bytes is over the 5 GiB one upload may hold", size)
	}
	resp, err := c.do(ctx, http.MethodPut, url, body, size, sum)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Get opens url. The caller closes it, and checks what it reads.
func (c Client) Get(ctx context.Context, url string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, http.MethodGet, url, nil, 0, emptySHA256)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Delete removes url. A missing object is not an error.
func (c Client) Delete(ctx context.Context, url string) error {
	resp, err := c.do(ctx, http.MethodDelete, url, nil, 0, emptySHA256)
	if e := (*Error)(nil); errors.As(err, &e) && e.Status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Error is a refusal by the service: its status and S3 error code, and
// nothing else it said.
type Error struct {
	Status int
	Code   string
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("the bucket answered %d", e.Status)
	}
	return fmt.Sprintf("the bucket answered %d %s", e.Status, e.Code)
}

func (c Client) do(ctx context.Context, method, rawURL string, body io.Reader, size int64, sum string) (*http.Response, error) {
	if !strings.HasPrefix(rawURL, c.Target.Endpoint+"/"+c.Target.Bucket+"/") {
		return nil, errors.New("the object is in another bucket than the one configured now")
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, errors.New("bad object URL")
	}
	if body != nil {
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
	}
	c.sign(req, sum, time.Now())
	resp, err := c.HTTP.Do(req) //nolint:gosec // G704: the endpoint is validated https, and HTTPClient dials public addresses only
	if err != nil {
		if ue := (*url.Error)(nil); errors.As(err, &ue) {
			err = ue.Err // without the URL
		}
		return nil, fmt.Errorf("reach the bucket: %w", err)
	}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	var x struct{ Code string }
	_ = xml.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&x) // not every answer is S3's XML
	if !codeRe.MatchString(x.Code) {
		x.Code = ""
	}
	return nil, &Error{Status: resp.StatusCode, Code: x.Code}
}

// sign adds AWS Signature Version 4 headers over the method, path, body hash,
// host and every header already set. The path holds only characters that need
// no escaping, and there is no query.
func (c Client) sign(req *http.Request, sum string, now time.Time) {
	stamp := now.UTC().Format("20060102T150405Z")
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", sum)
	headers := map[string]string{"host": req.URL.Host}
	names := []string{"host"}
	for k := range req.Header {
		k = strings.ToLower(k)
		headers[k] = strings.TrimSpace(req.Header.Get(k))
		names = append(names, k)
	}
	slices.Sort(names)
	var canonical strings.Builder
	canonical.WriteString(req.Method + "\n" + req.URL.Path + "\n\n")
	for _, k := range names {
		canonical.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	canonical.WriteString("\n" + signed + "\n" + sum)

	scope := stamp[:8] + "/" + c.Target.Region + "/s3/aws4_request"
	hash := sha256.Sum256([]byte(canonical.String()))
	key := []byte("AWS4" + c.Target.SecretKey)
	for _, part := range []string{stamp[:8], c.Target.Region, "s3", "aws4_request"} {
		key = mac(key, part)
	}
	sig := hex.EncodeToString(mac(key, "AWS4-HMAC-SHA256\n"+stamp+"\n"+scope+"\n"+hex.EncodeToString(hash[:])))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.Target.AccessKey+"/"+scope+",SignedHeaders="+signed+",Signature="+sig)
}

func mac(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = io.WriteString(m, s) // hash writes never fail
	return m.Sum(nil)
}
