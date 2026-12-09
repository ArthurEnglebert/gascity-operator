package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// The tests of SupervisorNodeLost: the node under the supervisor Pod stops
// being Ready, the City says so after the delay, once, and says what to do.
// The clock is the reconciler's own (Now); nothing here waits. The node is
// found in the EndpointSlices of the city's Service. There is no EndpointSlice
// controller in this environment, so the tests write the slice the way that
// controller does; there is no Pod either, and none is needed: the operator
// does not read it.

var nodeT0 = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// nodeEnv is a City whose supervisor Pod (an endpoint of the Service's slice)
// is bound to a node, with a clock the test moves.
type nodeEnv struct {
	*cityEnv
	ns, city, node string
	now            time.Time
}

func (n *nodeEnv) at(d time.Duration) {
	n.now = nodeT0.Add(d)
	n.r.Now = func() time.Time { return n.now }
}

func newNodeEnv(t *testing.T) *nodeEnv {
	t.Helper()
	ns := newNamespace(t)
	withDolt(t, ns)
	n := &nodeEnv{cityEnv: newCityEnv(), ns: ns, city: "example-city", node: "node-" + ns + "-a"}
	n.at(0)
	createCity(t, gitCity(ns, n.city))
	newNode(t, n.node, true, time.Time{})
	newSlice(t, ns, n.city, n.city+"-slice", endpoint(n.city+"-0", n.node))
	return n
}

// newNode creates a node that is Ready, or not Ready since the given time.
func newNode(t *testing.T, name string, ready bool, since time.Time) {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := k8s.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}) })
	setNodeReady(t, name, ready, since)
}

func setNodeReady(t *testing.T, name string, ready bool, since time.Time) {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{}
	if err := k8s.Get(ctx, key("", name), node); err != nil {
		t.Fatal(err)
	}
	c := corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady", LastTransitionTime: metav1.Time{Time: since}}
	if !ready {
		c.Status, c.Reason = corev1.ConditionUnknown, "NodeStatusUnknown" // what the node controller writes for a node that went silent
	}
	node.Status.Conditions = []corev1.NodeCondition{c}
	if err := k8s.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
}

// endpoint is what the EndpointSlice controller writes for a Pod on a node:
// the name of the Pod, the name of the node, and (the Service publishes
// addresses that are not ready) ready and not terminating.
func endpoint(pod, node string) discoveryv1.Endpoint {
	ep := discoveryv1.Endpoint{
		Addresses:  []string{"10.244.0.7"},
		Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true), Serving: ptr.To(false), Terminating: ptr.To(false)},
		TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: pod},
	}
	if node != "" {
		ep.NodeName = ptr.To(node)
	}
	return ep
}

// newSlice creates an EndpointSlice of the Service of the given name.
func newSlice(t *testing.T, ns, service, name string, eps ...discoveryv1.Endpoint) *discoveryv1.EndpointSlice {
	t.Helper()
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{discoveryv1.LabelServiceName: service}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   eps,
	}
	if err := k8s.Create(context.Background(), slice); err != nil {
		t.Fatal(err)
	}
	return slice
}

func setTerminating(t *testing.T, slice *discoveryv1.EndpointSlice) {
	t.Helper()
	for i := range slice.Endpoints {
		slice.Endpoints[i].Conditions.Terminating = ptr.To(true)
		slice.Endpoints[i].Conditions.Ready = ptr.To(true)
	}
	if err := k8s.Update(context.Background(), slice); err != nil {
		t.Fatal(err)
	}
}

func (n *nodeEnv) say(t *testing.T) (*gascityv1alpha1.City, []string) {
	t.Helper()
	n.reconcile(t, n.ns, n.city)
	return getCity(t, n.ns, n.city), drain(n.recorder)
}

func wantLost(t *testing.T, c *gascityv1alpha1.City, want metav1.ConditionStatus) *metav1.Condition {
	t.Helper()
	got := cond(c, ConditionSupervisorNodeLost)
	if got == nil || got.Status != want {
		t.Fatalf("%s = %+v, want %s", ConditionSupervisorNodeLost, got, want)
	}
	return got
}

func TestSupervisorNodeLostEpisode(t *testing.T) {
	n := newNodeEnv(t)

	// A Ready node: the condition is there, False, and nothing is said.
	c, ev := n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	if len(ev) != 0 {
		t.Fatalf("events for a Ready node: %v", ev)
	}

	// The node goes silent. Under the delay (2 min by default) it is not lost.
	setNodeReady(t, n.node, false, nodeT0.Add(10*time.Second))
	n.at(10*time.Second + 119*time.Second)
	c, ev = n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	if len(ev) != 0 || c.Status.Phase == gascityv1alpha1.CityPhaseDegraded {
		t.Fatalf("before the delay: events %v, phase %s", ev, c.Status.Phase)
	}

	// At the delay it is, and the City says what to do, with the real names.
	n.at(10*time.Second + 120*time.Second)
	c, ev = n.say(t)
	got := wantLost(t, c, metav1.ConditionTrue)
	if got.Reason != ReasonNodeLost {
		t.Errorf("reason = %s", got.Reason)
	}
	for _, want := range []string{
		"Node " + n.node + " has not been Ready since 2026-12-06T12:00:10Z",
		"kubectl delete pod example-city-0 --namespace " + n.ns + " --force --grace-period=0",
		"Only if the node is really powered off",
		"if the node is still running, do not",
		"a second supervisor could start while the first still writes into the same city volume",
	} {
		if !strings.Contains(got.Message, want) {
			t.Errorf("the message lacks %q:\n%s", want, got.Message)
		}
	}
	if len(ev) != 1 || !strings.HasPrefix(ev[0], "Warning SupervisorNodeLost ") || !strings.Contains(ev[0], "kubectl delete pod example-city-0 --namespace "+n.ns+" --force --grace-period=0") {
		t.Fatalf("events = %q, want one Warning SupervisorNodeLost with the gesture", ev)
	}
	// Starting would mislead: the City is Degraded and Ready says why.
	if c.Status.Phase != gascityv1alpha1.CityPhaseDegraded {
		t.Errorf("phase = %s, want Degraded", c.Status.Phase)
	}
	if r := cond(c, ConditionReady); r == nil || r.Status != metav1.ConditionFalse || r.Reason != ReasonNodeLost {
		t.Errorf("Ready = %+v", r)
	}

	// The same episode at the next passes is not said again, and the condition
	// does not move.
	since := got.LastTransitionTime
	for _, d := range []time.Duration{15 * time.Second, 5 * time.Minute, time.Hour} {
		n.at(10*time.Second + 120*time.Second + d)
		c, ev = n.say(t)
		if !wantLost(t, c, metav1.ConditionTrue).LastTransitionTime.Equal(&since) || len(ev) != 0 {
			t.Fatalf("after %s: transition %v, events %v", d, cond(c, ConditionSupervisorNodeLost).LastTransitionTime, ev)
		}
	}

	// The node comes back: the condition falls by itself, with no event.
	setNodeReady(t, n.node, true, n.now)
	c, ev = n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	if len(ev) != 0 || c.Status.Phase == gascityv1alpha1.CityPhaseDegraded {
		t.Fatalf("after the return: events %v, phase %s", ev, c.Status.Phase)
	}

	// A second episode is a second event.
	setNodeReady(t, n.node, false, n.now)
	n.at(n.now.Sub(nodeT0) + 3*time.Minute)
	c, ev = n.say(t)
	wantLost(t, c, metav1.ConditionTrue)
	if len(ev) != 1 {
		t.Fatalf("second episode: events = %v", ev)
	}
}

func TestSupervisorNodeLostDelayIsTheOperators(t *testing.T) {
	n := newNodeEnv(t)
	n.r.NodeLostAfter = 10 * time.Minute
	setNodeReady(t, n.node, false, nodeT0)
	n.at(9 * time.Minute)
	c, _ := n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	n.at(10 * time.Minute)
	c, _ = n.say(t)
	wantLost(t, c, metav1.ConditionTrue)
}

// A node that is not Ready but does not carry the supervisor changes nothing.
func TestSupervisorNodeLostIgnoresOtherNodes(t *testing.T) {
	n := newNodeEnv(t)
	other := "node-" + n.ns + "-b"
	newNode(t, other, false, nodeT0.Add(-time.Hour))
	n.at(time.Hour)
	c, ev := n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	if len(ev) != 0 || c.Status.Phase == gascityv1alpha1.CityPhaseDegraded {
		t.Fatalf("events %v, phase %s", ev, c.Status.Phase)
	}
	// And neither does a Pod that is not the supervisor's, in the same slice
	// or in the slice of another Service of the namespace.
	newSlice(t, n.ns, "somebody-else", "somebody-else-slice", endpoint("somebody-else-0", other))
	newSlice(t, n.ns, n.city, n.city+"-slice-2", endpoint("another-0", other))
	c, _ = n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
}

// A city that starts has no endpoint yet: it is not on a lost node.
func TestSupervisorNodeLostWithoutEndpoint(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")
	wantLost(t, getCity(t, ns, "example-city"), metav1.ConditionFalse)
	if got := drain(e.recorder); len(got) != 0 {
		t.Fatalf("events: %v", got)
	}
	// A slice that is there but empty, then one with another Pod only: same.
	newSlice(t, ns, "example-city", "example-city-slice")
	e.reconcile(t, ns, "example-city")
	wantLost(t, getCity(t, ns, "example-city"), metav1.ConditionFalse)
	newSlice(t, ns, "example-city", "example-city-slice-2", endpoint("someone-0", "some-node"))
	e.reconcile(t, ns, "example-city")
	wantLost(t, getCity(t, ns, "example-city"), metav1.ConditionFalse)
}

// An endpoint without nodeName (a Pod no scheduler placed yet) is not on a lost
// node, whatever the nodes do.
func TestSupervisorNodeLostEndpointWithoutNodeName(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	newNode(t, "node-"+ns+"-a", false, nodeT0.Add(-time.Hour))
	newSlice(t, ns, "example-city", "example-city-slice", endpoint("example-city-0", ""))
	e.r.Now = func() time.Time { return nodeT0 }
	e.reconcile(t, ns, "example-city")
	c := getCity(t, ns, "example-city")
	wantLost(t, c, metav1.ConditionFalse)
	if got := drain(e.recorder); len(got) != 0 || c.Status.Phase == gascityv1alpha1.CityPhaseDegraded {
		t.Fatalf("events %v, phase %s", got, c.Status.Phase)
	}
}

// A Service has one slice per address family, and more when it is large: the
// node is found in whichever slice carries it, and a slice that does not carry
// it does not hide it.
func TestSupervisorNodeLostSeveralSlices(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	node := "node-" + ns + "-a"
	newNode(t, node, false, nodeT0)
	newSlice(t, ns, "example-city", "a-others", endpoint("someone-0", "elsewhere"))
	newSlice(t, ns, "example-city", "b-no-node", endpoint("example-city-0", ""))
	newSlice(t, ns, "example-city", "c-the-node", endpoint("another-0", "elsewhere"), endpoint("example-city-0", node))
	e.r.Now = func() time.Time { return nodeT0.Add(3 * time.Minute) }
	e.reconcile(t, ns, "example-city")
	got := wantLost(t, getCity(t, ns, "example-city"), metav1.ConditionTrue)
	if !strings.Contains(got.Message, "Node "+node+" has not been Ready") {
		t.Errorf("message:\n%s", got.Message)
	}
	if ev := drain(e.recorder); len(ev) != 1 {
		t.Fatalf("events = %v", ev)
	}
}

// What a Pod deleted on a node that went silent looks like: its endpoint stays
// (the Service publishes addresses that are not ready) and says terminating.
// The delay is the node's, as for a Pod that is not deleted: terminating adds
// nothing, and a Ready node's terminating Pod is the kubelet's business.
func TestSupervisorNodeLostTerminatingEndpoint(t *testing.T) {
	n := newNodeEnv(t)
	slice := &discoveryv1.EndpointSlice{}
	if err := k8s.Get(context.Background(), key(n.ns, n.city+"-slice"), slice); err != nil {
		t.Fatal(err)
	}
	setTerminating(t, slice)

	n.at(24 * time.Hour) // a Ready node, however long
	c, ev := n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	if len(ev) != 0 {
		t.Fatalf("events on a Ready node: %v", ev)
	}

	setNodeReady(t, n.node, false, nodeT0.Add(24*time.Hour))
	n.at(24*time.Hour + 119*time.Second)
	c, _ = n.say(t)
	wantLost(t, c, metav1.ConditionFalse)

	n.at(24*time.Hour + 2*time.Minute)
	c, ev = n.say(t)
	got := wantLost(t, c, metav1.ConditionTrue)
	if !strings.Contains(got.Message, "kubectl delete pod "+n.city+"-0 --namespace "+n.ns+" --force --grace-period=0") || len(ev) != 1 {
		t.Fatalf("message:\n%s\nevents: %v", got.Message, ev)
	}
}

// A node object that is gone (Kubernetes deletes its Pods), and a node that
// says nothing of when it went silent, are not called lost.
func TestSupervisorNodeLostNodeGoneOrUndated(t *testing.T) {
	n := newNodeEnv(t)
	n.at(24 * time.Hour)

	node := &corev1.Node{}
	if err := k8s.Get(context.Background(), key("", n.node), node); err != nil {
		t.Fatal(err)
	}
	node.Status.Conditions = nil
	if err := k8s.Status().Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	c, ev := n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	if len(ev) != 0 {
		t.Fatalf("events: %v", ev)
	}

	if err := k8s.Delete(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	c, ev = n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	if len(ev) != 0 || c.Status.Phase == gascityv1alpha1.CityPhaseDegraded {
		t.Fatalf("events %v, phase %s", ev, c.Status.Phase)
	}
}

// denyReads stands for an operator whose role predates the check, or lost it:
// the reads of EndpointSlices, or of Nodes, are refused.
type denyReads struct {
	client.Client
	slices, nodes bool
}

func (d denyReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*discoveryv1.EndpointSliceList); ok && d.slices {
		return apierrors.NewForbidden(discoveryv1.Resource("endpointslices"), "", errors.New("test: no right"))
	}
	return d.Client.List(ctx, list, opts...)
}

func (d denyReads) Get(ctx context.Context, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Node); ok && d.nodes {
		return apierrors.NewForbidden(corev1.Resource("nodes"), k.Name, errors.New("test: no right"))
	}
	return d.Client.Get(ctx, k, obj, opts...)
}

func TestSupervisorNodeLostUnknownWhenTheReadFails(t *testing.T) {
	for name, tc := range map[string]struct {
		deny denyReads
		what string
	}{
		"slices": {denyReads{slices: true}, "Cannot read the EndpointSlices of the supervisor Service"},
		"nodes":  {denyReads{nodes: true}, "Cannot read the node "},
	} {
		t.Run(name, func(t *testing.T) {
			n := newNodeEnv(t)
			tc.deny.Client = k8s
			n.r.Client = tc.deny
			c, ev := n.say(t) // the reconcile does not fail
			got := wantLost(t, c, metav1.ConditionUnknown)
			if got.Reason != ReasonNodeUnknown || !strings.Contains(got.Message, tc.what) {
				t.Errorf("condition = %+v", got)
			}
			if len(ev) != 0 {
				t.Fatalf("events: %v", ev)
			}
			// The rest of the status is still written.
			if cond(c, ConditionStoreReachable) == nil {
				t.Error("the other conditions are missing")
			}
		})
	}
}

func TestNodeLostMessageFitsAnEvent(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	node, ns, pod := long(253), long(63), long(63)
	msg := nodeLostMessage("Node "+node+" has not been Ready since 2026-12-06T12:00:10Z and the supervisor Pod "+pod+" is on it.", ns, pod)
	if len(msg) >= 1000 {
		t.Fatalf("the message is %d bytes: the API allows 1 kB for the note of an event", len(msg))
	}
	if !strings.Contains(msg, "kubectl delete pod "+pod+" --namespace "+ns+" --force --grace-period=0") {
		t.Fatal("the gesture is not in the message")
	}
}

func TestNodeReadiness(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := map[string]struct {
		conds []corev1.NodeCondition
		ready bool
		since time.Time
	}{
		"ready":                 {[]corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}, true, time.Time{}},
		"unknown":               {[]corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown, LastTransitionTime: metav1.Time{Time: at}}}, false, at},
		"false":                 {[]corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.Time{Time: at}}}, false, at},
		"other conditions only": {[]corev1.NodeCondition{{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse}}, false, time.Time{}},
		"none":                  {nil, false, time.Time{}},
	}
	for name, c := range cases {
		node := &corev1.Node{Status: corev1.NodeStatus{Conditions: c.conds}}
		ready, since := nodeReadiness(node)
		if ready != c.ready || !since.Equal(c.since) {
			t.Errorf("%s: ready=%v since=%v, want %v %v", name, ready, since, c.ready, c.since)
		}
	}
}
