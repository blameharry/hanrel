package build

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// maxReason is how many characters of a line Reason returns.
const maxReason = 300

var (
	ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
	// buildx's plain output: "#13 0.214 text" from step 13, "#13 ERROR: ..." when it failed.
	stepFailedRe = regexp.MustCompile(`^(#[0-9]+ )ERROR: (.*)`)
	stepTextRe   = regexp.MustCompile(`^[0-9]+\.[0-9]+ (.*)`)

	// noiseRe is what tools print around the reason, or after it.
	noiseRe = regexp.MustCompile(`(?i)^\s*$|^npm (error|err!)( (code|errno|syscall|path|command|workspace|location|signal|cwd|a complete log|lifecycle script|[0-9]+$)|\s*$)|^npm (warn|notice)|^\s+at |^> |^[\s^~]+$|^\W*warn(ing)?\b|elifecycle|^info visit|^error command failed|^error: ignored the following .*versions|^node\.js v|failed to compile|\bbuild failed( in| with|\.?$)`)
	// causeRe is a line that names a cause, and hintRe one that only looks bad.
	causeRe = regexp.MustCompile(`(?i)(error|exception)(\[\w+\]| TS[0-9]+)?: \S|not found|cannot find|(could not|can't|failed to) resolve|no such file`)
	hintRe  = regexp.MustCompile(`(?i)\b(error|failed|cannot|unable|missing|fatal|panic)\b`)
	placeRe = regexp.MustCompile(`^\S+:[0-9]+:[0-9]+$`)
)

// Reason picks the line of a failed build's output (redacted by the caller, and
// maybe without its start) that says best what failed, "" if there is none.
//
// ponytail: a guess from the words tools use; the whole log has the rest.
func Reason(log string) string {
	lines := strings.Split(ansiRe.ReplaceAllString(log, ""), "\n")
	reason := ""
	for _, l := range slices.Backward(lines) {
		if m := stepFailedRe.FindStringSubmatch(l); m != nil {
			if reason = stepReason(lines, m[1]); reason == "" {
				reason = m[2]
			}
			break
		}
	}
	if reason == "" {
		for _, l := range slices.Backward(lines) {
			if e, ok := strings.CutPrefix(l, "ERROR: "); ok {
				reason = strings.TrimPrefix(strings.TrimPrefix(e, "failed to build: "), "failed to solve: ")
				break
			}
		}
	}
	reason = strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case unicode.Is(unicode.Cf, r): // invisible, or turns the text around
			return -1
		}
		return r
	}, reason))
	if r := []rune(reason); len(r) > maxReason {
		reason = string(r[:maxReason]) + "..."
	}
	return reason
}

// stepReason is Reason for the output of one step, whose lines start with prefix.
func stepReason(lines []string, prefix string) string {
	hint, last, before := "", "", ""
	for _, l := range lines {
		l, ok := strings.CutPrefix(l, prefix)
		m := stepTextRe.FindStringSubmatch(l)
		if !ok || m == nil || noiseRe.MatchString(m[1]) {
			continue
		}
		text := strings.TrimSpace(m[1])
		if causeRe.MatchString(text) {
			if placeRe.MatchString(before) { // Next.js has the file on a line of its own
				return before + " " + text
			}
			return text
		}
		if hint == "" && hintRe.MatchString(text) {
			hint = text
		}
		last, before = text, text
	}
	if hint != "" {
		return hint
	}
	return last
}
