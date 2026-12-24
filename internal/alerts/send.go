package alerts

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/blameharry/hanrel/internal/s3"
	"github.com/blameharry/hanrel/internal/store"
	"github.com/blameharry/hanrel/internal/validate"
)

// maxAnswer is how much is read of an answer that says no. Any other is not read.
const maxAnswer = 4 << 10

// sendTimeout is for all of it, from the lookup to the answer.
var sendTimeout = 10 * time.Second // shorter in tests

var hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// CheckURL checks the URL of a webhook and returns its host. Which address that
// has is checked at each connection. No error says anything of the URL.
func CheckURL(raw string) (host string, err error) {
	bad := func(why string) (string, error) { return "", fmt.Errorf("%w: url: %s", validate.ErrInvalid, why) }
	u, err := url.Parse(raw)
	switch {
	case len(raw) > 2048 || err != nil || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r > '~' }):
		return bad("must be a URL, as the chat shows it for the webhook")
	case u.Scheme != "https":
		return bad("must begin with https://")
	case u.User != nil:
		return bad("must hold no user name or password")
	case u.Opaque != "" || u.Fragment != "" || !hostRe.MatchString(u.Hostname()) || strings.Trim(u.Port(), "0123456789") != "":
		return bad("must be https://host/path")
	}
	if a, err := netip.ParseAddr(u.Hostname()); err == nil && validate.PublicAddr(a) != nil {
		return bad("must be a public address")
	}
	return strings.ToLower(u.Host), nil
}

// FormatFor is the format of the service at host.
func FormatFor(host string) string {
	switch {
	case host == "discord.com" || strings.HasSuffix(host, ".discord.com") || host == "discordapp.com":
		return Discord
	case host == "hooks.slack.com" || host == "hooks.slack-gov.com":
		return Slack
	}
	return JSON
}

// Client is the client of buckets: it connects to public addresses only,
// checked on the address being dialed, uses no proxy and follows no redirect.
func Client() *http.Client {
	c := s3.HTTPClient()
	if t, ok := c.Transport.(*http.Transport); ok {
		t.MaxResponseHeaderBytes = 64 << 10
	}
	return c
}

// notTaken is a message that did not arrive. why is hanrel's own words, and all
// that Error says; said is what came from the other side, with what is known of
// the URL taken out.
type notTaken struct{ why, said string }

func (e *notTaken) Error() string { return e.why }

// post sends body to w. Its error is fit to store, log and show to the team: it
// holds nothing that the other side made up, which could be the URL.
func (m *Manager) post(ctx context.Context, w store.Webhook, body []byte) error {
	raw, err := m.open(w)
	if err != nil {
		return err
	}
	if _, err := CheckURL(raw); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, raw, bytes.NewReader(body))
	if err != nil {
		return errors.New("its URL cannot be used; set it again")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "hanrel")
	m.clientOnce.Do(func() {
		if m.HTTP == nil {
			m.HTTP = Client()
		}
	})
	resp, err := m.HTTP.Do(req) //nolint:gosec // G704: checked https, and Client dials public addresses only
	if err != nil {
		return &notTaken{why: why(ctx, err)}
	}
	defer func() { _ = resp.Body.Close() }() // what was not read ends the connection
	if resp.StatusCode/100 == 2 {
		return nil
	}
	said, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswer)) // as much as came in time
	return &notTaken{
		why:  strings.TrimSpace(fmt.Sprintf("it answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))),
		said: hide(string(said), raw),
	}
}

// why says what went wrong on the way. It quotes no error: those can hold what
// the other side sent, or an address that only this server can look up.
func why(ctx context.Context, err error) string {
	_, dns := errors.AsType[*net.DNSError](err)
	_, cert := errors.AsType[*tls.CertificateVerificationError](err)
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Sprintf("it did not answer within %d seconds", int(sendTimeout.Seconds()))
	case errors.Is(err, s3.ErrRedirect):
		return "it redirects, which hanrel does not follow; set the final URL"
	case errors.Is(err, s3.ErrNotPublic):
		return "its host is not a public address"
	case dns:
		return "its host has no address"
	case cert:
		return "its certificate is not valid"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "its host refused the connection"
	}
	return "the connection failed"
}

// hide takes what is secret of the URL raw out of text from outside, and cleans
// it. Short parts are left, being words more often: so it is for an owner only.
func hide(text, raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	secret := []string{raw, u.RequestURI(), u.Path, u.RawQuery}
	parts := strings.FieldsFunc(u.EscapedPath()+"/"+u.Path+"/"+u.RawQuery, func(r rune) bool { return strings.ContainsRune("/&=", r) })
	for _, vs := range u.Query() {
		parts = append(parts, vs...)
	}
	for _, p := range parts {
		if len(p) >= 12 {
			secret = append(secret, p)
		}
	}
	slices.SortFunc(secret, func(a, b string) int { return len(b) - len(a) })
	for _, s := range secret {
		if len(s) > 1 {
			text = regexp.MustCompile("(?i)"+regexp.QuoteMeta(s)).ReplaceAllLiteralString(text, "[redacted]")
		}
	}
	return clean(text, maxReason)
}
