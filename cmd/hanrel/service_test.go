package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		"service create shop api --port 4000 -- node api.js --v":                        `POST /api/projects/shop/services {"config":{"command":["node","api.js","--v"],"port":4000},"name":"api","type":"web"}`,
		"service set shop api --memory-mb 256 --health-path /up":                        `PATCH /api/projects/shop/services/api {"healthPath":"/up","memoryMB":256}`,
		"service set shop api --pids 0":                                                 `PATCH /api/projects/shop/services/api {"pids":0}`,
		"service set shop api --preview-seed -- npm run seed":                           `PATCH /api/projects/shop/services/api {"previewSeed":["npm","run","seed"]}`,
		"service set shop api --":                                                       `PATCH /api/projects/shop/services/api {"command":[]}`,
		"service create shop jobs --type worker --root-dir apps/jobs --disk-path /data": `POST /api/projects/shop/services {"config":{"diskPath":"/data","rootDir":"apps/jobs"},"name":"jobs","type":"worker"}`,
		"service set shop api --drain-seconds 60 --dockerfile Dockerfile.api":           `PATCH /api/projects/shop/services/api {"dockerfile":"Dockerfile.api","drainSeconds":60}`,
		"service delete shop jobs --delete-disk":                                        "DELETE /api/projects/shop/services/jobs?deleteDisk=true",
		"service create shop site --type static --publish-path docs/dist":               `POST /api/projects/shop/services {"config":{"publishPath":"docs/dist"},"name":"site","type":"static"}`,
		"run shop digest":                    "POST /api/projects/shop/services/digest/runs",
		"runs shop digest":                   "GET /api/projects/shop/services/digest/runs",
		"runs shop digest --preview":         "GET /api/projects/shop/services/digest/runs?environment=preview",
		"logs r_1 -f":                        "GET /api/runs/r_1/logs?follow=1",
		"logs d_1":                           "GET /api/deploys/d_1/logs?type=runtime",
		"service set shop digest --previews": `PATCH /api/projects/shop/services/digest {"previews":true}`,
		"service set shop api --next-cache-redis pages": `PATCH /api/projects/shop/services/api {"nextCacheRedis":"pages"}`,
		"service set shop api --next-cache-redis=":      `PATCH /api/projects/shop/services/api {"nextCacheRedis":""}`,
		"service set shop api --sleep on":               `PATCH /api/projects/shop/services/api {"sleep":"on"}`,
		"service set shop api --sleep auto":             `PATCH /api/projects/shop/services/api {"sleep":""}`,
		"deploy shop --all --ref v2":                    `POST /api/projects/shop/releases {"ref":"v2"}`,
		"blueprint export shop":                         "GET /api/projects/shop/blueprint",
		"service delete shop api":                       "DELETE /api/projects/shop/services/api",
		"deploy shop --service api":                     "POST /api/projects/shop/services/api/deploys {}",
		"deploy shop":                                   "POST /api/projects/shop/deploys {}",
		"deploys shop --service api":                    "GET /api/projects/shop/services/api/deploys",
		"env set shop K --service api --preview":        `PUT /api/projects/shop/services/api/env/K?environment=preview {"value":"v"}`,
	} {
		got = ""
		if err := run(strings.Fields(args), strings.NewReader("v"), io.Discard, io.Discard); err != nil || got != want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", args, got, want, err)
		}
	}
	for _, args := range []string{"service", "service list", "service set shop api", "service delete shop api --port 1", "service set shop api --type worker --port 1", "service nope shop api", "run shop", "deploy shop --all --service api", "blueprint export", "blueprint check a b", "logs r_1 --build"} {
		if err := run(strings.Fields(args), strings.NewReader(""), io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s: %v, want a usage error", args, err)
		}
	}
}

func TestBlueprintCheck(t *testing.T) {
	dir := t.TempDir()
	good, bad := filepath.Join(dir, "good.yaml"), filepath.Join(dir, "bad.yaml")
	for path, body := range map[string]string{good: "services: [{name: web, type: web}, {name: jobs, type: worker}]", bad: "services: [{name: web, type: web, prot: 1}]"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HANREL_TOKEN", "") // needs no server
	var out strings.Builder
	if err := run([]string{"blueprint", "check", good}, nil, &out, io.Discard); err != nil || out.String() != "web (web)\njobs (worker)\n" {
		t.Fatalf("good: %q %v", out.String(), err)
	}
	if err := run([]string{"blueprint", "check", bad}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "prot") {
		t.Fatalf("bad: %v", err)
	}
}
