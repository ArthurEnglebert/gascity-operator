package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// ConditionSupervisorNodeLost is the condition that says the node of the supervisor Pod
// is gone and Kubernetes is waiting for somebody to say so. A StatefulSet never
// starts a second copy of a Pod it cannot see gone, so on a node that is turned
// off the city stays down until the Pod is deleted by hand; this condition, and
// the Warning event that goes with it, name the gesture. The operator does not
// make it (see docs/design.md, 12.4).
const ConditionSupervisorNodeLost = "SupervisorNodeLost"

// Reasons of the SupervisorNodeLost condition.
const (
	ReasonNodeLost    = "NodeLost"
	ReasonNodeNotLost = "NodeNotLost"
	ReasonNodeUnknown = "NodeUnknown"
)

// DefaultNodeLostAfter is how long a node must have been not Ready (or its
// state unknown) before the condition turns True. It is the operator's
// --node-lost-after flag: it is a property of the cluster, not of a city. The
// node controller of Kubernetes needs about a minute to mark a dead node, and a
// node that blinks for less than this is not worth a warning.
const DefaultNodeLostAfter = 2 * time.Minute

// nodeLoss is what one pass finds about the node of the supervisor Pod.
type nodeLoss struct {
	Status  metav1.ConditionStatus
	Reason  string
	Message string
}

func (n nodeLoss) lost() bool { return n.Status == metav1.ConditionTrue }

func notLost(msg string) nodeLoss {
	return nodeLoss{Status: metav1.ConditionFalse, Reason: ReasonNodeNotLost, Message: msg}
}

func (r *CityReconciler) nodeLostAfter() time.Duration {
	if r.NodeLostAfter > 0 {
		return r.NodeLostAfter
	}
	return DefaultNodeLostAfter
}

// supervisorNodeLoss looks at the supervisor Pod and at the node it is bound
// to. It changes nothing in the cluster. Both reads go to the API server by
// name (cmd/manager keeps no copy of the cluster's Pods and Nodes), and a read
// that fails leaves the condition Unknown instead of failing the reconcile: an
// operator whose role predates this check keeps managing its cities.
//
// The node is lost when its Ready condition has not been True for the delay,
// or when the Pod has been terminating past its grace period on a node that is
// not Ready: the second covers a Pod deleted on a node that has only just
// failed, and a node whose Ready condition is missing or has no date.
func (r *CityReconciler) supervisorNodeLoss(ctx context.Context, city *gascityv1alpha1.City) nodeLoss {
	podName := CityName(city.Name) + "-0"
	pod := &corev1.Pod{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: city.Namespace, Name: podName}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return notLost("The supervisor Pod does not exist.")
		}
		return unknownNode("the supervisor Pod", err)
	}
	if pod.Spec.NodeName == "" {
		return notLost("The supervisor Pod is not on a node yet.")
	}

	ready, since := true, time.Time{}
	node := &corev1.Node{}
	switch err := r.Get(ctx, types.NamespacedName{Name: pod.Spec.NodeName}, node); {
	case apierrors.IsNotFound(err):
		ready = false // the node object is gone: nothing says when
	case err != nil:
		return unknownNode("the node "+pod.Spec.NodeName, err)
	default:
		ready, since = nodeReadiness(node)
	}
	if ready {
		return notLost("The node of the supervisor Pod is Ready.")
	}

	now := r.now()
	downLongEnough := !since.IsZero() && now.Sub(since) >= r.nodeLostAfter()
	stuck := pod.DeletionTimestamp != nil && now.After(pod.DeletionTimestamp.Time)
	if !downLongEnough && !stuck {
		return notLost(fmt.Sprintf("The node of the supervisor Pod is not Ready, for less than %s.", r.nodeLostAfter()))
	}

	var what string
	if downLongEnough {
		what = fmt.Sprintf("Node %s has not been Ready since %s and the supervisor Pod %s is on it.",
			node.Name, since.UTC().Format(time.RFC3339), podName)
	} else {
		what = fmt.Sprintf("The supervisor Pod %s is stuck terminating on node %s, which is not Ready.", podName, pod.Spec.NodeName)
	}
	return nodeLoss{Status: metav1.ConditionTrue, Reason: ReasonNodeLost, Message: nodeLostMessage(what, city.Namespace, podName)}
}

// nodeLostMessage is the text of the condition and of the event: what was
// seen, the gesture, and the one reason not to make it.
func nodeLostMessage(what, ns, pod string) string {
	return what + " Kubernetes does not replace a StatefulSet Pod while it cannot tell that the Pod is gone, so the city stays down." +
		" Only if the node is really powered off, run: kubectl delete pod " + pod + " --namespace " + ns + " --force --grace-period=0" +
		" - if the node is still running, do not: a second supervisor could start while the first still writes into the same city volume."
}

func unknownNode(what string, err error) nodeLoss {
	return nodeLoss{
		Status:  metav1.ConditionUnknown,
		Reason:  ReasonNodeUnknown,
		Message: "Cannot read " + what + ": " + truncateRunes(err.Error(), 300),
	}
}

// nodeReadiness says whether the node is Ready and, when it is not, since when
// (the zero time when the node says nothing about it).
func nodeReadiness(node *corev1.Node) (ready bool, since time.Time) {
	for _, c := range node.Status.Conditions {
		if c.Type != corev1.NodeReady {
			continue
		}
		if c.Status == corev1.ConditionTrue {
			return true, time.Time{}
		}
		return false, c.LastTransitionTime.Time
	}
	return false, time.Time{}
}
