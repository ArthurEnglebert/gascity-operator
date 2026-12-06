package cityagent

import (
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
