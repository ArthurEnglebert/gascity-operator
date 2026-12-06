package controller

import (
	"sort"
	"time"
)

// Candidate is one object competing for the single place of its kind in a
// namespace (one City, one DoltCluster).
type Candidate struct {
	Name    string
	Created time.Time
	// Holder is true when the object already carries the namespace's
	// resources: it owns the StatefulSet, or its status was already
	// observed once.
	Holder bool
}

// Winner returns the name of the object that keeps the namespace's place.
//
// The holder is sticky: an object that already runs the resources wins
// whatever the order, so a second object created later, even one created in
// the same second with a smaller name, never takes a running city away.
// Without a holder, the oldest wins, and on a tie the smaller name.
// creationTimestamp has a resolution of one second, which is why the name is
// the tiebreak and why the holder rule exists.
func Winner(cs []Candidate) string {
	if len(cs) == 0 {
		return ""
	}
	sorted := append([]Candidate(nil), cs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Holder != b.Holder {
			return a.Holder
		}
		if !a.Created.Equal(b.Created) {
			return a.Created.Before(b.Created)
		}
		return a.Name < b.Name
	})
	return sorted[0].Name
}
