package controller

import (
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	gascityv1alpha1 "github.com/gastownhall/gascity-operator/api/v1alpha1"
)

// SessionPodLabel and SessionPodLabelValue are the label gc puts on every Pod
// it creates for a session. gc sets no other label the operator could select
// by, and the label is not configurable.
const (
	SessionPodLabel      = "app"
	SessionPodLabelValue = "gc-agent"
)

// The city's NetworkPolicies are two, because the two kinds of Pod carry
// different labels and one policy has one selector: the supervisor's Pod
// (labelled by the operator) and the sessions' Pods (labelled by gc).
func SupervisorNetworkPolicyName(c string) string { return c + "-supervisor" }
func SessionsNetworkPolicyName(c string) string   { return c + "-sessions" }

// networkPolicyEnabled is true unless spec.network.networkPolicy is false.
func networkPolicyEnabled(c *gascityv1alpha1.City) bool {
	p := c.Spec.Network.NetworkPolicy
	return p == nil || *p
}

// supervisorIngressRules are the supervisor Pod's ingress rules.
//
// Without spec.supervisor.api the Pod is open to every Pod of its namespace on
// every port, as it always was: nothing listens on the Pod's address but the
// agent's port, since the supervisor's API is on the loopback.
//
// With it, the API listens on the Pod's address, and "every port" would admit
// every Pod of the namespace, the sessions' included, to an API that may
// accept writes (policies add up: no other policy can take that back). The
// namespace is then admitted on the agent's port only, and the API port is
// admitted to the peers of the field, and to no one else. What the sessions'
// Pods reach in the supervisor's Pod is the agent's port at most: gc listens
// on no other port of the Pod's address (docs/install.md says how that was
// established), and nothing in a session's Pod holds the supervisor's address.
func supervisorIngressRules(c *gascityv1alpha1.City, operatorNamespace string) []networkingv1.NetworkPolicyIngressRule {
	tcp := corev1.ProtocolTCP
	sameNamespace := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	agentPort := intstr.FromInt32(AgentPort)

	same := networkingv1.NetworkPolicyIngressRule{From: []networkingv1.NetworkPolicyPeer{sameNamespace}}
	api := apiSpec(c)
	if api != nil {
		same.Ports = []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &agentPort}}
	}
	rules := []networkingv1.NetworkPolicyIngressRule{same}
	if operatorNamespace != "" && operatorNamespace != c.Namespace {
		rules = append(rules, networkingv1.NetworkPolicyIngressRule{
			From: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": operatorNamespace}},
			}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &agentPort}},
		})
	}
	if api != nil && len(api.Peers) > 0 {
		apiPort := intstr.FromInt32(gascityv1alpha1.SupervisorAPIPort)
		var from []networkingv1.NetworkPolicyPeer
		for _, p := range api.Peers {
			from = append(from, networkingv1.NetworkPolicyPeer{
				PodSelector:       p.PodSelector.DeepCopy(),
				NamespaceSelector: p.NamespaceSelector.DeepCopy(),
			})
		}
		rules = append(rules, networkingv1.NetworkPolicyIngressRule{
			From:  from,
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &apiPort}},
		})
	}
	return rules
}

// CityNetworkPolicies builds the NetworkPolicies of a city, or none when the
// spec turns them off.
//
// Ingress: the Pods of the city's own namespace, and, for the supervisor's
// Pod, the operator's namespace on the agent's port only (that is how the
// operator reads /state). The kubelet's probes come from the node and are not
// subject to a NetworkPolicy on the CNIs that enforce them.
//
// Egress is left free unless spec.network.egressAllowedCIDRs is set. Then it
// is limited to those ranges, DNS, the Pods of the city's namespace and the
// address of the cluster's API Service (apiServerHost, the operator's own
// KUBERNETES_SERVICE_HOST). A CNI that applies policies after it has
// translated the Service to the API server's real address needs that address
// in the list too: docs/install.md says how to find it.
//
// Nothing is written for what a rule would need beyond this: whoever deploys
// the city adds a policy of their own next to these, as policies add up.
func CityNetworkPolicies(c *gascityv1alpha1.City, operatorNamespace, apiServerHost string) []*networkingv1.NetworkPolicy {
	if !networkPolicyEnabled(c) {
		return nil
	}
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	sameNamespace := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}

	supervisorIngress := supervisorIngressRules(c, operatorNamespace)
	sessionsIngress := []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{sameNamespace}}}

	var egress []networkingv1.NetworkPolicyEgressRule
	types := []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
	if len(c.Spec.Network.EgressAllowedCIDRs) > 0 {
		types = append(types, networkingv1.PolicyTypeEgress)
		dns := intstr.FromInt32(53)
		egress = []networkingv1.NetworkPolicyEgressRule{
			// DNS, to any address: the cluster's resolver is not at an address
			// the operator knows (kube-dns, a node-local cache).
			{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}}},
			{To: []networkingv1.NetworkPolicyPeer{sameNamespace}},
		}
		var ranges []networkingv1.NetworkPolicyPeer
		for _, cidr := range c.Spec.Network.EgressAllowedCIDRs {
			ranges = append(ranges, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
		}
		if ip, err := netip.ParseAddr(apiServerHost); err == nil {
			ranges = append(ranges, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{
				CIDR: netip.PrefixFrom(ip, ip.BitLen()).String(),
			}})
		}
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{To: ranges})
	}

	build := func(name string, selector map[string]string, ingress []networkingv1.NetworkPolicyIngressRule) *networkingv1.NetworkPolicy {
		return &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.Namespace, Labels: CityLabels(c.Name)},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: selector},
				PolicyTypes: types,
				Ingress:     ingress,
				Egress:      egress,
			},
		}
	}
	return []*networkingv1.NetworkPolicy{
		build(SupervisorNetworkPolicyName(c.Name), CitySelector(c.Name), supervisorIngress),
		build(SessionsNetworkPolicyName(c.Name), map[string]string{SessionPodLabel: SessionPodLabelValue}, sessionsIngress),
	}
}
