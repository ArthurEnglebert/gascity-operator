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

// Paths in the Pods.
const (
	// CityVolumeMountPath is where the Pods of sessions see the city when the
	// operator mounts the city volume in them. It is also the path gc expects
	// for a volume that holds the whole city.
	CityVolumeMountPath = "/workspace"
)

// SupervisorAPIPort is the port of the supervisor's API (gc's own default).
// It is not a field: a peer, a Service and a policy all agree on it.
const SupervisorAPIPort = 8372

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

// CityStorageSpec is the single volume of a city: the size and class of every
// volume, and how Pods may mount it.
type CityStorageSpec struct {
	StorageSpec `json:",inline"`

	// AccessModes of the volume claim. ReadWriteOnce (the default) lets every
	// Pod that mounts the volume run on the node the volume is attached to:
	// the supervisor and, when the sessions mount the city volume, their Pods.
	// ReadWriteMany lets them run on any node, and needs a storage class that
	// provides it.
	// +kubebuilder:default={ReadWriteOnce}
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:Enum=ReadWriteOnce;ReadWriteMany
	// +listType=set
	// +optional
	AccessModes []corev1.PersistentVolumeAccessMode `json:"accessModes,omitempty"`
}

// SupervisorAPIPeer admits pods to the supervisor's API port. It has the
// meaning of the two selectors of a NetworkPolicy peer: podSelector alone
// selects pods of the city's namespace, namespaceSelector alone selects every
// pod of the namespaces it matches, both select the pods that match podSelector
// in the namespaces that match namespaceSelector. An empty selector matches
// everything it can.
// +kubebuilder:validation:XValidation:rule="has(self.podSelector) || has(self.namespaceSelector)",message="a peer sets podSelector, namespaceSelector or both"
type SupervisorAPIPeer struct {
	// +optional
	PodSelector *metav1.LabelSelector `json:"podSelector,omitempty"`
	// +optional
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`
}

// SupervisorAPISpec opens the supervisor's API (port 8372) to other workloads.
// It is absent by default: the API then listens on the Pod's loopback only,
// nothing is created for it, and nothing changes for the city.
//
// Setting it makes the operator write the supervisor's supervisor.toml (bind on
// every address, allowed_hosts from the Service's names, allow_mutations as
// asked), expose the API by the Service <city>-api, and let only the peers
// below reach its port. gc reads the file once, when it starts: changing
// anything here restarts the supervisor's Pod.
type SupervisorAPISpec struct {
	// AllowMutations lets the API change things (register a city, change its
	// configuration). The default is read-only. When it is true, set
	// verifyKeySecretRef (the writes must then carry a signed grant) or
	// allowUnverified (they need nothing but a route to the port): the
	// supervisor refuses to start with neither, so the operator refuses the
	// City first (condition Ready, reason InvalidSpec).
	// +optional
	AllowMutations bool `json:"allowMutations,omitempty"`

	// VerifyKeySecretRef names a key of a Secret of the same namespace that
	// holds the keys that verify the signed grants of writes, in the format of
	// gc's write_auth_verify_key: "kid:base64" (the 32 bytes of an ed25519
	// public key), several separated by commas. The kubelet hands it to the
	// supervisor as GC_CITY_WRITE_PUBKEY; the operator never reads the
	// Secret, and a Secret that does not exist keeps the Pod from starting
	// (CreateContainerConfigError). It is used only when allowMutations is
	// true, and then makes the supervisor refuse writes without a grant.
	// +optional
	VerifyKeySecretRef *corev1.SecretKeySelector `json:"verifyKeySecretRef,omitempty"`

	// AllowUnverified acknowledges that writes carry no grant: every peer
	// below, and everything else that reaches the port, can change the
	// supervisor. It is exclusive with verifyKeySecretRef and has an effect
	// only when allowMutations is true.
	// +optional
	AllowUnverified bool `json:"allowUnverified,omitempty"`

	// Peers are the pods that may connect to the API port, and the only ones:
	// the city's NetworkPolicy admits no one else to it. Empty means no one
	// (the API is served and the Service exists, but nothing reaches it).
	// The restriction is made by NetworkPolicy, so it holds only where the
	// cluster enforces them and network.networkPolicy is not false.
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +optional
	Peers []SupervisorAPIPeer `json:"peers,omitempty"`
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
	Storage CityStorageSpec `json:"storage,omitempty"`

	// CityMountPath is a second path, in the supervisor's container, where the
	// city directory (the same volume, the same sub-directory as the sessions'
	// Pods get) is mounted. Set it when the city's configuration holds absolute
	// paths that the sessions' Pods see under /workspace: the supervisor then
	// finds the same files at the same path. It must be absolute and clean, and
	// must not be, hold or lie inside a path of the operator: /, /gc, /run/gc,
	// /opt/gascity, /secrets/git. Empty means no second mount.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^/`
	// +optional
	CityMountPath string `json:"cityMountPath,omitempty"`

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

	// API opens the supervisor's API to other workloads of the cluster.
	// Absent (the default), the API stays on the Pod's loopback.
	// +optional
	API *SupervisorAPISpec `json:"api,omitempty"`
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

	// NodeSelector of the session Pods, passed to gc as GC_K8S_NODE_SELECTOR.
	// Empty means supervisor.nodeSelector: the Pods mount the city volume,
	// which is ReadWriteOnce by default, so they go where the supervisor is.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations of the session Pods, passed to gc as GC_K8S_TOLERATIONS.
	// Empty means supervisor.tolerations.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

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

	// MountCityVolume says whether the Pods of sessions mount the city's own
	// volume, on /workspace, at the city's sub-directory (the operator passes
	// GC_K8S_VOLUME_MOUNTS). A volume mounted there holds the city: gc copies
	// nothing into the Pod, and what a session writes under /workspace is what
	// the supervisor reads. The default is true because that is what makes a
	// session Pod see the same city as the supervisor, the same Dolt-backed
	// work and the same files, without a copy that drifts. Set it to false to
	// keep the copy in an emptyDir, which gc makes for each Pod.
	// It matters only when sessions run as Pods (K8s, or Hybrid with remoteMatch).
	// +kubebuilder:default=true
	// +optional
	MountCityVolume *bool `json:"mountCityVolume,omitempty"`

	// VolumeMounts are more volume claims for the Pods of sessions, passed to
	// gc as the rest of GC_K8S_VOLUME_MOUNTS. The claims must exist in the
	// city's namespace; the operator does not create them.
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=mountPath
	// +optional
	VolumeMounts []SessionVolumeMount `json:"volumeMounts,omitempty"`
}

// SessionVolumeMount mounts a PersistentVolumeClaim in the Pods of sessions.
// The names are the ones of a Kubernetes volume mount (mountPath, subPath,
// readOnly) and of a claim volume source (claimName).
type SessionVolumeMount struct {
	// ClaimName is the PersistentVolumeClaim, in the city's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ClaimName string `json:"claimName"`

	// MountPath is where the claim is mounted in the session's container:
	// absolute and clean.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^/`
	MountPath string `json:"mountPath"`

	// SubPath is a relative directory of the volume to mount.
	// +optional
	SubPath string `json:"subPath,omitempty"`

	// ReadOnly mounts the volume read-only. gc refuses it on /workspace.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`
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

// CityNetworkSpec configures the network of the city's Pods.
type CityNetworkSpec struct {
	// NetworkPolicy says whether the operator creates the city's NetworkPolicies
	// (one for the supervisor's Pod, one for the Pods of sessions): they accept
	// connections only from the Pods of their namespace and, on the agent's
	// port, from the operator. It has no effect in a cluster that does not
	// enforce NetworkPolicies. Set it to false to write your own.
	// +kubebuilder:default=true
	// +optional
	NetworkPolicy *bool `json:"networkPolicy,omitempty"`

	// EgressAllowedCIDRs, when not empty, limits what the city's Pods may
	// connect to: these ranges, DNS (port 53), the Pods of the city's namespace
	// and the cluster's API. Empty (the default) leaves the egress free. Git
	// hosts and the model provider's API must be in the list: they are outside
	// the cluster.
	// +kubebuilder:validation:MaxItems=64
	// +listType=set
	// +optional
	EgressAllowedCIDRs []string `json:"egressAllowedCIDRs,omitempty"`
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

	// +kubebuilder:default={}
	// +optional
	Network CityNetworkSpec `json:"network,omitempty"`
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
	// composed itself. The only text that comes from a command is one bounded
	// line of the reason gc gives: for a city it lists but cannot open, and for
	// a gc register that fails (credentials of URLs removed).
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
