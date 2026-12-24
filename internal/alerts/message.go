package alerts

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/blameharry/hanrel/internal/store"
)

// Formats of a webhook.
const (
	Discord = "discord"
	Slack   = "slack"
	JSON    = "json"
)

// What a message says of an alert.
const (
	stateNew   = "problem"
	stateStill = "still"
	stateFine  = "fine"
	stateOver  = "over" // it was wrong, and nobody was told in time
)

const (
	maxReason = 240
	// Discord takes 2000 characters. Bytes are never fewer.
	maxMessage = 1900
	maxItems   = 10
)

type item struct {
	store.Alert
	state string
}

// clean makes one short line of text that hanrel did not write itself: no
// control characters, and none that hide or turn text around.
func clean(s string, most int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "?"))), " ")
	if r := []rune(s); len(r) > most {
		s = strings.TrimSpace(string(r[:most])) + "..."
	}
	return s
}

// stop ends s with a full stop.
func stop(s string) string {
	if s == "" || strings.HasSuffix(s, ".") {
		return s
	}
	return s + "."
}

// Both chats read some characters as their own language. An @ is never one of
// them on its own, so an invisible space after it ends every mention, also those
// that are only made of a name. The same space keeps an address in untrusted
// text from being a link.
const gap = "\u200b"

var escapes = map[string]*strings.Replacer{
	Discord: strings.NewReplacer(`\`, `\\`, `*`, `\*`, `_`, `\_`, `~`, `\~`, "`", "\\`", `|`, `\|`, `[`, `\[`, `]`, `\]`, `(`, `\(`, `)`, `\)`, `<`, `\<`, `>`, `\>`, `#`, `\#`, `@`, `@`+gap, `://`, `:`+gap+`//`),
	Slack:   strings.NewReplacer(`&`, `&amp;`, `<`, `&lt;`, `>`, `&gt;`, `@`, `@`+gap, `://`, `:`+gap+`//`),
	JSON:    strings.NewReplacer(`@`, `@`+gap), // whoever posts it to a chat mentions nobody either
}

// message returns the body for a webhook of format, and how many of items it
// tells: the first always. None at all is a test.
func (m *Manager) message(format string, items []item) ([]byte, int) {
	esc := escapes[format].Replace
	text, n := "", 0
	for _, it := range items[:min(len(items), maxItems)] {
		line := m.line(format, it, esc)
		if n > 0 && len(text)+len(line)+1 > maxMessage {
			break
		}
		if n++; n > 1 {
			text += "\n"
		}
		text += line
	}
	if len(items) == 0 {
		text = "This is a test from hanrel. Alerts will arrive here."
	}
	var v any
	switch format {
	case Discord:
		// 4 is SUPPRESS_EMBEDS: no pictures of the pages that are linked.
		v = map[string]any{"content": text, "allowed_mentions": map[string]any{"parse": []string{}}, "flags": 4}
	case Slack:
		v = map[string]any{"text": text, "mrkdwn": false, "link_names": false, "unfurl_links": false, "unfurl_media": false}
	default:
		type entry struct {
			State   string    `json:"state"`
			Kind    string    `json:"kind"`
			Title   string    `json:"title"`
			Subject string    `json:"subject"`
			Preview bool      `json:"preview"`
			Reason  string    `json:"reason"`
			Since   time.Time `json:"since"`
			LastAt  time.Time `json:"lastAt"`
			Count   int       `json:"count"`
			URL     string    `json:"url,omitempty"`
		}
		list := []entry{}
		for _, it := range items[:n] {
			list = append(list, entry{it.state, it.Kind, it.Title, it.Subject, it.Preview, it.Reason, it.Since.UTC(), it.LastAt.UTC(), it.Count, m.link(it)})
		}
		v = map[string]any{"source": "hanrel", "test": len(items) == 0, "text": text, "alerts": list}
	}
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // strings, numbers and times
	}
	return b, n
}

func (m *Manager) link(it item) string {
	if m.DashboardURL == "" {
		return ""
	}
	return m.DashboardURL + it.Path
}

func when(t time.Time) string { return t.UTC().Format("2 Jan 15:04 UTC") }

// line is one alert as text. Everything but the words here goes through esc.
func (m *Manager) line(format string, it item, esc func(string) string) string {
	bold := func(s string) string {
		if format == Discord {
			return "**" + s + "**"
		}
		return s
	}
	title, subject, reason := esc(it.Title), esc(clean(it.Subject, 160)), stop(esc(it.Reason))
	var s string
	switch it.state {
	case stateFine:
		s = bold("Fine again: "+subject) + ". It was: " + title + ", " + when(it.Since) + "."
	case stateOver:
		s = bold(title+": "+subject) + " at " + when(it.Since) + ". " + reason + " It is fine again."
	case stateStill:
		s = bold("Still: "+title+": "+subject) + ", since " + when(it.Since)
		if it.LastAt.After(it.Since) {
			s += fmt.Sprintf(", %d times so far, last at %s", it.Count, when(it.LastAt))
		}
		s += ". " + reason
	default:
		s = bold(title+": "+subject) + " at " + when(it.Since) + ". " + reason
	}
	if u := m.link(it); u != "" {
		if format == JSON {
			return s + " " + u
		}
		s += " <" + u + ">"
	}
	return s
}
