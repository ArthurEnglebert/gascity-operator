package controller

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

// fakeProber and fakeReader stand for the network: the Dolt Service and the
// city agent.
type fakeProber struct {
	mu  sync.Mutex
	err error
}

func (f *fakeProber) Probe(context.Context, string, int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}
func (f *fakeProber) set(err error) { f.mu.Lock(); f.err = err; f.mu.Unlock() }

type fakeReader struct {
	mu    sync.Mutex
	state *agentstate.State
	err   error
}

func (f *fakeReader) Read(context.Context, *gascityv1alpha1.City) (*agentstate.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if f.state == nil {
		return nil, nil
	}
	s := *f.state
	return &s, nil
}
func (f *fakeReader) set(s *agentstate.State, err error) {
	f.mu.Lock()
	f.state, f.err = s, err
	f.mu.Unlock()
}

type cityEnv struct {
	r        *CityReconciler
	prober   *fakeProber
	reader   *fakeReader
	recorder *events.FakeRecorder
}

func newCityEnv() *cityEnv {
	e := &cityEnv{prober: &fakeProber{}, reader: &fakeReader{err: context.DeadlineExceeded}, recorder: events.NewFakeRecorder(100)}
	e.r = &CityReconciler{
		Client: k8s, Scheme: scheme, AgentImage: "registry.example.com/gascity-operator:test",
		Prober: e.prober, Reader: e.reader,
		OperatorNamespace: "gascity-system", APIServerHost: "10.43.0.1", Recorder: e.recorder,
		Now: func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) },
	}
	return e
}

func (e *cityEnv) reconcile(t *testing.T, ns, name string) ctrl.Result {
	t.Helper()
	res, err := e.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key(ns, name)})
	if err != nil {
		t.Fatalf("reconcile city %s/%s: %v", ns, name, err)
	}
	return res
}

func gitCity(ns, name string) *gascityv1alpha1.City {
	return &gascityv1alpha1.City{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: gascityv1alpha1.CitySpec{
			Source:     gascityv1alpha1.CitySource{Git: &gascityv1alpha1.GitSource{URL: "https://git.example.com/team/example-city.git"}},
			Supervisor: gascityv1alpha1.SupervisorSpec{Image: "registry.example.com/gascity-city:test"},
		},
	}
}

func createCity(t *testing.T, c *gascityv1alpha1.City) *gascityv1alpha1.City {
	t.Helper()
	if err := k8s.Create(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	return c
}

func getCity(t *testing.T, ns, name string) *gascityv1alpha1.City {
	t.Helper()
	c := &gascityv1alpha1.City{}
	if err := k8s.Get(context.Background(), key(ns, name), c); err != nil {
		t.Fatal(err)
	}
	return c
}

func cond(c *gascityv1alpha1.City, typ string) *metav1.Condition {
	return meta.FindStatusCondition(c.Status.Conditions, typ)
}

// withDolt creates and reconciles the namespace's DoltCluster.
func withDolt(t *testing.T, ns string) {
	t.Helper()
	newDolt(t, ns, "main")
	reconcileDolt(t, newDoltReconciler(), ns, "main")
}

// --- unit tests -------------------------------------------------------------

func envMap(env []corev1.EnvVar) map[string]corev1.EnvVar {
	m := map[string]corev1.EnvVar{}
	for _, e := range env {
		m[e.Name] = e
	}
	return m
}

func containerOf(sts *appsv1.StatefulSet) corev1.Container {
	return sts.Spec.Template.Spec.Containers[0]
}

func TestCityStatefulSetEnv(t *testing.T) {
	target := DoltTarget{Host: "main-dolt.example.svc", Port: 3307}
	c := gitCity("example", "example-city")

	// Hybrid, the default: local sessions; nothing about K8s resources is set.
	env := envMap(containerOf(CityStatefulSet(c, target, "img")).Env)
	if env["GC_SESSION"].Value != "hybrid" || env["HOME"].Value != "/gc/home" || env["XDG_RUNTIME_DIR"].Value != "/run/gc" {
		t.Fatalf("env = %+v", env)
	}
	if env["GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL"].Value != "1" {
		t.Fatal("sessions must survive a SIGTERM of the supervisor")
	}
	if _, ok := env["GC_HYBRID_REMOTE_MATCH"]; ok {
		t.Fatal("remoteMatch is not set, so the variable must not be")
	}
	if env["GC_K8S_NAMESPACE"].ValueFrom == nil || env["GC_K8S_NAMESPACE"].ValueFrom.FieldRef.FieldPath != "metadata.namespace" {
		t.Fatal("GC_K8S_NAMESPACE must come from the downward API")
	}
	if env["GC_K8S_SERVICE_ACCOUNT"].Value != "example-city-agent" || env["GC_K8S_IMAGE"].Value != "registry.example.com/gascity-city:test" {
		t.Fatalf("k8s env = %+v", env)
	}
	for _, n := range []string{"GC_K8S_CPU_REQUEST", "GC_K8S_MEM_LIMIT", "GC_K8S_PREBAKED", "GC_K8S_PRIORITY_CLASS_NAME"} {
		if _, ok := env[n]; ok {
			t.Errorf("%s is set without a value", n)
		}
	}

	// K8s, with a match, resources and a session image.
	c.Spec.Sessions = gascityv1alpha1.SessionsSpec{
		Provider:    gascityv1alpha1.SessionProviderK8s,
		RemoteMatch: "worker*",
		K8s: gascityv1alpha1.K8sSessionSpec{
			Image:    "registry.example.com/agent:1",
			Prebaked: true, PriorityClassName: "agents",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("2Gi")},
			},
		},
	}
	sts := CityStatefulSet(c, target, "img")
	env = envMap(containerOf(sts).Env)
	want := map[string]string{
		"GC_SESSION": "k8s", "GC_HYBRID_REMOTE_MATCH": "worker*", "GC_K8S_IMAGE": "registry.example.com/agent:1",
		"GC_K8S_CPU_REQUEST": "250m", "GC_K8S_MEM_REQUEST": "512Mi", "GC_K8S_CPU_LIMIT": "2", "GC_K8S_MEM_LIMIT": "2Gi",
		"GC_K8S_PREBAKED": "true", "GC_K8S_PRIORITY_CLASS_NAME": "agents",
	}
	for k, v := range want {
		if env[k].Value != v {
			t.Errorf("%s = %q, want %q", k, env[k].Value, v)
		}
	}
	// Never set: they would override the city's own configuration.
	for name := range env {
		if name == "GC_HOME" || strings.HasPrefix(name, "GC_DOLT_") || strings.HasPrefix(name, "GC_K8S_DOLT_") {
			t.Errorf("the operator must not set %s", name)
		}
	}
}

func TestCityStatefulSetShape(t *testing.T) {
	target := DoltTarget{Host: "main-dolt.example.svc", Port: 3307}
	c := gitCity("example", "example-city")
	c.Spec.Source.Git.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "git-creds"}
	c.Spec.Source.Git.Path = "cities/example"
	sts := CityStatefulSet(c, target, "registry.example.com/gascity-operator:test")
	pod := sts.Spec.Template.Spec
	gc := containerOf(sts)

	if pod.InitContainers[0].Name != "install" || pod.InitContainers[0].Image != "registry.example.com/gascity-operator:test" ||
		!reflect.DeepEqual(pod.InitContainers[0].Command, []string{"/city-agent", "install", "--mkdir=/gc/home/.gc", "/opt/gascity/city-agent"}) {
		t.Fatalf("init container = %+v", pod.InitContainers[0])
	}
	if !reflect.DeepEqual(gc.Command, []string{"/opt/gascity/city-agent"}) {
		t.Fatalf("command = %v", gc.Command)
	}
	for _, want := range []string{
		"run", "--city-name=example-city", "--city-dir=/gc/cities/example-city", "--dolt-host=main-dolt.example.svc",
		"--dolt-port=3307", "--dolt-database=example_city", "--source=git", "--git-ref=main",
		"--git-url=https://git.example.com/team/example-city.git", "--git-path=cities/example",
		"--git-credentials-dir=/secrets/git", "--listen=:8080", "--stop-timeout=50s",
	} {
		if !contains(gc.Args, want) {
			t.Errorf("args lack %q: %v", want, gc.Args)
		}
	}
	if gc.LivenessProbe.HTTPGet == nil || gc.LivenessProbe.HTTPGet.Path != "/healthz" || gc.ReadinessProbe.HTTPGet == nil || gc.ReadinessProbe.HTTPGet.Path != "/readyz" {
		t.Fatal("the probes must be httpGet on the agent")
	}
	if gc.StartupProbe != nil {
		t.Fatal("there is no startup probe: /healthz is 200 while the city is seeded")
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range gc.VolumeMounts {
		mounts[m.Name] = m
	}
	if mounts["pack-cache"].MountPath != "/gc/home/.gc/cache" || mounts["pack-cache"].SubPath != "" {
		t.Fatalf("the pack cache is not an emptyDir mounted over the cache directory: %+v", mounts["pack-cache"])
	}
	if mounts["data"].MountPath != "/gc" || mounts["run"].MountPath != "/run/gc" || mounts["git-credentials"].MountPath != "/secrets/git" || !mounts["git-credentials"].ReadOnly {
		t.Fatalf("mounts = %+v", mounts)
	}
	if sts.Spec.VolumeClaimTemplates[0].Name != "data" || sts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String() != "20Gi" {
		t.Fatalf("claims = %+v", sts.Spec.VolumeClaimTemplates)
	}
	if pod.ServiceAccountName != "example-city-supervisor" || *pod.EnableServiceLinks || *pod.TerminationGracePeriodSeconds != 60 {
		t.Fatalf("pod = %+v", pod)
	}
	if *pod.SecurityContext.RunAsUser != 10001 || *pod.SecurityContext.FSGroup != 10001 {
		t.Fatalf("default security context = %+v", pod.SecurityContext)
	}
	if p := pod.SecurityContext.FSGroupChangePolicy; p == nil || *p != corev1.FSGroupChangeOnRootMismatch {
		t.Fatalf("default security context: fsGroupChangePolicy = %v", p)
	}

	// An existing directory: no git arguments.
	c.Spec.Source = gascityv1alpha1.CitySource{Existing: &gascityv1alpha1.ExistingSource{}}
	args := containerOf(CityStatefulSet(c, target, "img")).Args
	if !contains(args, "--source=existing") {
		t.Fatalf("args = %v", args)
	}
	for _, a := range args {
		if strings.HasPrefix(a, "--git-") {
			t.Fatalf("unexpected git argument %q for source.existing", a)
		}
	}
}

func TestSecretRefsCopiedVerbatim(t *testing.T) {
	c := gitCity("example", "example-city")
	c.Spec.Supervisor.Env = []corev1.EnvVar{
		{Name: "MODEL_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "model-token"}, Key: "token", Optional: ptr.To(true)}}},
		{Name: "FORGE_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "forge-token"}, Key: "token"}}},
		{Name: "PLAIN", Value: "x"},
	}
	c.Spec.Supervisor.EnvFrom = []corev1.EnvFromSource{
		{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "bulk"}}},
		{Prefix: "CFG_", ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "settings"}}},
	}
	gc := containerOf(CityStatefulSet(c, DoltTarget{Host: "h", Port: 3307}, "img"))
	if !reflect.DeepEqual(gc.EnvFrom, c.Spec.Supervisor.EnvFrom) {
		t.Fatalf("envFrom changed:\n got %+v\nwant %+v", gc.EnvFrom, c.Spec.Supervisor.EnvFrom)
	}
	got := envMap(gc.Env)
	for _, want := range c.Spec.Supervisor.Env {
		if !reflect.DeepEqual(got[want.Name], want) {
			t.Errorf("%s changed:\n got %+v\nwant %+v", want.Name, got[want.Name], want)
		}
	}
	// Nothing the operator wrote carries a value from a Secret: only the
	// user's own entries have valueFrom.secretKeyRef.
	for _, e := range gc.Env {
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && e.Name != "MODEL_TOKEN" && e.Name != "FORGE_TOKEN" {
			t.Errorf("the operator added a secret reference: %s", e.Name)
		}
	}
}

func TestReservedEnvNames(t *testing.T) {
	env := []corev1.EnvVar{
		{Name: "MODEL_TOKEN"}, {Name: "GC_DOLT_HOST"}, {Name: "GC_K8S_IMAGE"}, {Name: "GC_SESSION"}, {Name: "GC_SESSION_X"},
		{Name: "HOME"}, {Name: "GC_HOME"}, {Name: "XDG_RUNTIME_DIR"}, {Name: "GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL"},
		{Name: "GC_HYBRID_REMOTE_MATCH"}, {Name: "GC_OTHER"}, {Name: "COPILOT_GITHUB_TOKEN"},
	}
	got := ReservedEnvNames(env)
	want := []string{"GC_DOLT_HOST", "GC_HOME", "GC_HYBRID_REMOTE_MATCH", "GC_K8S_IMAGE", "GC_SESSION", "GC_SESSION_X", "GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL", "HOME", "XDG_RUNTIME_DIR"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

func TestDatabaseName(t *testing.T) {
	for in, want := range map[string]string{"example-city": "example_city", "a.b-c": "a_b_c", "9lives": "city_9lives", "plain": "plain"} {
		c := gitCity("n", in)
		if got := DatabaseName(c); got != want {
			t.Errorf("DatabaseName(%q) = %q, want %q", in, got, want)
		}
	}
	c := gitCity("n", "x")
	c.Spec.Dolt.Database = "custom_db"
	if DatabaseName(c) != "custom_db" {
		t.Fatal("the spec's database must win")
	}
}

func TestCityPhase(t *testing.T) {
	cases := []struct {
		pod  bool
		st   *agentstate.State
		want string
	}{
		{false, nil, "Pending"},
		{true, nil, "Starting"},
		{true, &agentstate.State{Phase: agentstate.PhaseInitializing}, "Starting"},
		{true, &agentstate.State{Phase: agentstate.PhaseSeeding}, "Seeding"},
		{true, &agentstate.State{Phase: agentstate.PhaseStarting, Seeded: true}, "Starting"},
		{true, &agentstate.State{Phase: agentstate.PhaseStarting, Seeded: true, LastError: "register failed"}, "Degraded"},
		{true, &agentstate.State{Phase: agentstate.PhaseOpen, Seeded: true, CityOpen: true}, "Ready"},
		{true, &agentstate.State{Phase: agentstate.PhaseOpen, Seeded: true, CityOpen: true, LastError: "x"}, "Degraded"},
	}
	for i, c := range cases {
		lastErr := ""
		if c.st != nil {
			lastErr = c.st.LastError
		}
		if got := cityPhase(c.pod, c.st, lastErr); got != c.want {
			t.Errorf("case %d: %s, want %s", i, got, c.want)
		}
	}
}

// --- envtest ------------------------------------------------------------------

func TestCityCreatesResources(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	city := createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")

	sts := getSTS(t, ns, "example-city")
	if !metav1.IsControlledBy(sts, city) {
		t.Fatal("the StatefulSet is not owned by the City")
	}
	gc := containerOf(sts)
	if gc.Image != "registry.example.com/gascity-city:test" || gc.LivenessProbe.HTTPGet == nil || gc.ReadinessProbe.HTTPGet == nil {
		t.Fatalf("container = %+v", gc)
	}
	if !contains(gc.Args, "--dolt-host=main-dolt."+ns+".svc") || !contains(gc.Args, "--dolt-database=example_city") {
		t.Fatalf("args = %v", gc.Args)
	}
	if sts.Spec.VolumeClaimTemplates[0].Name != "data" || sts.Spec.Template.Spec.InitContainers[0].Name != "install" {
		t.Fatal("volume claim or init container missing")
	}
	if p := sts.Spec.Template.Spec.SecurityContext.FSGroupChangePolicy; p == nil || *p != corev1.FSGroupChangeOnRootMismatch {
		t.Fatalf("the stored StatefulSet lost fsGroupChangePolicy: %v", p)
	}

	svc := &corev1.Service{}
	if err := k8s.Get(context.Background(), key(ns, "example-city"), svc); err != nil {
		t.Fatal(err)
	}
	if svc.Spec.ClusterIP != corev1.ClusterIPNone || !svc.Spec.PublishNotReadyAddresses || !metav1.IsControlledBy(svc, city) {
		t.Fatalf("service = %+v", svc.Spec)
	}
	for _, name := range []string{"example-city-supervisor", "example-city-agent"} {
		sa := &corev1.ServiceAccount{}
		if err := k8s.Get(context.Background(), key(ns, name), sa); err != nil {
			t.Fatalf("service account %s: %v", name, err)
		}
		if !metav1.IsControlledBy(sa, city) {
			t.Fatalf("%s is not owned by the City", name)
		}
		if name == "example-city-agent" && (sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken) {
			t.Fatal("the agent ServiceAccount must not mount a token")
		}
	}
	rb := &rbacv1.RoleBinding{}
	if err := k8s.Get(context.Background(), key(ns, "example-city-supervisor"), rb); err != nil {
		t.Fatal(err)
	}
	if rb.RoleRef.Kind != "ClusterRole" || rb.RoleRef.Name != "gascity-supervisor" ||
		len(rb.Subjects) != 1 || rb.Subjects[0].Name != "example-city-supervisor" || rb.Subjects[0].Namespace != ns {
		t.Fatalf("role binding = %+v", rb)
	}
	// No Role is created by the operator.
	roles := &rbacv1.RoleList{}
	if err := k8s.List(context.Background(), roles); err != nil {
		t.Fatal(err)
	}
	for _, r := range roles.Items {
		if r.Namespace == ns {
			t.Fatalf("the operator created a Role: %s", r.Name)
		}
	}
	got := getCity(t, ns, "example-city")
	if got.Spec.Sessions.Provider != "Hybrid" || got.Spec.Supervisor.Identity.Name != "Gas City" {
		t.Fatalf("CRD defaults missing: %+v", got.Spec)
	}
}

func TestCityWaitsForDolt(t *testing.T) {
	ns := newNamespace(t)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	res := e.reconcile(t, ns, "example-city")
	if res.RequeueAfter == 0 {
		t.Fatal("a waiting City must be looked at again")
	}
	got := getCity(t, ns, "example-city")
	if got.Status.Phase != "Pending" || cond(got, ConditionReady).Reason != ReasonNoDoltCluster {
		t.Fatalf("status = %+v", got.Status)
	}
	if err := k8s.Get(context.Background(), key(ns, "example-city"), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a StatefulSet exists without a Dolt: %v", err)
	}
}

func TestCityWithAnUnknownClusterRef(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns) // a DoltCluster exists, but not the one that is named
	e := newCityEnv()
	c := gitCity(ns, "example-city")
	c.Spec.Dolt.ClusterRef = &corev1.LocalObjectReference{Name: "nope"}
	createCity(t, c)
	e.reconcile(t, ns, "example-city")
	got := getCity(t, ns, "example-city")
	if got.Status.Phase != "Pending" || cond(got, ConditionReady).Reason != ReasonDoltNotFound {
		t.Fatalf("status = %+v", got.Status)
	}
	if err := k8s.Get(context.Background(), key(ns, "example-city"), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a StatefulSet exists for an unresolved reference: %v", err)
	}
}

func TestSecondCityRefused(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "zeta"))
	e.reconcile(t, ns, "zeta")
	// Created later, and named to sort first: the running city keeps the place.
	createCity(t, gitCity(ns, "alpha"))
	e.reconcile(t, ns, "alpha")
	got := getCity(t, ns, "alpha")
	ready := cond(got, ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != ReasonOnlyOne {
		t.Fatalf("conditions = %+v", got.Status.Conditions)
	}
	if err := k8s.Get(context.Background(), key(ns, "alpha"), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a StatefulSet was created for the refused City: %v", err)
	}
	if err := k8s.Get(context.Background(), key(ns, "alpha-supervisor"), &corev1.ServiceAccount{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a ServiceAccount was created for the refused City: %v", err)
	}
	if err := k8s.Get(context.Background(), key(ns, "alpha"), &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a Service was created for the refused City: %v", err)
	}
	// The running city is unaffected.
	e.reconcile(t, ns, "zeta")
	getSTS(t, ns, "zeta")
}

func TestReservedEnvRefused(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	c := gitCity(ns, "example-city")
	c.Spec.Supervisor.Env = []corev1.EnvVar{{Name: "GC_DOLT_HOST", Value: "elsewhere"}, {Name: "MODEL_TOKEN", Value: "x"}}
	createCity(t, c)
	e.reconcile(t, ns, "example-city")
	got := getCity(t, ns, "example-city")
	ready := cond(got, ConditionReady)
	if got.Status.Phase != "Failed" || ready.Reason != ReasonReservedEnv || !strings.Contains(ready.Message, "GC_DOLT_HOST") {
		t.Fatalf("status = %+v", got.Status)
	}
	if strings.Contains(ready.Message, "MODEL_TOKEN") || strings.Contains(ready.Message, "elsewhere") {
		t.Fatalf("the message names more than the reserved variables: %q", ready.Message)
	}
	if err := k8s.Get(context.Background(), key(ns, "example-city"), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a StatefulSet exists for a refused City: %v", err)
	}
}

func TestStoreReachableFollowsProbe(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")
	base := getSTS(t, ns, "example-city")

	check := func(want metav1.ConditionStatus) {
		t.Helper()
		got := cond(getCity(t, ns, "example-city"), ConditionStoreReachable)
		if got == nil || got.Status != want {
			t.Fatalf("StoreReachable = %+v, want %s", got, want)
		}
		sts := getSTS(t, ns, "example-city")
		if sts.ResourceVersion != base.ResourceVersion || sts.Generation != base.Generation {
			t.Fatalf("the StatefulSet was written: resourceVersion %s -> %s, generation %d -> %d",
				base.ResourceVersion, sts.ResourceVersion, base.Generation, sts.Generation)
		}
	}
	check(metav1.ConditionTrue)
	e.prober.set(context.DeadlineExceeded)
	for i := 0; i < 3; i++ {
		e.reconcile(t, ns, "example-city")
	}
	check(metav1.ConditionFalse)
	e.prober.set(nil)
	for i := 0; i < 3; i++ {
		e.reconcile(t, ns, "example-city")
	}
	check(metav1.ConditionTrue)
}

func TestStatusFollowsAgent(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// The agent cannot be read yet: unknown, and Pending (no Pod status in envtest).
	e.reconcile(t, ns, "example-city")
	got := getCity(t, ns, "example-city")
	if got.Status.Phase != "Pending" || cond(got, ConditionSupervisorRunning).Status != metav1.ConditionUnknown || cond(got, ConditionReady).Status != metav1.ConditionFalse {
		t.Fatalf("unreadable agent: %+v", got.Status)
	}

	steps := []struct {
		name  string
		st    agentstate.State
		phase string
		ready metav1.ConditionStatus
		sup   metav1.ConditionStatus
	}{
		{"seeding", agentstate.State{Phase: agentstate.PhaseSeeding}, "Seeding", metav1.ConditionFalse, metav1.ConditionFalse},
		{"starting", agentstate.State{Phase: agentstate.PhaseStarting, Seeded: true, SupervisorRunning: true, GCVersion: "v1.5.1"}, "Starting", metav1.ConditionFalse, metav1.ConditionTrue},
		{"open", agentstate.State{Phase: agentstate.PhaseOpen, Seeded: true, SupervisorRunning: true, Registered: true, CityOpen: true, GCVersion: "v1.5.1", SupervisorRestarts: 2}, "Ready", metav1.ConditionTrue, metav1.ConditionTrue},
	}
	for _, s := range steps {
		st := s.st
		e.reader.set(&st, nil)
		e.reconcile(t, ns, "example-city")
		got := getCity(t, ns, "example-city")
		if got.Status.Phase != s.phase || cond(got, ConditionReady).Status != s.ready || cond(got, ConditionSupervisorRunning).Status != s.sup {
			t.Fatalf("%s: status = %+v", s.name, got.Status)
		}
		if got.Status.GCVersion != st.GCVersion || got.Status.SupervisorRestarts != st.SupervisorRestarts {
			t.Fatalf("%s: version or restarts not followed: %+v", s.name, got.Status)
		}
		if got.Status.LastAgentReport == nil || !got.Status.LastAgentReport.Time.Equal(base) {
			t.Fatalf("%s: lastAgentReport = %v", s.name, got.Status.LastAgentReport)
		}
	}

	// An error message the agent published shows up, and the city is Degraded.
	e.reader.set(&agentstate.State{Phase: agentstate.PhaseOpen, Seeded: true, SupervisorRunning: true, CityOpen: true, LastError: "register failed: gc register exited with code 1"}, nil)
	e.reconcile(t, ns, "example-city")
	got = getCity(t, ns, "example-city")
	if got.Status.Phase != "Degraded" || got.Status.LastError != "register failed: gc register exited with code 1" {
		t.Fatalf("status = %+v", got.Status)
	}

	// The agent becomes unreachable: unknown, and nothing is restarted.
	before := getSTS(t, ns, "example-city")
	e.reader.set(nil, context.DeadlineExceeded)
	e.reconcile(t, ns, "example-city")
	got = getCity(t, ns, "example-city")
	if cond(got, ConditionSupervisorRunning).Status != metav1.ConditionUnknown {
		t.Fatalf("SupervisorRunning = %+v", cond(got, ConditionSupervisorRunning))
	}
	after := getSTS(t, ns, "example-city")
	if after.ResourceVersion != before.ResourceVersion {
		t.Fatal("an unreachable agent changed the StatefulSet")
	}
}

// A city that does not open says why on the City itself: in status.lastError
// and in the message of Ready, which `kubectl describe` shows.
func TestReadyMessageCarriesWhyTheCityDoesNotOpen(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))

	why := `the city does not open: provider catalog is missing referenced providers: - agent "worker": provider "copilot": add [providers.copilot] base = "builtin:copilot"`
	e.reader.set(&agentstate.State{Phase: agentstate.PhaseStarting, Seeded: true, SupervisorRunning: true, Registered: true, LastError: why}, nil)
	e.reconcile(t, ns, "example-city")
	got := getCity(t, ns, "example-city")
	ready := cond(got, ConditionReady)
	if got.Status.LastError != why {
		t.Fatalf("lastError = %q", got.Status.LastError)
	}
	if ready.Status != metav1.ConditionFalse || ready.Reason != ReasonCityNotOpen || !strings.Contains(ready.Message, why) {
		t.Fatalf("Ready = %+v, want the cause in its message", ready)
	}

	// The city opens and the agent drops the error: nothing stale is left.
	e.reader.set(&agentstate.State{Phase: agentstate.PhaseOpen, Seeded: true, SupervisorRunning: true, Registered: true, CityOpen: true}, nil)
	e.reconcile(t, ns, "example-city")
	got = getCity(t, ns, "example-city")
	ready = cond(got, ConditionReady)
	if got.Status.LastError != "" || ready.Status != metav1.ConditionTrue || strings.Contains(ready.Message, "does not open") {
		t.Fatalf("stale error kept: lastError %q, Ready %+v", got.Status.LastError, ready)
	}
}

func TestNotOpenMessage(t *testing.T) {
	if got := notOpenMessage(""); got != "The city is not open yet." {
		t.Fatalf("no error: %q", got)
	}
	if got := notOpenMessage("seed failed: git clone exited with code 128"); got != "The city is not open yet: seed failed: git clone exited with code 128" {
		t.Fatalf("with an error: %q", got)
	}
	// The agent bounds its message, and the operator does not rely on it.
	long := strings.Repeat("é", 5000)
	if got := notOpenMessage(long); len([]rune(got)) > maxConditionDetail+len("The city is not open yet: ") || !strings.HasSuffix(got, "…") {
		t.Fatalf("unbounded: %d characters", len([]rune(got)))
	}
}

// --- image pull secrets of the sessions ---------------------------------------

func refs(names ...string) []corev1.LocalObjectReference {
	var out []corev1.LocalObjectReference
	for _, n := range names {
		out = append(out, corev1.LocalObjectReference{Name: n})
	}
	return out
}

func refNames(r []corev1.LocalObjectReference) []string {
	out := []string{}
	for _, x := range r {
		out = append(out, x.Name)
	}
	return out
}

func TestSessionPullSecretsDefaultToTheSupervisors(t *testing.T) {
	c := gitCity("ns", "example-city")
	c.Spec.Supervisor.ImagePullSecrets = refs("registry-a", "", "registry-a", "registry-b")
	if got := refNames(sessionPullSecrets(c)); !reflect.DeepEqual(got, []string{"registry-a", "registry-b"}) {
		t.Fatalf("default = %v, want the supervisor's, deduplicated and without empty names", got)
	}
	c.Spec.Sessions.K8s.ImagePullSecrets = refs("agents-only")
	if got := refNames(sessionPullSecrets(c)); !reflect.DeepEqual(got, []string{"agents-only"}) {
		t.Fatalf("explicit = %v, want only the sessions' own", got)
	}
	c.Spec.Sessions.K8s.ImagePullSecrets = nil
	c.Spec.Supervisor.ImagePullSecrets = nil
	if got := sessionPullSecrets(c); len(got) != 0 {
		t.Fatalf("nothing to pull with = %v", got)
	}
}

func TestMergePullSecrets(t *testing.T) {
	cases := []struct {
		name    string
		current []string
		ann     string
		want    []string
		out     []string
		outAnn  string
	}{
		{"adds what is wanted", nil, "", []string{"a", "b"}, []string{"a", "b"}, "a,b"},
		{"keeps a hand-made entry in its place", []string{"mine"}, "", []string{"a"}, []string{"mine", "a"}, "a"},
		{"removes what it added and no longer wants", []string{"mine", "a", "b"}, "a,b", []string{"b"}, []string{"mine", "b"}, "b"},
		{"removes all of its own and leaves the rest", []string{"mine", "a"}, "a", nil, []string{"mine"}, ""},
		{"never takes over a name that was there by hand", []string{"a"}, "", []string{"a"}, []string{"a"}, ""},
		{"a hand-made entry the operator does not want any more stays", []string{"a"}, "", nil, []string{"a"}, ""},
		{"puts back one that was removed by hand", []string{"mine"}, "a", []string{"a"}, []string{"mine", "a"}, "a"},
		{"is stable", []string{"mine", "a"}, "a", []string{"a"}, []string{"mine", "a"}, "a"},
		{"drops a duplicate", []string{"a", "a"}, "a", []string{"a"}, []string{"a"}, "a"},
	}
	for _, c := range cases {
		got, ann := mergePullSecrets(refs(c.current...), c.ann, refs(c.want...))
		if !reflect.DeepEqual(refNames(got), c.out) || ann != c.outAnn {
			t.Errorf("%s: got %v %q, want %v %q", c.name, refNames(got), ann, c.out, c.outAnn)
		}
	}
}

func getSA(t *testing.T, ns, name string) *corev1.ServiceAccount {
	t.Helper()
	sa := &corev1.ServiceAccount{}
	if err := k8s.Get(context.Background(), key(ns, name), sa); err != nil {
		t.Fatal(err)
	}
	return sa
}

func TestAgentServiceAccountCarriesThePullSecrets(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	c := gitCity(ns, "example-city")
	c.Spec.Supervisor.ImagePullSecrets = refs("registry")
	c.Spec.Sessions.K8s.ImagePullSecrets = refs("agents")
	createCity(t, c)
	e.reconcile(t, ns, "example-city")

	if got := refNames(getSA(t, ns, "example-city-agent").ImagePullSecrets); !reflect.DeepEqual(got, []string{"agents"}) {
		t.Fatalf("agent account pulls with %v", got)
	}
	// The supervisor's account has none: its Pod names its own.
	if got := getSA(t, ns, "example-city-supervisor").ImagePullSecrets; len(got) != 0 {
		t.Fatalf("supervisor account pulls with %v", got)
	}

	// Somebody adds a secret to the account by hand: it survives the next passes.
	sa := getSA(t, ns, "example-city-agent")
	sa.ImagePullSecrets = append(sa.ImagePullSecrets, corev1.LocalObjectReference{Name: "by-hand"})
	if err := k8s.Update(context.Background(), sa); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if got := refNames(getSA(t, ns, "example-city-agent").ImagePullSecrets); !reflect.DeepEqual(got, []string{"agents", "by-hand"}) {
		t.Fatalf("after a hand-made addition: %v", got)
	}

	// The spec changes: only what the operator added is replaced.
	got := getCity(t, ns, "example-city")
	got.Spec.Sessions.K8s.ImagePullSecrets = refs("other")
	if err := k8s.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	sa = getSA(t, ns, "example-city-agent")
	if names := refNames(sa.ImagePullSecrets); !reflect.DeepEqual(names, []string{"by-hand", "other"}) {
		t.Fatalf("after a change of the list: %v", names)
	}
	if sa.Annotations[AnnotationPullSecrets] != "other" {
		t.Fatalf("annotation = %q", sa.Annotations[AnnotationPullSecrets])
	}

	// The field is emptied: the supervisor's secrets are the default.
	got = getCity(t, ns, "example-city")
	got.Spec.Sessions.K8s.ImagePullSecrets = nil
	if err := k8s.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if names := refNames(getSA(t, ns, "example-city-agent").ImagePullSecrets); !reflect.DeepEqual(names, []string{"by-hand", "registry"}) {
		t.Fatalf("after falling back to the supervisor's: %v", names)
	}

	// An unchanged spec writes nothing.
	before := getSA(t, ns, "example-city-agent")
	e.reconcile(t, ns, "example-city")
	if after := getSA(t, ns, "example-city-agent"); after.ResourceVersion != before.ResourceVersion {
		t.Fatal("the account was written again with nothing to change")
	}
}

func TestCityReplicasAreLeftAlone(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")
	sts := getSTS(t, ns, "example-city")
	sts.Spec.Replicas = ptr.To(int32(0))
	if err := k8s.Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if got := *getSTS(t, ns, "example-city").Spec.Replicas; got != 0 {
		t.Fatalf("replicas = %d: the reconciler undid a scale to zero", got)
	}
}

func TestCRDDefaultsAndCEL(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	got := createCity(t, gitCity(ns, "example-city"))
	if got.Spec.Sessions.Provider != "Hybrid" || got.Spec.Source.Git.Ref != "main" ||
		got.Spec.Supervisor.Storage.Size == nil || got.Spec.Supervisor.Storage.Size.String() != "20Gi" ||
		got.Spec.Supervisor.TerminationGracePeriodSeconds == nil || *got.Spec.Supervisor.TerminationGracePeriodSeconds != 60 ||
		got.Spec.Supervisor.Identity.Email != "gascity@localhost" {
		t.Fatalf("defaults not applied: %+v", got.Spec)
	}

	refused := func(what string, c *gascityv1alpha1.City, wantErr string) {
		t.Helper()
		err := k8s.Create(ctx, c)
		if err == nil {
			t.Errorf("%s: accepted", what)
		} else if !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: error %q does not mention %q", what, err, wantErr)
		}
	}
	both := gitCity(ns, "both")
	both.Spec.Source.Existing = &gascityv1alpha1.ExistingSource{}
	refused("source with git and existing", both, "exactly one of git and existing")
	neither := gitCity(ns, "neither")
	neither.Spec.Source = gascityv1alpha1.CitySource{}
	refused("source with neither", neither, "exactly one of git and existing")
	creds := gitCity(ns, "creds")
	creds.Spec.Source.Git.URL = "https://oauth2:token@git.example.com/x.git"
	refused("a URL with credentials", creds, "must not carry credentials")
	ssh := gitCity(ns, "ssh")
	ssh.Spec.Source.Git.URL = "git@git.example.com:x.git"
	refused("an ssh URL", ssh, "spec.source.git.url")
	plain := gitCity(ns, "plain")
	plain.Spec.Source.Git.URL = "http://git.example.com/x.git"
	refused("a plain http URL", plain, "spec.source.git.url")
	noImage := gitCity(ns, "noimage")
	noImage.Spec.Supervisor.Image = ""
	refused("no supervisor image", noImage, "image")
	badName := gitCity(ns, "badname")
	badName.Spec.CityName = "-bad"
	refused("a bad cityName", badName, "cityName")
	provider := gitCity(ns, "provider")
	provider.Spec.Sessions.Provider = "Docker"
	refused("an unknown provider", provider, "provider")

	// The name of the object is bounded, because everything is named after it.
	for _, bad := range []string{strings.Repeat("a", 53), "team.city", "1city", "City", "trailing-"} {
		refused("a City named "+bad, gitCity(ns, bad), "the name of a City")
	}
	okName := gitCity(ns, strings.Repeat("a", 52))
	if err := k8s.Create(ctx, okName); err != nil {
		t.Errorf("a City named with 52 characters was refused: %v", err)
	}

	// Immutability.
	named := gitCity(ns, "named")
	named.Spec.CityName = "first"
	createCity(t, named)
	named = getCity(t, ns, "named")
	named.Spec.CityName = "second"
	if err := k8s.Update(ctx, named); err == nil || !strings.Contains(err.Error(), "cityName is immutable") {
		t.Fatalf("cityName change: %v", err)
	}
	unnamed := getCity(t, ns, "example-city")
	unnamed.Spec.CityName = "now-named"
	if err := k8s.Update(ctx, unnamed); err == nil || !strings.Contains(err.Error(), "cityName is immutable") {
		t.Fatalf("setting cityName afterwards: %v", err)
	}
	src := getCity(t, ns, "example-city")
	src.Spec.Source.Git.URL = "https://git.example.com/other.git"
	if err := k8s.Update(ctx, src); err == nil || !strings.Contains(err.Error(), "source is immutable") {
		t.Fatalf("source change: %v", err)
	}
	stor := getCity(t, ns, "example-city")
	stor.Spec.Supervisor.Storage.Size = ptr.To(resource.MustParse("40Gi"))
	if err := k8s.Update(ctx, stor); err == nil || !strings.Contains(err.Error(), "storage is immutable") {
		t.Fatalf("storage change: %v", err)
	}
	// What may change, changes.
	img := getCity(t, ns, "example-city")
	img.Spec.Supervisor.Image = "registry.example.com/gascity-city:next"
	if err := k8s.Update(ctx, img); err != nil {
		t.Fatalf("image change refused: %v", err)
	}
}

func TestDoltClusterNameIsBounded(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	for _, bad := range []string{strings.Repeat("a", 48), "team.dolt", "1dolt"} {
		dc := &gascityv1alpha1.DoltCluster{ObjectMeta: metav1.ObjectMeta{Name: bad, Namespace: ns}}
		err := k8s.Create(ctx, dc)
		if err == nil || !strings.Contains(err.Error(), "the name of a DoltCluster") {
			t.Errorf("a DoltCluster named %q: %v", bad, err)
		}
	}
	ok := &gascityv1alpha1.DoltCluster{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a", 47), Namespace: ns}}
	if err := k8s.Create(ctx, ok); err != nil {
		t.Errorf("a DoltCluster named with 47 characters was refused: %v", err)
	}
}

func TestCityFollowsAChangeOfImage(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")
	c := getCity(t, ns, "example-city")
	c.Spec.Supervisor.Image = "registry.example.com/gascity-city:next"
	if err := k8s.Update(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if got := containerOf(getSTS(t, ns, "example-city")).Image; got != "registry.example.com/gascity-city:next" {
		t.Fatalf("image = %s", got)
	}
}

// A city that exists before the pack cache left the volume: its StatefulSet has
// the old init command and no cache volume, and carries other volumes and a
// hash from before. The next reconciliation brings it to the new shape and
// keeps everything else it has.
func TestCityWithoutThePackCacheIsUpdated(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	c := gitCity(ns, "example-city")
	c.Spec.Source.Git.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "git-creds"}
	c.Spec.Supervisor.CityMountPath = "/workspace"
	createCity(t, c)
	e.reconcile(t, ns, "example-city")

	// Take the StatefulSet back to what the previous release made.
	sts := getSTS(t, ns, "example-city")
	pod := &sts.Spec.Template.Spec
	var volumes []corev1.Volume
	for _, v := range pod.Volumes {
		if v.Name != "pack-cache" {
			volumes = append(volumes, v)
		}
	}
	var mounts []corev1.VolumeMount
	for _, m := range pod.Containers[0].VolumeMounts {
		if m.Name != "pack-cache" {
			mounts = append(mounts, m)
		}
	}
	if len(volumes) != len(pod.Volumes)-1 || len(mounts) != len(pod.Containers[0].VolumeMounts)-1 {
		t.Fatalf("the new StatefulSet has no pack-cache volume: %+v", pod.Volumes)
	}
	pod.Volumes, pod.Containers[0].VolumeMounts = volumes, mounts
	pod.InitContainers[0].Command = []string{"/city-agent", "install", "--mkdir=/gc/cities/example-city", "/opt/gascity/city-agent"}
	sts.Annotations[AnnotationSpecHash] = "from-the-previous-release"
	if err := k8s.Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}

	e.reconcile(t, ns, "example-city")
	got := getSTS(t, ns, "example-city")
	gpod := got.Spec.Template.Spec
	names := map[string]corev1.Volume{}
	for _, v := range gpod.Volumes {
		names[v.Name] = v
	}
	for _, want := range []string{"run", "agent", "git-credentials", "pack-cache"} {
		if _, ok := names[want]; !ok {
			t.Errorf("volume %q is missing after the update: %+v", want, gpod.Volumes)
		}
	}
	if names["pack-cache"].EmptyDir == nil {
		t.Errorf("pack-cache is not an emptyDir: %+v", names["pack-cache"])
	}
	found := map[string]string{}
	for _, m := range gpod.Containers[0].VolumeMounts {
		found[m.Name+"@"+m.MountPath] = m.SubPath
	}
	for _, want := range []string{"data@/gc", "data@/workspace", "run@/run/gc", "agent@/opt/gascity", "git-credentials@/secrets/git", "pack-cache@/gc/home/.gc/cache"} {
		if _, ok := found[want]; !ok {
			t.Errorf("mount %q is missing after the update: %v", want, found)
		}
	}
	if want := []string{"/city-agent", "install", "--mkdir=/gc/home/.gc", "--mkdir=/gc/cities/example-city", "/opt/gascity/city-agent"}; !reflect.DeepEqual(gpod.InitContainers[0].Command, want) {
		t.Errorf("init command = %v, want %v", gpod.InitContainers[0].Command, want)
	}
	if len(got.Spec.VolumeClaimTemplates) != 1 || got.Spec.VolumeClaimTemplates[0].Name != "data" {
		t.Errorf("the claim of the city volume changed: %+v", got.Spec.VolumeClaimTemplates)
	}
}
