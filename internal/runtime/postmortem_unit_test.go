package runtime

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestStartError(t *testing.T) {
	for in, want := range map[string]string{ //nolint:gosec // G101: error texts, no credentials
		`failed to create task for container: OCI runtime create failed: runc create failed: unable to start container process: error during container init: exec: "nope": executable file not found in $PATH: unknown`: `command not found: the image has no "nope"`,
		"OCI runtime create failed: crun: executable file `nope` not found in $PATH: No such file or directory: OCI runtime attempted to invoke a command that was not found":                                           `command not found: the image has no "nope"`,
		`unable to start container process: exec: "/app/run.sh": stat /app/run.sh: no such file or directory: unknown`:                                                                                                  `command not found: the image has no "/app/run.sh"`,
		`unable to start container process: exec: "/etc/passwd": permission denied: unknown`:                                                                                                                            `the command "/etc/passwd" is not executable`,
		"crun: open executable: Permission denied: OCI permission denied":                                                                                                                                               `the command is not executable`,
		"OCI runtime create failed: the path `/etc/passwd` exists but it is not executable: unknown":                                                                                                                    `the command "/etc/passwd" is not executable`,
		"OCI runtime create failed: the path /etc/passwd exists but it is not executable: unknown":                                                                                                                      `the command "/etc/passwd" is not executable`,
		"no space left on device": "",
	} {
		err := startError(errors.New(in))
		_, plain := errors.AsType[*NotStartedError](err)
		if want == "" {
			if plain || !strings.HasPrefix(err.Error(), "start container: ") {
				t.Errorf("%s\n => %v", in, err)
			}
		} else if !plain || err.Error() != want {
			t.Errorf("%s\n => %v, want %s", in, err, want)
		}
	}
}

func TestParseListeners(t *testing.T) {
	const head = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	for name, tc := range map[string]struct {
		in   string
		want []Listener
	}{
		"nothing readable": {"cat: /proc/net/tcp: No such file or directory\n", nil},
		"none":             {head + "   0: 0B00007F:9C2B 00000000:0000 0A 0:0\n   1: 020011AC:1F90 010011AC:C350 01 0:0\n" + head, []Listener{}},
		"every address, localhost, IPv6": {head + "   0: 00000000:1F90 00000000:0000 0A 0:0\n   1: 0100007F:0BB8 00000000:0000 0A 0:0\n" + head +
			"   0: 00000000000000000000000001000000:0BB9 00000000000000000000000000000000:0000 0A 0:0\n   1: 00000000000000000000000000000000:0BB8 0:0 0A 0:0\n",
			[]Listener{{3000, false}, {3001, true}, {8080, false}}},
	} {
		if got := parseListeners(strings.NewReader(tc.in)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %#v, want %#v", name, got, tc.want)
		}
	}
}
