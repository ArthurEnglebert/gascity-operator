package controller

import (
	"encoding/json"
	"fmt"
	"net"
	"path"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// What the operator tells gc about the Pods of sessions, by environment
// variables of the supervisor. The operator does not create these Pods, it
// only says what Kubernetes should do for them: which volume they mount, as
// whom they run, and who owns them.
//
// The variables are gc's, not the operator's. GC_K8S_VOLUME_MOUNTS and
// GC_K8S_OWNER_REFERENCE are not in every gc (docs/install.md says which);
// a gc that does not know a variable ignores it, and its Pods are then made as
// they were before.
const (
	envVolumeMounts   = "GC_K8S_VOLUME_MOUNTS"
	envOwnerReference = "GC_K8S_OWNER_REFERENCE"
	envRunAsUser      = "GC_K8S_RUN_AS_USER"
	envRunAsGroup     = "GC_K8S_RUN_AS_GROUP"
	envFSGroup        = "GC_K8S_FS_GROUP"
	// envFSGroupChangePolicy is not in any upstream gc yet; see docs/install.md.
	envFSGroupChangePolicy = "GC_K8S_FS_GROUP_CHANGE_POLICY"
	envNodeSelector        = "GC_K8S_NODE_SELECTOR"
	envTolerations         = "GC_K8S_TOLERATIONS"
)

// citiesDir is the directory of the city volume that holds the city
// directories (see the layout in city_resources.go).
const citiesDir = "cities"

// CityDirInVolume is the sub-directory of the city volume that holds the city
// directory: the sub_path of the sessions' mount and of cityMountPath.
func CityDirInVolume(c *gascityv1alpha1.City) string {
	return citiesDir + "/" + EffectiveCityName(c)
}

// CityClaimName is the volume claim the StatefulSet makes for the city's Pod
// (its template is named "data", its only Pod has the ordinal 0).
func CityClaimName(c *gascityv1alpha1.City) string {
	return "data-" + CityName(c.Name) + "-0"
}

// sessionsInPods tells whether gc will create Pods for sessions: always with
// K8s, with Hybrid only when remoteMatch names the sessions that go there.
func sessionsInPods(c *gascityv1alpha1.City) bool {
	s := c.Spec.Sessions
	return s.Provider == gascityv1alpha1.SessionProviderK8s || s.RemoteMatch != ""
}

// mountsCityVolume tells whether the sessions' Pods get the city volume.
func mountsCityVolume(c *gascityv1alpha1.City) bool {
	m := c.Spec.Sessions.K8s.MountCityVolume
	return m == nil || *m // true unless it is set to false: the CRD's default
}

// gcVolumeMount is one entry of GC_K8S_VOLUME_MOUNTS, with the names gc reads.
type gcVolumeMount struct {
	Claim     string `json:"claim"`
	MountPath string `json:"mount_path"`
	SubPath   string `json:"sub_path,omitempty"`
	ReadOnly  bool   `json:"read_only"`
}

// sessionVolumeMounts lists what the sessions' Pods mount: the city volume
// first (on /workspace, at the city's sub-directory), then spec's own claims.
func sessionVolumeMounts(c *gascityv1alpha1.City) []gcVolumeMount {
	var out []gcVolumeMount
	if mountsCityVolume(c) {
		out = append(out, gcVolumeMount{
			Claim:     CityClaimName(c),
			MountPath: gascityv1alpha1.CityVolumeMountPath,
			SubPath:   CityDirInVolume(c),
		})
	}
	for _, m := range c.Spec.Sessions.K8s.VolumeMounts {
		out = append(out, gcVolumeMount{Claim: m.ClaimName, MountPath: m.MountPath, SubPath: m.SubPath, ReadOnly: m.ReadOnly})
	}
	return out
}

// sessionIdentityEnv gives the sessions' Pods the user, group and fsGroup of
// the supervisor's Pod, as far as its security context sets them: a volume
// that both mount is then writable on both sides. With an fsGroup it also
// gives the fsGroup change policy of the supervisor's Pod (OnRootMismatch
// unless its context says otherwise), so that the kubelet does not walk the
// city volume again for every session.
func sessionIdentityEnv(c *gascityv1alpha1.City) []corev1.EnvVar {
	sc := supervisorPodSecurity(c)
	var env []corev1.EnvVar
	for _, v := range []struct {
		name string
		val  *int64
	}{
		{envRunAsUser, sc.RunAsUser},
		{envRunAsGroup, sc.RunAsGroup},
		{envFSGroup, sc.FSGroup},
	} {
		if v.val != nil {
			env = append(env, corev1.EnvVar{Name: v.name, Value: strconv.FormatInt(*v.val, 10)})
		}
	}
	if sc.FSGroup != nil && sc.FSGroupChangePolicy != nil {
		env = append(env, corev1.EnvVar{Name: envFSGroupChangePolicy, Value: string(*sc.FSGroupChangePolicy)})
	}
	return env
}

// gcOwnerReference is GC_K8S_OWNER_REFERENCE: the fields of an owner reference
// that gc reads.
type gcOwnerReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
}

// sessionOwnerEnv makes the City the owner of the sessions' Pods: Kubernetes'
// garbage collector removes them when the City is deleted. The owner is the
// City, not the supervisor's Pod (which comes and goes, and whose sessions
// must outlive it). It is left out when the City has no uid yet (an object
// that was never stored).
func sessionOwnerEnv(c *gascityv1alpha1.City) []corev1.EnvVar {
	if c.UID == "" {
		return nil
	}
	b, _ := json.Marshal(gcOwnerReference{
		APIVersion: gascityv1alpha1.GroupVersion.String(), Kind: "City", Name: c.Name, UID: string(c.UID),
	})
	return []corev1.EnvVar{{Name: envOwnerReference, Value: string(b)}}
}

// sessionSchedulingEnv places the sessions' Pods: spec.sessions.k8s's node
// selector and tolerations, or the supervisor's when they are empty.
func sessionSchedulingEnv(c *gascityv1alpha1.City) []corev1.EnvVar {
	sel := c.Spec.Sessions.K8s.NodeSelector
	if len(sel) == 0 {
		sel = c.Spec.Supervisor.NodeSelector
	}
	tol := c.Spec.Sessions.K8s.Tolerations
	if len(tol) == 0 {
		tol = c.Spec.Supervisor.Tolerations
	}
	var env []corev1.EnvVar
	if len(sel) > 0 {
		b, _ := json.Marshal(sel)
		env = append(env, corev1.EnvVar{Name: envNodeSelector, Value: string(b)})
	}
	if len(tol) > 0 {
		b, _ := json.Marshal(tol)
		env = append(env, corev1.EnvVar{Name: envTolerations, Value: string(b)})
	}
	return env
}

// sessionPodsEnv is what only matters when gc creates Pods for sessions.
func sessionPodsEnv(c *gascityv1alpha1.City) []corev1.EnvVar {
	if !sessionsInPods(c) {
		return nil
	}
	var env []corev1.EnvVar
	if mounts := sessionVolumeMounts(c); len(mounts) > 0 {
		b, _ := json.Marshal(mounts)
		env = append(env, corev1.EnvVar{Name: envVolumeMounts, Value: string(b)})
		env = append(env, sessionIdentityEnv(c)...)
	}
	env = append(env, sessionSchedulingEnv(c)...)
	return append(env, sessionOwnerEnv(c)...)
}

// operatorPaths are the paths of the supervisor's container that the operator
// uses. cityMountPath may not be one of them, hold one or lie inside one.
var operatorPaths = []string{VolumeMountPath, RuntimeDir, AgentDir, GitSecretDir}

// validateCityMountPath says why p cannot be a second mount of the city in the
// supervisor's container, or returns nil.
func validateCityMountPath(p string) error {
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p {
		return fmt.Errorf("spec.supervisor.cityMountPath %q must be an absolute, clean path", p)
	}
	if p == "/" {
		return fmt.Errorf("spec.supervisor.cityMountPath cannot be the root")
	}
	for _, o := range operatorPaths {
		if p == o || strings.HasPrefix(p, o+"/") || strings.HasPrefix(o, p+"/") {
			return fmt.Errorf("spec.supervisor.cityMountPath %q overlaps %s, which the operator uses", p, o)
		}
	}
	return nil
}

// ValidateCitySpec returns why the spec cannot be applied, or nil: what the
// CRD's schema cannot say. The City is then Failed, with reason InvalidSpec,
// and nothing is created or changed.
func ValidateCitySpec(c *gascityv1alpha1.City) error {
	if err := validateSupervisorAPI(c); err != nil {
		return err
	}
	if p := c.Spec.Supervisor.CityMountPath; p != "" {
		if err := validateCityMountPath(p); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, m := range sessionVolumeMounts(c) {
		if !strings.HasPrefix(m.MountPath, "/") || path.Clean(m.MountPath) != m.MountPath || m.MountPath == "/" {
			return fmt.Errorf("spec.sessions.k8s.volumeMounts: mountPath %q must be an absolute, clean path other than the root", m.MountPath)
		}
		if seen[m.MountPath] {
			return fmt.Errorf("spec.sessions.k8s.volumeMounts: %s is mounted twice (the city volume is mounted there while mountCityVolume is true)", m.MountPath)
		}
		seen[m.MountPath] = true
		if m.ReadOnly && m.MountPath == gascityv1alpha1.CityVolumeMountPath {
			return fmt.Errorf("spec.sessions.k8s.volumeMounts: gc refuses a read-only volume on %s: it prepares the Pod by writing there", m.MountPath)
		}
		if m.SubPath != "" && (strings.HasPrefix(m.SubPath, "/") || path.Clean(m.SubPath) != m.SubPath || m.SubPath == ".." || strings.HasPrefix(m.SubPath, "../")) {
			return fmt.Errorf("spec.sessions.k8s.volumeMounts: subPath %q must be a relative, clean path inside the volume", m.SubPath)
		}
	}
	// gc builds a pod that copies the city unless the city is in place there
	// (a volume exactly on /workspace, or a prebaked image), and refuses at the
	// start of its provider a mount below /workspace that the copy would cover.
	if !c.Spec.Sessions.K8s.Prebaked && !seen[gascityv1alpha1.CityVolumeMountPath] {
		for _, m := range sessionVolumeMounts(c) {
			if strings.HasPrefix(m.MountPath, gascityv1alpha1.CityVolumeMountPath+"/") {
				return fmt.Errorf("spec.sessions.k8s.volumeMounts: %s is below %s, but no volume holds the city there and the image is not prebaked: gc would copy the city over it; mount the city volume (mountCityVolume) or use a prebaked image (sessions.k8s.prebaked)", m.MountPath, gascityv1alpha1.CityVolumeMountPath)
			}
		}
	}
	for _, cidr := range c.Spec.Network.EgressAllowedCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return fmt.Errorf("spec.network.egressAllowedCIDRs: %q is not a CIDR", cidr)
		}
	}
	return nil
}
