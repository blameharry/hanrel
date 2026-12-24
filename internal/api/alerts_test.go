package api

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/blameharry/hanrel/internal/alerts"
	"github.com/blameharry/hanrel/internal/store"
)

const hookSecret = "aVerySecretToken1234567890"

// withAlerts makes every webhook end at a server that takes messages at /ok/ and
// says no elsewhere, and returns how many it took.
func withAlerts(t *testing.T, f fixture) *int {
	t.Helper()
	n := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/ok/") {
			n++
			return
		}
		w.WriteHeader(404)
		_, _ = io.WriteString(w, "Unknown Webhook "+r.URL.Path) //nolint:gosec // G705: a test server that echoes on purpose
	}))
	t.Cleanup(srv.Close)
	c := srv.Client()
	tr := c.Transport.(*http.Transport)
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	tr.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // G402: the test's own server
	f.s.Alerts = &alerts.Manager{Store: f.st, Key: f.d.Key, Records: f.d, HTTP: c}
	return &n
}

func hookRoutes(id string) []route {
	const p = "/api/alerts/webhooks"
	return []route{
		{"GET", p, ""},
		{"POST", p, `{"url":"https://hooks.example.test/other/` + hookSecret + `"}`},
		{"PATCH", p + "/" + id, `{"previews":true}`},
		{"POST", p + "/" + id + "/test", ""},
		{"DELETE", p + "/" + id, ""},
	}
}

func mkHook(t *testing.T, f fixture, tok, path string) store.Webhook {
	t.Helper()
	w := f.req(t, "POST", "/api/alerts/webhooks", tok, `{"name":"ops","url":"https://hooks.example.test`+path+hookSecret+`"}`)
	var x store.Webhook
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &x) != nil || x.ID == "" {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	return x
}

func TestWebhookAuthz(t *testing.T) {
	f := setup(t)
	withAlerts(t, f)
	x := mkHook(t, f, f.tokA, "/ok/")
	for _, rt := range hookRoutes(x.ID) {
		// Another team's: as if there were none.
		w := f.req(t, rt.method, rt.path, f.tokB, rt.body)
		if named := strings.Contains(rt.path, x.ID); named && w.Code != 404 || strings.Contains(w.Body.String(), x.ID) {
			t.Errorf("another team: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
		if w := f.req(t, rt.method, rt.path, f.tokScop, rt.body); w.Code != 404 {
			t.Errorf("a token of one project: %s %s: %d %s", rt.method, rt.path, w.Code, w.Body)
		}
		need := "alerts:write"
		if rt.method == "GET" {
			need = "alerts:read"
		}
		var others []string
		for _, a := range allActions {
			if a != need {
				others = append(others, a)
			}
		}
		plain, _, err := f.st.CreateToken(store.Token{TeamID: store.DefaultTeam, Actions: others})
		if err != nil {
			t.Fatal(err)
		}
		if w := f.req(t, rt.method, rt.path, plain, rt.body); w.Code != 403 {
			t.Errorf("without %s: %s %s: %d", need, rt.method, rt.path, w.Code)
		}
	}
	if got, err := f.st.Webhook(store.DefaultTeam, x.ID); err != nil || got.Previews {
		t.Fatalf("a refused request changed it: %+v %v", got, err)
	}
	// Only the team that owns the server hears of its disk.
	if w := f.req(t, "POST", "/api/alerts/webhooks", f.tokB, `{"url":"https://hooks.example.test/b","kinds":["disk"]}`); w.Code != 400 {
		t.Errorf("another team's disk alert: %d %s", w.Code, w.Body)
	}
	if hooks, err := f.st.Webhooks(f.teamB); err != nil || len(hooks) != 1 || strings.Contains(strings.Join(hooks[0].Kinds, " "), "disk") {
		t.Errorf("team B: %+v %v", hooks, err)
	}
}

func TestWebhookSessions(t *testing.T) {
	f := setup(t)
	withAlerts(t, f)
	owner := f.setupOwner(t)
	member := f.user(t, "member@example.test", store.DefaultTeam, store.RoleMember)
	x := mkHook(t, f, f.tokA, "/ok/")
	if _, err := rawExec(f, `UPDATE sessions SET reauth_at = 0`); err != nil {
		t.Fatal(err)
	}
	member.want(t, 200, "GET", "/api/alerts/webhooks", "")
	for _, rt := range hookRoutes(x.ID)[1:] {
		member.want(t, 403, rt.method, rt.path, rt.body)
		if w := owner.want(t, 403, rt.method, rt.path, rt.body); !strings.Contains(w.Body.String(), "reauth") {
			t.Errorf("%s %s: not asked to confirm: %s", rt.method, rt.path, w.Body)
		}
	}
	owner.reauth(t)
	owner.want(t, 204, "DELETE", "/api/alerts/webhooks/"+x.ID, "")
}

// The URL goes in and never comes out: not in an answer, an error or the audit
// log, and in the database it is sealed.
func TestWebhookURLIsSecret(t *testing.T) {
	f := setup(t)
	took := withAlerts(t, f)
	x := mkHook(t, f, f.tokA, "/ok/")
	const p = "/api/alerts/webhooks"
	var said strings.Builder
	do := func(want int, method, path, body string) string {
		t.Helper()
		w := f.req(t, method, path, f.tokA, body)
		if w.Code != want {
			t.Errorf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, want)
		}
		said.WriteString(w.Body.String())
		return w.Body.String()
	}
	if got := do(200, "GET", p, ""); !strings.Contains(got, `"host":"hooks.example.test"`) || !strings.Contains(got, `"previews":false`) || !strings.Contains(got, `"kinds":["app","backup","cron","database","deploy","disk"]`) {
		t.Errorf("list: %s", got)
	}
	do(204, "POST", p+"/"+x.ID+"/test", "")
	if *took != 1 {
		t.Errorf("%d tests arrived", *took)
	}
	do(409, "POST", p, `{"url":"https://hooks.example.test/ok/`+hookSecret+`"}`) // it would get everything twice
	do(200, "PATCH", p+"/"+x.ID, `{"url":"https://hooks.example.test/no/`+hookSecret+`","kinds":["app"]}`)
	if got := do(502, "POST", p+"/"+x.ID+"/test", ""); !strings.Contains(got, "it answered 404 Not Found: Unknown Webhook [redacted]") {
		t.Errorf("test: %s", got)
	}
	if got := do(200, "GET", p, ""); !strings.Contains(got, `"error":"it answered 404 Not Found"`) || !strings.Contains(got, `"kinds":["app"]`) {
		t.Errorf("list: %s", got)
	}
	for _, bad := range []string{"http://example.test/" + hookSecret, "https://10.0.0.1/" + hookSecret, "https://u:" + hookSecret + "@example.test/"} {
		do(400, "POST", p, `{"url":"`+bad+`"}`)
	}
	do(400, "POST", p, `{"url":"https://example.test/x","kinds":["nope"]}`)
	do(400, "POST", p, `{"url":"https://example.test/x","format":"xml"}`)
	do(400, "POST", p, `{}`)
	audit := do(200, "GET", "/api/audit", "")
	for _, want := range []string{"alerts:create", "alerts:update", "alerts:test", "ops host=hooks.example.test new url format=json"} {
		if !strings.Contains(audit, want) {
			t.Errorf("the audit log has no %q: %s", want, audit)
		}
	}
	if strings.Contains(said.String(), hookSecret) {
		t.Errorf("the URL came out: %s", said.String())
	}
	if got, err := f.st.Webhook(store.DefaultTeam, x.ID); err != nil || strings.Contains(string(got.URL), hookSecret) {
		t.Errorf("not sealed: %v", err)
	}
	for i := range store.MaxWebhooks - 1 {
		do(201, "POST", p, `{"url":"https://hooks.example.test/`+strings.Repeat("y", i+1)+`"}`)
	}
	do(409, "POST", p, `{"url":"https://hooks.example.test/z"}`)
}
