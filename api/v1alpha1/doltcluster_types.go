package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Phases of a DoltCluster.
const (
	DoltPhasePending = "Pending"
	DoltPhaseReady   = "Ready"
	DoltPhaseFailed  = "Failed"
)

// Defaults of a DoltCluster, repeated here so that tests and the controller
// agree with the CRD markers below.
const (
	DefaultDoltVersion        = "2.6.0"
	DefaultDoltImage          = "dolthub/dolt"
	DefaultDoltMaxConnections = int32(500)
	DefaultStorageSize        = "20Gi"
)

// StorageSpec is the size and class of one volume.
type StorageSpec struct {
	// Size of the volume.
	// A pointer, so that an unset size is left out of the JSON and the CRD
	// default applies (a zero Quantity would be sent as "0").
	// +kubebuilder:default="20Gi"
	// +optional
	Size *resource.Quantity `json:"size,omitempty"`

	// StorageClassName of the volume claim. Empty means the cluster default.
	// +optional
	StorageClassName *string `json:"storageClassName,omitempty"`
}

// DoltClusterSpec is the desired state of a DoltCluster.
//
// Stage 1 runs one Dolt server with the root account of the reference manifest
// of Gas City (root@% without a password). Per-city accounts, partitions and
// replication are not implemented yet.
type DoltClusterSpec struct {
	// Version is the image tag of the Dolt server. Gas City needs 2.6.0 or more.
	// +kubebuilder:default="2.6.0"
	// +kubebuilder:validation:Pattern=`^[0-9]+\.[0-9]+\.[0-9]+([-+.][0-9A-Za-z.-]+)?$`
	// +optional
	Version string `json:"version,omitempty"`

	// Image is the repository of the Dolt image; the tag comes from version.
	// +kubebuilder:default="dolthub/dolt"
	// +optional
	Image string `json:"image,omitempty"`

	// Storage of the single Dolt volume. It cannot change once set: a
	// StatefulSet cannot resize its volume claim templates.
	// +kubebuilder:default={}
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storage is immutable"
	// +optional
	Storage StorageSpec `json:"storage,omitempty"`

	// Resources of the Dolt container.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// MaxConnections is passed to Dolt as --max-connections.
	// +kubebuilder:default=500
	// +kubebuilder:validation:Minimum=10
	// +optional
	MaxConnections int32 `json:"maxConnections,omitempty"`

	// NodeSelector of the Dolt Pod.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations of the Dolt Pod.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
}

// DoltClusterStatus is the observed state of a DoltCluster.
type DoltClusterStatus struct {
	// ObservedGeneration is the generation the status was computed for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is Pending, Ready or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`

	// Endpoint is host:port of the Dolt Service, reachable inside the namespace.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// ReadyReplicas is the number of ready Dolt Pods.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// Conditions: Ready.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// DoltCluster is a managed Dolt server for the cities of one namespace.
//
// The StatefulSet and the Service are named name-dolt, so the name must be a
// DNS-1035 label of at most 47 characters (name-dolt within 52, see City).
// +kubebuilder:object:root=true
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 47 && self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="the name of a DoltCluster must be a DNS label that starts with a letter, with at most 47 characters (no dot, no capital)"
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=dolt
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.endpoint`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DoltCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DoltClusterSpec   `json:"spec,omitempty"`
	Status DoltClusterStatus `json:"status,omitempty"`
}

// DoltClusterList is a list of DoltCluster.
// +kubebuilder:object:root=true
type DoltClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DoltCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DoltCluster{}, &DoltClusterList{})
}
