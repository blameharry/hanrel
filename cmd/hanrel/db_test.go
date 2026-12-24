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
		"db delete shop main --confirm main --skip-final-backup":                          "DELETE " + p + "/databases/main?confirm=main&skipFinalBackup=true",
		"db create shop c --engine redis --from-backup bk_1 --backups 3":                  `POST ` + p + `/databases {"config":{"backups":3},"engine":"redis","name":"c","restoreFrom":"bk_1"}`,
		"db preview-servers shop":                                                         "GET " + p + "/preview-servers",
		"db set shop main --preview-copy=true":                                            `PATCH ` + p + `/databases/main {"previewCopy":true}`,
		"db backup shop main":                                                             "POST " + p + "/databases/main/backups",
		"db backups shop":                                                                 "GET " + p + "/backups",
		"db backups shop main":                                                            "GET " + p + "/databases/main/backups",
		"db restore shop main bk_1 --confirm main":                                        `POST ` + p + `/databases/main/restore {"backup":"bk_1","confirm":"main"}`,
		"db restores shop main":                                                           "GET " + p + "/databases/main/restores",
		"db delete-backup shop bk_1":                                                      "DELETE " + p + "/backups/bk_1",
		"db volumes shop main":                                                            "GET " + p + "/databases/main/volumes",
		"db delete-volume shop main hanrel-db_1-ab --confirm main":                        "DELETE " + p + "/databases/main/volumes/hanrel-db_1-ab",
		"db bucket shop":                                                                  "GET " + p + "/backup-target",
		"db bucket shop --remove":                                                         "DELETE " + p + "/backup-target",
		"db bucket shop --endpoint https://s3 --region r --bucket b --access-key AK --prefix x": `PUT ` + p + `/backup-target {"accessKey":"AK","bucket":"b","endpoint":"https://s3","prefix":"x","region":"r","secretKey":"typed"}`,
		"db links shop --service jobs":                            "GET " + p + "/services/jobs/links",
		"db link shop main DATABASE_URL":                          `PUT ` + p + `/services/web/links/DATABASE_URL {"database":"main","property":"url"}`,
		"db link shop main PGHOST --service jobs --property host": `PUT ` + p + `/services/jobs/links/PGHOST {"database":"main","property":"host"}`,
		"env links shop":                                          "GET " + p + "/services/web/service-links",
		"env link shop API_URL api":                               `PUT ` + p + `/services/web/service-links/API_URL {"property":"url","service":"api"}`,
		"env link shop H store --service api --property hostport": `PUT ` + p + `/services/api/service-links/H {"property":"hostport","service":"store"}`,
		"env unlink shop API_URL":                                 "DELETE " + p + "/services/web/service-links/API_URL",
		"db unlink shop PGHOST":                                   "DELETE " + p + "/services/web/links/PGHOST",
	} {
		got = ""
		if err := run(strings.Fields(args), strings.NewReader("typed\n"), io.Discard, io.Discard); err != nil || got != want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", args, got, want, err)
		}
	}
	got = ""
	for _, args := range []string{"db delete shop main", "db delete shop main --confirm other", "db restore shop main bk_1"} {
		if err := run(strings.Fields(args), strings.NewReader("yes\n"), io.Discard, io.Discard); err == nil || got != "" {
			t.Errorf("%s: %v, sent %q", args, err, got)
		}
	}
	for _, args := range []string{"env link shop KEY", "env unlink shop", "db list", "db nope shop", "db create shop main", "db set shop main", "db delete shop main --pids 1", "db link shop main", "db restore shop main", "db bucket shop --endpoint https://s3", "db bucket shop --remove --region r", "db backups shop main extra"} {
		if err := run(strings.Fields(args), strings.NewReader(""), io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s: %v, want a usage error", args, err)
		}
	}
}
