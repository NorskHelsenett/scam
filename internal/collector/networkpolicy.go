package collector

import (
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"
	netinformers "k8s.io/client-go/informers/networking/v1"
)

// EmitNetworkPolicy emits a native networking.k8s.io/v1 NetworkPolicy.
// pod_selector, ingress and egress are the Kubernetes objects as-is
// (camelCase inside), so the rule semantics are not reinterpreted here.
//
// denies_all_ingress / denies_all_egress flag the common default-deny
// shape: the direction is listed in policyTypes and has no rules, so
// every selected pod is isolated in that direction.
func EmitNetworkPolicy(event string, np *networkingv1.NetworkPolicy) {
	types := make([]string, 0, len(np.Spec.PolicyTypes))
	for _, t := range np.Spec.PolicyTypes {
		types = append(types, string(t))
	}
	denyIn, denyOut := networkPolicyDenies(np)
	Log.Info(event,
		"kind", "NetworkPolicy",
		"event_id", NextEventID(),
		"api_version", "networking.k8s.io/v1",
		"uid", string(np.UID),
		"namespace", np.Namespace,
		"name", np.Name,
		"labels", np.Labels,
		"annotations", np.Annotations,
		"pod_selector", np.Spec.PodSelector,
		"selects_all_pods", len(np.Spec.PodSelector.MatchLabels) == 0 && len(np.Spec.PodSelector.MatchExpressions) == 0,
		"policy_types", types,
		"ingress", np.Spec.Ingress,
		"egress", np.Spec.Egress,
		"denies_all_ingress", denyIn,
		"denies_all_egress", denyOut,
	)
}

// networkPolicyDenies reports whether the policy isolates its pods with
// no allowed traffic in each direction. With policyTypes unset the API
// server defaults to Ingress (plus Egress when egress rules exist), so
// an empty policyTypes with no ingress rules is an ingress deny too.
func networkPolicyDenies(np *networkingv1.NetworkPolicy) (ingress, egress bool) {
	hasIn, hasOut := false, false
	for _, t := range np.Spec.PolicyTypes {
		switch t {
		case networkingv1.PolicyTypeIngress:
			hasIn = true
		case networkingv1.PolicyTypeEgress:
			hasOut = true
		}
	}
	if len(np.Spec.PolicyTypes) == 0 {
		hasIn = true
		hasOut = len(np.Spec.Egress) > 0
	}
	return hasIn && len(np.Spec.Ingress) == 0, hasOut && len(np.Spec.Egress) == 0
}

func EmitNetworkPolicyDelete(np *networkingv1.NetworkPolicy) {
	Log.Info("DELETE",
		"kind", "NetworkPolicy",
		"event_id", NextEventID(),
		"api_version", "networking.k8s.io/v1",
		"uid", string(np.UID),
		"namespace", np.Namespace,
		"name", np.Name,
	)
}

func EmitNetworkPolicySnapshot(inf netinformers.NetworkPolicyInformer, snapshotID string) {
	list, err := inf.Lister().List(labels.Everything())
	if err != nil {
		Log.Error("snapshot: list networkpolicies", "err", err)
		return
	}
	DumpSorted("NetworkPolicy", list,
		func(a, b *networkingv1.NetworkPolicy) bool {
			return nsNameLess(a.Namespace, a.Name, b.Namespace, b.Name)
		},
		func(np *networkingv1.NetworkPolicy) int { EmitNetworkPolicy("INITIAL", np); return 1 })
	emitSnapshotKeys(snapshotID, "NetworkPolicy", uidKeys(list))
}
