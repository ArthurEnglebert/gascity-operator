package controller

import (
	"testing"
	"time"
)

func TestSingletonOldestWins(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		in   []Candidate
		want string
	}{
		{"older wins", []Candidate{{Name: "b", Created: t0}, {Name: "a", Created: t0.Add(time.Second)}}, "b"},
		{"same second: the smaller name", []Candidate{{Name: "b", Created: t0}, {Name: "a", Created: t0}}, "a"},
		{"single", []Candidate{{Name: "only", Created: t0}}, "only"},
		{"none", nil, ""},
	}
	for _, c := range cases {
		if got := Winner(c.in); got != c.want {
			t.Errorf("%s: Winner = %q, want %q", c.name, got, c.want)
		}
	}
}

// A holder keeps the place even against an object created in the same second
// with a smaller name, or an older one that never ran.
func TestSingletonHolderIsSticky(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	running := Candidate{Name: "zeta", Created: t0, Holder: true}
	newcomer := Candidate{Name: "alpha", Created: t0}
	if got := Winner([]Candidate{newcomer, running}); got != "zeta" {
		t.Fatalf("a newcomer with a smaller name displaced the holder: %q", got)
	}
	older := Candidate{Name: "alpha", Created: t0.Add(-time.Hour)}
	if got := Winner([]Candidate{older, running}); got != "zeta" {
		t.Fatalf("an older object displaced the holder: %q", got)
	}
	// The order of the list does not matter.
	if got := Winner([]Candidate{running, newcomer}); got != "zeta" {
		t.Fatalf("order changed the winner: %q", got)
	}
}
