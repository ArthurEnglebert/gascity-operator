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

func TestLastLineText(t *testing.T) {
	long := strings.Repeat("é", maxCityErrorRunes+50)
	cases := []struct{ name, in, want string }{
		{"empty", "", ""},
		{"blank lines", "\n \n\t\n", ""},
		{"only decoration", "----\n====\n", ""},
		{"one line", "boom", "boom"},
		{"the last line wins", "first\nsecond: why\n", "second: why"},
		{"trailing blank and rule lines", "reason here\n\n-----\n\n", "reason here"},
		{"a line with only a number is useful", "x\n42\n", "42"},
		{"colours", "\x1b[1;31mfatal:\x1b[0m nope\n", "fatal: nope"},
		{"control characters", "a\x00b\x07c\n", "abc"},
		{"credentials", "see https://u:tok@host.example/x\n", "see https://***@host.example/x"},
		{"windows line ends", "one\r\ntwo\r\n", "two"},
	}
	for _, c := range cases {
		if got := lastLineText(c.in); got != c.want {
			t.Errorf("%s: lastLineText(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
	if got := lastLineText("head\n" + long); len([]rune(got)) != maxCityErrorRunes || !strings.HasSuffix(got, "…") {
		t.Errorf("a long line is not bounded: %d runes", len([]rune(got)))
	}
}
