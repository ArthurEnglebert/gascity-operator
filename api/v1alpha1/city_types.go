package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Phases of a City.
const (
	CityPhasePending  = "Pending"
	CityPhaseSeeding  = "Seeding"
	CityPhaseStarting = "Starting"
	CityPhaseReady    = "Ready"
	CityPhaseDegraded = "Degraded"
	CityPhaseFailed   = "Failed"
)

// Session providers of a City.
const (
	SessionProviderHybrid = "Hybrid"
	SessionProviderK8s    = "K8s"
)

// Defaults of a City, repeated here so that tests and the controller agree
// with the CRD markers below.
const (
	DefaultGitRef        = "main"
	DefaultIdentityName  = "Gas City"
	DefaultIdentityEmail = "gascity@localhost"
	DefaultGracePeriod   = int64(60)
	DefaultPodUserID     = int64(10001)
	MaxCityNameLength    = 52
)

// CityDolt says which Dolt server and database the city uses.
type CityDolt struct {
	// ClusterRef names a DoltCluster of the same namespace. Empty means the
	// DoltCluster of the namespace (there is at most one in stage 1).
	// +optional
	ClusterRef *corev1.LocalObjectReference `json:"clusterRef,omitempty"`

	// Database is the name of the city's database. Empty means the city name
	// with '-' replaced by '_'.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	// +optional
	Database string `json:"database,omitempty"`
}

// GitSource seeds the city directory from a git repository, once.
type GitSource struct {
	// URL of the repository, https only. A URL that carries credentials is
	// refused: use credentialsSecretRef.
	// +kubebuilder:validation:Pattern=`^https://[^\s]+$`
	// +kubebuilder:validation:XValidation:rule="!self.matches('^https://[^/]*@')",message="the URL must not carry credentials; use credentialsSecretRef"
	URL string `json:"url"`

	// Ref is a branch or a tag (git clone --branch). A commit is not accepted.
	// +kubebuilder:default="main"
	// +optional
	Ref string `json:"ref,omitempty"`

	// Path is the directory of the repository that holds the city
	// (city.toml). Empty means the root.
	// +optional
	Path string `json:"path,omitempty"`

	// CredentialsSecretRef names a Secret of type kubernetes.io/basic-auth in
	// the same namespace. The kubelet mounts it read-only into the Pod; the
	// operator never reads it.
	// +optional
	CredentialsSecretRef *corev1.LocalObjectReference `json:"credentialsSecretRef,omitempty"`
}

// ExistingSource adopts a city directory that is already on the city volume.
type ExistingSource struct{}

// CitySource tells where the city directory comes from. Exactly one of git
// and existing is set. The seed is applied once and the field is immutable.
// +kubebuilder:validation:XValidation:rule="has(self.git) != has(self.existing)",message="exactly one of git and existing must be set"
type CitySource struct {
	// +optional
	Git *GitSource `json:"git,omitempty"`
	// +optional
	Existing *ExistingSource `json:"existing,omitempty"`
}

// Identity is the git and Dolt identity the city's tools commit with.
type Identity struct {
	// +kubebuilder:default="Gas City"
	// +optional
	Name string `json:"name,omitempty"`
	// +kubebuilder:default="gascity@localhost"
	// +optional
	Email string `json:"email,omitempty"`
}

// SupervisorSpec configures the Pod of the city's supervisor.
type SupervisorSpec struct {
	// Image holds gc, bd, dolt, git and tmux. It is required: the operator
	// has no default image.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// Resources of the supervisor container.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Env is copied into the container as is. Secrets are passed by
	// valueFrom.secretKeyRef; the operator never reads one. Names the
	// operator sets itself, and names that start with GC_K8S_, GC_SESSION or
	// GC_DOLT_, are refused.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// EnvFrom is copied into the container as is (secretRef, configMapRef).
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// Storage of the single city volume. Immutable.
	// +kubebuilder:default={}
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storage is immutable"
	// +optional
	Storage StorageSpec `json:"storage,omitempty"`

	// PodSecurityContext replaces the default (user and group 10001, fsGroup
	// 10001, RuntimeDefault seccomp).
	// +optional
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`

	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// TerminationGracePeriodSeconds must exceed the shutdown timeout of the city.
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=1
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// Identity of the git and Dolt tools of the city.
	// +kubebuilder:default={}
	// +optional
	Identity Identity `json:"identity,omitempty"`
}

// K8sSessionSpec configures the Pods that gc creates for sessions.
type K8sSessionSpec struct {
	// Image of the session Pods. Empty means supervisor.image.
	// +optional
	Image string `json:"image,omitempty"`

	// Resources of the session Pods: one value serves every session.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Prebaked says the session image already holds the city's tools.
	// +optional
	Prebaked bool `json:"prebaked,omitempty"`

	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// ImagePullSecrets lets the session Pods pull their image from a private
	// registry. gc sets none on the Pods it creates, so the operator puts them
	// on the ServiceAccount the Pods run as (<city>-agent), and Kubernetes adds
	// them to each Pod. Empty means the secrets of supervisor.imagePullSecrets
	// (the session image defaults to the supervisor's, so the same registry).
	// A secret someone else added to that ServiceAccount by hand is kept; only
	// the ones the operator added are removed when they leave this list.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
}

// SessionsSpec configures how sessions run.
type SessionsSpec struct {
	// Provider is Hybrid (local sessions in the supervisor Pod, plus Pods for
	// the sessions matching remoteMatch) or K8s (every session in a Pod).
	// +kubebuilder:default="Hybrid"
	// +kubebuilder:validation:Enum=Hybrid;K8s
	// +optional
	Provider string `json:"provider,omitempty"`

	// RemoteMatch is passed to gc as GC_HYBRID_REMOTE_MATCH. Without it,
	// Hybrid keeps every session local.
	// +optional
	RemoteMatch string `json:"remoteMatch,omitempty"`

	// +optional
	K8s K8sSessionSpec `json:"k8s,omitempty"`
}

// CitySpec is the desired state of a City.
// +kubebuilder:validation:XValidation:rule="has(self.cityName) == has(oldSelf.cityName) && (!has(self.cityName) || self.cityName == oldSelf.cityName)",message="cityName is immutable"
type CitySpec struct {
	// CityName is the name under which the supervisor knows the city. Empty
	// means metadata.name. Immutable.
	// +kubebuilder:validation:MaxLength=52
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`
	// +optional
	CityName string `json:"cityName,omitempty"`

	// +optional
	Dolt CityDolt `json:"dolt,omitempty"`

	// Source of the city directory. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="source is immutable"
	Source CitySource `json:"source"`

	Supervisor SupervisorSpec `json:"supervisor"`

	// +kubebuilder:default={}
	// +optional
	Sessions SessionsSpec `json:"sessions,omitempty"`
}

// CityStatus is the observed state of a City.
type CityStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is Pending, Seeding, Starting, Ready, Degraded or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`

	// PodName of the supervisor Pod.
	// +optional
	PodName string `json:"podName,omitempty"`

	// GCVersion as reported by the city agent.
	// +optional
	GCVersion string `json:"gcVersion,omitempty"`

	// LastError is the last error the city agent reported, in words the agent
	// composed itself (never the output of a command).
	// +optional
	LastError string `json:"lastError,omitempty"`

	// SupervisorRestarts is how many times the agent restarted gc.
	// +optional
	SupervisorRestarts int32 `json:"supervisorRestarts,omitempty"`

	// LastAgentReport is when the operator last read the city agent.
	// +optional
	LastAgentReport *metav1.Time `json:"lastAgentReport,omitempty"`

	// Conditions: Ready, SupervisorRunning, StoreReachable.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// City is one Gas City: a supervisor Pod with a volume, seeded once.
//
// Every object the operator creates is named after metadata.name (the
// StatefulSet and the Service, the Pod name-0), so the name must be a DNS-1035
// label (a Service name) of at most 52 characters (the controller-revision-hash
// label of the Pod is name plus a hash and must stay within 63).
// +kubebuilder:object:root=true
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 52 && self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="the name of a City must be a DNS label that starts with a letter, with at most 52 characters (no dot, no capital)"
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="gc",type=string,JSONPath=`.status.gcVersion`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type City struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CitySpec   `json:"spec,omitempty"`
	Status CityStatus `json:"status,omitempty"`
}

// CityList is a list of City.
// +kubebuilder:object:root=true
type CityList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []City `json:"items"`
}

func init() {
	SchemeBuilder.Register(&City{}, &CityList{})
}
