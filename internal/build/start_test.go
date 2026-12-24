package build

import (
	"strings"
	"testing"
)

func TestNeedsStart(t *testing.T) {
	const none = `{"deploy":{"base":{}}}`
	info := func(p string) string { return `{"detectedProviders":["` + p + `"]}` }
	fast := map[string]string{"requirements.txt": "fastapi\nuvicorn\n", "app/__init__.py": "", "app/main.py": "from fastapi import FastAPI\n\napp = FastAPI(title='x')\n"}
	with := func(name, body string) map[string]string {
		out := map[string]string{name: body}
		for k, v := range fast {
			out[k] = v
		}
		return out
	}
	for name, tc := range map[string]struct {
		plan, info string
		files      map[string]string
		port       int
		want       string // "" is no error
	}{
		"planned":             {`{"deploy":{"startCommand":"python main.py"}}`, info("python"), fast, 3000, ""},
		"planned, folded":     {`{"Deploy":{"StartCommand":"x"}}`, info("python"), fast, 3000, ""},
		"FastAPI":             {none, info("python"), fast, 3000, "no start command found for this Python app. Set the service's command, likely this one, since app/main.py has a FastAPI app: uvicorn app.main:app --host 0.0.0.0 --port 3000"},
		"typed, in a package": {none, info("python"), map[string]string{"api/__init__.py": "server: FastAPI = fastapi.FastAPI()\n"}, 8000, "no start command found for this Python app. Set the service's command, likely this one, since api/__init__.py has a FastAPI app: uvicorn api:server --host 0.0.0.0 --port 8000"},
		"two FastAPI apps":    {none, info("python"), with("app/other.py", "app = FastAPI()\n"), 3000, "no start command found for this Python app. Set the service's command, such as: python main.py (the app has to listen on 0.0.0.0, port 3000)"},
		"one in a test":       {none, info("python"), with("tests/x.py", "app = FastAPI()\n"), 3000, "uvicorn app.main:app"},
		"odd file name":       {none, info("python"), map[string]string{"a b;c.py": "app = FastAPI()\n"}, 3000, "such as: python main.py"},
		"worker":              {none, info("python"), fast, 0, "no start command found for this Python app. Set the service's command, such as: python main.py"},
		"node":                {`{"deploy":{"startCommand":" "}}`, info("node"), nil, 3000, "this Node.js app. Set the service's command, such as: node server.js (the app"},
		"unknown":             {none, "", nil, 3000, "no start command found for this app. Set the service's command, such as: ./start.sh (the app"},
	} {
		err := needsStart([]byte(tc.plan), []byte(tc.info), writeTree(t, tc.files), tc.port)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) || tc.port == 0 && strings.Contains(err.Error(), "listen") {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
