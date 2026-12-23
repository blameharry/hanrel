package runtime

import (
	"strings"
	"testing"
)

// endless is an answer that never stops, and counts what is read of it.
type endless struct {
	head string
	read int
}

func (e *endless) Read(p []byte) (int, error) {
	n := copy(p, e.head)
	e.head = e.head[n:]
	for i := n; i < len(p); i++ {
		p[i] = 'x'
	}
	e.read += len(p)
	return len(p), nil
}

func TestStatusOK(t *testing.T) {
	for in, want := range map[string]bool{
		"HTTP/1.1 200 OK\r\nA: b\r\n\r\n": true,
		"HTTP/1.0 204\r\n":                true,
		"HTTP/1.1 302 Found\r\n":          true,
		"HTTP/1.1 400 Bad Request\r\n":    false,
		"HTTP/1.1 503 x\r\n":              false,
		"HTTP/1.1 100 Continue\r\n":       false,
		"HTTP/1.1 2000 x\r\n":             false,
		"HTTP/1.1 -20 x\r\n":              false,
		"HTTP/2 200\r\n":                  false,
		"SSH-2.0-OpenSSH_9.6\r\n":         false,
		"HTTP/1.1 200 OK":                 false, // cut off
		"":                                false,
	} {
		if got := statusOK(strings.NewReader(in)); got != want {
			t.Errorf("%q = %v", in, got)
		}
	}
	// An app cannot make hanrel read, or hold, more than the status line's cap.
	for head, want := range map[string]bool{"HTTP/1.1 200 OK\r\nX: ": true, "HTTP/1.1 200 ": false} {
		e := &endless{head: head}
		if got := statusOK(e); got != want || e.read > maxStatusLine {
			t.Errorf("endless after %q = %v, read %d bytes", head, got, e.read)
		}
	}
}
