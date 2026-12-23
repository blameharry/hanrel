package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDatabaseCommands(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = strings.TrimSpace(r.Method + " " + r.URL.RequestURI() + " " + string(b))
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()
	t.Setenv("HANREL_URL", srv.URL)
	t.Setenv("HANREL_TOKEN", "t")
	const p = "/api/projects/shop"
	for args, want := range map[string]string{
		"db list shop":                          "GET " + p + "/databases",
		"db create shop main --engine postgres": `POST ` + p + `/databases {"config":{},"engine":"postgres","name":"main"}`,
		"db create shop c --engine redis --version 7 --services web,jobs --memory-mb 256": `POST ` + p + `/databases {"config":{"memoryMB":256},"engine":"redis","name":"c","services":["web","jobs"],"version":"7"}`,
		"db create shop c --engine redis --services none":                                 `POST ` + p + `/databases {"config":{},"engine":"redis","name":"c","services":[]}`,
		"db set shop main --pids 0":                                                       `PATCH ` + p + `/databases/main {"pids":0}`,
		"db delete shop main --confirm main":                                              "DELETE " + p + "/databases/main?confirm=main",
		"db delete shop typed":                                                            "DELETE " + p + "/databases/typed?confirm=typed",
		"db links shop --service jobs":                                                    "GET " + p + "/services/jobs/links",
		"db link shop main DATABASE_URL":                                                  `PUT ` + p + `/services/web/links/DATABASE_URL {"database":"main","property":"url"}`,
		"db link shop main PGHOST --service jobs --property host":                         `PUT ` + p + `/services/jobs/links/PGHOST {"database":"main","property":"host"}`,
		"db unlink shop PGHOST":                                                           "DELETE " + p + "/services/web/links/PGHOST",
	} {
		got = ""
		if err := run(strings.Fields(args), strings.NewReader("typed\n"), io.Discard, io.Discard); err != nil || got != want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", args, got, want, err)
		}
	}
	got = ""
	for _, args := range []string{"db delete shop main", "db delete shop main --confirm other"} {
		if err := run(strings.Fields(args), strings.NewReader("yes\n"), io.Discard, io.Discard); err == nil || got != "" {
			t.Errorf("%s: %v, sent %q", args, err, got)
		}
	}
	for _, args := range []string{"db list", "db nope shop", "db create shop main", "db set shop main", "db delete shop main --pids 1", "db link shop main"} {
		if err := run(strings.Fields(args), strings.NewReader(""), io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s: %v, want a usage error", args, err)
		}
	}
}
