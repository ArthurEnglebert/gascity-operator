package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

// supervisorNodeLoss finds the node of the supervisor Pod and looks at it. It
// changes nothing in the cluster.
//
// The node is read from the EndpointSlices of the city's Service, never from
// the Pod: the Service is headless and publishes the address of the Pod
// whether it is ready or not (CityService), and the EndpointSlice controller
// writes in each endpoint the name of the Pod (targetRef) and of its node
// (nodeName). A Pod on a node that went silent keeps its endpoint, so the node
// is still named while the city is down. The Pod itself is not read, so the
// operator never sees what is in its definition.
//
// The node is lost when its Ready condition has not been True for the delay.
// Whether the Pod is terminating (the endpoint's terminating condition) is not
// part of the rule: a Pod deleted on a node that is not Ready is stuck for the
// same reason the node is lost, and the delay is the same. A node that says
// nothing of when it went silent, or whose object is gone (Kubernetes deletes
// the Pods bound to a Node that no longer exists), is not called lost.
//
// Both reads go to the API server (cmd/manager keeps no copy of the cluster's
// EndpointSlices and Nodes), and a read that fails leaves the condition
// Unknown instead of failing the reconcile: an operator whose role predates
// this check keeps managing its cities.
func (r *CityReconciler) supervisorNodeLoss(ctx context.Context, city *gascityv1alpha1.City) nodeLoss {
	podName := CityName(city.Name) + "-0"
	nodeName, found, err := r.supervisorNodeName(ctx, city, podName)
	switch {
	case err != nil:
		return unknownNode("the EndpointSlices of the supervisor Service", err)
	case !found:
		return notLost("The supervisor Pod is not in the EndpointSlices of its Service yet.")
	case nodeName == "":
		return notLost("The supervisor Pod is not on a node yet.")
	}

	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return notLost("The node of the supervisor Pod does not exist: Kubernetes deletes the Pods of a node that is gone.")
		}
		return unknownNode("the node "+nodeName, err)
	}
	ready, since := nodeReadiness(node)
	switch {
	case ready:
		return notLost("The node of the supervisor Pod is Ready.")
	case since.IsZero():
		return notLost("The node of the supervisor Pod is not Ready, and says since when nowhere.")
	case r.now().Sub(since) < r.nodeLostAfter():
		return notLost(fmt.Sprintf("The node of the supervisor Pod is not Ready, for less than %s.", r.nodeLostAfter()))
	}
	what := fmt.Sprintf("Node %s has not been Ready since %s and the supervisor Pod %s is on it.",
		nodeName, since.UTC().Format(time.RFC3339), podName)
	return nodeLoss{Status: metav1.ConditionTrue, Reason: ReasonNodeLost, Message: nodeLostMessage(what, city.Namespace, podName)}
}

// supervisorNodeName reads the node the supervisor Pod is bound to from the
// EndpointSlices of the city's Service. A Service has one slice per address
// family and more when it is large, so every slice is looked at; the names of
// slices are generated, so they are listed (by the Service's label), never read
// by name. found is false when no endpoint is the Pod's (the city is starting);
// the name is empty when the endpoint carries no nodeName.
func (r *CityReconciler) supervisorNodeName(ctx context.Context, city *gascityv1alpha1.City, podName string) (name string, found bool, err error) {
	slices := &discoveryv1.EndpointSliceList{}
	if err := r.List(ctx, slices, client.InNamespace(city.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: city.Name}); err != nil {
		return "", false, err
	}
	for _, slice := range slices.Items {
		for _, ep := range slice.Endpoints {
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" || ep.TargetRef.Name != podName {
				continue
			}
			found = true
			if ep.NodeName != nil && *ep.NodeName != "" {
				return *ep.NodeName, true, nil
			}
		}
	}
	return "", found, nil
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
