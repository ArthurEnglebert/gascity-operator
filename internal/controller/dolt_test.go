package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

func TestDoltNetworkPolicy(t *testing.T) {
	dc := &gascityv1alpha1.DoltCluster{ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "example"}}
	np := DoltNetworkPolicy(dc, "gascity-system")
	if got := np.Spec.PodSelector.MatchLabels; got[LabelName] != "dolt" || got[LabelInstance] != "main" {
		t.Fatalf("pod selector = %v", got)
	}
	if len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
		t.Fatalf("policy types = %v", np.Spec.PolicyTypes)
	}
	rule := np.Spec.Ingress[0]
	if len(rule.Ports) != 1 || rule.Ports[0].Port.IntValue() != 3307 || *rule.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Fatalf("ports = %+v", rule.Ports)
	}
	if len(rule.From) != 2 {
		t.Fatalf("peers = %+v", rule.From)
	}
	own := rule.From[0]
	if own.PodSelector == nil || len(own.PodSelector.MatchLabels) != 0 || own.NamespaceSelector != nil {
		t.Fatalf("the first peer must be every Pod of the own namespace: %+v", own)
	}
	op := rule.From[1]
	if op.NamespaceSelector == nil || op.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "gascity-system" || op.PodSelector != nil {
		t.Fatalf("the second peer must be the operator's namespace: %+v", op)
	}
	// No operator namespace given, or the same one: no second peer.
	if got := DoltNetworkPolicy(dc, "").Spec.Ingress[0].From; len(got) != 1 {
		t.Fatalf("peers without an operator namespace = %+v", got)
	}
	if got := DoltNetworkPolicy(dc, "example").Spec.Ingress[0].From; len(got) != 1 {
		t.Fatalf("peers with the same namespace = %+v", got)
	}
}

func TestDoltStatefulSetShape(t *testing.T) {
	dc := &gascityv1alpha1.DoltCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "example"},
		Spec: gascityv1alpha1.DoltClusterSpec{
			Version: "2.6.1", Image: "registry.example.com/dolt", MaxConnections: 250,
			Storage: gascityv1alpha1.StorageSpec{Size: ptr.To(resource.MustParse("50Gi")), StorageClassName: ptr.To("fast")},
		},
	}
	sts := DoltStatefulSet(dc)
	c := sts.Spec.Template.Spec.Containers[0]
	if c.Image != "registry.example.com/dolt:2.6.1" {
		t.Fatalf("image = %s", c.Image)
	}
	if !contains(c.Command, "--max-connections=250") || !contains(c.Command, "--port=3307") {
		t.Fatalf("command = %v", c.Command)
	}
	if c.LivenessProbe.TCPSocket == nil || c.ReadinessProbe.TCPSocket == nil {
		t.Fatal("the Dolt probes must be TCP probes")
	}
	pvc := sts.Spec.VolumeClaimTemplates[0]
	if pvc.Spec.Resources.Requests.Storage().String() != "50Gi" || *pvc.Spec.StorageClassName != "fast" {
		t.Fatalf("claim = %+v", pvc.Spec)
	}
	if *sts.Spec.Replicas != 1 || sts.Spec.ServiceName != "main-dolt" {
		t.Fatalf("replicas/serviceName = %d %s", *sts.Spec.Replicas, sts.Spec.ServiceName)
	}
	sc := sts.Spec.Template.Spec.SecurityContext
	if !*sc.RunAsNonRoot || *sc.RunAsUser != 10001 {
		t.Fatalf("security context = %+v", sc)
	}
	if sc.FSGroup == nil || sc.FSGroupChangePolicy == nil || *sc.FSGroupChangePolicy != corev1.FSGroupChangeOnRootMismatch {
		t.Fatalf("the fsGroup must come with OnRootMismatch: %+v", sc)
	}
	if !strings.Contains(sts.Spec.Template.Spec.InitContainers[0].Command[2], "CREATE USER IF NOT EXISTS 'root'@'%'") {
		t.Fatal("the init container must create root@%")
	}
	if ps := sts.Spec.Template.Spec; ps.NodeSelector != nil || ps.Tolerations != nil {
		t.Fatalf("no placement asked, none given: %v %v", ps.NodeSelector, ps.Tolerations)
	}
}

func TestDoltStatefulSetPlacement(t *testing.T) {
	tol := []corev1.Toleration{{Key: "gc-taint", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule}}
	dc := &gascityv1alpha1.DoltCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "example"},
		Spec: gascityv1alpha1.DoltClusterSpec{
			NodeSelector: map[string]string{"gc-taint": "true"},
			Tolerations:  tol,
		},
	}
	ps := DoltStatefulSet(dc).Spec.Template.Spec
	if ps.NodeSelector["gc-taint"] != "true" || len(ps.NodeSelector) != 1 {
		t.Fatalf("node selector = %v", ps.NodeSelector)
	}
	if !reflect.DeepEqual(ps.Tolerations, tol) {
		t.Fatalf("tolerations = %+v", ps.Tolerations)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestDoltClusterCreatesItsResources(t *testing.T) {
	ns := newNamespace(t)
	dc := newDolt(t, ns, "main")
	r := newDoltReconciler()
	reconcileDolt(t, r, ns, "main")

	sts := getSTS(t, ns, "main-dolt")
	if !metav1.IsControlledBy(sts, dc) {
		t.Fatal("the StatefulSet is not owned by the DoltCluster")
	}
	if p := sts.Spec.Template.Spec.SecurityContext.FSGroupChangePolicy; p == nil || *p != corev1.FSGroupChangeOnRootMismatch {
		t.Fatalf("the stored StatefulSet lost fsGroupChangePolicy: %v", p)
	}
	svc := &corev1.Service{}
	if err := k8s.Get(context.Background(), key(ns, "main-dolt"), svc); err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Ports[0].Port != 3307 {
		t.Fatalf("service ports = %+v", svc.Spec.Ports)
	}
	np := &networkingv1.NetworkPolicy{}
	if err := k8s.Get(context.Background(), key(ns, "main-dolt"), np); err != nil {
		t.Fatal(err)
	}
	got := &gascityv1alpha1.DoltCluster{}
	if err := k8s.Get(context.Background(), key(ns, "main"), got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Version != "2.6.0" || got.Spec.MaxConnections != 500 || got.Spec.Image != "dolthub/dolt" || got.Spec.Storage.Size == nil || got.Spec.Storage.Size.String() != "20Gi" {
		t.Fatalf("defaults not applied by the CRD: %+v", got.Spec)
	}
	if got.Status.Phase != gascityv1alpha1.DoltPhasePending || got.Status.Endpoint != "main-dolt."+ns+".svc:3307" {
		t.Fatalf("status = %+v", got.Status)
	}

	// The StatefulSet becomes ready: the DoltCluster follows.
	sts.Status.Replicas, sts.Status.ReadyReplicas = 1, 1
	if err := k8s.Status().Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	reconcileDolt(t, r, ns, "main")
	if err := k8s.Get(context.Background(), key(ns, "main"), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != gascityv1alpha1.DoltPhaseReady || got.Status.ReadyReplicas != 1 {
		t.Fatalf("status after ready = %+v", got.Status)
	}
}

func TestSecondDoltClusterRefused(t *testing.T) {
	ns := newNamespace(t)
	newDolt(t, ns, "zeta")
	r := newDoltReconciler()
	reconcileDolt(t, r, ns, "zeta")
	// Created later, with a name that sorts first: the running one still holds the place.
	newDolt(t, ns, "alpha")
	res := reconcileDolt(t, r, ns, "alpha")
	if res.RequeueAfter == 0 {
		t.Fatal("a refused DoltCluster must be looked at again")
	}
	alpha := &gascityv1alpha1.DoltCluster{}
	if err := k8s.Get(context.Background(), key(ns, "alpha"), alpha); err != nil {
		t.Fatal(err)
	}
	var ready *metav1.Condition
	for i := range alpha.Status.Conditions {
		if alpha.Status.Conditions[i].Type == ConditionReady {
			ready = &alpha.Status.Conditions[i]
		}
	}
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != ReasonOnlyOneDolt {
		t.Fatalf("conditions = %+v", alpha.Status.Conditions)
	}
	if alpha.Status.ObservedGeneration != 0 {
		t.Fatal("a refused object must not claim to be observed")
	}
	if err := k8s.Get(context.Background(), key(ns, "alpha-dolt"), &appsv1.StatefulSet{}); !errors.IsNotFound(err) {
		t.Fatalf("a StatefulSet was created for the refused DoltCluster: %v", err)
	}
	// The holder is untouched, and the next pass of the holder still works.
	reconcileDolt(t, r, ns, "zeta")
	getSTS(t, ns, "zeta-dolt")
}

// Scaling Dolt to zero is an operating gesture the operator must not undo, and
// a change of the pod template must not need the immutable fields.
func TestDoltReplicasAndClaimsAreSetOnlyAtCreation(t *testing.T) {
	ns := newNamespace(t)
	dc := newDolt(t, ns, "main")
	r := newDoltReconciler()
	reconcileDolt(t, r, ns, "main")

	sts := getSTS(t, ns, "main-dolt")
	sts.Spec.Replicas = ptr.To(int32(0))
	if err := k8s.Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	reconcileDolt(t, r, ns, "main")
	if got := *getSTS(t, ns, "main-dolt").Spec.Replicas; got != 0 {
		t.Fatalf("the reconciler set replicas back to %d", got)
	}

	// A change that reaches the template is applied, with replicas left alone.
	before := getSTS(t, ns, "main-dolt")
	if err := k8s.Get(context.Background(), key(ns, "main"), dc); err != nil {
		t.Fatal(err)
	}
	dc.Spec.MaxConnections = 321
	if err := k8s.Update(context.Background(), dc); err != nil {
		t.Fatal(err)
	}
	reconcileDolt(t, r, ns, "main")
	after := getSTS(t, ns, "main-dolt")
	if !contains(after.Spec.Template.Spec.Containers[0].Command, "--max-connections=321") {
		t.Fatalf("the template did not follow: %v", after.Spec.Template.Spec.Containers[0].Command)
	}
	if *after.Spec.Replicas != 0 {
		t.Fatalf("replicas = %d", *after.Spec.Replicas)
	}
	if after.Generation == before.Generation {
		t.Fatal("the pod template change did not reach the StatefulSet")
	}

	// Nothing changed: nothing is written, over several passes.
	rv, gen := after.ResourceVersion, after.Generation
	for i := 0; i < 4; i++ {
		reconcileDolt(t, r, ns, "main")
	}
	again := getSTS(t, ns, "main-dolt")
	if again.ResourceVersion != rv || again.Generation != gen {
		t.Fatalf("an unchanged reconciliation wrote the StatefulSet: %s -> %s", rv, again.ResourceVersion)
	}
}

func TestDoltStorageIsImmutable(t *testing.T) {
	ns := newNamespace(t)
	dc := newDolt(t, ns, "main")
	dc.Spec.Storage.Size = ptr.To(resource.MustParse("40Gi"))
	err := k8s.Update(context.Background(), dc)
	if err == nil || !strings.Contains(err.Error(), "storage is immutable") {
		t.Fatalf("err = %v", err)
	}
}
