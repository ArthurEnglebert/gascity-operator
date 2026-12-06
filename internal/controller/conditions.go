package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

// Condition types.
const (
	ConditionReady             = "Ready"
	ConditionSupervisorRunning = "SupervisorRunning"
	ConditionStoreReachable    = "StoreReachable"
)

// Condition reasons.
const (
	ReasonOnlyOne          = "OnlyOneCityPerNamespace"
	ReasonOnlyOneDolt      = "OnlyOneDoltClusterPerNamespace"
	ReasonNoDoltCluster    = "NoDoltCluster"
	ReasonDoltNotFound     = "DoltClusterNotFound"
	ReasonReservedEnv      = "ReservedEnv"
	ReasonInvalidSpec      = "InvalidSpec"
	ReasonWaitingForPod    = "WaitingForPod"
	ReasonAgentUnreachable = "AgentUnreachable"
	ReasonCityOpen         = "CityOpen"
	ReasonCityNotOpen      = "CityNotOpen"
	ReasonSupervisorUp     = "SupervisorUp"
	ReasonSupervisorDown   = "SupervisorDown"
	ReasonStoreAnswers     = "StoreAnswers"
	ReasonStoreSilent      = "StoreSilent"
	ReasonStoreUnknown     = "StoreNotChecked"
	ReasonStatefulSetReady = "StatefulSetReady"
	ReasonStatefulSetWait  = "StatefulSetNotReady"
)

func setCondition(conds *[]metav1.Condition, gen int64, t string, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(conds, metav1.Condition{
		Type: t, Status: status, Reason: reason, Message: msg, ObservedGeneration: gen,
	})
}

// cityPhase computes the phase of a City from what the agent reports. A nil
// report means the agent could not be read.
func cityPhase(podExists bool, st *agentstate.State, lastErr string) string {
	switch {
	case !podExists:
		return gascityv1alpha1.CityPhasePending
	case st == nil:
		return gascityv1alpha1.CityPhaseStarting
	case st.CityOpen && lastErr == "":
		return gascityv1alpha1.CityPhaseReady
	case st.CityOpen:
		return gascityv1alpha1.CityPhaseDegraded
	case st.Phase == agentstate.PhaseSeeding:
		return gascityv1alpha1.CityPhaseSeeding
	case st.Phase == agentstate.PhaseInitializing || !st.Seeded:
		return gascityv1alpha1.CityPhaseStarting
	case st.LastError != "":
		return gascityv1alpha1.CityPhaseDegraded
	default:
		return gascityv1alpha1.CityPhaseStarting
	}
}
