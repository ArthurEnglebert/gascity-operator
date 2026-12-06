// Package controller holds the reconcilers of the Gas City operator.
package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// Labels set on everything the operator creates.
const (
	LabelName      = "app.kubernetes.io/name"
	LabelInstance  = "app.kubernetes.io/instance"
	LabelPartOf    = "app.kubernetes.io/part-of"
	LabelManagedBy = "app.kubernetes.io/managed-by"

	PartOf    = "gas-city"
	ManagedBy = "gascity-operator"

	// AnnotationSpecHash holds the hash of the pod template the operator
	// wants. It keeps an unchanged template from being written again.
	AnnotationSpecHash = "gascity.com/spec-hash"

	// AnnotationPullSecrets lists, on the ServiceAccount of the sessions, the
	// imagePullSecrets the operator itself added (comma separated). It is what
	// tells them apart from the ones somebody added by hand.
	AnnotationPullSecrets = "gascity.com/managed-image-pull-secrets"
)

// Ports and fixed names.
const (
	DoltPort     = 3307
	DoltPortName = "mysql"
	AgentPort    = 8080
	AgentPortNm  = "agent"

	// SupervisorClusterRole is the name of the ClusterRole shipped with the
	// installation. The operator binds it in a city's namespace; it never
	// creates a Role that carries pods/exec itself.
	SupervisorClusterRole = "gascity-supervisor"
)

// DoltStatefulSetName is the name of the StatefulSet, and of the Service, of a
// DoltCluster.
func DoltStatefulSetName(dc string) string { return dc + "-dolt" }

// City object names, all derived from the City's metadata.name.
func CityName(city string) string                  { return city }
func SupervisorServiceAccountName(c string) string { return c + "-supervisor" }
func AgentServiceAccountName(c string) string      { return c + "-agent" }
func SupervisorRoleBindingName(c string) string    { return c + "-supervisor" }

// DoltLabels labels the objects of one DoltCluster.
func DoltLabels(dc string) map[string]string {
	return map[string]string{
		LabelName:      "dolt",
		LabelInstance:  dc,
		LabelPartOf:    PartOf,
		LabelManagedBy: ManagedBy,
	}
}

// DoltSelector is the immutable selector of the Dolt StatefulSet.
func DoltSelector(dc string) map[string]string {
	return map[string]string{LabelName: "dolt", LabelInstance: dc}
}

// CityLabels labels the objects of one City.
func CityLabels(city string) map[string]string {
	return map[string]string{
		LabelName:      "gascity",
		LabelInstance:  city,
		LabelPartOf:    PartOf,
		LabelManagedBy: ManagedBy,
	}
}

// CitySelector is the immutable selector of the city StatefulSet.
func CitySelector(city string) map[string]string {
	return map[string]string{LabelName: "gascity", LabelInstance: city}
}

// DoltEndpoint is host and port of the Dolt Service as seen from its namespace.
func DoltEndpoint(dc, ns string) (host string, port int) {
	return fmt.Sprintf("%s.%s.svc", DoltStatefulSetName(dc), ns), DoltPort
}

// hashOf returns a short stable hash of v's JSON form.
func hashOf(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}
