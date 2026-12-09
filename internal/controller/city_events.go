package controller

import (
	corev1 "k8s.io/api/core/v1"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

// Reasons of the events on a City. They are for what the city's Pod used to
// say only in its log: the same events are what `kubectl describe city` and
// `kubectl get events` show. CityNotOpen is also the reason of the Ready
// condition.
const (
	ReasonSeedFailed          = "SeedFailed"
	ReasonRegisterFailed      = "RegisterFailed"
	ReasonSupervisorRestarted = "SupervisorRestarted"
	ReasonSupervisorNodeLost  = "SupervisorNodeLost"
)

// maxEventNote bounds the text of an event: the API allows 1 kB, and a rune
// takes up to four bytes.
const maxEventNote = 250

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// errorEvent says which event, if any, an error of the agent is, by the step
// that set it. The wait for Dolt and a foreign supervisor are not events: the
// first goes by itself, and the second is stopped by the agent.
func errorEvent(source string) (reason, action string) {
	switch source {
	case agentstate.ErrorSourceIdentity, agentstate.ErrorSourceSeed:
		return ReasonSeedFailed, "Seeding"
	case agentstate.ErrorSourceRegister:
		return ReasonRegisterFailed, "Registering"
	case agentstate.ErrorSourceCity:
		return ReasonCityNotOpen, "Opening"
	}
	return "", ""
}

// emitEvents writes the Warning events of one pass: a new error of the agent
// (not the same text again), and each restart of gc the agent counted since
// the status the operator stored last. The agent's text is bounded again here;
// it is already bounded and scrubbed by the agent.
func (r *CityReconciler) emitEvents(city *gascityv1alpha1.City, st *agentstate.State, prevErr string, prevRestarts int32) {
	if r.Recorder == nil {
		return
	}
	if st.LastError != "" && st.LastError != prevErr {
		if reason, action := errorEvent(st.LastErrorSource); reason != "" {
			r.Recorder.Eventf(city, nil, corev1.EventTypeWarning, reason, action, "%s", truncateRunes(st.LastError, maxEventNote))
		}
	}
	if st.SupervisorRestarts > prevRestarts {
		r.Recorder.Eventf(city, nil, corev1.EventTypeWarning, ReasonSupervisorRestarted, "Restarting",
			"The agent started gc supervisor run again (%d restarts in all).", st.SupervisorRestarts)
	}
}

// emitNodeLost writes the Warning of an episode of SupervisorNodeLost, with
// the text of the condition: the gesture and its warning. The caller says it
// once, when the condition was not True before. Node and Pod names are DNS
// names, so the text stays well under the 1 kB the API allows.
func (r *CityReconciler) emitNodeLost(city *gascityv1alpha1.City, msg string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(city, nil, corev1.EventTypeWarning, ReasonSupervisorNodeLost, "Waiting", "%s", msg)
}
