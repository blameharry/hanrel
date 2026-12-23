package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServiceCommands(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = strings.TrimSpace(r.Method + " " + r.URL.RequestURI() + " " + string(b))
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "t")
	for args, want := range map[string]string{
		"service list shop": "GET /api/projects/shop/services",
		"service create shop api --port 4000 -- node api.js --v": `POST /api/projects/shop/services {"config":{"command":["node","api.js","--v"],"port":4000},"name":"api","type":"web"}`,
		"service set shop api --memory-mb 256 --health-path /up": `PATCH /api/projects/shop/services/api {"healthPath":"/up","memoryMB":256}`,
		"service set shop api --pids 0":                          `PATCH /api/projects/shop/services/api {"pids":0}`,
		"service set shop api --":                                `PATCH /api/projects/shop/services/api {"command":[]}`,
		"service delete shop api":                                "DELETE /api/projects/shop/services/api",
		"deploy shop --service api":                              "POST /api/projects/shop/services/api/deploys {}",
		"deploy shop":                                            "POST /api/projects/shop/deploys {}",
		"deploys shop --service api":                             "GET /api/projects/shop/services/api/deploys",
		"env set shop K --service api --preview":                 `PUT /api/projects/shop/services/api/env/K?environment=preview {"value":"v"}`,
	} {
		got = ""
		if err := run(strings.Fields(args), strings.NewReader("v"), io.Discard, io.Discard); err != nil || got != want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", args, got, want, err)
		}
	}
	for _, args := range []string{"service", "service list", "service set shop api", "service delete shop api --port 1", "service nope shop api"} {
		if err := run(strings.Fields(args), strings.NewReader(""), io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s: %v, want a usage error", args, err)
		}
	}
}
