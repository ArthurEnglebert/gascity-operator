package controller

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// doltInitScript starts a throwaway server, creates root@% so that other
// Pods can log in, then stops. It is the script of the reference manifest of
// Gas City (contrib/k8s/dolt-statefulset.yaml): stage 1 uses the same root
// account, without a password.
const doltInitScript = `# Start a temporary dolt server, create root@% for remote access, then stop.
dolt sql-server --host=127.0.0.1 --port=3307 --data-dir=/var/lib/dolt &
pid=$!
for i in $(seq 1 30); do
  dolt --host=127.0.0.1 --port=3307 --user=root --no-tls sql -q "SELECT 1" 2>/dev/null && break
  sleep 1
done
DOLT_CLI_PASSWORD="" dolt --host=127.0.0.1 --port=3307 --user=root --no-tls sql -q \
  "CREATE USER IF NOT EXISTS 'root'@'%' IDENTIFIED BY ''; GRANT ALL PRIVILEGES ON *.* TO 'root'@'%'"
kill $pid 2>/dev/null; wait $pid 2>/dev/null || true
`

func doltImage(spec gascityv1alpha1.DoltClusterSpec) string {
	image := spec.Image
	if image == "" {
		image = gascityv1alpha1.DefaultDoltImage
	}
	version := spec.Version
	if version == "" {
		version = gascityv1alpha1.DefaultDoltVersion
	}
	return image + ":" + version
}

func containerSecurity() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		ReadOnlyRootFilesystem:   ptr.To(true),
	}
}

// DoltStatefulSet builds the StatefulSet of a DoltCluster, as the reference
// manifest of Gas City has it. Only its pod template follows later changes
// of the DoltCluster; see applyStatefulSet.
func DoltStatefulSet(dc *gascityv1alpha1.DoltCluster) *appsv1.StatefulSet {
	name := DoltStatefulSetName(dc.Name)
	maxConn := dc.Spec.MaxConnections
	if maxConn == 0 {
		maxConn = gascityv1alpha1.DefaultDoltMaxConnections
	}
	size := resource.MustParse(gascityv1alpha1.DefaultStorageSize)
	if dc.Spec.Storage.Size != nil {
		size = *dc.Spec.Storage.Size
	}
	image := doltImage(dc.Spec)
	tmpMount := corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"}
	dataMount := corev1.VolumeMount{Name: "dolt-data", MountPath: "/var/lib/dolt"}
	home := corev1.EnvVar{Name: "HOME", Value: "/tmp"}

	resources := dc.Spec.Resources
	if len(resources.Requests) == 0 && len(resources.Limits) == 0 {
		resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("1Gi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")},
		}
	}

	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: DoltLabels(dc.Name)},
		Spec: corev1.PodSpec{
			NodeSelector: dc.Spec.NodeSelector,
			Tolerations:  dc.Spec.Tolerations,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:        ptr.To(true),
				RunAsUser:           ptr.To(int64(10001)),
				RunAsGroup:          ptr.To(int64(10001)),
				FSGroup:             ptr.To(int64(10001)),
				FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
				SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			InitContainers: []corev1.Container{{
				Name:            "init-user",
				Image:           image,
				Env:             []corev1.EnvVar{home},
				SecurityContext: containerSecurity(),
				Command:         []string{"sh", "-c", doltInitScript},
				VolumeMounts:    []corev1.VolumeMount{dataMount, tmpMount},
			}},
			Containers: []corev1.Container{{
				Name:            "dolt",
				Image:           image,
				Env:             []corev1.EnvVar{home},
				SecurityContext: containerSecurity(),
				Command: []string{
					"dolt", "sql-server", "--host=0.0.0.0", fmt.Sprintf("--port=%d", DoltPort),
					"--data-dir=/var/lib/dolt", fmt.Sprintf("--max-connections=%d", maxConn),
				},
				Ports:        []corev1.ContainerPort{{Name: DoltPortName, ContainerPort: DoltPort, Protocol: corev1.ProtocolTCP}},
				VolumeMounts: []corev1.VolumeMount{dataMount, tmpMount},
				LivenessProbe: &corev1.Probe{
					ProbeHandler:        corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString(DoltPortName)}},
					InitialDelaySeconds: 10, PeriodSeconds: 15, FailureThreshold: 3,
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler:        corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString(DoltPortName)}},
					InitialDelaySeconds: 5, PeriodSeconds: 5, FailureThreshold: 3,
				},
				Resources: resources,
			}},
			Volumes: []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		},
	}

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: dc.Namespace, Labels: DoltLabels(dc.Name)},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: name,
			Replicas:    ptr.To(int32(1)),
			Selector:    &metav1.LabelSelector{MatchLabels: DoltSelector(dc.Name)},
			Template:    template,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: "dolt-data"},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					StorageClassName: dc.Spec.Storage.StorageClassName,
					Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
				},
			}},
		},
	}
}

// DoltService is the Service in front of the Dolt Pod.
func DoltService(dc *gascityv1alpha1.DoltCluster) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: DoltStatefulSetName(dc.Name), Namespace: dc.Namespace, Labels: DoltLabels(dc.Name)},
		Spec: corev1.ServiceSpec{
			Selector: DoltSelector(dc.Name),
			Ports: []corev1.ServicePort{{
				Name: DoltPortName, Port: DoltPort, TargetPort: intstr.FromString(DoltPortName), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
}

// DoltNetworkPolicy lets only the Pods of the DoltCluster's own namespace, and
// the operator's namespace (for its TCP probe), reach Dolt's port. Without a
// NetworkPolicy controller in the cluster it has no effect.
func DoltNetworkPolicy(dc *gascityv1alpha1.DoltCluster, operatorNamespace string) *networkingv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP
	port := intstr.FromInt32(DoltPort)
	peers := []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}
	if operatorNamespace != "" && operatorNamespace != dc.Namespace {
		peers = append(peers, networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": operatorNamespace}},
		})
	}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: DoltStatefulSetName(dc.Name), Namespace: dc.Namespace, Labels: DoltLabels(dc.Name)},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: DoltSelector(dc.Name)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From:  peers,
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
			}},
		},
	}
}
