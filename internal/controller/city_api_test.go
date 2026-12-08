package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// The tests of spec.supervisor.api: the file gc reads, the Service, the mount,
// the NetworkPolicy, the restart, and the refusals. The first ones need no
// cluster; the ones that create a City need envtest.

func apiPeer(label string) gascityv1alpha1.SupervisorAPIPeer {
	return gascityv1alpha1.SupervisorAPIPeer{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": label}}}
}

// apiCity is a City whose supervisor API is open, read-only, to one peer.
func apiCity(mutate ...func(*gascityv1alpha1.SupervisorAPISpec)) *gascityv1alpha1.City {
	c := gitCity("example", "example-city")
	c.Spec.Supervisor.API = &gascityv1alpha1.SupervisorAPISpec{Peers: []gascityv1alpha1.SupervisorAPIPeer{apiPeer("dashboard")}}
	for _, m := range mutate {
		m(c.Spec.Supervisor.API)
	}
	return c
}

func keyRef(name, key string) *corev1.SecretKeySelector {
	return &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}
}

func stsOf(c *gascityv1alpha1.City) *appsv1.StatefulSet {
	return CityStatefulSet(c, DoltTarget{Host: "d.example.svc", Port: 3307}, "img")
}

// --- the file -----------------------------------------------------------------

const hostsLine = `allowed_hosts = ["example-city-api", "example-city-api.example", "example-city-api.example.svc", "example-city-api.example.svc.cluster.local"]`

func TestSupervisorConfigTOML(t *testing.T) {
	head := "# Written by the Gas City operator from spec.supervisor.api of the City.\n" +
		"# Change the City, not this file: it is mounted read-only and is rewritten.\n" +
		"[supervisor]\nbind = \"0.0.0.0\"\nport = 8372\n" + hostsLine + "\n"

	cases := []struct {
		name string
		city *gascityv1alpha1.City
		want string
	}{
		{"absent: no file at all", gitCity("example", "example-city"), ""},
		// A non-loopback bind without allow_mutations is read-only in gc.
		{"read-only", apiCity(), head},
		{"read-only ignores the key and the acknowledgement", apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
			a.VerifyKeySecretRef = keyRef("k", "pub")
		}), head},
		{"writes with a key", apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
			a.AllowMutations, a.VerifyKeySecretRef = true, keyRef("k", "pub")
		}), head + "allow_mutations = true\nwrite_auth_required = true\n"},
		{"writes acknowledged without a key", apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
			a.AllowMutations, a.AllowUnverified = true, true
		}), head + "allow_mutations = true\nwrite_auth_allow_unverified = true\n"},
		{"the acknowledgement alone does nothing read-only", apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
			a.AllowUnverified = true
		}), head},
	}
	for _, tc := range cases {
		if got := SupervisorConfigTOML(tc.city); got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", tc.name, got, tc.want)
		}
	}
	// The key never goes into the file: the operator does not read it.
	if got := SupervisorConfigTOML(apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
		a.AllowMutations, a.VerifyKeySecretRef = true, keyRef("k", "pub")
	})); strings.Contains(got, "verify_key") {
		t.Errorf("the key is in the file:\n%s", got)
	}
}

func TestSupervisorAPIHosts(t *testing.T) {
	c := gitCity("team-a", "example-city")
	want := []string{"example-city-api", "example-city-api.team-a", "example-city-api.team-a.svc", "example-city-api.team-a.svc.cluster.local"}
	if got := SupervisorAPIHosts(c); !reflect.DeepEqual(got, want) {
		t.Fatalf("hosts = %v, want %v", got, want)
	}
}

// --- nothing changes without the field -----------------------------------------

func TestSupervisorAPIAbsentChangesNothing(t *testing.T) {
	c := gitCity("example", "example-city")
	tmpl := stsOf(c).Spec.Template
	gc := tmpl.Spec.Containers[0]
	if len(gc.Ports) != 1 || gc.Ports[0].Name != AgentPortNm {
		t.Errorf("ports = %+v: only the agent's", gc.Ports)
	}
	if tmpl.Annotations != nil {
		t.Errorf("template annotations = %v", tmpl.Annotations)
	}
	for _, v := range tmpl.Spec.Volumes {
		if v.ConfigMap != nil {
			t.Errorf("a ConfigMap volume %s", v.Name)
		}
	}
	for _, m := range gc.VolumeMounts {
		if m.MountPath == SupervisorConfigPath {
			t.Errorf("supervisor.toml is mounted: %+v", m)
		}
	}
	for _, e := range gc.Env {
		if strings.HasPrefix(e.Name, "GC_CITY_WRITE") {
			t.Errorf("env %s", e.Name)
		}
	}
	// Setting the field, with nothing else, does change the template.
	if got := stsOf(apiCity()).Spec.Template; reflect.DeepEqual(got, tmpl) {
		t.Error("the field changes nothing in the template")
	}
	// And the NetworkPolicy is what it was: every Pod of the namespace, every port.
	rules := supervisorIngressRules(c, "gascity-system")
	if len(rules) != 2 || len(rules[0].Ports) != 0 {
		t.Errorf("ingress without the field = %+v", rules)
	}
}

// --- the Pod --------------------------------------------------------------------

func TestSupervisorAPIPodParts(t *testing.T) {
	c := apiCity()
	tmpl := stsOf(c).Spec.Template
	gc := tmpl.Spec.Containers[0]

	var port *corev1.ContainerPort
	for i := range gc.Ports {
		if gc.Ports[i].Name == SupervisorAPIPortName {
			port = &gc.Ports[i]
		}
	}
	if port == nil || port.ContainerPort != 8372 || port.Protocol != corev1.ProtocolTCP || len(gc.Ports) != 2 {
		t.Fatalf("ports = %+v", gc.Ports)
	}

	var mount *corev1.VolumeMount
	for i := range gc.VolumeMounts {
		if gc.VolumeMounts[i].MountPath == "/gc/home/.gc/supervisor.toml" {
			mount = &gc.VolumeMounts[i]
		}
	}
	if mount == nil || !mount.ReadOnly || mount.SubPath != "supervisor.toml" {
		t.Fatalf("mount = %+v: supervisor.toml must be read-only, on the path gc reads (HOME/.gc/supervisor.toml, HOME=/gc/home)", mount)
	}
	var vol *corev1.Volume
	for i := range tmpl.Spec.Volumes {
		if tmpl.Spec.Volumes[i].Name == mount.Name {
			vol = &tmpl.Spec.Volumes[i]
		}
	}
	if vol == nil || vol.ConfigMap == nil || vol.ConfigMap.Name != "example-city-supervisor" ||
		len(vol.ConfigMap.Items) != 1 || vol.ConfigMap.Items[0].Key != "supervisor.toml" {
		t.Fatalf("volume = %+v", vol)
	}
	// The path is under the home the operator gives gc, and the init container makes its directory.
	if HomeDir+"/.gc/supervisor.toml" != SupervisorConfigPath || !strings.HasPrefix(SupervisorConfigPath, GCDir+"/") {
		t.Errorf("SupervisorConfigPath = %s, GCDir = %s", SupervisorConfigPath, GCDir)
	}
	if env := envMap(gc.Env); env["HOME"].Value != HomeDir {
		t.Errorf("HOME = %q: gc finds its file under it", env["HOME"].Value)
	}
}

func TestSupervisorAPIConfigHashDrivesTheRestart(t *testing.T) {
	hash := func(c *gascityv1alpha1.City) string {
		return stsOf(c).Spec.Template.Annotations[AnnotationSupervisorConfigHash]
	}
	base := apiCity()
	h := hash(base)
	if h == "" {
		t.Fatal("no hash of the file on the template: a changed file would not replace the Pod")
	}
	specHash := func(c *gascityv1alpha1.City) string { return hashOf(stsOf(c).Spec.Template) }

	// What gc reads once: a change replaces the Pod.
	for name, c := range map[string]*gascityv1alpha1.City{
		"allowMutations": apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
			a.AllowMutations, a.AllowUnverified = true, true
		}),
		"the key": apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
			a.AllowMutations, a.VerifyKeySecretRef = true, keyRef("k", "pub")
		}),
	} {
		if hash(c) == h {
			t.Errorf("a change of %s leaves the hash of the file as it was", name)
		}
		if specHash(c) == specHash(base) {
			t.Errorf("a change of %s leaves the Pod template as it was: the Pod would keep running with the old settings", name)
		}
	}
	// A change of the key's reference moves the template through the env even
	// when the file is the same.
	a := apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
		a.AllowMutations, a.VerifyKeySecretRef = true, keyRef("k1", "pub")
	})
	b := apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
		a.AllowMutations, a.VerifyKeySecretRef = true, keyRef("k2", "pub")
	})
	if hash(a) != hash(b) || specHash(a) == specHash(b) {
		t.Errorf("another Secret: same file (%v), but the template must move (%v)", hash(a) == hash(b), specHash(a) != specHash(b))
	}

	// The peers are the NetworkPolicy's: a change of them restarts nothing.
	peers := apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
		a.Peers = append(a.Peers, apiPeer("another"))
	})
	if specHash(peers) != specHash(base) {
		t.Error("a change of peers replaces the Pod, which it need not")
	}
	// The same spec gives the same hash (no map order, no time).
	if hash(apiCity()) != h || specHash(apiCity()) != specHash(base) {
		t.Error("the template is not deterministic")
	}
}

func TestSupervisorAPIKeyIsAReferenceTheOperatorDoesNotRead(t *testing.T) {
	ref := keyRef("write-keys", "pub")
	ref.Optional = ptr.To(true) // would let the Pod start without the key, then gc refuses to start
	c := apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) { a.AllowMutations, a.VerifyKeySecretRef = true, ref })
	e := envMap(stsOf(c).Spec.Template.Spec.Containers[0].Env)[envWritePubKey]
	if e.Value != "" || e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil {
		t.Fatalf("GC_CITY_WRITE_PUBKEY = %+v: it must be a secretKeyRef, never a value", e)
	}
	got := e.ValueFrom.SecretKeyRef
	if got.Name != "write-keys" || got.Key != "pub" || got.Optional != nil {
		t.Errorf("secretKeyRef = %+v: name and key, and not optional", got)
	}
	// Read-only: the key is not asked of the cluster for nothing.
	c = apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) { a.VerifyKeySecretRef = ref })
	if _, ok := envMap(stsOf(c).Spec.Template.Spec.Containers[0].Env)[envWritePubKey]; ok {
		t.Error("the key is passed to a read-only API")
	}
}

// --- the Service ------------------------------------------------------------------

func TestCityAPIService(t *testing.T) {
	svc := CityAPIService(apiCity())
	if svc.Name != "example-city-api" || svc.Namespace != "example" {
		t.Fatalf("service = %s/%s", svc.Namespace, svc.Name)
	}
	if svc.Spec.ClusterIP == corev1.ClusterIPNone || svc.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("the API's Service is the one with an address: %+v", svc.Spec)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8372 || svc.Spec.Ports[0].TargetPort.String() != "api" {
		t.Errorf("ports = %+v", svc.Spec.Ports)
	}
	if !reflect.DeepEqual(svc.Spec.Selector, CitySelector("example-city")) {
		t.Errorf("selector = %v", svc.Spec.Selector)
	}
	// The Service's name is the one allowed_hosts holds first.
	if SupervisorAPIHosts(apiCity())[0] != svc.Name {
		t.Error("allowed_hosts does not start with the Service's name")
	}
}

// --- the NetworkPolicy -----------------------------------------------------------

func TestSupervisorIngressRulesWithTheAPI(t *testing.T) {
	c := apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) {
		a.Peers = []gascityv1alpha1.SupervisorAPIPeer{
			apiPeer("dashboard"),
			{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "ops"}}},
			{
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "viewer"}},
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "ops"}},
			},
		}
	})
	rules := supervisorIngressRules(c, "gascity-system")
	if len(rules) != 3 {
		t.Fatalf("rules = %+v", rules)
	}
	port := func(r networkingv1.NetworkPolicyIngressRule) []int {
		var out []int
		for _, p := range r.Ports {
			out = append(out, p.Port.IntValue())
		}
		return out
	}
	// The namespace reaches the agent's port and nothing else.
	if len(rules[0].From) != 1 || rules[0].From[0].PodSelector == nil || len(rules[0].From[0].PodSelector.MatchLabels) != 0 ||
		!reflect.DeepEqual(port(rules[0]), []int{8080}) {
		t.Errorf("namespace rule = %+v: every Pod of the namespace, on 8080 only", rules[0])
	}
	// The operator's namespace too, as before.
	if !reflect.DeepEqual(port(rules[1]), []int{8080}) || rules[1].From[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "gascity-system" {
		t.Errorf("operator rule = %+v", rules[1])
	}
	// Only the peers reach the API's port, as the selectors they were given.
	api := rules[2]
	if !reflect.DeepEqual(port(api), []int{8372}) || *api.Ports[0].Protocol != corev1.ProtocolTCP || len(api.From) != 3 {
		t.Fatalf("API rule = %+v", api)
	}
	if !reflect.DeepEqual(api.From[0].PodSelector.MatchLabels, map[string]string{"app": "dashboard"}) || api.From[0].NamespaceSelector != nil {
		t.Errorf("peer 0 = %+v: a pod selector alone selects in the City's namespace", api.From[0])
	}
	if api.From[1].PodSelector != nil || api.From[1].NamespaceSelector.MatchLabels["team"] != "ops" {
		t.Errorf("peer 1 = %+v", api.From[1])
	}
	if api.From[2].PodSelector == nil || api.From[2].NamespaceSelector == nil {
		t.Errorf("peer 2 = %+v: both selectors", api.From[2])
	}
	// No rule other than the API's lets anything reach 8372: the first two name 8080.
	for _, r := range rules[:2] {
		if len(r.Ports) == 0 {
			t.Errorf("a rule without ports admits every port, the API's included: %+v", r)
		}
	}
	// The policy copies the selectors: a change of the City's spec does not move it by aliasing.
	api.From[0].PodSelector.MatchLabels["app"] = "x"
	if c.Spec.Supervisor.API.Peers[0].PodSelector.MatchLabels["app"] != "dashboard" {
		t.Error("the policy shares its selector with the spec")
	}
}

func TestSupervisorIngressRulesWithoutPeersAdmitNoOneToTheAPI(t *testing.T) {
	c := apiCity(func(a *gascityv1alpha1.SupervisorAPISpec) { a.Peers = nil })
	for _, op := range []string{"gascity-system", "", "example"} {
		for _, r := range supervisorIngressRules(c, op) {
			if len(r.Ports) == 0 {
				t.Fatalf("operator namespace %q: a rule has no port, so it admits the API's: %+v", op, r)
			}
			for _, p := range r.Ports {
				if p.Port.IntValue() == 8372 {
					t.Fatalf("operator namespace %q: nothing is listed, yet port 8372 is admitted: %+v", op, r)
				}
			}
		}
	}
	// The same through the whole policy: its only Pod selector is the supervisor's.
	nps := CityNetworkPolicies(c, "gascity-system", "")
	if len(nps) != 2 || nps[0].Name != "example-city-supervisor" {
		t.Fatalf("policies = %+v", nps)
	}
	// The sessions' policy is untouched by the field.
	if got, want := nps[1].Spec.Ingress, CityNetworkPolicies(gitCity("example", "example-city"), "gascity-system", "")[1].Spec.Ingress; !reflect.DeepEqual(got, want) {
		t.Errorf("the sessions' policy changed with the field: %+v", got)
	}
}

// --- the refusals -----------------------------------------------------------------

func TestValidateSupervisorAPI(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*gascityv1alpha1.City)
		want   string // "" is valid
	}{
		{"absent", func(c *gascityv1alpha1.City) { c.Spec.Supervisor.API = nil }, ""},
		{"read-only, one peer", func(*gascityv1alpha1.City) {}, ""},
		{"read-only, no peer", func(c *gascityv1alpha1.City) { c.Spec.Supervisor.API.Peers = nil }, ""},
		{"writes with a key", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.API.AllowMutations, c.Spec.Supervisor.API.VerifyKeySecretRef = true, keyRef("k", "pub")
		}, ""},
		{"writes acknowledged", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.API.AllowMutations, c.Spec.Supervisor.API.AllowUnverified = true, true
		}, ""},
		{"writes with neither", func(c *gascityv1alpha1.City) { c.Spec.Supervisor.API.AllowMutations = true }, "allowMutations is true with neither verifyKeySecretRef nor allowUnverified"},
		{"both a key and the acknowledgement", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.API.AllowMutations, c.Spec.Supervisor.API.AllowUnverified, c.Spec.Supervisor.API.VerifyKeySecretRef = true, true, keyRef("k", "pub")
		}, "both verifyKeySecretRef and allowUnverified"},
		{"a key without a name", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.API.AllowMutations, c.Spec.Supervisor.API.VerifyKeySecretRef = true, keyRef("", "pub")
		}, "needs a name and a key"},
		{"a key without a key", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.API.AllowMutations, c.Spec.Supervisor.API.VerifyKeySecretRef = true, keyRef("k", "")
		}, "needs a name and a key"},
		{"the key's variable set by hand", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.Env = []corev1.EnvVar{{Name: "GC_CITY_WRITE_PUBKEY", Value: "x"}}
		}, "GC_CITY_WRITE_PUBKEY"},
		{"the acknowledgement's variable set by hand", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.Env = []corev1.EnvVar{{Name: "GC_CITY_WRITE_ALLOW_UNVERIFIED", Value: "1"}}
		}, "GC_CITY_WRITE_ALLOW_UNVERIFIED"},
		{"a peer that selects nothing", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.API.Peers = []gascityv1alpha1.SupervisorAPIPeer{{}}
		}, "peers[0] sets neither"},
		{"a selector that is not one", func(c *gascityv1alpha1.City) {
			c.Spec.Supervisor.API.Peers = []gascityv1alpha1.SupervisorAPIPeer{apiPeer("ok"), {PodSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Between", Values: []string{"a"}}},
			}}}
		}, "peers[1].podSelector"},
	}
	for _, tc := range cases {
		c := apiCity()
		tc.mutate(c)
		err := validateSupervisorAPI(c)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: error %v, want one that holds %q", tc.name, err, tc.want)
		}
		// ValidateCitySpec, which the reconciler runs, says the same.
		if got := ValidateCitySpec(c); (got == nil) != (err == nil) {
			t.Errorf("%s: ValidateCitySpec = %v, validateSupervisorAPI = %v", tc.name, got, err)
		}
	}
	// The variables are free for a City that does not set the field: nothing changes for it.
	c := gitCity("example", "example-city")
	c.Spec.Supervisor.Env = []corev1.EnvVar{{Name: "GC_CITY_WRITE_ALLOW_UNVERIFIED", Value: "1"}}
	if err := ValidateCitySpec(c); err != nil {
		t.Errorf("a City without the field was refused: %v", err)
	}
}

// --- with a cluster -----------------------------------------------------------------

func getCM(ns, name string) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	return cm, k8s.Get(context.Background(), key(ns, name), cm)
}

func TestCityWithoutTheAPICreatesNothingForIt(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")
	e.reconcile(t, ns, "example-city")
	if _, err := getCM(ns, "example-city-supervisor"); !apierrors.IsNotFound(err) {
		t.Errorf("a ConfigMap for a City without the field: %v", err)
	}
	if err := k8s.Get(context.Background(), key(ns, "example-city-api"), &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Errorf("a Service for a City without the field: %v", err)
	}
	gc := containerOf(getSTS(t, ns, "example-city"))
	if len(gc.Ports) != 1 {
		t.Errorf("ports = %+v", gc.Ports)
	}
}

func TestCityWithTheAPI(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	ctx := context.Background()
	c := gitCity(ns, "example-city")
	c.Spec.Supervisor.API = &gascityv1alpha1.SupervisorAPISpec{Peers: []gascityv1alpha1.SupervisorAPIPeer{apiPeer("dashboard")}}
	city := createCity(t, c)
	e.reconcile(t, ns, "example-city")

	cm, err := getCM(ns, "example-city-supervisor")
	if err != nil {
		t.Fatalf("no ConfigMap: %v", err)
	}
	if !metav1.IsControlledBy(cm, city) {
		t.Error("the ConfigMap is not owned by the City: it would outlive it")
	}
	want := SupervisorConfigTOML(getCity(t, ns, "example-city"))
	if cm.Data["supervisor.toml"] != want || !strings.Contains(want, "example-city-api."+ns+".svc") {
		t.Errorf("supervisor.toml = %q", cm.Data["supervisor.toml"])
	}

	svc := &corev1.Service{}
	if err := k8s.Get(ctx, key(ns, "example-city-api"), svc); err != nil {
		t.Fatalf("no Service: %v", err)
	}
	if !metav1.IsControlledBy(svc, city) || svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone ||
		len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8372 || svc.Spec.Ports[0].TargetPort.String() != "api" ||
		!reflect.DeepEqual(svc.Spec.Selector, CitySelector("example-city")) {
		t.Errorf("service = %+v", svc.Spec)
	}
	// The agent's Service is not the API's.
	agent := &corev1.Service{}
	if err := k8s.Get(ctx, key(ns, "example-city"), agent); err != nil || agent.Spec.ClusterIP != corev1.ClusterIPNone || len(agent.Spec.Ports) != 1 {
		t.Errorf("the agent's Service changed: %v %+v", err, agent.Spec)
	}

	sts := getSTS(t, ns, "example-city")
	gc := containerOf(sts)
	var mounted bool
	for _, m := range gc.VolumeMounts {
		mounted = mounted || (m.MountPath == "/gc/home/.gc/supervisor.toml" && m.ReadOnly && m.SubPath == "supervisor.toml")
	}
	if !mounted || len(gc.Ports) != 2 || sts.Spec.Template.Annotations[AnnotationSupervisorConfigHash] == "" {
		t.Errorf("the stored StatefulSet lost the API's parts: mounted %v, ports %+v, annotations %v", mounted, gc.Ports, sts.Spec.Template.Annotations)
	}

	np := &networkingv1.NetworkPolicy{}
	if err := k8s.Get(ctx, key(ns, "example-city-supervisor"), np); err != nil {
		t.Fatal(err)
	}
	var onAPI, onAnyPort int
	for _, r := range np.Spec.Ingress {
		if len(r.Ports) == 0 {
			onAnyPort++
		}
		for _, p := range r.Ports {
			if p.Port.IntValue() == 8372 {
				onAPI++
				if len(r.From) != 1 || r.From[0].PodSelector.MatchLabels["app"] != "dashboard" {
					t.Errorf("the API's rule admits %+v", r.From)
				}
			}
		}
	}
	if onAPI != 1 || onAnyPort != 0 {
		t.Errorf("stored policy: %d rules on 8372 (want 1), %d on every port (want 0): %+v", onAPI, onAnyPort, np.Spec.Ingress)
	}
}

// Changing what gc reads once replaces the Pod; changing the peers does not.
func TestSupervisorAPIChangesReplaceThePodOnlyWhenTheyMust(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	ctx := context.Background()
	c := gitCity(ns, "example-city")
	c.Spec.Supervisor.API = &gascityv1alpha1.SupervisorAPISpec{Peers: []gascityv1alpha1.SupervisorAPIPeer{apiPeer("dashboard")}}
	createCity(t, c)
	e.reconcile(t, ns, "example-city")
	before := getSTS(t, ns, "example-city")
	hashBefore := before.Annotations[AnnotationSpecHash]

	update := func(f func(*gascityv1alpha1.SupervisorAPISpec)) {
		t.Helper()
		got := getCity(t, ns, "example-city")
		f(got.Spec.Supervisor.API)
		if err := k8s.Update(ctx, got); err != nil {
			t.Fatal(err)
		}
		e.reconcile(t, ns, "example-city")
	}

	// A second peer: the policy changes, the template does not.
	update(func(a *gascityv1alpha1.SupervisorAPISpec) { a.Peers = append(a.Peers, apiPeer("viewer")) })
	after := getSTS(t, ns, "example-city")
	if after.Annotations[AnnotationSpecHash] != hashBefore || after.ResourceVersion != before.ResourceVersion {
		t.Errorf("a change of peers wrote the StatefulSet (and so replaced the Pod)")
	}
	np := &networkingv1.NetworkPolicy{}
	if err := k8s.Get(ctx, key(ns, "example-city-supervisor"), np); err != nil {
		t.Fatal(err)
	}
	last := np.Spec.Ingress[len(np.Spec.Ingress)-1]
	if len(last.From) != 2 {
		t.Errorf("the policy did not follow the peers: %+v", last)
	}

	// Writes, acknowledged: the file changes, so the template does.
	update(func(a *gascityv1alpha1.SupervisorAPISpec) { a.AllowMutations, a.AllowUnverified = true, true })
	after = getSTS(t, ns, "example-city")
	if after.Annotations[AnnotationSpecHash] == hashBefore {
		t.Fatal("a change of allowMutations left the StatefulSet's template as it was: the Pod keeps the old settings")
	}
	if after.Spec.Template.Annotations[AnnotationSupervisorConfigHash] == before.Spec.Template.Annotations[AnnotationSupervisorConfigHash] {
		t.Error("the hash of the file did not move")
	}
	cm, _ := getCM(ns, "example-city-supervisor")
	if !strings.Contains(cm.Data["supervisor.toml"], "allow_mutations = true") || !strings.Contains(cm.Data["supervisor.toml"], "write_auth_allow_unverified = true") {
		t.Errorf("supervisor.toml = %s", cm.Data["supervisor.toml"])
	}
	// The file and the template move in the same pass: the Pod never starts with a file it was not made for.
	if tmplHash := after.Annotations[AnnotationSpecHash]; tmplHash == "" {
		t.Error("no spec hash")
	}

	// A pass that changes nothing writes nothing.
	rv := getSTS(t, ns, "example-city").ResourceVersion
	cmRV := cm.ResourceVersion
	e.reconcile(t, ns, "example-city")
	if getSTS(t, ns, "example-city").ResourceVersion != rv {
		t.Error("a repeated pass wrote the StatefulSet")
	}
	if cm2, _ := getCM(ns, "example-city-supervisor"); cm2.ResourceVersion != cmRV {
		t.Error("a repeated pass wrote the ConfigMap")
	}
}

// A writable API without what makes it safe to start is refused by condition,
// and nothing is replaced: the Pod keeps running, no restart loop.
func TestSupervisorAPIWritesWithoutKeyOrAcknowledgementAreRefused(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	ctx := context.Background()

	// First refused from the start: nothing is created.
	c := gitCity(ns, "example-city")
	c.Spec.Supervisor.API = &gascityv1alpha1.SupervisorAPISpec{AllowMutations: true}
	createCity(t, c)
	e.reconcile(t, ns, "example-city")
	got := getCity(t, ns, "example-city")
	ready := cond(got, ConditionReady)
	if got.Status.Phase != "Failed" || ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != ReasonInvalidSpec ||
		!strings.Contains(ready.Message, "allowMutations") || !strings.Contains(ready.Message, "verifyKeySecretRef") || !strings.Contains(ready.Message, "allowUnverified") {
		t.Fatalf("status = %+v", got.Status)
	}
	for _, o := range []struct {
		obj  client.Object
		name string
	}{{&appsv1.StatefulSet{}, "example-city"}, {&corev1.Service{}, "example-city-api"}, {&corev1.ConfigMap{}, "example-city-supervisor"}} {
		if err := k8s.Get(ctx, key(ns, o.name), o.obj); !apierrors.IsNotFound(err) {
			t.Errorf("%s was created for a refused City: %v", o.name, err)
		}
	}

	// Then fixed: it starts.
	got.Spec.Supervisor.API.AllowUnverified = true
	if err := k8s.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if cond(getCity(t, ns, "example-city"), ConditionReady).Reason == ReasonInvalidSpec {
		t.Fatal("still refused once acknowledged")
	}
	good := getSTS(t, ns, "example-city")

	// Then broken again: refused, and the running configuration is left as it is.
	got = getCity(t, ns, "example-city")
	got.Spec.Supervisor.API.AllowUnverified = false
	if err := k8s.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		e.reconcile(t, ns, "example-city")
	}
	got = getCity(t, ns, "example-city")
	if ready := cond(got, ConditionReady); got.Status.Phase != "Failed" || ready.Reason != ReasonInvalidSpec {
		t.Fatalf("status = %+v", got.Status)
	}
	now := getSTS(t, ns, "example-city")
	if now.ResourceVersion != good.ResourceVersion || now.Annotations[AnnotationSpecHash] != good.Annotations[AnnotationSpecHash] {
		t.Error("a refused spec rewrote the StatefulSet: the Pod would restart for a configuration that was not applied")
	}
	cm, _ := getCM(ns, "example-city-supervisor")
	if !strings.Contains(cm.Data["supervisor.toml"], "write_auth_allow_unverified = true") {
		t.Errorf("the ConfigMap was rewritten by a refused spec: %s", cm.Data["supervisor.toml"])
	}
}

// Removing the field takes back what the City made, and only that.
func TestSupervisorAPIRemoved(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	ctx := context.Background()
	c := gitCity(ns, "example-city")
	c.Spec.Supervisor.API = &gascityv1alpha1.SupervisorAPISpec{Peers: []gascityv1alpha1.SupervisorAPIPeer{apiPeer("dashboard")}}
	createCity(t, c)
	e.reconcile(t, ns, "example-city")
	if _, err := getCM(ns, "example-city-supervisor"); err != nil {
		t.Fatal(err)
	}

	got := getCity(t, ns, "example-city")
	got.Spec.Supervisor.API = nil
	if err := k8s.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if _, err := getCM(ns, "example-city-supervisor"); !apierrors.IsNotFound(err) {
		t.Errorf("the ConfigMap stayed: %v", err)
	}
	if err := k8s.Get(ctx, key(ns, "example-city-api"), &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Errorf("the Service stayed: %v", err)
	}
	sts := getSTS(t, ns, "example-city")
	gc := containerOf(sts)
	if len(gc.Ports) != 1 || sts.Spec.Template.Annotations[AnnotationSupervisorConfigHash] != "" {
		t.Errorf("the Pod template still has the API: ports %+v, annotations %v", gc.Ports, sts.Spec.Template.Annotations)
	}
	for _, m := range gc.VolumeMounts {
		if m.MountPath == SupervisorConfigPath {
			t.Errorf("supervisor.toml is still mounted: %+v", m)
		}
	}
	np := &networkingv1.NetworkPolicy{}
	if err := k8s.Get(ctx, key(ns, "example-city-supervisor"), np); err != nil {
		t.Fatal(err)
	}
	if len(np.Spec.Ingress[0].Ports) != 0 {
		t.Errorf("the policy did not go back to the namespace on every port: %+v", np.Spec.Ingress)
	}

	// A ConfigMap and a Service of those names that someone else made are left alone.
	ns2 := newNamespace(t)
	withDolt(t, ns2)
	mine := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "example-city-supervisor", Namespace: ns2}, Data: map[string]string{"x": "y"}}
	mineSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "example-city-api", Namespace: ns2},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	}
	for _, o := range []client.Object{mine, mineSvc} {
		if err := k8s.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	createCity(t, gitCity(ns2, "example-city"))
	e.reconcile(t, ns2, "example-city")
	if cm, err := getCM(ns2, "example-city-supervisor"); err != nil || cm.Data["x"] != "y" {
		t.Errorf("a ConfigMap the City did not make was removed or changed: %v", err)
	}
	if err := k8s.Get(ctx, key(ns2, "example-city-api"), &corev1.Service{}); err != nil {
		t.Errorf("a Service the City did not make was removed: %v", err)
	}
}

// What the API server says about the field.
func TestCRDSupervisorAPI(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	c := gitCity(ns, "no-selector")
	c.Spec.Supervisor.API = &gascityv1alpha1.SupervisorAPISpec{Peers: []gascityv1alpha1.SupervisorAPIPeer{{}}}
	if err := k8s.Create(ctx, c); err == nil || !strings.Contains(err.Error(), "a peer sets podSelector, namespaceSelector or both") {
		t.Errorf("a peer without a selector: %v", err)
	}

	c = gitCity(ns, "too-many")
	api := &gascityv1alpha1.SupervisorAPISpec{}
	for i := 0; i < 17; i++ {
		api.Peers = append(api.Peers, apiPeer("p"))
	}
	c.Spec.Supervisor.API = api
	if err := k8s.Create(ctx, c); err == nil || !strings.Contains(err.Error(), "peers") {
		t.Errorf("17 peers: %v", err)
	}

	// An empty selector is allowed (it means every Pod: the guide says so), and
	// the field's defaults leave everything off.
	c = gitCity(ns, "defaults")
	c.Spec.Supervisor.API = &gascityv1alpha1.SupervisorAPISpec{Peers: []gascityv1alpha1.SupervisorAPIPeer{{PodSelector: &metav1.LabelSelector{}}}}
	if err := k8s.Create(ctx, c); err != nil {
		t.Fatalf("a valid field was refused: %v", err)
	}
	got := getCity(t, ns, "defaults").Spec.Supervisor.API
	if got == nil || got.AllowMutations || got.AllowUnverified || got.VerifyKeySecretRef != nil || len(got.Peers) != 1 {
		t.Errorf("stored field = %+v", got)
	}
	// Absent stays absent: the CRD does not default it into existence.
	createCity(t, gitCity(ns, "absent"))
	if getCity(t, ns, "absent").Spec.Supervisor.API != nil {
		t.Error("the CRD set a default for spec.supervisor.api")
	}
}
