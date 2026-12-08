package controller

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// Layout of the city volume, mounted whole on /gc. This is the persistent
// format that stage 2 must keep or migrate:
//
//	/gc/home                     HOME: gc's registry (HOME/.gc), git and Dolt
//	                             identities, the local mayor's conversation
//	/gc/home/.gc/cache           NOT on the volume: an emptyDir mounted over it
//	                             (see CacheDir)
//	/gc/cities/<cityName>        the city directory
//	/gc/state/city-agent/seeded  the agent's own marker
//	/gc/seed-tmp                 scratch for the clone, removed after the seed
const (
	VolumeMountPath = "/gc"
	HomeDir         = "/gc/home"
	RuntimeDir      = "/run/gc"
	AgentDir        = "/opt/gascity"
	AgentBinary     = "/opt/gascity/city-agent"
	GitSecretDir    = "/secrets/git"
	StateDir        = "/gc/state/city-agent"
	SeedTmpDir      = "/gc/seed-tmp"

	// GCDir is gc's own directory under HOME: the registry, the journal.
	GCDir = HomeDir + "/.gc"
	// CacheDir is gc's pack cache. It is an emptyDir, on the node's local disk,
	// and not the city volume: gc deletes and rewrites the bundled packs' caches
	// after every session creation, and on a network file system the scripts of
	// the orders that run from that cache keep their files open, so the
	// deletion fails and the cache stays without its marker for tens of seconds.
	// The bundled packs are rebuilt from the binary when the Pod starts.
	CacheDir = GCDir + "/cache"
	// cacheVolume is the name of the emptyDir that holds CacheDir.
	cacheVolume = "pack-cache"
)

// DoltTarget is where the city's database lives.
type DoltTarget struct {
	Host string
	Port int
}

// EffectiveCityName is the name the supervisor knows the city by.
func EffectiveCityName(c *gascityv1alpha1.City) string {
	if c.Spec.CityName != "" {
		return c.Spec.CityName
	}
	return c.Name
}

var nonDoltChars = regexp.MustCompile(`[^A-Za-z0-9_]`)

// DatabaseName is the city's database: the spec's, or the city name with every
// character a Dolt database name cannot hold replaced by '_'.
func DatabaseName(c *gascityv1alpha1.City) string {
	if c.Spec.Dolt.Database != "" {
		return c.Spec.Dolt.Database
	}
	n := nonDoltChars.ReplaceAllString(EffectiveCityName(c), "_")
	if n != "" && n[0] >= '0' && n[0] <= '9' {
		n = "city_" + n
	}
	return n
}

// reservedEnvNames are set by the operator itself.
var reservedEnvNames = map[string]bool{
	"HOME":            true,
	"GC_HOME":         true,
	"XDG_RUNTIME_DIR": true,
	"GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL": true,
	"GC_HYBRID_REMOTE_MATCH":                    true,
}

var reservedEnvPrefixes = []string{"GC_K8S_", "GC_SESSION", "GC_DOLT_"}

// ReservedEnvNames returns the names in env that the operator owns: the ones
// it sets itself, and every GC_K8S_*, GC_SESSION* and GC_DOLT_* (the last
// would override the city's own configuration, which is the source of truth
// for where its database is).
func ReservedEnvNames(env []corev1.EnvVar) []string {
	var out []string
	for _, e := range env {
		reserved := reservedEnvNames[e.Name]
		for _, p := range reservedEnvPrefixes {
			if strings.HasPrefix(e.Name, p) {
				reserved = true
			}
		}
		if reserved {
			out = append(out, e.Name)
		}
	}
	sort.Strings(out)
	return out
}

func quantityString(q resource.Quantity) string { return q.String() }

// sessionEnv translates spec.sessions into the variables of the supervisor.
// Only values that exist are set: gc has its own defaults.
func sessionEnv(c *gascityv1alpha1.City) []corev1.EnvVar {
	s := c.Spec.Sessions
	provider := "hybrid"
	if s.Provider == gascityv1alpha1.SessionProviderK8s {
		provider = "k8s"
	}
	env := []corev1.EnvVar{{Name: "GC_SESSION", Value: provider}}
	if s.RemoteMatch != "" {
		env = append(env, corev1.EnvVar{Name: "GC_HYBRID_REMOTE_MATCH", Value: s.RemoteMatch})
	}
	image := s.K8s.Image
	if image == "" {
		image = c.Spec.Supervisor.Image
	}
	env = append(env,
		corev1.EnvVar{Name: "GC_K8S_NAMESPACE", ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
		}},
		corev1.EnvVar{Name: "GC_K8S_IMAGE", Value: image},
		corev1.EnvVar{Name: "GC_K8S_SERVICE_ACCOUNT", Value: AgentServiceAccountName(c.Name)},
	)
	for _, r := range []struct {
		name string
		q    *resource.Quantity
	}{
		{"GC_K8S_CPU_REQUEST", s.K8s.Resources.Requests.Cpu()},
		{"GC_K8S_MEM_REQUEST", s.K8s.Resources.Requests.Memory()},
		{"GC_K8S_CPU_LIMIT", s.K8s.Resources.Limits.Cpu()},
		{"GC_K8S_MEM_LIMIT", s.K8s.Resources.Limits.Memory()},
	} {
		if !r.q.IsZero() {
			env = append(env, corev1.EnvVar{Name: r.name, Value: quantityString(*r.q)})
		}
	}
	if s.K8s.Prebaked {
		env = append(env, corev1.EnvVar{Name: "GC_K8S_PREBAKED", Value: "true"})
	}
	if s.K8s.PriorityClassName != "" {
		env = append(env, corev1.EnvVar{Name: "GC_K8S_PRIORITY_CLASS_NAME", Value: s.K8s.PriorityClassName})
	}
	// What Kubernetes does for the Pods: their volume, their user, their owner.
	return append(env, sessionPodsEnv(c)...)
}

// sessionPullSecrets are the image pull secrets wanted on the ServiceAccount
// of the sessions: spec.sessions.k8s.imagePullSecrets, or the supervisor's when
// that is empty. Names are deduplicated and empty ones dropped.
func sessionPullSecrets(c *gascityv1alpha1.City) []corev1.LocalObjectReference {
	src := c.Spec.Sessions.K8s.ImagePullSecrets
	if len(src) == 0 {
		src = c.Spec.Supervisor.ImagePullSecrets
	}
	var out []corev1.LocalObjectReference
	seen := map[string]bool{}
	for _, r := range src {
		if r.Name == "" || seen[r.Name] {
			continue
		}
		seen[r.Name] = true
		out = append(out, r)
	}
	return out
}

// mergePullSecrets computes the imagePullSecrets of the sessions'
// ServiceAccount from what it holds now, the names the operator added last time
// (the annotation) and what is wanted. A secret that is not in the annotation
// belongs to somebody else and stays, in its place; one the operator added and
// no longer wants goes; a wanted one that is missing is appended. It returns
// the new list and the new annotation value: only the names the operator added
// itself, so that a name which was already there by hand is never taken over.
func mergePullSecrets(current []corev1.LocalObjectReference, annotation string, want []corev1.LocalObjectReference) ([]corev1.LocalObjectReference, string) {
	ours := map[string]bool{}
	for _, n := range strings.Split(annotation, ",") {
		if n = strings.TrimSpace(n); n != "" {
			ours[n] = true
		}
	}
	wanted := map[string]bool{}
	for _, r := range want {
		wanted[r.Name] = true
	}
	var out []corev1.LocalObjectReference
	present := map[string]bool{}
	var added []string
	for _, r := range current {
		if ours[r.Name] && !wanted[r.Name] {
			continue // the operator added it, and it is no longer wanted
		}
		if present[r.Name] {
			continue
		}
		present[r.Name] = true
		out = append(out, r)
		if ours[r.Name] {
			added = append(added, r.Name) // still ours
		}
	}
	for _, r := range want {
		if !present[r.Name] {
			present[r.Name] = true
			out = append(out, r)
			added = append(added, r.Name)
		}
	}
	sort.Strings(added)
	return out, strings.Join(added, ",")
}

// agentArgs are the flags of `city-agent run`.
func agentArgs(c *gascityv1alpha1.City, dolt DoltTarget, grace int64) []string {
	name := EffectiveCityName(c)
	ident := c.Spec.Supervisor.Identity
	if ident.Name == "" {
		ident.Name = gascityv1alpha1.DefaultIdentityName
	}
	if ident.Email == "" {
		ident.Email = gascityv1alpha1.DefaultIdentityEmail
	}
	stop := grace - 10
	if stop < 1 {
		stop = 1
	}
	args := []string{
		"run",
		"--city-name=" + name,
		"--city-dir=" + VolumeMountPath + "/cities/" + name,
		"--dolt-host=" + dolt.Host,
		fmt.Sprintf("--dolt-port=%d", dolt.Port),
		"--dolt-database=" + DatabaseName(c),
		"--identity-name=" + ident.Name,
		"--identity-email=" + ident.Email,
		fmt.Sprintf("--listen=:%d", AgentPort),
		"--state-dir=" + StateDir,
		"--seed-tmp-dir=" + SeedTmpDir,
		fmt.Sprintf("--stop-timeout=%ds", stop),
	}
	if g := c.Spec.Source.Git; g != nil {
		ref := g.Ref
		if ref == "" {
			ref = gascityv1alpha1.DefaultGitRef
		}
		args = append(args, "--source=git", "--git-url="+g.URL, "--git-ref="+ref)
		if g.Path != "" {
			args = append(args, "--git-path="+g.Path)
		}
		if g.CredentialsSecretRef != nil {
			args = append(args, "--git-credentials-dir="+GitSecretDir)
		}
	} else {
		args = append(args, "--source=existing")
	}
	return args
}

// supervisorPodSecurity is the supervisor Pod's security context. When it sets
// an fsGroup, it also sets fsGroupChangePolicy: OnRootMismatch unless the
// context says otherwise: the city volume is the city's own, and a driver that
// applies the group to the files (fsGroupPolicy: File) would otherwise have
// the kubelet walk the whole volume, and add the group's write bit to every
// file, each time a Pod mounts it.
func supervisorPodSecurity(c *gascityv1alpha1.City) *corev1.PodSecurityContext {
	if sc := c.Spec.Supervisor.PodSecurityContext; sc != nil {
		sc = sc.DeepCopy()
		if sc.FSGroup != nil && sc.FSGroupChangePolicy == nil {
			sc.FSGroupChangePolicy = ptr.To(corev1.FSGroupChangeOnRootMismatch)
		}
		return sc
	}
	id := gascityv1alpha1.DefaultPodUserID
	return &corev1.PodSecurityContext{
		RunAsNonRoot:        ptr.To(true),
		RunAsUser:           ptr.To(id),
		RunAsGroup:          ptr.To(id),
		FSGroup:             ptr.To(id),
		FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
		SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// CityStatefulSet builds the StatefulSet of one city: one replica, one volume,
// and the city agent as the container's entry point. spec.supervisor.env and
// envFrom are copied as they are (references only: the operator reads no
// Secret, and its role has no right to).
func CityStatefulSet(c *gascityv1alpha1.City, dolt DoltTarget, agentImage string) *appsv1.StatefulSet {
	sup := c.Spec.Supervisor
	grace := gascityv1alpha1.DefaultGracePeriod
	if sup.TerminationGracePeriodSeconds != nil {
		grace = *sup.TerminationGracePeriodSeconds
	}
	size := resource.MustParse(gascityv1alpha1.DefaultStorageSize)
	if sup.Storage.Size != nil {
		size = *sup.Storage.Size
	}

	env := []corev1.EnvVar{
		{Name: "HOME", Value: HomeDir},
		{Name: "XDG_RUNTIME_DIR", Value: RuntimeDir},
		{Name: "GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL", Value: "1"},
	}
	env = append(env, sessionEnv(c)...)
	env = append(env, sup.Env...)

	accessModes := sup.Storage.AccessModes
	if len(accessModes) == 0 {
		accessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}

	mounts := []corev1.VolumeMount{
		{Name: "data", MountPath: VolumeMountPath},
		{Name: "run", MountPath: RuntimeDir},
		{Name: "agent", MountPath: AgentDir},
		{Name: cacheVolume, MountPath: CacheDir},
	}
	// The kubelet makes a missing directory of a nested mount point as root,
	// inside the volume that holds it: GCDir must exist, and belong to the
	// user the Pod runs as, before the cache is mounted under it, or gc could
	// not write its registry and its journal there. The init container makes
	// it first, which is why it mounts the city volume in every case.
	mkdirs := []string{GCDir}
	install := corev1.Container{
		Name:  "install",
		Image: agentImage,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			ReadOnlyRootFilesystem:   ptr.To(true),
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "agent", MountPath: AgentDir},
			{Name: "data", MountPath: VolumeMountPath},
		},
	}
	if p := sup.CityMountPath; p != "" {
		// The city directory, a second time, where the sessions' Pods see it.
		// The kubelet makes a missing sub-directory as root, which the agent
		// could not write the seed into: the init container makes it first,
		// as the user the Pod runs as.
		mounts = append(mounts, corev1.VolumeMount{Name: "data", MountPath: p, SubPath: CityDirInVolume(c)})
		mkdirs = append(mkdirs, VolumeMountPath+"/"+CityDirInVolume(c))
	}
	install.Command = []string{"/city-agent", "install"}
	for _, d := range mkdirs {
		install.Command = append(install.Command, "--mkdir="+d)
	}
	install.Command = append(install.Command, AgentBinary)
	volumes := []corev1.Volume{
		{Name: cacheVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "run", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "agent", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	if g := c.Spec.Source.Git; g != nil && g.CredentialsSecretRef != nil {
		mounts = append(mounts, corev1.VolumeMount{Name: "git-credentials", MountPath: GitSecretDir, ReadOnly: true})
		volumes = append(volumes, corev1.Volume{Name: "git-credentials", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: g.CredentialsSecretRef.Name},
		}})
	}

	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: CityLabels(c.Name)},
		Spec: corev1.PodSpec{
			ServiceAccountName:            SupervisorServiceAccountName(c.Name),
			EnableServiceLinks:            ptr.To(false),
			ImagePullSecrets:              sup.ImagePullSecrets,
			NodeSelector:                  sup.NodeSelector,
			Tolerations:                   sup.Tolerations,
			TerminationGracePeriodSeconds: ptr.To(grace),
			SecurityContext:               supervisorPodSecurity(c),
			InitContainers:                []corev1.Container{install},
			Containers: []corev1.Container{{
				Name:            "gc",
				Image:           sup.Image,
				ImagePullPolicy: sup.ImagePullPolicy,
				Command:         []string{AgentBinary},
				Args:            agentArgs(c, dolt, grace),
				Ports:           []corev1.ContainerPort{{Name: AgentPortNm, ContainerPort: AgentPort, Protocol: corev1.ProtocolTCP}},
				Env:             env,
				EnvFrom:         sup.EnvFrom,
				Resources:       sup.Resources,
				VolumeMounts:    mounts,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				// Liveness never looks at the store, and stays 200 while the
				// city is seeded. The kubelet restarts the container after 18
				// failures at 10 s, which the agent starts to give once gc has
				// been silent for 60 s: about four minutes in all.
				LivenessProbe: &corev1.Probe{
					ProbeHandler:     corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromString(AgentPortNm)}},
					PeriodSeconds:    10,
					FailureThreshold: 18,
					TimeoutSeconds:   3,
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler:     corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromString(AgentPortNm)}},
					PeriodSeconds:    5,
					FailureThreshold: 3,
					TimeoutSeconds:   3,
				},
			}},
			Volumes: volumes,
		},
	}

	// The API's port, key, supervisor.toml: nothing when spec.supervisor.api is
	// absent, so that the template of such a city is the one it always was.
	apiPodParts(c, &template.Spec.Containers[0], &template)

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: CityName(c.Name), Namespace: c.Namespace, Labels: CityLabels(c.Name)},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: c.Name,
			Replicas:    ptr.To(int32(1)),
			Selector:    &metav1.LabelSelector{MatchLabels: CitySelector(c.Name)},
			Template:    template,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "data"},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      accessModes,
					StorageClassName: sup.Storage.StorageClassName,
					Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
				},
			}},
		},
	}
}

// CityService is the headless Service of the StatefulSet. It publishes the
// address of the Pod before it is ready, which is how the operator reads the
// agent's /state while the Pod is still starting.
func CityService(c *gascityv1alpha1.City) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: c.Namespace, Labels: CityLabels(c.Name)},
		Spec: corev1.ServiceSpec{
			ClusterIP:                corev1.ClusterIPNone,
			PublishNotReadyAddresses: true,
			Selector:                 CitySelector(c.Name),
			Ports: []corev1.ServicePort{{
				Name: AgentPortNm, Port: AgentPort, TargetPort: intstr.FromString(AgentPortNm), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
}

// SupervisorRoleBinding binds the shipped ClusterRole to the supervisor's
// ServiceAccount in the city's namespace. The operator never creates a Role
// that carries pods/exec itself: RBAC would refuse it unless the operator held
// pods/exec too. It holds only the right to bind this one ClusterRole.
func SupervisorRoleBinding(c *gascityv1alpha1.City) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: SupervisorRoleBindingName(c.Name), Namespace: c.Namespace, Labels: CityLabels(c.Name)},
		Subjects: []rbacv1.Subject{{
			Kind: rbacv1.ServiceAccountKind, Name: SupervisorServiceAccountName(c.Name), Namespace: c.Namespace,
		}},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: SupervisorClusterRole},
	}
}
