package cityagent

import (
	"strings"
	"testing"
)

func TestCityErrorText(t *testing.T) {
	long := strings.Repeat("é", maxCityErrorRunes+50)
	cases := []struct {
		name, in string
		want     func(string) bool
	}{
		{"empty", "", func(s string) bool { return s == "" }},
		{"blank", " \n\t ", func(s string) bool { return s == "" }},
		{"one line", "a\n- b\r\n\tc", func(s string) bool { return s == "a - b c" }},
		{"control characters", "a\x00b\x1b[31mc", func(s string) bool { return s == "ab[31mc" }},
		{"credentials in a URL", "clone https://user:pw@host.example/x.git failed", func(s string) bool {
			return !strings.Contains(s, "pw") && strings.Contains(s, "host.example")
		}},
		{"bounded in characters, not bytes", long, func(s string) bool {
			return len([]rune(s)) == maxCityErrorRunes && strings.HasSuffix(s, "…")
		}},
		{"short stays whole", "gc-fatal: nope", func(s string) bool { return s == "gc-fatal: nope" }},
	}
	for _, c := range cases {
		if got := cityErrorText(c.in); !c.want(got) {
			t.Errorf("%s: cityErrorText(%q) = %q", c.name, c.in, got)
		}
	}
}
