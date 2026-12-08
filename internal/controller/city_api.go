package controller

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// The supervisor's API, opened by spec.supervisor.api.
//
// gc reads its API settings from one file, supervisor.toml, under gc's own
// directory (HOME/.gc: GCDir), and only when it starts. bind, allow_mutations
// and allowed_hosts have no environment variable and no flag, so the operator
// writes the file: a ConfigMap it owns, mounted read-only on the path gc reads.
// gc itself never writes that file (it only reads it, and `gc supervisor
// reload` re-reads write_auth_verify_key), so a read-only mount costs nothing.
//
// The key that verifies signed writes is the exception that needs no file:
// gc reads it from GC_CITY_WRITE_PUBKEY first, so the Secret goes in as a
// secretKeyRef of the container's environment and the kubelet resolves it. The
// operator copies the reference and never reads the Secret.
const (
	// SupervisorAPIPortName is the name of the container port and the Service
	// port of the API.
	SupervisorAPIPortName = "api"

	// SupervisorConfigFile is the name of supervisor.toml, in the ConfigMap and
	// on disk.
	SupervisorConfigFile = "supervisor.toml"
	// SupervisorConfigPath is where gc reads it: HOME/.gc/supervisor.toml.
	SupervisorConfigPath = GCDir + "/" + SupervisorConfigFile

	supervisorConfigVolume = "supervisor-config"

	// AnnotationSupervisorConfigHash is on the pod template: the hash of the
	// file the Pod mounts. gc does not read the file again, so a changed file
	// has to replace the Pod, and a changed annotation does.
	AnnotationSupervisorConfigHash = "gascity.com/supervisor-config-hash"

	// The variables gc reads for writes. The operator sets them from the
	// field, so a City that sets the field may not set them itself.
	envWritePubKey = "GC_CITY_WRITE_PUBKEY"
)

// apiOwnedEnv are the names the operator sets, or that would contradict what
// it sets, when spec.supervisor.api is present.
var apiOwnedEnv = []string{envWritePubKey, "GC_CITY_WRITE_REQUIRED", "GC_CITY_WRITE_ALLOW_UNVERIFIED"}

// SupervisorAPIServiceName is the Service of the supervisor's API.
func SupervisorAPIServiceName(c string) string { return c + "-api" }

// SupervisorConfigMapName is the ConfigMap that holds supervisor.toml.
func SupervisorConfigMapName(c string) string { return c + "-supervisor" }

// apiSpec is spec.supervisor.api, or nil when the API stays on the loopback.
func apiSpec(c *gascityv1alpha1.City) *gascityv1alpha1.SupervisorAPISpec {
	return c.Spec.Supervisor.API
}

// apiWrites tells whether the API is configured to accept writes.
func apiWrites(a *gascityv1alpha1.SupervisorAPISpec) bool { return a != nil && a.AllowMutations }

// SupervisorAPIHosts are the names a client uses to reach the Service, which
// is what the Host header of its requests holds: gc answers any other Host
// with 421, even to a GET. The cluster's domain is assumed to be cluster.local
// for the last form; the three before it work whatever the domain is.
func SupervisorAPIHosts(c *gascityv1alpha1.City) []string {
	svc := SupervisorAPIServiceName(c.Name)
	return []string{
		svc,
		svc + "." + c.Namespace,
		svc + "." + c.Namespace + ".svc",
		svc + "." + c.Namespace + ".svc.cluster.local",
	}
}

// SupervisorConfigTOML is the supervisor.toml of a city that sets
// spec.supervisor.api; it is empty for one that does not.
//
// bind is 0.0.0.0, which gc's own clients in the Pod dial as 127.0.0.1, so
// the agent's calls and the `gc` commands of the Pod are unchanged. Without
// allow_mutations gc serves the API read-only on a non-loopback bind.
func SupervisorConfigTOML(c *gascityv1alpha1.City) string {
	a := apiSpec(c)
	if a == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Written by the Gas City operator from spec.supervisor.api of the City.\n")
	b.WriteString("# Change the City, not this file: it is mounted read-only and is rewritten.\n")
	b.WriteString("[supervisor]\n")
	b.WriteString("bind = \"0.0.0.0\"\n")
	fmt.Fprintf(&b, "port = %d\n", gascityv1alpha1.SupervisorAPIPort)
	quoted := make([]string, 0, 4)
	for _, h := range SupervisorAPIHosts(c) {
		quoted = append(quoted, strconv.Quote(h))
	}
	fmt.Fprintf(&b, "allowed_hosts = [%s]\n", strings.Join(quoted, ", "))
	if a.AllowMutations {
		b.WriteString("allow_mutations = true\n")
		if a.VerifyKeySecretRef != nil {
			// The key itself comes by GC_CITY_WRITE_PUBKEY (see apiEnv).
			b.WriteString("write_auth_required = true\n")
		} else if a.AllowUnverified {
			b.WriteString("write_auth_allow_unverified = true\n")
		}
	}
	return b.String()
}

// SupervisorConfigMap is the ConfigMap that carries supervisor.toml.
func SupervisorConfigMap(c *gascityv1alpha1.City) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: SupervisorConfigMapName(c.Name), Namespace: c.Namespace, Labels: CityLabels(c.Name)},
		Data:       map[string]string{SupervisorConfigFile: SupervisorConfigTOML(c)},
	}
}

// CityAPIService exposes the supervisor's API inside the namespace (and, by
// its full name, to the others). It publishes the Pod's address before the
// Pod is ready: the API answers from the moment the supervisor starts, long
// before the city is open, and a client that watches the supervisor wants to
// see the city while it is not. Which Pods may connect is the NetworkPolicy's
// business, not the Service's.
func CityAPIService(c *gascityv1alpha1.City) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: SupervisorAPIServiceName(c.Name), Namespace: c.Namespace, Labels: CityLabels(c.Name)},
		Spec: corev1.ServiceSpec{
			Type:                     corev1.ServiceTypeClusterIP,
			PublishNotReadyAddresses: true,
			Selector:                 CitySelector(c.Name),
			Ports: []corev1.ServicePort{{
				Name: SupervisorAPIPortName, Port: gascityv1alpha1.SupervisorAPIPort,
				TargetPort: intstr.FromString(SupervisorAPIPortName), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
}

// apiEnv is what the field adds to the supervisor's environment: the key that
// verifies signed writes, as a reference the kubelet resolves. Only name and
// key are copied: optional would let the Pod start without the key, and the
// supervisor then refuse to start, again and again.
func apiEnv(c *gascityv1alpha1.City) []corev1.EnvVar {
	a := apiSpec(c)
	if !apiWrites(a) || a.VerifyKeySecretRef == nil {
		return nil
	}
	ref := a.VerifyKeySecretRef
	return []corev1.EnvVar{{
		Name: envWritePubKey,
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: ref.Name},
			Key:                  ref.Key,
		}},
	}}
}

// apiPodParts adds to the supervisor's container and Pod what the field needs:
// the API port, the key's reference, supervisor.toml (read-only, on the path gc
// reads) and the hash of that file on the template. It changes nothing when the
// field is absent.
func apiPodParts(c *gascityv1alpha1.City, container *corev1.Container, tmpl *corev1.PodTemplateSpec) {
	if apiSpec(c) == nil {
		return
	}
	container.Ports = append(container.Ports, corev1.ContainerPort{
		Name: SupervisorAPIPortName, ContainerPort: gascityv1alpha1.SupervisorAPIPort, Protocol: corev1.ProtocolTCP,
	})
	container.Env = append(container.Env, apiEnv(c)...)
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
		Name: supervisorConfigVolume, MountPath: SupervisorConfigPath, SubPath: SupervisorConfigFile, ReadOnly: true,
	})
	tmpl.Spec.Volumes = append(tmpl.Spec.Volumes, corev1.Volume{
		Name: supervisorConfigVolume,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: SupervisorConfigMapName(c.Name)},
			Items:                []corev1.KeyToPath{{Key: SupervisorConfigFile, Path: SupervisorConfigFile}},
			DefaultMode:          ptr.To(int32(0o444)),
		}},
	})
	if tmpl.Annotations == nil {
		tmpl.Annotations = map[string]string{}
	}
	tmpl.Annotations[AnnotationSupervisorConfigHash] = hashOf(SupervisorConfigTOML(c))
}

// validateSupervisorAPI says why spec.supervisor.api cannot be applied, or
// returns nil. What would make gc refuse to start is refused here, so that the
// City says so in its status instead of its Pod restarting in a loop.
func validateSupervisorAPI(c *gascityv1alpha1.City) error {
	a := apiSpec(c)
	if a == nil {
		return nil
	}
	if a.AllowMutations && a.VerifyKeySecretRef == nil && !a.AllowUnverified {
		return fmt.Errorf("spec.supervisor.api.allowMutations is true with neither verifyKeySecretRef nor allowUnverified: the supervisor refuses to start a writable API on a non-loopback address without a key to verify writes or the explicit acknowledgement that they carry none")
	}
	if a.VerifyKeySecretRef != nil && a.AllowUnverified {
		return fmt.Errorf("spec.supervisor.api sets both verifyKeySecretRef and allowUnverified: the first requires a signed grant on writes, the second acknowledges that there is none; keep one")
	}
	if r := a.VerifyKeySecretRef; r != nil && (r.Name == "" || r.Key == "") {
		return fmt.Errorf("spec.supervisor.api.verifyKeySecretRef needs a name and a key")
	}
	var clash []string
	for _, e := range c.Spec.Supervisor.Env {
		for _, n := range apiOwnedEnv {
			if e.Name == n {
				clash = append(clash, e.Name)
			}
		}
	}
	if len(clash) > 0 {
		sort.Strings(clash)
		return fmt.Errorf("spec.supervisor.env sets %s, which spec.supervisor.api owns while it is present: use verifyKeySecretRef and allowUnverified", strings.Join(clash, ", "))
	}
	for i, p := range a.Peers {
		if p.PodSelector == nil && p.NamespaceSelector == nil {
			return fmt.Errorf("spec.supervisor.api.peers[%d] sets neither podSelector nor namespaceSelector", i)
		}
		for _, f := range []struct {
			name string
			sel  *metav1.LabelSelector
		}{{"podSelector", p.PodSelector}, {"namespaceSelector", p.NamespaceSelector}} {
			if f.sel == nil {
				continue
			}
			if _, err := metav1.LabelSelectorAsSelector(f.sel); err != nil {
				return fmt.Errorf("spec.supervisor.api.peers[%d].%s: %v", i, f.name, err)
			}
		}
	}
	return nil
}
