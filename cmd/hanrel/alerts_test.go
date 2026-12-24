package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAlertsCommands(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = strings.TrimSpace(r.Method + " " + r.URL.RequestURI() + " " + string(b))
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "t")
	const p = "/api/alerts/webhooks"
	for args, want := range map[string]string{
		"alerts list": "GET " + p,
		"alerts add":  `POST ` + p + ` {"url":"https://typed"}`,
		"alerts add --name ops --format json --kinds app,backup --previews": `POST ` + p + ` {"format":"json","kinds":["app","backup"],"name":"ops","previews":true,"url":"https://typed"}`,
		"alerts set wh_1 --kinds none --previews=false":                     `PATCH ` + p + `/wh_1 {"kinds":[],"previews":false}`,
		"alerts set wh_1 --url":                                             `PATCH ` + p + `/wh_1 {"url":"https://typed"}`,
		"alerts test wh_1":                                                  "POST " + p + "/wh_1/test",
		"alerts remove wh_1":                                                "DELETE " + p + "/wh_1",
	} {
		got = ""
		if err := run(strings.Fields(args), strings.NewReader("https://typed\n"), io.Discard, io.Discard); err != nil || got != want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", args, got, want, err)
		}
	}
	for _, args := range []string{"alerts add", "alerts add https://in-argv", "alerts set wh_1", "alerts test", "alerts nope", "alerts set wh_1 --url"} {
		if err := run(strings.Fields(args), strings.NewReader(""), io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s: %v, want a usage error", args, err)
		}
	}
}
