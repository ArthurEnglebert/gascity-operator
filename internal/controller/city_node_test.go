package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// The tests of SupervisorNodeLost: the node under the supervisor Pod stops
// being Ready, the City says so after the delay, once, and says what to do.
// The clock is the reconciler's own (Now); nothing here waits.

var nodeT0 = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// nodeEnv is a City whose supervisor Pod is bound to a node, with a clock the
// test moves.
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
	newSupervisorPod(t, ns, n.city+"-0", n.node)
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

func newSupervisorPod(t *testing.T, ns, name, node string) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "gc", Image: "registry.example.com/gascity-city:test"}}},
	}
	if err := k8s.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	return pod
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
	// And neither does a Pod of the namespace that is not the supervisor's.
	newSupervisorPod(t, n.ns, "somebody-else-0", other)
	c, _ = n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
}

func TestSupervisorNodeLostWithoutPod(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")
	wantLost(t, getCity(t, ns, "example-city"), metav1.ConditionFalse)
	if got := drain(e.recorder); len(got) != 0 {
		t.Fatalf("events: %v", got)
	}
	// A Pod that no scheduler placed yet is not on a lost node either.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "example-city-0", Namespace: ns},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "gc", Image: "registry.example.com/gascity-city:test"}}},
	}
	if err := k8s.Create(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	wantLost(t, getCity(t, ns, "example-city"), metav1.ConditionFalse)
}

// A Pod marked for deletion that the kubelet will never confirm, on a node
// that went silent less than the delay ago (or whose object is gone): lost once
// its grace period has run out.
func TestSupervisorNodeLostPodStuckTerminating(t *testing.T) {
	for _, name := range []string{"node not Ready for less than the delay", "node object gone"} {
		t.Run(name, func(t *testing.T) {
			n := newNodeEnv(t)
			if name == "node object gone" {
				if err := k8s.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.node}}); err != nil {
					t.Fatal(err)
				}
			}
			pod := &corev1.Pod{}
			if err := k8s.Get(context.Background(), key(n.ns, "example-city-0"), pod); err != nil {
				t.Fatal(err)
			}
			if err := k8s.Delete(context.Background(), pod, client.GracePeriodSeconds(60)); err != nil {
				t.Fatal(err)
			}
			if err := k8s.Get(context.Background(), key(n.ns, "example-city-0"), pod); err != nil || pod.DeletionTimestamp == nil {
				t.Fatalf("the Pod is not terminating (no kubelet in this environment): %v", err)
			}
			due := pod.DeletionTimestamp.Time
			if name != "node object gone" {
				setNodeReady(t, n.node, false, due.Add(-20*time.Second))
			}

			// Within the grace period: nothing yet.
			n.now = due.Add(-time.Second)
			n.r.Now = func() time.Time { return n.now }
			c, ev := n.say(t)
			wantLost(t, c, metav1.ConditionFalse)
			if len(ev) != 0 {
				t.Fatalf("events within the grace period: %v", ev)
			}
			// Past it: lost, and the message names the stuck Pod.
			n.now = due.Add(time.Second)
			c, ev = n.say(t)
			got := wantLost(t, c, metav1.ConditionTrue)
			if !strings.Contains(got.Message, "Pod example-city-0 is stuck terminating on node "+n.node) ||
				!strings.Contains(got.Message, "kubectl delete pod example-city-0 --namespace "+n.ns+" --force --grace-period=0") {
				t.Errorf("message:\n%s", got.Message)
			}
			if len(ev) != 1 {
				t.Fatalf("events = %v", ev)
			}
		})
	}
}

// A Pod that is terminating on a Ready node is the kubelet's business.
func TestSupervisorNodeLostReadyNodeTerminatingPod(t *testing.T) {
	n := newNodeEnv(t)
	pod := &corev1.Pod{}
	if err := k8s.Get(context.Background(), key(n.ns, "example-city-0"), pod); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Delete(context.Background(), pod, client.GracePeriodSeconds(1)); err != nil {
		t.Fatal(err)
	}
	n.at(24 * time.Hour)
	c, ev := n.say(t)
	wantLost(t, c, metav1.ConditionFalse)
	if len(ev) != 0 {
		t.Fatalf("events: %v", ev)
	}
}

// denyPods stands for an operator whose role predates the check: the reads of
// Pods are refused.
type denyPods struct{ client.Client }

func (d denyPods) Get(ctx context.Context, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		return apierrors.NewForbidden(corev1.Resource("pods"), k.Name, errors.New("test: no right"))
	}
	return d.Client.Get(ctx, k, obj, opts...)
}

func TestSupervisorNodeLostUnknownWhenTheReadFails(t *testing.T) {
	n := newNodeEnv(t)
	n.r.Client = denyPods{k8s}
	c, ev := n.say(t) // the reconcile does not fail
	got := wantLost(t, c, metav1.ConditionUnknown)
	if got.Reason != ReasonNodeUnknown || !strings.Contains(got.Message, "Cannot read the supervisor Pod") {
		t.Errorf("condition = %+v", got)
	}
	if len(ev) != 0 {
		t.Fatalf("events: %v", ev)
	}
	// The rest of the status is still written.
	if cond(c, ConditionStoreReachable) == nil {
		t.Error("the other conditions are missing")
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
