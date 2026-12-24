package deploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/blameharry/hanrel/internal/runtime"
	"github.com/blameharry/hanrel/internal/store"
)

func TestExplain(t *testing.T) {
	slow := errors.New("not healthy after 1m0s")
	for want, tc := range map[string]struct {
		typ   string
		c     store.ServiceConfig
		p     runtime.Postmortem
		cause error
	}{
		"the app exited with code 1 after 0.8 s, before it answered on port 3000":                                                                                                                     {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{Exited: true, Code: 1, After: 800 * time.Millisecond}, slow},
		"the app exited with code 0 after 12 s; it has to keep running and listen on port 3000":                                                                                                       {store.TypePrivate, store.ServiceConfig{Port: 3000}, runtime.Postmortem{Exited: true, After: 12 * time.Second}, slow},
		"the app exited with code 0 after 0.1 s; a worker has to keep running":                                                                                                                        {store.TypeWorker, store.ServiceConfig{}, runtime.Postmortem{Exited: true, After: time.Millisecond}, slow},
		"the app did not answer on port 80; hanrel could not see why":                                                                                                                                 {store.TypeWeb, store.ServiceConfig{Port: 80}, runtime.Postmortem{Unseen: true}, slow},
		"the worker did not stay up; hanrel could not see why":                                                                                                                                        {store.TypeWorker, store.ServiceConfig{}, runtime.Postmortem{Unseen: true}, slow},
		"the app exited with code 2 after 3.0 s":                                                                                                                                                      {store.TypeWorker, store.ServiceConfig{}, runtime.Postmortem{Exited: true, Code: 2, After: 3 * time.Second}, slow},
		"command not found: the app exited with code 127 after 0.1 s, before it answered on port 80":                                                                                                  {store.TypeWeb, store.ServiceConfig{Port: 80}, runtime.Postmortem{Exited: true, Code: 127, After: 50 * time.Millisecond}, slow},
		"the app exited, before it answered on port 80":                                                                                                                                               {store.TypeWeb, store.ServiceConfig{Port: 80}, runtime.Postmortem{Exited: true, Code: -1}, slow},
		"the app used all of its 256 MB of memory and was ended after 5.0 s, before it answered on port 80":                                                                                           {store.TypeWeb, store.ServiceConfig{Port: 80, MemoryMB: 256}, runtime.Postmortem{Exited: true, Code: 137, OutOfMemory: true, After: 5 * time.Second}, slow},
		"the app runs, but nothing answered on port 3000 for 60 s; it listens on port 8080: change the service's port, or make the app use the PORT variable":                                         {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{Listening: []runtime.Listener{{Port: 8080}}}, slow},
		"the app runs, but nothing answered on port 3000 for 60 s; it listens on ports 4000, 8080: change the service's port, or make the app use the PORT variable":                                  {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{Listening: []runtime.Listener{{Port: 4000, Local: true}, {Port: 8080}}}, slow},
		"the app runs, but listens on port 3000 only on localhost; make it listen on 0.0.0.0":                                                                                                         {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{Listening: []runtime.Listener{{Port: 3000, Local: true}}}, slow},
		"a process of the app used all of its 256 MB of memory and was ended, and nothing answered on port 80 for 60 s":                                                                               {store.TypeWeb, store.ServiceConfig{Port: 80, MemoryMB: 256}, runtime.Postmortem{OutOfMemory: true, Listening: []runtime.Listener{}}, slow},
		"the app runs, but nothing answered on port 3000 for 60 s; it listens on no port at all":                                                                                                      {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{Listening: []runtime.Listener{}}, slow},
		"the app runs, but nothing answered on port 3000 for 60 s":                                                                                                                                    {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{}, slow},
		"the app listens on port 3000, but did not answer for 60 s":                                                                                                                                   {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{Listening: []runtime.Listener{{Port: 3000}}}, slow},
		"the app listens on port 3000, but did not answer /up well for 60 s":                                                                                                                          {store.TypePrivate, store.ServiceConfig{Port: 3000, HealthPath: "/up"}, runtime.Postmortem{Listening: []runtime.Listener{{Port: 3000}}}, slow},
		"the app runs, but answered /up with status 404 for 60 s; a deploy needs one under 400":                                                                                                       {store.TypeWeb, store.ServiceConfig{Port: 3000, HealthPath: "/up"}, runtime.Postmortem{}, &runtime.UnhealthyError{Status: 404}},
		"the app runs, but answered / with status 500 for 60 s; a deploy needs one under 500":                                                                                                         {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{}, &runtime.UnhealthyError{Status: 500}},
		"the app runs, but answered / for the host shop.example.test with status 500 for 60 s; a deploy needs one under 500":                                                                          {store.TypeWeb, store.ServiceConfig{Port: 3000}, runtime.Postmortem{}, &runtime.UnhealthyError{Status: 500, Host: "shop.example.test"}},
		"the app runs, but answered /up for the host shop.example.test with status 400 for 60 s; a deploy needs one under 400. If the app only accepts hosts it knows, add shop.example.test to them": {store.TypeWeb, store.ServiceConfig{Port: 4000, HealthPath: "/up"}, runtime.Postmortem{}, &runtime.UnhealthyError{Status: 400, Host: "shop.example.test"}},
		"the app runs, but answered /up for the host api:4000 with status 403 for 60 s; a deploy needs one under 400. If the app only accepts hosts it knows, add api to them":                        {store.TypePrivate, store.ServiceConfig{Port: 4000, HealthPath: "/up"}, runtime.Postmortem{}, &runtime.UnhealthyError{Status: 403, Host: "api:4000"}},
		"the app runs, but answered /up for the host shop.example.test with status 421 for 60 s; a deploy needs one under 400. If the app only accepts hosts it knows, add shop.example.test to them": {store.TypeWeb, store.ServiceConfig{Port: 4000, HealthPath: "/up"}, runtime.Postmortem{}, &runtime.UnhealthyError{Status: 421, Host: "shop.example.test"}},
	} {
		if got := explain(tc.typ, tc.c, tc.p, tc.cause); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

func TestLastOutput(t *testing.T) {
	var o lastOutput
	if o.String() != "" {
		t.Error("nothing printed")
	}
	for i := range 5000 {
		_, _ = fmt.Fprintf(&o, "line %d\n", i)
	}
	if got := strings.Split(strings.TrimSuffix(o.String(), "\n"), "\n"); len(got) != outputLines || got[0] != "line 4900" || got[99] != "line 4999" {
		t.Errorf("%d lines, %q to %q", len(got), got[0], got[len(got)-1])
	}
	o = lastOutput{}
	for i := range 90 {
		_, _ = fmt.Fprintf(&o, "%d %s\n", i, strings.Repeat("x", 5000))
	}
	if got := o.String(); len(got) > outputBytes+1 || !strings.HasPrefix(got, "87 xxx") || !strings.HasSuffix(got, "x\n") {
		t.Errorf("%d bytes, starts %.20q", len(got), got)
	}
	o = lastOutput{}
	_, _ = o.Write([]byte(strings.Repeat("y", 10<<20))) // one line without an end
	if got := o.String(); len(got) != outputBytes+1 {
		t.Errorf("one huge line: %d bytes", len(got))
	}
}

func runtimeLog(t *testing.T, e env, id string) string {
	t.Helper()
	p := RuntimeLogPath(e.dataDir, id)
	b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own data dir
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("runtime log: %v %v, want 0600", fi.Mode(), err)
	}
	return string(b)
}

// The output of an app that does not come up outlives its container, without
// the values hanrel knows, even one of many lines that the cut goes through.
func TestFailedStartKeepsOutput(t *testing.T) {
	e := setup(t)
	pem := "-----BEGIN-----\n" + strings.Repeat("c2VjcmV0\n", 60) + "-----END-----"
	e.setEnv(t, "KEY", pem)
	e.setEnv(t, "TOKEN", "s3cret-token")
	e.r.SetOutput("early\n"+pem+"\n"+strings.Repeat("filler\n", 60)+"Error: DATABASE_URL is not set, token s3cret-token at 127.0.0.1:5432\n", runtime.Postmortem{Exited: true, Code: 1, After: time.Second})
	e.r.SetHealthErr(errors.New("container exited before becoming healthy"))
	dep, err := e.d.Deploy(context.Background(), e.p.ID, "main")
	const want = "the app exited with code 1 after 1.0 s, before it answered on port 3000"
	if err == nil || err.Error() != want || status(t, e, dep.ID).Error != want {
		t.Fatalf("error %v, stored %q", err, status(t, e, dep.ID).Error)
	}
	log := runtimeLog(t, e, dep.ID)
	if strings.Contains(log, "c2VjcmV0") || strings.Contains(log, "s3cret-token") || strings.Contains(log, "-----") {
		t.Errorf("the log holds a secret:\n%s", log)
	}
	if !strings.Contains(log, "Error: DATABASE_URL is not set, token [redacted] at 127.0.0.1:5432\nhanrel: "+want+"\n") {
		t.Errorf("log:\n%s", log)
	}
	if n := len(e.r.Running()); n != 0 {
		t.Errorf("%d containers left", n)
	}

	// Output that could not be read is not output that was not there.
	for part, want := range map[string]string{"": "", "half of it\n": "half of it\n"} {
		e.r.SetOutput(part, runtime.Postmortem{Exited: true, Code: 1})
		e.r.SetOutputErr(errors.New("deadline exceeded"))
		dep, _ = e.d.Deploy(context.Background(), e.p.ID, "main")
		if log := runtimeLog(t, e, dep.ID); !strings.HasPrefix(log, want+"hanrel: the app's output could not be read") || strings.Contains(log, "printed nothing") {
			t.Errorf("log: %q", log)
		}
	}
	e.r.SetOutputErr(nil)

	e.r.SetRunErr(&runtime.NotStartedError{Why: `command not found: the image has no "nope"`})
	dep, err = e.d.Deploy(context.Background(), e.p.ID, "main")
	if err == nil || err.Error() != `command not found: the image has no "nope"` {
		t.Errorf("not started: %v", err)
	}
	if log := runtimeLog(t, e, dep.ID); log != "hanrel: the app printed nothing\nhanrel: command not found: the image has no \"nope\"\n" {
		t.Errorf("log: %q", log)
	}
	e.r.SetRunErr(errors.New("driver failed: Bind for 127.0.0.1:44265 failed"))
	if _, err = e.d.Deploy(context.Background(), e.p.ID, "main"); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("an address of the box in %v", err)
	}
	e.r.SetRunErr(nil)
	e.r.SetHealthErr(nil)
	if dep := deployOK(t, e); HasRuntimeLog(e.dataDir, dep.ID) {
		t.Error("a live deploy has a kept log")
	}
}
