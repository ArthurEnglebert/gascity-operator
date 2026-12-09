package controller

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
	"github.com/gastownhall/gascity-operator/internal/agentstate"
	"github.com/gastownhall/gascity-operator/internal/render"
)

func repo(parts ...string) string { return filepath.Join(append([]string{"..", ".."}, parts...)...) }

func decodeDocs(t *testing.T, data []byte) []*unstructured.Unstructured {
	t.Helper()
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var out []*unstructured.Unstructured
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err != nil {
			if err == io.EOF {
				return out
			}
			t.Fatal(err)
		}
		if len(u.Object) > 0 {
			out = append(out, u)
		}
	}
}

func renderDocs(t *testing.T, dir string) ([]byte, []*unstructured.Unstructured) {
	t.Helper()
	b, err := render.Render(repo(dir))
	if err != nil {
		t.Fatalf("render %s: %v", dir, err)
	}
	return b, decodeDocs(t, b)
}

// dist/install.yaml is what `kubectl apply -f` users get: it must be the
// rendering of config/default, made by the one renderer of this repository.
// The test needs no cluster.
func TestInstallYamlIsUpToDate(t *testing.T) {
	rendered, _ := renderDocs(t, "config/default")
	onDisk, err := os.ReadFile(repo("dist", "install.yaml"))
	if err != nil {
		t.Fatalf("dist/install.yaml: %v (run: go run ./hack/render config/default > dist/install.yaml)", err)
	}
	if !bytes.Equal(rendered, onDisk) {
		t.Fatal("dist/install.yaml is stale; run: go run ./hack/render config/default > dist/install.yaml")
	}
}

func TestInstallContents(t *testing.T) {
	_, docs := renderDocs(t, "config/default")
	kinds := map[string]int{}
	for _, d := range docs {
		kinds[d.GetKind()]++
	}
	// kubectl apply -f creates objects in file order: the Namespace first, the
	// CRDs and roles before the Deployment.
	if docs[0].GetKind() != "Namespace" {
		t.Errorf("the first object is a %s, want the Namespace", docs[0].GetKind())
	}
	if docs[len(docs)-1].GetKind() != "Deployment" {
		t.Errorf("the last object is a %s, want the Deployment", docs[len(docs)-1].GetKind())
	}
	for kind, n := range map[string]int{"CustomResourceDefinition": 2, "Namespace": 1, "Deployment": 1, "ServiceAccount": 1, "ClusterRoleBinding": 1, "Role": 1, "RoleBinding": 1} {
		if kinds[kind] != n {
			t.Errorf("%s: %d objects, want %d (all: %v)", kind, kinds[kind], n, kinds)
		}
	}
	if kinds["ClusterRole"] != 2 {
		t.Errorf("ClusterRole: %d, want 2 (the operator's and gascity-supervisor)", kinds["ClusterRole"])
	}
	for _, d := range docs {
		if d.GetKind() != "Deployment" {
			continue
		}
		var dep struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Image string `json:"image"`
							Env   []struct{ Name, Value string }
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
		}
		b, _ := yaml.Marshal(d.Object)
		if err := yaml.Unmarshal(b, &dep); err != nil {
			t.Fatal(err)
		}
		c := dep.Spec.Template.Spec.Containers[0]
		var agentImage string
		for _, e := range c.Env {
			if e.Name == "CITY_AGENT_IMAGE" {
				agentImage = e.Value
			}
		}
		if agentImage == "" || agentImage != c.Image {
			t.Errorf("CITY_AGENT_IMAGE (%q) must name the operator's own image (%q)", agentImage, c.Image)
		}
	}
}

// The role file that ships with the operator must grant nothing on Secrets,
// Pods or Roles. What it reads to say that a node is lost (SupervisorNodeLost)
// is a Node by name and the EndpointSlices of one namespace: no more than that.
func TestShippedRoleHasNoSecretsPodsOrRoles(t *testing.T) {
	b, err := os.ReadFile(repo("config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.ClusterRole
	if err := yaml.Unmarshal(b, &role); err != nil {
		t.Fatal(err)
	}
	for _, rule := range role.Rules {
		for _, res := range rule.Resources {
			switch {
			case res == "*", res == "secrets", res == "pods", strings.HasPrefix(res, "pods/"), res == "roles", res == "clusterroles" && !onlyBind(rule):
				t.Errorf("the operator role grants %q: %+v", res, rule)
			case res == "nodes" && !onlyVerbs(rule, "get"), res == "endpointslices" && !onlyVerbs(rule, "list"):
				t.Errorf("the operator role grants more than it needs on %q: %+v", res, rule)
			}
		}
		for _, v := range rule.Verbs {
			if v == "*" || v == "escalate" || v == "impersonate" {
				t.Errorf("the operator role grants verb %q: %+v", v, rule)
			}
		}
	}
}

func onlyBind(r rbacv1.PolicyRule) bool {
	return len(r.Verbs) == 1 && r.Verbs[0] == "bind" && len(r.ResourceNames) == 1 && r.ResourceNames[0] == SupervisorClusterRole
}

// onlyVerbs says that the rule grants exactly the verb given and no other.
func onlyVerbs(r rbacv1.PolicyRule, verb string) bool {
	return len(r.Verbs) == 1 && r.Verbs[0] == verb
}

// The installation applies to a real API server (a dry run), and the samples
// apply for real.
func TestInstallManifestsApply(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()
	_, docs := renderDocs(t, "config/default")

	// The namespace has to exist for a dry run of the objects inside it.
	for _, d := range docs {
		if d.GetKind() == "Namespace" {
			if err := k8s.Create(ctx, d.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
				t.Fatal(err)
			}
		}
	}
	for _, d := range docs {
		obj := d.DeepCopy()
		err := k8s.Patch(ctx, obj, client.Apply, client.DryRunAll, client.ForceOwnership, client.FieldOwner("install-test"))
		if err != nil {
			t.Errorf("dry run of %s %s: %v", d.GetKind(), d.GetName(), err)
		}
	}

	ns := newNamespace(t)
	_, samples := renderDocs(t, "config/samples")
	if len(samples) != 2 {
		t.Fatalf("%d samples, want 2", len(samples))
	}
	for _, s := range samples {
		s.SetNamespace(ns)
		if err := k8s.Create(ctx, s); err != nil {
			t.Errorf("sample %s %s: %v", s.GetKind(), s.GetName(), err)
		}
	}
}

// The reconcilers run with only the rights of config/rbac/role.yaml. The
// negative witnesses prove the server enforces RBAC and that the client is the
// one it claims to be: without them, "no 403 in the log" would also be true of
// a server that checks nothing.
func TestReconcilesUnderShippedRBAC(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	_, docs := renderDocs(t, "config/rbac")
	installed := map[string]bool{}
	for _, d := range docs {
		if d.GetKind() != "ClusterRole" {
			continue
		}
		if err := k8s.Create(ctx, d.DeepCopy()); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
		installed[d.GetName()] = true
	}
	if !installed["gascity-operator-role"] || !installed[SupervisorClusterRole] {
		t.Fatalf("the rbac kustomization lacks a ClusterRole: %v", installed)
	}

	user, err := testEnv.AddUser(envtest.User{Name: "gascity-operator-test", Groups: []string{"gascity-operator-test-group"}}, &rest.Config{})
	if err != nil {
		t.Fatal(err)
	}
	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "gascity-operator-test"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "gascity-operator-role"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "gascity-operator-test-group"}},
	}
	if err := k8s.Create(ctx, crb); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	op, err := client.New(user.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	ns := newNamespace(t)

	// Negative witnesses, with the very client the reconcilers use.
	if err := op.Get(ctx, key(ns, "anything"), &corev1.Secret{}); !apierrors.IsForbidden(err) {
		t.Fatalf("reading a Secret did not give 403 (%v): the envtest API server is not enforcing RBAC, or the operator role grants secrets", err)
	}
	if err := op.List(ctx, &corev1.PodList{}, client.InNamespace(ns)); !apierrors.IsForbidden(err) {
		t.Fatalf("listing Pods did not give 403: %v", err)
	}
	if err := op.Get(ctx, key(ns, "anything"), &corev1.Pod{}); !apierrors.IsForbidden(err) {
		t.Fatalf("reading a Pod by name did not give 403: %v", err)
	}
	if err := op.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "anything", Namespace: ns}}); !apierrors.IsForbidden(err) {
		t.Fatalf("deleting a Pod did not give 403 (%v): the operator must not be able to force-delete the supervisor", err)
	}
	// What the check of SupervisorNodeLost reads: a Node by name and the
	// EndpointSlices of a namespace. Allowed (404 or an empty list, not 403), and
	// nothing wider: no list of Nodes, no watch, no write.
	if err := op.Get(ctx, key("", "no-such-node"), &corev1.Node{}); !apierrors.IsNotFound(err) {
		t.Fatalf("reading a Node by name did not give 404 (%v): the node-loss check would fail", err)
	}
	if err := op.List(ctx, &corev1.NodeList{}); !apierrors.IsForbidden(err) {
		t.Fatalf("listing Nodes did not give 403: %v", err)
	}
	slices := &discoveryv1.EndpointSliceList{}
	if err := op.List(ctx, slices, client.InNamespace(ns), client.MatchingLabels{discoveryv1.LabelServiceName: "anything"}); err != nil || len(slices.Items) != 0 {
		t.Fatalf("listing EndpointSlices failed (%v): the node-loss check would fail", err)
	}
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "anything", Namespace: ns}, AddressType: discoveryv1.AddressTypeIPv4}
	if err := op.Create(ctx, slice); !apierrors.IsForbidden(err) {
		t.Fatalf("creating an EndpointSlice did not give 403: %v", err)
	}
	escalation := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "escalation", Namespace: ns},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"create"}}},
	}
	if err := op.Create(ctx, escalation); !apierrors.IsForbidden(err) {
		t.Fatalf("creating a Role that carries pods/exec did not give 403 (%v): RBAC escalation is not refused", err)
	}
	// A ClusterRole of our own, not the built-in view: view is an aggregated
	// role, empty here because no controller manager fills it, and RBAC lets
	// anyone bind a role that grants nothing.
	powerful := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "gascity-test-powerful"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets", "pods", "pods/exec"}, Verbs: []string{"*"}}},
	}
	if err := k8s.Create(ctx, powerful); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	other := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "to-powerful", Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "gascity-test-powerful"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "x", Namespace: ns}},
	}
	if err := op.Create(ctx, other); !apierrors.IsForbidden(err) {
		t.Fatalf("binding another ClusterRole did not give 403 (%v): bind is not limited by resourceNames", err)
	}
	ok := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "to-supervisor", Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: SupervisorClusterRole},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "x", Namespace: ns}},
	}
	if err := op.Create(ctx, ok); err != nil {
		t.Fatalf("binding gascity-supervisor was refused although the role holds bind on it: %v", err)
	}

	// The full reconciliations, under that identity.
	newDolt(t, ns, "main")
	dr := &DoltClusterReconciler{Client: op, Scheme: scheme, OperatorNamespace: "gascity-system"}
	reconcileDolt(t, dr, ns, "main")
	e := newCityEnv()
	e.r.Client = op
	createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")
	e.reconcile(t, ns, "example-city")
	getSTS(t, ns, "main-dolt")
	getSTS(t, ns, "example-city")
	if err := k8s.Get(ctx, key(ns, "example-city-supervisor"), &rbacv1.RoleBinding{}); err != nil {
		t.Fatalf("the city's RoleBinding was not created under the shipped role: %v", err)
	}
	// The NetworkPolicies are made by default: the shipped role allows them.
	for _, name := range []string{"example-city-supervisor", "example-city-sessions"} {
		if err := k8s.Get(ctx, key(ns, name), &networkingv1.NetworkPolicy{}); err != nil {
			t.Fatalf("the NetworkPolicy %s was not created under the shipped role: %v", name, err)
		}
	}

	// The supervisor's API: its ConfigMap and its Service are made, and taken
	// back, under the shipped role. The role holds no list and no watch on
	// ConfigMaps: the operator reads them by name (cmd/manager), and does not
	// keep a copy of the cluster's.
	if err := op.List(ctx, &corev1.ConfigMapList{}, client.InNamespace(ns)); !apierrors.IsForbidden(err) {
		t.Fatalf("listing ConfigMaps did not give 403 (%v): the operator role grants more than it needs", err)
	}
	withAPI := getCity(t, ns, "example-city")
	withAPI.Spec.Supervisor.API = &gascityv1alpha1.SupervisorAPISpec{Peers: []gascityv1alpha1.SupervisorAPIPeer{apiPeer("dashboard")}}
	if err := k8s.Update(ctx, withAPI); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if _, err := getCM(ns, "example-city-supervisor"); err != nil {
		t.Fatalf("the ConfigMap of supervisor.toml was not created under the shipped role: %v", err)
	}
	if err := k8s.Get(ctx, key(ns, "example-city-api"), &corev1.Service{}); err != nil {
		t.Fatalf("the API's Service was not created under the shipped role: %v", err)
	}
	withAPI = getCity(t, ns, "example-city")
	withAPI.Spec.Supervisor.API = nil
	if err := k8s.Update(ctx, withAPI); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if _, err := getCM(ns, "example-city-supervisor"); !apierrors.IsNotFound(err) {
		t.Fatalf("the ConfigMap was not removed under the shipped role: %v", err)
	}

	// And so are the events: the recorder writes them with the operator's own
	// identity, which must be allowed to create events.k8s.io events.
	cs, err := kubernetes.NewForConfig(user.Config())
	if err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b := events.NewBroadcaster(&events.EventSinkImpl{Interface: cs.EventsV1()})
	if err := b.StartRecordingToSinkWithContext(rctx); err != nil {
		t.Fatal(err)
	}
	defer b.Shutdown()
	e.r.Recorder = b.NewRecorder(scheme, "gascity-operator")
	e.reader.set(&agentstate.State{LastError: "seed failed: git clone exited with code 128", LastErrorSource: agentstate.ErrorSourceSeed}, nil)
	e.reconcile(t, ns, "example-city")
	admin, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		list, err := admin.EventsV1().Events(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, ev := range list.Items {
			found = found || ev.Reason == ReasonSeedFailed
		}
		if found {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no event was written under the shipped role (%d events): does it allow events.k8s.io?", len(list.Items))
		}
		time.Sleep(200 * time.Millisecond)
	}
}
