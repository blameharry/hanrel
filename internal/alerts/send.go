package alerts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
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

// post sends body to w. The error is fit to show: it holds what the other side
// said, made harmless, and nothing of the URL but its host.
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
		return errors.New(hide(why(ctx, err), raw))
	}
	defer func() { _ = resp.Body.Close() }() // what was not read ends the connection
	if resp.StatusCode/100 == 2 {
		return nil
	}
	said, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswer)) // as much as came in time
	text := fmt.Sprintf("it answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	if s := hide(string(said), raw); s != "" {
		text += ": " + s
	}
	return errors.New(strings.TrimSpace(text))
}

// why says what went wrong on the way. It names no address: those of names that
// only this server can look up are nobody's business.
func why(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Sprintf("it did not answer within %d seconds", int(sendTimeout.Seconds()))
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "its host has no address"
	}
	if e, ok := errors.AsType[*net.OpError](err); ok {
		err = e.Err
	} else if e, ok := errors.AsType[*url.Error](err); ok {
		err = e.Err // without the URL
	}
	return "it cannot be reached: " + err.Error()
}

// hide takes what is secret of the URL raw out of text from outside, and cleans
// it.
func hide(text, raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	secret := []string{raw, u.RequestURI(), u.Path, u.RawQuery}
	for _, p := range strings.FieldsFunc(u.EscapedPath()+"/"+u.Path+"/"+u.RawQuery, func(r rune) bool { return strings.ContainsRune("/&=", r) }) {
		if len(p) >= 12 { // shorter ones are words and names, such as "webhooks"
			secret = append(secret, p)
		}
	}
	for _, s := range secret {
		if len(s) > 1 {
			text = strings.ReplaceAll(text, s, "[redacted]")
		}
	}
	return clean(text, maxReason)
}
