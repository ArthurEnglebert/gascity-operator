package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

// The tests of what the operator leaves to Kubernetes: the city volume and the
// user of the sessions' Pods, their owner, the access mode of the volume, the
// NetworkPolicies, and the events.

const testUID = types.UID("0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0")

// podsCity is a City whose sessions all run as Pods.
func podsCity() *gascityv1alpha1.City {
	c := gitCity("example", "example-city")
	c.UID = testUID
	c.Spec.Sessions.Provider = gascityv1alpha1.SessionProviderK8s
	return c
}

func stsEnv(c *gascityv1alpha1.City) map[string]corev1.EnvVar {
	return envMap(containerOf(CityStatefulSet(c, DoltTarget{Host: "d.example.svc", Port: 3307}, "img")).Env)
}

func decodeMounts(t *testing.T, v string) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal([]byte(v), &out); err != nil {
		t.Fatalf("GC_K8S_VOLUME_MOUNTS is not a JSON array: %v: %s", err, v)
	}
	return out
}

// --- the city volume in the sessions' Pods ------------------------------------

func TestSessionPodsGetTheCityVolume(t *testing.T) {
	env := stsEnv(podsCity())
	got := env["GC_K8S_VOLUME_MOUNTS"].Value
	want := `[{"claim":"data-example-city-0","mount_path":"/workspace","sub_path":"cities/example-city","read_only":false}]`
	if got != want {
		t.Fatalf("GC_K8S_VOLUME_MOUNTS = %s\nwant %s", got, want)
	}

	// The sub-directory is the city's name as the supervisor knows it.
	c := podsCity()
	c.Spec.CityName = "other.name"
	if got := stsEnv(c)["GC_K8S_VOLUME_MOUNTS"].Value; !strings.Contains(got, `"sub_path":"cities/other.name"`) {
		t.Fatalf("with cityName: %s", got)
	}
	// ... and the claim is the one the StatefulSet makes for its only Pod.
	sts := CityStatefulSet(podsCity(), DoltTarget{}, "img")
	if claim := sts.Spec.VolumeClaimTemplates[0].Name + "-" + sts.Name + "-0"; claim != "data-example-city-0" {
		t.Fatalf("the claim of the Pod is %s", claim)
	}
}

func TestSessionVolumeOnlyWhenSessionsAreInPods(t *testing.T) {
	names := []string{"GC_K8S_VOLUME_MOUNTS", "GC_K8S_OWNER_REFERENCE", "GC_K8S_RUN_AS_USER", "GC_K8S_RUN_AS_GROUP", "GC_K8S_FS_GROUP"}

	// Hybrid without remoteMatch: gc creates no Pod, so nothing is said.
	c := podsCity()
	c.Spec.Sessions.Provider = gascityv1alpha1.SessionProviderHybrid
	env := stsEnv(c)
	for _, n := range names {
		if _, ok := env[n]; ok {
			t.Errorf("%s is set while no session runs in a Pod", n)
		}
	}
	// Hybrid with remoteMatch: some do.
	c.Spec.Sessions.RemoteMatch = "worker"
	env = stsEnv(c)
	for _, n := range names {
		if _, ok := env[n]; !ok {
			t.Errorf("%s is not set although sessions run in Pods", n)
		}
	}
}

// --- where the sessions' Pods run -----------------------------------------------

func TestSessionPodsFollowTheSupervisorsPlacement(t *testing.T) {
	tol := []corev1.Toleration{{Key: "gc-taint", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule}}

	// Nothing asked anywhere: gc is told nothing.
	env := stsEnv(podsCity())
	for _, n := range []string{"GC_K8S_NODE_SELECTOR", "GC_K8S_TOLERATIONS"} {
		if _, ok := env[n]; ok {
			t.Errorf("%s is set while no placement is asked", n)
		}
	}

	// The supervisor's placement is the default of the sessions'.
	c := podsCity()
	c.Spec.Supervisor.NodeSelector = map[string]string{"gc-taint": "true"}
	c.Spec.Supervisor.Tolerations = tol
	env = stsEnv(c)
	if got := env["GC_K8S_NODE_SELECTOR"].Value; got != `{"gc-taint":"true"}` {
		t.Fatalf("GC_K8S_NODE_SELECTOR = %s", got)
	}
	var gotTol []corev1.Toleration
	if err := json.Unmarshal([]byte(env["GC_K8S_TOLERATIONS"].Value), &gotTol); err != nil || !reflect.DeepEqual(gotTol, tol) {
		t.Fatalf("GC_K8S_TOLERATIONS = %s (%v)", env["GC_K8S_TOLERATIONS"].Value, err)
	}

	// The sessions' own placement wins.
	c.Spec.Sessions.K8s.NodeSelector = map[string]string{"pool": "agents"}
	c.Spec.Sessions.K8s.Tolerations = []corev1.Toleration{{Key: "agents", Operator: corev1.TolerationOpExists}}
	env = stsEnv(c)
	if got := env["GC_K8S_NODE_SELECTOR"].Value; got != `{"pool":"agents"}` {
		t.Fatalf("GC_K8S_NODE_SELECTOR = %s", got)
	}
	if got := env["GC_K8S_TOLERATIONS"].Value; got != `[{"key":"agents","operator":"Exists"}]` {
		t.Fatalf("GC_K8S_TOLERATIONS = %s", got)
	}

	// No session in a Pod: nothing is said.
	c.Spec.Sessions.Provider = gascityv1alpha1.SessionProviderHybrid
	env = stsEnv(c)
	for _, n := range []string{"GC_K8S_NODE_SELECTOR", "GC_K8S_TOLERATIONS"} {
		if _, ok := env[n]; ok {
			t.Errorf("%s is set while no session runs in a Pod", n)
		}
	}
}

func TestMountCityVolumeCanBeTurnedOff(t *testing.T) {
	c := podsCity()
	c.Spec.Sessions.K8s.MountCityVolume = ptr.To(false)
	env := stsEnv(c)
	for _, n := range []string{"GC_K8S_VOLUME_MOUNTS", "GC_K8S_RUN_AS_USER", "GC_K8S_RUN_AS_GROUP", "GC_K8S_FS_GROUP"} {
		if _, ok := env[n]; ok {
			t.Errorf("%s is set although the Pods mount nothing", n)
		}
	}
	if _, ok := env["GC_K8S_OWNER_REFERENCE"]; !ok {
		t.Error("the owner does not depend on the volume")
	}
	// Explicitly true is the default.
	c.Spec.Sessions.K8s.MountCityVolume = ptr.To(true)
	if _, ok := stsEnv(c)["GC_K8S_VOLUME_MOUNTS"]; !ok {
		t.Error("mountCityVolume: true must mount the city volume")
	}
}

func TestMoreVolumeMountsFollowTheCityVolume(t *testing.T) {
	c := podsCity()
	c.Spec.Sessions.K8s.VolumeMounts = []gascityv1alpha1.SessionVolumeMount{
		{ClaimName: "cache", MountPath: "/cache", SubPath: "builds"},
		{ClaimName: "models", MountPath: "/models", ReadOnly: true},
	}
	m := decodeMounts(t, stsEnv(c)["GC_K8S_VOLUME_MOUNTS"].Value)
	if len(m) != 3 || m[0]["mount_path"] != "/workspace" ||
		m[1]["claim"] != "cache" || m[1]["mount_path"] != "/cache" || m[1]["sub_path"] != "builds" || m[1]["read_only"] != false ||
		m[2]["claim"] != "models" || m[2]["read_only"] != true {
		t.Fatalf("mounts = %v", m)
	}
	if _, ok := m[2]["sub_path"]; ok {
		t.Errorf("an empty sub_path must be left out: %v", m[2])
	}
	// Without the city volume, only the extra ones, and the identity still follows.
	c.Spec.Sessions.K8s.MountCityVolume = ptr.To(false)
	env := stsEnv(c)
	m = decodeMounts(t, env["GC_K8S_VOLUME_MOUNTS"].Value)
	if len(m) != 2 || m[0]["claim"] != "cache" {
		t.Fatalf("mounts without the city volume = %v", m)
	}
	if env["GC_K8S_FS_GROUP"].Value != "10001" {
		t.Errorf("the fsGroup must follow the supervisor's for an extra volume too: %v", env["GC_K8S_FS_GROUP"])
	}
}

// --- the user of the sessions' Pods -------------------------------------------

func TestFSGroupChangePolicy(t *testing.T) {
	const name = "GC_K8S_FS_GROUP_CHANGE_POLICY"
	policy := func(c *gascityv1alpha1.City) *corev1.PodFSGroupChangePolicy {
		return CityStatefulSet(c, DoltTarget{Host: "d.example.svc", Port: 3307}, "img").Spec.Template.Spec.SecurityContext.FSGroupChangePolicy
	}

	// The default context: the Pod and the sessions both get OnRootMismatch.
	c := podsCity()
	if p := policy(c); p == nil || *p != corev1.FSGroupChangeOnRootMismatch {
		t.Fatalf("default context: policy = %v", p)
	}
	if v := stsEnv(c)[name].Value; v != "OnRootMismatch" {
		t.Fatalf("%s = %q", name, v)
	}

	// A context of the user's that sets an fsGroup gets it too, and the City is not touched.
	c.Spec.Supervisor.PodSecurityContext = &corev1.PodSecurityContext{FSGroup: ptr.To(int64(3000))}
	if p := policy(c); p == nil || *p != corev1.FSGroupChangeOnRootMismatch {
		t.Fatalf("custom context: policy = %v", p)
	}
	if v := stsEnv(c)[name].Value; v != "OnRootMismatch" {
		t.Fatalf("%s = %q", name, v)
	}
	if c.Spec.Supervisor.PodSecurityContext.FSGroupChangePolicy != nil {
		t.Fatal("the City's own security context was modified")
	}

	// A policy the user chose is kept, and the sessions follow it.
	c.Spec.Supervisor.PodSecurityContext.FSGroupChangePolicy = ptr.To(corev1.FSGroupChangeAlways)
	if p := policy(c); *p != corev1.FSGroupChangeAlways {
		t.Fatalf("explicit policy: %v", *p)
	}
	if v := stsEnv(c)[name].Value; v != "Always" {
		t.Fatalf("%s = %q", name, v)
	}

	// Without an fsGroup there is nothing to change: no policy, no variable.
	c.Spec.Supervisor.PodSecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To(int64(1000))}
	if p := policy(c); p != nil {
		t.Fatalf("no fsGroup: policy = %v", *p)
	}
	if _, ok := stsEnv(c)[name]; ok {
		t.Errorf("%s is passed while there is no fsGroup", name)
	}

	// The variable is for the sessions' Pods: not passed when they mount no volume.
	c = podsCity()
	c.Spec.Sessions.K8s.MountCityVolume = ptr.To(false)
	c.Spec.Sessions.K8s.VolumeMounts = nil
	if _, ok := stsEnv(c)[name]; ok {
		t.Errorf("%s is passed while the sessions mount no volume", name)
	}
}

func TestSessionIdentityFollowsTheSupervisor(t *testing.T) {
	env := stsEnv(podsCity())
	if env["GC_K8S_RUN_AS_USER"].Value != "10001" || env["GC_K8S_RUN_AS_GROUP"].Value != "10001" || env["GC_K8S_FS_GROUP"].Value != "10001" {
		t.Fatalf("default identity: %v %v %v", env["GC_K8S_RUN_AS_USER"], env["GC_K8S_RUN_AS_GROUP"], env["GC_K8S_FS_GROUP"])
	}

	c := podsCity()
	c.Spec.Supervisor.PodSecurityContext = &corev1.PodSecurityContext{
		RunAsUser: ptr.To(int64(1000)), RunAsGroup: ptr.To(int64(2000)), FSGroup: ptr.To(int64(3000)),
	}
	env = stsEnv(c)
	if env["GC_K8S_RUN_AS_USER"].Value != "1000" || env["GC_K8S_RUN_AS_GROUP"].Value != "2000" || env["GC_K8S_FS_GROUP"].Value != "3000" {
		t.Fatalf("custom identity: %v %v %v", env["GC_K8S_RUN_AS_USER"], env["GC_K8S_RUN_AS_GROUP"], env["GC_K8S_FS_GROUP"])
	}

	// A context that sets only some of them passes only those.
	c.Spec.Supervisor.PodSecurityContext = &corev1.PodSecurityContext{FSGroup: ptr.To(int64(3000))}
	env = stsEnv(c)
	if env["GC_K8S_FS_GROUP"].Value != "3000" {
		t.Fatalf("fsGroup = %v", env["GC_K8S_FS_GROUP"])
	}
	for _, n := range []string{"GC_K8S_RUN_AS_USER", "GC_K8S_RUN_AS_GROUP"} {
		if _, ok := env[n]; ok {
			t.Errorf("%s is set while the supervisor's context does not set it", n)
		}
	}
}

// --- the owner of the sessions' Pods ------------------------------------------

func TestSessionPodsAreOwnedByTheCity(t *testing.T) {
	v := stsEnv(podsCity())["GC_K8S_OWNER_REFERENCE"].Value
	var got map[string]any
	if err := json.Unmarshal([]byte(v), &got); err != nil {
		t.Fatalf("not JSON: %v: %s", err, v)
	}
	want := map[string]any{"apiVersion": "gascity.com/v1alpha1", "kind": "City", "name": "example-city", "uid": string(testUID)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("owner reference = %v\nwant %v", got, want)
	}

	// A City that was never stored has no uid, and a reference without one
	// would be refused by gc: none is passed.
	c := podsCity()
	c.UID = ""
	if _, ok := stsEnv(c)["GC_K8S_OWNER_REFERENCE"]; ok {
		t.Fatal("an owner reference without a uid was passed")
	}
}

// --- access mode of the volume ------------------------------------------------

func TestVolumeAccessModes(t *testing.T) {
	claim := func(c *gascityv1alpha1.City) []corev1.PersistentVolumeAccessMode {
		return CityStatefulSet(c, DoltTarget{}, "img").Spec.VolumeClaimTemplates[0].Spec.AccessModes
	}
	c := podsCity()
	if got := claim(c); !reflect.DeepEqual(got, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}) {
		t.Fatalf("default access modes = %v", got)
	}
	c.Spec.Supervisor.Storage.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
	if got := claim(c); !reflect.DeepEqual(got, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}) {
		t.Fatalf("access modes = %v", got)
	}
}

// --- the city directory in the supervisor's container -------------------------

func TestCityMountPath(t *testing.T) {
	c := podsCity()
	sts := CityStatefulSet(c, DoltTarget{}, "img")
	for _, m := range containerOf(sts).VolumeMounts {
		if m.SubPath != "" {
			t.Fatalf("a sub-path mount without cityMountPath: %+v", m)
		}
	}
	if got := sts.Spec.Template.Spec.InitContainers[0].Command; !reflect.DeepEqual(got, []string{"/city-agent", "install", "--mkdir=/gc/home/.gc", "/opt/gascity/city-agent"}) {
		t.Fatalf("the init container makes more than gc's directory without cityMountPath: %v", got)
	}

	c.Spec.Supervisor.CityMountPath = "/workspace"
	sts = CityStatefulSet(c, DoltTarget{}, "img")
	var found []corev1.VolumeMount
	for _, m := range containerOf(sts).VolumeMounts {
		if m.MountPath == "/workspace" {
			found = append(found, m)
		}
		if m.MountPath == "/gc" && m.SubPath != "" {
			t.Fatalf("the whole volume must stay on /gc: %+v", m)
		}
	}
	if len(found) != 1 || found[0].Name != "data" || found[0].SubPath != "cities/example-city" || found[0].ReadOnly {
		t.Fatalf("mounts on /workspace = %+v", found)
	}
	// The sub-directory is made by the init container, as the Pod's user.
	init := sts.Spec.Template.Spec.InitContainers[0]
	if !reflect.DeepEqual(init.Command, []string{"/city-agent", "install", "--mkdir=/gc/home/.gc", "--mkdir=/gc/cities/example-city", "/opt/gascity/city-agent"}) {
		t.Fatalf("init command = %v", init.Command)
	}
	hasData := false
	for _, m := range init.VolumeMounts {
		hasData = hasData || (m.Name == "data" && m.MountPath == "/gc" && m.SubPath == "" && !m.ReadOnly)
	}
	if !hasData {
		t.Fatalf("the init container does not mount the volume: %+v", init.VolumeMounts)
	}
	// The same sub-directory as the sessions' Pods get.
	if !strings.Contains(stsEnv(c)["GC_K8S_VOLUME_MOUNTS"].Value, `"sub_path":"cities/example-city"`) {
		t.Fatal("the sessions and the supervisor do not see the same directory")
	}
}

// --- the pack cache is not on the city volume ----------------------------------

func TestPackCacheIsLocal(t *testing.T) {
	for _, withMount := range []bool{false, true} {
		c := podsCity()
		if withMount {
			c.Spec.Supervisor.CityMountPath = "/workspace"
		}
		sts := CityStatefulSet(c, DoltTarget{}, "img")
		pod := sts.Spec.Template.Spec

		// An emptyDir, on the node's disk, and not a claim of the volume.
		var vol *corev1.Volume
		for i := range pod.Volumes {
			if pod.Volumes[i].Name == "pack-cache" {
				vol = &pod.Volumes[i]
			}
		}
		if vol == nil || vol.EmptyDir == nil || vol.PersistentVolumeClaim != nil {
			t.Fatalf("cityMountPath=%v: pack-cache is not an emptyDir: %+v", withMount, vol)
		}
		if vol.EmptyDir.Medium != "" {
			t.Fatalf("pack-cache must be on the node's disk, not in memory: %+v", vol.EmptyDir)
		}

		// Mounted over gc's cache directory in the supervisor's container only.
		var onCache []corev1.VolumeMount
		for _, m := range containerOf(sts).VolumeMounts {
			if m.MountPath == "/gc/home/.gc/cache" {
				onCache = append(onCache, m)
			}
		}
		if len(onCache) != 1 || onCache[0].Name != "pack-cache" || onCache[0].SubPath != "" || onCache[0].ReadOnly {
			t.Fatalf("cityMountPath=%v: mounts on the cache directory = %+v", withMount, onCache)
		}
		if CacheDir != HomeDir+"/.gc/cache" {
			t.Fatalf("CacheDir = %s, want <HOME>/.gc/cache", CacheDir)
		}
		for _, m := range pod.InitContainers[0].VolumeMounts {
			if m.Name == "pack-cache" {
				t.Fatalf("the init container must not mount the cache: %+v", m)
			}
		}

		// The data volume is mounted before the cache, which lies under it.
		order := map[string]int{}
		for i, m := range containerOf(sts).VolumeMounts {
			order[m.Name+"@"+m.MountPath] = i
		}
		if order["data@/gc"] >= order["pack-cache@/gc/home/.gc/cache"] {
			t.Fatalf("the cache is listed before the volume it lies in: %v", order)
		}

		// gc's directory exists, as the Pod's user, before the cache is mounted
		// under it (the kubelet would make it as root): the init container makes
		// it, on the volume, in every case.
		init := pod.InitContainers[0]
		if len(init.Command) < 3 || init.Command[2] != "--mkdir=/gc/home/.gc" {
			t.Fatalf("cityMountPath=%v: the init container does not make gc's directory first: %v", withMount, init.Command)
		}
		hasData := false
		for _, m := range init.VolumeMounts {
			hasData = hasData || (m.Name == "data" && m.MountPath == "/gc" && m.SubPath == "" && !m.ReadOnly)
		}
		if !hasData {
			t.Fatalf("the init container does not mount the city volume: %+v", init.VolumeMounts)
		}

		// Nothing else of the pod was dropped.
		for _, want := range []string{"run", "agent"} {
			found := false
			for _, v := range pod.Volumes {
				found = found || v.Name == want
			}
			if !found {
				t.Fatalf("volume %q is gone", want)
			}
		}
	}
}

func TestValidateCitySpec(t *testing.T) {
	ok := func(mod func(c *gascityv1alpha1.City)) {
		t.Helper()
		c := podsCity()
		mod(c)
		if err := ValidateCitySpec(c); err != nil {
			t.Errorf("refused: %v", err)
		}
	}
	bad := func(want string, mod func(c *gascityv1alpha1.City)) {
		t.Helper()
		c := podsCity()
		mod(c)
		err := ValidateCitySpec(c)
		if err == nil {
			t.Errorf("accepted (wanted a refusal mentioning %q)", want)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	mount := func(p string) func(c *gascityv1alpha1.City) {
		return func(c *gascityv1alpha1.City) { c.Spec.Supervisor.CityMountPath = p }
	}
	vm := func(m ...gascityv1alpha1.SessionVolumeMount) func(c *gascityv1alpha1.City) {
		return func(c *gascityv1alpha1.City) { c.Spec.Sessions.K8s.VolumeMounts = m }
	}
	noCity := func(c *gascityv1alpha1.City) { c.Spec.Sessions.K8s.MountCityVolume = ptr.To(false) }

	ok(func(*gascityv1alpha1.City) {})
	for _, p := range []string{"/workspace", "/data/city", "/secrets/other", "/gcx", "/opt/other"} {
		ok(mount(p))
	}
	for _, p := range []string{"/gc", "/gc/cities", "/run/gc", "/run/gc/sock", "/run", "/opt/gascity", "/opt/gascity/bin", "/opt", "/secrets/git", "/secrets"} {
		bad("overlaps", mount(p))
	}
	bad("root", mount("/"))
	for _, p := range []string{"workspace", "/a/../b", "/a/", "/a//b", "/./a"} {
		bad("absolute, clean", mount(p))
	}

	ok(vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "c", MountPath: "/cache", SubPath: "a/b"}))
	bad("mounted twice", vm(
		gascityv1alpha1.SessionVolumeMount{ClaimName: "a", MountPath: "/cache"},
		gascityv1alpha1.SessionVolumeMount{ClaimName: "b", MountPath: "/cache"}))
	bad("mounted twice", vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "a", MountPath: "/workspace"})) // the city volume is there
	ok(func(c *gascityv1alpha1.City) {
		noCity(c)
		vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "mine", MountPath: "/workspace"})(c)
	})
	bad("read-only", func(c *gascityv1alpha1.City) {
		noCity(c)
		vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "mine", MountPath: "/workspace", ReadOnly: true})(c)
	})
	ok(vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "c", MountPath: "/cache", ReadOnly: true}))
	for _, p := range []string{"cache", "/", "/a/../b", "/a/"} {
		bad("mountPath", vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "c", MountPath: p}))
	}
	for _, sp := range []string{"/abs", "../up", "..", "a/../b"} {
		bad("subPath", vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "c", MountPath: "/cache", SubPath: sp}))
	}

	// Below /workspace, gc copies the city over the mount unless the city is in
	// place there: with the city volume, or a prebaked image, it is fine.
	under := gascityv1alpha1.SessionVolumeMount{ClaimName: "cache", MountPath: "/workspace/cache"}
	ok(vm(under)) // mountCityVolume is true: the city volume is on /workspace
	bad("below /workspace", func(c *gascityv1alpha1.City) { noCity(c); vm(under)(c) })
	ok(func(c *gascityv1alpha1.City) { noCity(c); c.Spec.Sessions.K8s.Prebaked = true; vm(under)(c) })
	ok(func(c *gascityv1alpha1.City) {
		noCity(c)
		vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "mine", MountPath: "/workspace"}, under)(c)
	})
	ok(func(c *gascityv1alpha1.City) {
		noCity(c)
		vm(gascityv1alpha1.SessionVolumeMount{ClaimName: "c", MountPath: "/workspaces"})(c)
	})

	cidr := func(v ...string) func(c *gascityv1alpha1.City) {
		return func(c *gascityv1alpha1.City) { c.Spec.Network.EgressAllowedCIDRs = v }
	}
	ok(cidr("10.0.0.0/8", "192.0.2.7/32", "2001:db8::/32"))
	bad("not a CIDR", cidr("10.0.0.1"))
	bad("not a CIDR", cidr("10.0.0.0/8", "anywhere"))
}

// --- NetworkPolicies -----------------------------------------------------------

func TestCityNetworkPolicies(t *testing.T) {
	c := podsCity()
	nps := CityNetworkPolicies(c, "gascity-system", "10.43.0.1")
	if len(nps) != 2 || nps[0].Name != "example-city-supervisor" || nps[1].Name != "example-city-sessions" {
		t.Fatalf("policies = %+v", nps)
	}
	sup, ses := nps[0], nps[1]
	if !reflect.DeepEqual(sup.Spec.PodSelector.MatchLabels, CitySelector("example-city")) {
		t.Errorf("the supervisor policy selects %v", sup.Spec.PodSelector.MatchLabels)
	}
	if !reflect.DeepEqual(ses.Spec.PodSelector.MatchLabels, map[string]string{"app": "gc-agent"}) {
		t.Errorf("the sessions policy selects %v (gc labels its Pods app=gc-agent)", ses.Spec.PodSelector.MatchLabels)
	}
	for _, np := range nps {
		if !reflect.DeepEqual(np.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) || len(np.Spec.Egress) != 0 {
			t.Errorf("%s: types %v, egress %v: the egress must stay free by default", np.Name, np.Spec.PolicyTypes, np.Spec.Egress)
		}
		if np.Namespace != "example" {
			t.Errorf("%s is in namespace %q", np.Name, np.Namespace)
		}
		first := np.Spec.Ingress[0]
		if len(first.From) != 1 || first.From[0].PodSelector == nil || len(first.From[0].PodSelector.MatchLabels) != 0 || first.From[0].NamespaceSelector != nil || len(first.Ports) != 0 {
			t.Errorf("%s: the first rule must admit every Pod of the namespace, on every port: %+v", np.Name, first)
		}
	}
	// The operator reads the agent on its port; only the supervisor has one.
	if len(sup.Spec.Ingress) != 2 {
		t.Fatalf("supervisor ingress = %+v", sup.Spec.Ingress)
	}
	op := sup.Spec.Ingress[1]
	if len(op.From) != 1 || op.From[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "gascity-system" ||
		len(op.Ports) != 1 || op.Ports[0].Port.IntValue() != 8080 || *op.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Errorf("operator rule = %+v", op)
	}
	if len(ses.Spec.Ingress) != 1 {
		t.Errorf("sessions ingress = %+v", ses.Spec.Ingress)
	}
	// An operator in the city's own namespace, or unknown, needs no rule.
	for _, opns := range []string{"", "example"} {
		if got := CityNetworkPolicies(c, opns, "")[0].Spec.Ingress; len(got) != 1 {
			t.Errorf("operator namespace %q: ingress = %+v", opns, got)
		}
	}
	// Turned off.
	c.Spec.Network.NetworkPolicy = ptr.To(false)
	if got := CityNetworkPolicies(c, "gascity-system", ""); got != nil {
		t.Fatalf("networkPolicy: false still gives %+v", got)
	}
}

func TestCityNetworkPoliciesLimitEgress(t *testing.T) {
	c := podsCity()
	c.Spec.Network.EgressAllowedCIDRs = []string{"192.0.2.0/24", "2001:db8::/32"}
	for _, np := range CityNetworkPolicies(c, "gascity-system", "10.43.0.1") {
		if !reflect.DeepEqual(np.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}) {
			t.Fatalf("%s: types = %v", np.Name, np.Spec.PolicyTypes)
		}
		if len(np.Spec.Egress) != 3 {
			t.Fatalf("%s: egress = %+v", np.Name, np.Spec.Egress)
		}
		dns, own, ranges := np.Spec.Egress[0], np.Spec.Egress[1], np.Spec.Egress[2]
		if len(dns.To) != 0 || len(dns.Ports) != 2 || dns.Ports[0].Port.IntValue() != 53 || dns.Ports[1].Port.IntValue() != 53 ||
			*dns.Ports[0].Protocol != corev1.ProtocolUDP || *dns.Ports[1].Protocol != corev1.ProtocolTCP {
			t.Errorf("%s: DNS rule = %+v", np.Name, dns)
		}
		if len(own.To) != 1 || own.To[0].PodSelector == nil || len(own.To[0].PodSelector.MatchLabels) != 0 || len(own.Ports) != 0 {
			t.Errorf("%s: namespace rule = %+v", np.Name, own)
		}
		var cidrs []string
		for _, p := range ranges.To {
			cidrs = append(cidrs, p.IPBlock.CIDR)
		}
		if !reflect.DeepEqual(cidrs, []string{"192.0.2.0/24", "2001:db8::/32", "10.43.0.1/32"}) {
			t.Errorf("%s: allowed ranges = %v", np.Name, cidrs)
		}
	}
	// An IPv6 API Service is a /128, and a host that is not an address adds nothing.
	nps := CityNetworkPolicies(c, "", "fd00::1")
	last := nps[0].Spec.Egress[2].To
	if last[len(last)-1].IPBlock.CIDR != "fd00::1/128" {
		t.Errorf("IPv6 API address = %+v", last)
	}
	nps = CityNetworkPolicies(c, "", "kubernetes.default.svc")
	if got := len(nps[0].Spec.Egress[2].To); got != 2 {
		t.Errorf("a host name must add no range: %d ranges", got)
	}
}

func TestCityNetworkPolicyLifecycle(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	ctx := context.Background()
	city := createCity(t, gitCity(ns, "example-city"))
	e.reconcile(t, ns, "example-city")

	get := func(name string) (*networkingv1.NetworkPolicy, error) {
		np := &networkingv1.NetworkPolicy{}
		return np, k8s.Get(ctx, key(ns, name), np)
	}
	for _, name := range []string{"example-city-supervisor", "example-city-sessions"} {
		np, err := get(name)
		if err != nil {
			t.Fatalf("NetworkPolicy %s: %v (a NetworkPolicy is made by default)", name, err)
		}
		if !metav1.IsControlledBy(np, city) {
			t.Errorf("%s is not owned by the City: it would outlive it", name)
		}
	}

	// Limiting the egress rewrites both.
	c := getCity(t, ns, "example-city")
	c.Spec.Network.EgressAllowedCIDRs = []string{"192.0.2.0/24"}
	if err := k8s.Update(ctx, c); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	for _, name := range []string{"example-city-supervisor", "example-city-sessions"} {
		np, _ := get(name)
		if len(np.Spec.Egress) != 3 || len(np.Spec.PolicyTypes) != 2 {
			t.Errorf("%s after egressAllowedCIDRs: %+v", name, np.Spec)
		}
	}

	// Turning it off removes what the City made.
	c = getCity(t, ns, "example-city")
	c.Spec.Network.NetworkPolicy = ptr.To(false)
	if err := k8s.Update(ctx, c); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	for _, name := range []string{"example-city-supervisor", "example-city-sessions"} {
		if _, err := get(name); !apierrors.IsNotFound(err) {
			t.Errorf("%s was not removed by networkPolicy: false (%v)", name, err)
		}
	}
	// Back on, they come back.
	c = getCity(t, ns, "example-city")
	c.Spec.Network.NetworkPolicy = ptr.To(true)
	if err := k8s.Update(ctx, c); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if _, err := get("example-city-sessions"); err != nil {
		t.Fatalf("not recreated: %v", err)
	}
}

func TestNetworkPolicyOffLeavesSomeoneElsesPolicy(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	ctx := context.Background()
	c := gitCity(ns, "example-city")
	c.Spec.Network.NetworkPolicy = ptr.To(false)
	createCity(t, c)
	mine := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "example-city-sessions", Namespace: ns},
		Spec:       networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}},
	}
	if err := k8s.Create(ctx, mine); err != nil {
		t.Fatal(err)
	}
	e.reconcile(t, ns, "example-city")
	if err := k8s.Get(ctx, key(ns, "example-city-sessions"), &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("a policy the City did not make was removed: %v", err)
	}
	if err := k8s.Get(ctx, key(ns, "example-city-supervisor"), &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatalf("networkPolicy: false made a policy: %v", err)
	}
}

// --- what the API server says about the new fields -----------------------------

func TestCRDNewFields(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()

	got := createCity(t, gitCity(ns, "example-city"))
	if !reflect.DeepEqual(got.Spec.Supervisor.Storage.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}) {
		t.Errorf("accessModes default = %v", got.Spec.Supervisor.Storage.AccessModes)
	}
	if got.Spec.Sessions.K8s.MountCityVolume == nil || !*got.Spec.Sessions.K8s.MountCityVolume {
		t.Errorf("mountCityVolume default = %v", got.Spec.Sessions.K8s.MountCityVolume)
	}
	if got.Spec.Network.NetworkPolicy == nil || !*got.Spec.Network.NetworkPolicy {
		t.Errorf("networkPolicy default = %v", got.Spec.Network.NetworkPolicy)
	}

	rwx := gitCity(ns, "rwx")
	rwx.Spec.Supervisor.Storage.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
	if err := k8s.Create(ctx, rwx); err != nil {
		t.Errorf("ReadWriteMany refused: %v", err)
	}

	refused := func(what string, mod func(c *gascityv1alpha1.City), wantErr string) {
		t.Helper()
		c := gitCity(ns, "refused")
		mod(c)
		err := k8s.Create(ctx, c)
		if err == nil {
			_ = k8s.Delete(ctx, c)
			t.Errorf("%s: accepted", what)
		} else if !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: error %q does not mention %q", what, err, wantErr)
		}
	}
	refused("ReadWriteOncePod", func(c *gascityv1alpha1.City) {
		c.Spec.Supervisor.Storage.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}
	}, "accessModes")
	refused("a repeated access mode", func(c *gascityv1alpha1.City) {
		c.Spec.Supervisor.Storage.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce, corev1.ReadWriteOnce}
	}, "accessModes")
	refused("a relative cityMountPath", func(c *gascityv1alpha1.City) { c.Spec.Supervisor.CityMountPath = "workspace" }, "cityMountPath")
	refused("a relative session mountPath", func(c *gascityv1alpha1.City) {
		c.Spec.Sessions.K8s.VolumeMounts = []gascityv1alpha1.SessionVolumeMount{{ClaimName: "c", MountPath: "cache"}}
	}, "mountPath")
	refused("a claim without a name", func(c *gascityv1alpha1.City) {
		c.Spec.Sessions.K8s.VolumeMounts = []gascityv1alpha1.SessionVolumeMount{{MountPath: "/cache"}}
	}, "claimName")
	refused("two mounts on one path", func(c *gascityv1alpha1.City) {
		c.Spec.Sessions.K8s.VolumeMounts = []gascityv1alpha1.SessionVolumeMount{{ClaimName: "a", MountPath: "/cache"}, {ClaimName: "b", MountPath: "/cache"}}
	}, "Duplicate")

	// Like the rest of the storage, the access mode cannot change.
	c := getCity(t, ns, "example-city")
	c.Spec.Supervisor.Storage.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
	if err := k8s.Update(ctx, c); err == nil || !strings.Contains(err.Error(), "storage is immutable") {
		t.Fatalf("access mode change: %v", err)
	}
	// What may change, changes.
	c = getCity(t, ns, "example-city")
	c.Spec.Supervisor.CityMountPath = "/workspace"
	c.Spec.Sessions.K8s.MountCityVolume = ptr.To(false)
	c.Spec.Network.EgressAllowedCIDRs = []string{"192.0.2.0/24"}
	if err := k8s.Update(ctx, c); err != nil {
		t.Fatalf("a change of cityMountPath, mountCityVolume and egressAllowedCIDRs was refused: %v", err)
	}
}

// --- through the reconciler ----------------------------------------------------

func TestAccessModeReachesTheClaim(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	c := gitCity(ns, "example-city")
	c.Spec.Supervisor.Storage.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
	createCity(t, c)
	e.reconcile(t, ns, "example-city")
	got := getSTS(t, ns, "example-city").Spec.VolumeClaimTemplates[0].Spec.AccessModes
	if !reflect.DeepEqual(got, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}) {
		t.Fatalf("the claim asks for %v", got)
	}

	// And a City that does not say gets ReadWriteOnce, from the CRD's default.
	ns2 := newNamespace(t)
	withDolt(t, ns2)
	createCity(t, gitCity(ns2, "example-city"))
	e.reconcile(t, ns2, "example-city")
	got = getSTS(t, ns2, "example-city").Spec.VolumeClaimTemplates[0].Spec.AccessModes
	if !reflect.DeepEqual(got, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}) {
		t.Fatalf("the default claim asks for %v", got)
	}
}

// A City whose sessions run as Pods passes the owner reference with the uid
// that the API server gave it. A Pod that carries that reference is accepted
// by the API server, which is what gc will create. The garbage collector, which
// removes such a Pod when the City is deleted, is the Kubernetes controller
// manager's: envtest has none, so that last step is in hack/e2e.sh.
func TestSessionOwnerReferenceIsTheStoredCity(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	ctx := context.Background()
	c := gitCity(ns, "example-city")
	c.Spec.Sessions.Provider = gascityv1alpha1.SessionProviderK8s
	city := createCity(t, c)
	if city.UID == "" {
		t.Fatal("the API server gave no uid")
	}
	e.reconcile(t, ns, "example-city")

	env := envMap(containerOf(getSTS(t, ns, "example-city")).Env)
	var ref struct{ APIVersion, Kind, Name, UID string }
	if err := json.Unmarshal([]byte(env["GC_K8S_OWNER_REFERENCE"].Value), &ref); err != nil {
		t.Fatal(err)
	}
	if ref.UID != string(city.UID) || ref.Name != "example-city" || ref.Kind != "City" || ref.APIVersion != "gascity.com/v1alpha1" {
		t.Fatalf("owner reference = %+v, City uid %s", ref, city.UID)
	}
	// Not the StatefulSet and not its Pod: they are replaced, the City is not.
	if ref.Kind != "City" || ref.UID == string(getSTS(t, ns, "example-city").UID) {
		t.Fatal("the owner must be the City")
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "session-pod", Namespace: ns, Labels: map[string]string{"app": "gc-agent"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: ref.APIVersion, Kind: ref.Kind, Name: ref.Name, UID: types.UID(ref.UID)}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "img"}}},
	}
	if err := k8s.Create(ctx, pod); err != nil {
		t.Fatalf("the API server refuses a Pod that carries the reference: %v", err)
	}
}

func TestMountBelowWorkspaceIsRefusedWithoutTheCity(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	c := gitCity(ns, "example-city")
	c.Spec.Sessions.Provider = gascityv1alpha1.SessionProviderK8s
	c.Spec.Sessions.K8s.MountCityVolume = ptr.To(false)
	c.Spec.Sessions.K8s.VolumeMounts = []gascityv1alpha1.SessionVolumeMount{{ClaimName: "cache", MountPath: "/workspace/cache"}}
	createCity(t, c)
	e.reconcile(t, ns, "example-city")
	got := getCity(t, ns, "example-city")
	ready := cond(got, ConditionReady)
	if got.Status.Phase != "Failed" || ready.Reason != ReasonInvalidSpec || !strings.Contains(ready.Message, "/workspace/cache") || !strings.Contains(ready.Message, "prebaked") {
		t.Fatalf("status = %+v", got.Status)
	}
	if err := k8s.Get(context.Background(), key(ns, "example-city"), &appsv1.StatefulSet{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a StatefulSet exists for a refused City: %v", err)
	}
}

func TestInvalidSpecIsRefused(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	c := gitCity(ns, "example-city")
	c.Spec.Supervisor.CityMountPath = "/gc"
	createCity(t, c)
	e.reconcile(t, ns, "example-city")
	got := getCity(t, ns, "example-city")
	ready := cond(got, ConditionReady)
	if got.Status.Phase != "Failed" || ready.Reason != ReasonInvalidSpec || !strings.Contains(ready.Message, "cityMountPath") || !strings.Contains(ready.Message, "/gc") {
		t.Fatalf("status = %+v", got.Status)
	}
	if err := k8s.Get(context.Background(), key(ns, "example-city"), &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Fatalf("something was created for a refused City: %v", err)
	}
	if err := k8s.Get(context.Background(), key(ns, "example-city-supervisor"), &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a NetworkPolicy was created for a refused City: %v", err)
	}
}

// --- events --------------------------------------------------------------------

func drain(f *events.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-f.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func TestEventsOnTheCity(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	e := newCityEnv()
	createCity(t, gitCity(ns, "example-city"))
	steady := func() {
		t.Helper()
		e.reconcile(t, ns, "example-city")
		if got := drain(e.recorder); len(got) != 0 {
			t.Fatalf("events without a change: %v", got)
		}
	}
	say := func(st agentstate.State) []string {
		t.Helper()
		e.reader.set(&st, nil)
		e.reconcile(t, ns, "example-city")
		return drain(e.recorder)
	}
	only := func(got []string, prefix string) {
		t.Helper()
		if len(got) != 1 || !strings.HasPrefix(got[0], prefix) {
			t.Fatalf("events = %q, want one starting with %q", got, prefix)
		}
	}

	// Nothing is said while the agent cannot be read, and while all is well.
	steady()
	if got := say(agentstate.State{Phase: agentstate.PhaseStarting, Seeded: true, SupervisorRunning: true}); len(got) != 0 {
		t.Fatalf("events for a healthy start: %v", got)
	}

	seed := agentstate.State{Phase: agentstate.PhaseSeeding, LastError: "seed failed: git clone exited with code 128", LastErrorSource: agentstate.ErrorSourceSeed}
	got := say(seed)
	only(got, "Warning SeedFailed ")
	if !strings.Contains(got[0], "git clone exited with code 128") {
		t.Fatalf("the event does not say why: %q", got)
	}
	// The same error at the next pass is not said again ...
	if got := say(seed); len(got) != 0 {
		t.Fatalf("the same error was repeated: %v", got)
	}
	// ... and a different one is.
	seed.LastError = "seed failed: gc init exited with code 1"
	only(say(seed), "Warning SeedFailed ")
	// The identity step is part of the seed.
	only(say(agentstate.State{LastError: "identities failed: git config exited with code 1", LastErrorSource: agentstate.ErrorSourceIdentity}), "Warning SeedFailed ")

	reg := agentstate.State{Phase: agentstate.PhaseStarting, Seeded: true, SupervisorRunning: true,
		LastError:       "register failed: gc register exited with code 1: loading city.toml: parsing config: toml: line 334: expected value",
		LastErrorSource: agentstate.ErrorSourceRegister}
	got = say(reg)
	only(got, "Warning RegisterFailed ")
	if !strings.Contains(got[0], "toml: line 334") {
		t.Fatalf("the cause is not in the event: %q", got)
	}

	only(say(agentstate.State{Phase: agentstate.PhaseStarting, Seeded: true, SupervisorRunning: true, Registered: true,
		LastError: "the city does not open: provider catalog is missing referenced providers", LastErrorSource: agentstate.ErrorSourceCity}), "Warning CityNotOpen ")

	// What goes by itself is no event: the wait for Dolt, a foreign supervisor, an
	// agent that does not say where the error comes from.
	for _, st := range []agentstate.State{
		{LastError: "waiting for the Dolt server to accept connections", LastErrorSource: agentstate.ErrorSourceStore},
		{LastError: "another gc supervisor run holds the place: stopping it", LastErrorSource: agentstate.ErrorSourceForeign},
		{LastError: "something from an older agent"},
	} {
		if got := say(st); len(got) != 0 {
			t.Fatalf("an event for %q: %v", st.LastError, got)
		}
	}

	// Restarts of gc: one event for the ones counted since the status stored.
	only(say(agentstate.State{SupervisorRunning: true, SupervisorRestarts: 1}), "Warning SupervisorRestarted ")
	if got := say(agentstate.State{SupervisorRunning: true, SupervisorRestarts: 1}); len(got) != 0 {
		t.Fatalf("a restart said twice: %v", got)
	}
	got = say(agentstate.State{SupervisorRunning: true, SupervisorRestarts: 3})
	only(got, "Warning SupervisorRestarted ")
	if !strings.Contains(got[0], "3 restarts") {
		t.Fatalf("restarts = %q", got)
	}
	// Both at once are two events.
	if got := say(agentstate.State{SupervisorRestarts: 4, LastError: "the city does not open: x", LastErrorSource: agentstate.ErrorSourceCity}); len(got) != 2 {
		t.Fatalf("events = %v", got)
	}
}

func TestEventTextIsBounded(t *testing.T) {
	f := events.NewFakeRecorder(4)
	r := &CityReconciler{Recorder: f}
	long := strings.Repeat("é", 2000)
	r.emitEvents(&gascityv1alpha1.City{}, &agentstate.State{LastError: long, LastErrorSource: agentstate.ErrorSourceSeed}, "", 0)
	got := drain(f)
	if len(got) != 1 {
		t.Fatalf("events = %q", got)
	}
	if len([]rune(got[0])) > len("Warning SeedFailed ")+maxEventNote || len(got[0]) > 1024 {
		t.Fatalf("event of %d bytes, %d characters: not bounded", len(got[0]), len([]rune(got[0])))
	}
	// No recorder, no event, no panic.
	(&CityReconciler{}).emitEvents(&gascityv1alpha1.City{}, &agentstate.State{LastError: "x", LastErrorSource: agentstate.ErrorSourceSeed}, "", 0)
}

// The events the manager writes are events.k8s.io/v1 objects, which the API
// server validates (an action and a reporting controller are required): this
// test has the real recorder write one.
func TestRealRecorderWritesAnEvent(t *testing.T) {
	ns := newNamespace(t)
	withDolt(t, ns)
	cs, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := events.NewBroadcaster(&events.EventSinkImpl{Interface: cs.EventsV1()})
	if err := b.StartRecordingToSinkWithContext(ctx); err != nil {
		t.Fatal(err)
	}
	defer b.Shutdown()

	e := newCityEnv()
	e.r.Recorder = b.NewRecorder(scheme, "gascity-operator")
	createCity(t, gitCity(ns, "example-city"))
	e.reader.set(&agentstate.State{LastError: "seed failed: git clone exited with code 128", LastErrorSource: agentstate.ErrorSourceSeed}, nil)
	e.reconcile(t, ns, "example-city")

	deadline := time.Now().Add(15 * time.Second)
	for {
		list, err := cs.EventsV1().Events(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range list.Items {
			if ev.Reason == ReasonSeedFailed {
				if ev.Regarding.Kind != "City" || ev.Regarding.Name != "example-city" || ev.Type != corev1.EventTypeWarning ||
					!strings.Contains(ev.Note, "git clone exited with code 128") {
					t.Fatalf("event = %+v", ev)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no event was written; events: %d", len(list.Items))
		}
		time.Sleep(200 * time.Millisecond)
	}
}
