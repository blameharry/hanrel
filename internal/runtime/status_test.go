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

func TestStatusOf(t *testing.T) {
	for in, want := range map[string]int{
		"HTTP/1.1 200 OK\r\nA: b\r\n\r\n": 200,
		"HTTP/1.0 204\r\n":                204,
		"HTTP/1.1 302 Found\r\n":          302,
		"HTTP/1.1 400 Bad Request\r\n":    400,
		"HTTP/1.1 503 x\r\n":              503,
		"HTTP/1.1 100 Continue\r\n":       0,
		"HTTP/1.1 2000 x\r\n":             0,
		"HTTP/1.1 -20 x\r\n":              0,
		"HTTP/2 200\r\n":                  0,
		"SSH-2.0-OpenSSH_9.6\r\n":         0,
		"HTTP/1.1 200 OK":                 0, // cut off
		"":                                0,
	} {
		if got := statusOf(strings.NewReader(in)); got != want {
			t.Errorf("%q = %d", in, got)
		}
	}
	// An app cannot make hanrel read, or hold, more than the status line's cap.
	for head, want := range map[string]int{"HTTP/1.1 200 OK\r\nX: ": 200, "HTTP/1.1 200 ": 0} {
		e := &endless{head: head}
		if got := statusOf(e); got != want || e.read > maxStatusLine {
			t.Errorf("endless after %q = %d, read %d bytes", head, got, e.read)
		}
	}
}
