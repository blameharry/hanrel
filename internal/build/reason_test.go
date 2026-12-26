package build

import (
	"strings"
	"testing"
)

func TestReason(t *testing.T) {
	// step is a failed step as buildx prints it, next to one that went well.
	step := func(lines ...string) string {
		s := "#12 [build 4/7] RUN npm ci\n#12 0.100 Error: from a step that went well\n#12 DONE 1.0s\n#13 [build 6/7] RUN npm run build\n"
		for _, l := range lines {
			s += "#13 0.214 " + l + "\n"
		}
		return s + "#13 ERROR: process \"/bin/sh -c npm run build\" did not complete successfully: exit code: 1\n------\n > [build 6/7]:\n0.214 x\n------\nERROR: failed to build: failed to solve: process \"/bin/sh -c npm run build\" did not complete successfully: exit code: 1\n"
	}
	for name, tc := range map[string]struct{ log, want string }{
		"missing command": {step("", "> build", "> vite build", "", "sh: 1: vite: not found", "npm error code 127", "npm error path /app/web"), "sh: 1: vite: not found"},
		"missing package": {step("npm error code E404", "npm error 404 Not Found - GET https://registry.npmjs.org/@a%2fb - Not found", "npm error 404"), "npm error 404 Not Found - GET https://registry.npmjs.org/@a%2fb - Not found"},
		"next type error": {step("  Creating an optimized production build ...", "Failed to compile.", "", "./lib/catalogue.ts:3:14", "\x1b[31mType error\x1b[0m: Type 'string' is not assignable to type 'number'.", "  1 | x"), "./lib/catalogue.ts:3:14 Type error: Type 'string' is not assignable to type 'number'."},
		"prerender":       {step(`Error occurred prerendering page "/shop/all". Read more: https://nextjs.org/docs`, "Error: getaddrinfo ENOTFOUND main", "    at x (y.js:1:2)"), "Error: getaddrinfo ENOTFOUND main"},
		"tsc":             {step("src/a.ts(1,7): error TS2322: Type 'string' is wrong.", "npm error Lifecycle script `build` failed"), "src/a.ts(1,7): error TS2322: Type 'string' is wrong."},
		"pip yanked":      {step("Collecting amqp==5.4.2 (from -r requirements.txt (line 3))", "ERROR: Ignored the following yanked versions: 4.2.12, 5.0.5", "ERROR: Could not find a version that satisfies the requirement django==99.99.99 (from versions: 5.2.8, 5.2.9)", "ERROR: No matching distribution found for django==99.99.99"), "ERROR: Could not find a version that satisfies the requirement django==99.99.99 (from versions: 5.2.8, 5.2.9)"},
		"pip python":      {step("ERROR: Ignored the following versions that require a different python version: 6.0 Requires-Python >=3.12", "ERROR: Could not find a version that satisfies the requirement django==99.99.99 (from versions: 5.2.8, 5.2.9)", "ERROR: No matching distribution found for django==99.99.99"), "ERROR: Could not find a version that satisfies the requirement django==99.99.99 (from versions: 5.2.8, 5.2.9)"},
		"hanrel's own":    {step("vite v8 building", "hanrel: no out, dist or build directory with an index.html after the build"), "hanrel: no out, dist or build directory with an index.html after the build"},
		"unknown words":   {step("compiling", "./main.go:3:2: undefined: x"), "./main.go:3:2: undefined: x"},
		"after a warning": {step("warning: module not found, using fallback", "[WARN] x: not found", "src/a.ts(1,7): error TS2322: no."), "src/a.ts(1,7): error TS2322: no."},
		"invisible":       {step("Error: a\u202eb\u200bc"), "Error: abc"},
		"silent step":     {step(), `process "/bin/sh -c npm run build" did not complete successfully: exit code: 1`},
		"no step":         {"#1 DONE 0.0s\nERROR: failed to build: failed to solve: failed to read dockerfile: open x: no such file or directory\n", "failed to read dockerfile: open x: no such file or directory"},
		"nothing":         {"#1 DONE 0.0s\n", ""},
		"long":            {step("Error: " + strings.Repeat("é", 1000)), "Error: " + strings.Repeat("é", maxReason-7) + "..."},
	} {
		if got := Reason(tc.log); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
