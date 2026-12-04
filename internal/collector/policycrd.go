package collector

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
)

// PolicyCRD is a security-relevant custom resource that SCAM passes
// through generically: identity + labels + allowlisted annotations +
// the spec verbatim. These decide who can reach a workload (network
// policy engines, load-balancer ACLs and WAF, gateway auth/TLS) and
// their schemas vary by vendor and version, so SCAM does not interpret
// them; the consumer reads `spec` with knowledge of `api_version`.
type PolicyCRD struct {
	Group    string
	Versions []string // most preferred first
	Resource string
	// Kind is the emitted record kind. It is not always the CRD's own
	// kind: Antrea's NetworkPolicy is renamed so it can't collide with
	// the core NetworkPolicy in SPAM's per-kind snapshot reconcile.
	Kind string
}

// policyCRDs is the watch list. Each is only watched when discovery
// shows it installed. Sources: docs.nhn.no k8s/brukerdokumentasjon
// (cluster/networkpolicy: Antrea; lb/waf + lb/publisering: AKO
// HostRule/HTTPRule; lb/publisering-l4: L4Rule; lb/viti/*: Envoy
// Gateway ClientTrafficPolicy, BackendTLSPolicy).
var policyCRDs = []PolicyCRD{
	// Network policy engines.
	{"crd.antrea.io", []string{"v1beta1", "v1alpha1"}, "networkpolicies", "AntreaNetworkPolicy"},
	{"crd.antrea.io", []string{"v1beta1", "v1alpha1"}, "clusternetworkpolicies", "AntreaClusterNetworkPolicy"},
	{"cilium.io", []string{"v2"}, "ciliumnetworkpolicies", "CiliumNetworkPolicy"},
	{"cilium.io", []string{"v2"}, "ciliumclusterwidenetworkpolicies", "CiliumClusterwideNetworkPolicy"},
	// AVI Kubernetes Operator (NHN Tanzu): WAF policy, expose-* access
	// datascripts, analytics, backend TLS.
	{"ako.vmware.com", []string{"v1beta1", "v1alpha1"}, "hostrules", "HostRule"},
	{"ako.vmware.com", []string{"v1beta1", "v1alpha1"}, "httprules", "HTTPRule"},
	{"ako.vmware.com", []string{"v1alpha2", "v1alpha1"}, "l4rules", "L4Rule"},
	// Envoy Gateway (NHN Viti): authn/authz and IP allowlists, client
	// IP detection (geo-blocking), and Gateway API backend TLS.
	{"gateway.envoyproxy.io", []string{"v1alpha1"}, "securitypolicies", "SecurityPolicy"},
	{"gateway.envoyproxy.io", []string{"v1alpha1"}, "clienttrafficpolicies", "ClientTrafficPolicy"},
	{"gateway.networking.k8s.io", []string{"v1", "v1alpha3", "v1alpha2"}, "backendtlspolicies", "BackendTLSPolicy"},
}

// DiscoveredPolicy is a PolicyCRD resolved to the version the server
// serves.
type DiscoveredPolicy struct {
	GVR  schema.GroupVersionResource
	Kind string
}

// DiscoverPolicyCRDs returns the policy CRDs installed on the server,
// each at its most preferred served version.
func DiscoverPolicyCRDs(disc discovery.DiscoveryInterface) []DiscoveredPolicy {
	served := map[string]map[string]bool{} // gv -> resource set; nil = not served
	resourcesFor := func(gv string) map[string]bool {
		if rs, ok := served[gv]; ok {
			return rs
		}
		rl, err := disc.ServerResourcesForGroupVersion(gv)
		if err != nil || rl == nil {
			if err != nil && !apierrors.IsNotFound(err) {
				Log.Debug("policy crd discovery", "group_version", gv, "err", err)
			}
			served[gv] = nil
			return nil
		}
		rs := make(map[string]bool, len(rl.APIResources))
		for _, r := range rl.APIResources {
			rs[r.Name] = true
		}
		served[gv] = rs
		return rs
	}

	var out []DiscoveredPolicy
	for _, p := range policyCRDs {
		for _, v := range p.Versions {
			if resourcesFor(p.Group + "/" + v)[p.Resource] {
				out = append(out, DiscoveredPolicy{
					GVR:  schema.GroupVersionResource{Group: p.Group, Version: v, Resource: p.Resource},
					Kind: p.Kind,
				})
				break
			}
		}
	}
	return out
}

func PolicyKinds(ps []DiscoveredPolicy) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Kind+" ("+p.GVR.GroupVersion().String()+")")
	}
	return out
}

func EmitPolicyCRD(event string, p DiscoveredPolicy, u *unstructured.Unstructured) {
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	// Cilium policies may carry a list of rules in `specs` beside (or
	// instead of) `spec`; nil for every other kind.
	specs, _, _ := unstructured.NestedSlice(u.Object, "specs")
	Log.Info(event,
		"kind", p.Kind,
		"event_id", NextEventID(),
		"api_version", p.GVR.GroupVersion().String(),
		"uid", string(u.GetUID()),
		"namespace", u.GetNamespace(),
		"name", u.GetName(),
		"labels", u.GetLabels(),
		"annotations", u.GetAnnotations(),
		"spec", spec,
		"specs", specs,
	)
}

func EmitPolicyCRDDelete(p DiscoveredPolicy, u *unstructured.Unstructured) {
	Log.Info("DELETE",
		"kind", p.Kind,
		"event_id", NextEventID(),
		"api_version", p.GVR.GroupVersion().String(),
		"uid", string(u.GetUID()),
		"namespace", u.GetNamespace(),
		"name", u.GetName(),
	)
}

// PolicySnapshot pairs a discovered policy CRD with its informer.
type PolicySnapshot struct {
	Policy DiscoveredPolicy
	Inf    cache.SharedIndexInformer
}

func EmitPolicyCRDSnapshot(ps PolicySnapshot, snapshotID string) {
	list := UnstructuredList(ps.Inf)
	DumpSorted(ps.Policy.Kind, list, LessUnstructured,
		func(u *unstructured.Unstructured) int { EmitPolicyCRD("INITIAL", ps.Policy, u); return 1 })
	emitSnapshotKeys(snapshotID, ps.Policy.Kind, uidKeys(list))
}

// ListAllowed probes whether the agent may list gvr, with a one-item
// LIST. A resource whose informer can't list never syncs and would hold
// WaitForCacheSync (and so the whole agent) forever, which is what an
// image upgrade without the matching ClusterRole update would cause.
// Callers skip the resource on error instead.
func ListAllowed(ctx context.Context, dyn dynamic.Interface, gvr schema.GroupVersionResource) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, err := dyn.Resource(gvr).List(ctx, metav1.ListOptions{Limit: 1})
	return err
}
