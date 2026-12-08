package cityagent

import (
	"regexp"
	"strings"
	"unicode"
)

// maxCityErrorRunes bounds the excerpt of gc's own error that the agent
// publishes: enough for "provider catalog is missing referenced providers" and
// the agent and provider it names, far from a whole log.
const maxCityErrorRunes = 400

// cityErrorText turns the error gc keeps for a city that does not load (the
// "error" field of /v0/cities) into one bounded line that is safe to publish:
// the lines are joined, control characters dropped, the credentials of any URL
// removed, and the rest cut at maxCityErrorRunes characters. It returns "" when
// nothing is left.
func cityErrorText(raw string) string {
	raw = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, raw)
	text := ScrubURLs(strings.Join(strings.Fields(raw), " "))
	r := []rune(text)
	if len(r) > maxCityErrorRunes {
		text = string(r[:maxCityErrorRunes-1]) + "…"
	}
	return text
}

// ansiRE matches the colour and cursor sequences a command prints on a terminal.
var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// lastLineText returns the last useful line of a command's output, made safe
// to publish like cityErrorText does (control characters dropped, credentials
// of URLs removed, bounded). A useful line holds a letter or a digit: blank
// lines and rules made of punctuation are skipped. It returns "" when there
// is none.
//
// Only the last line is taken, on purpose: the commands of the agent print the
// reason they fail with last, and one line is what a status field can carry.
// The whole output is in the container's log.
func lastLineText(output string) string {
	output = ansiRE.ReplaceAllString(output, "")
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		text := cityErrorText(lines[i])
		if strings.IndexFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0 {
			return text
		}
	}
	return ""
}
