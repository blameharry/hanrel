package runtime

import (
	"io"
	"testing"
)

// A zero Runtime has no Docker client: a spec that got past validation
// would panic, so an error here proves no container was created.
func TestRunOnceRejectsBeforeDocker(t *testing.T) {
	ok := OnceSpec{Image: "x", Cmd: []string{"true"}}
	cases := map[string]func(*OnceSpec){
		"network host":      func(s *OnceSpec) { s.Network = "host" },
		"network none":      func(s *OnceSpec) { s.Network = "none" },
		"network container": func(s *OnceSpec) { s.Network = "container:abc" },
		"network custom":    func(s *OnceSpec) { s.Network = "hanrel-app" },
		"relative bind":     func(s *OnceSpec) { s.Binds = []string{"src:/src:ro"} },
		"comma bind":        func(s *OnceSpec) { s.Binds = []string{"/a,b:/src:ro"} },
		"unclean bind":      func(s *OnceSpec) { s.Binds = []string{"/a/../b:/src:ro"} },
		"relative target":   func(s *OnceSpec) { s.Binds = []string{"/a:src:ro"} },
		"bad mode":          func(s *OnceSpec) { s.Binds = []string{"/a:/src:z"} },
		"no mode":           func(s *OnceSpec) { s.Binds = []string{"/a:/src"} },
		"colon in path":     func(s *OnceSpec) { s.Binds = []string{"/a:b:/src:ro"} },
		"relative tmpfs":    func(s *OnceSpec) { s.Tmpfs = map[string]string{"tmp": ""} },
		"no image":          func(s *OnceSpec) { s.Image = "" },
	}
	for name, mutate := range cases {
		s := ok
		mutate(&s)
		if _, err := new(Runtime).RunOnce(t.Context(), s, io.Discard); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
