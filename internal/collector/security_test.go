package collector

import (
	"encoding/json"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	k8stesting "k8s.io/client-go/testing"
)

func ptr[T any](v T) *T { return &v }

func TestFilterAnnotations(t *testing.T) {
	in := map[string]string{
		"ipam.vitistack.io/zone":                             "inet",
		"securitypolicies.vitistack.io/lists":                "expose-nhn-office-devops",
		"cert-manager.io/cluster-issuer":                     "letsencrypt-prod",
		"ako.vmware.com/l4rule":                              "my-rule",
		"ako.vmware.com/host-fqdn-vs-uuid-map":               `{"a":"b"}`,
		"nginx.ingress.kubernetes.io/whitelist-source-range": "10.0.0.0/8",
		"nginx.ingress.kubernetes.io/configuration-snippet":  "more_set_headers x",
		"kubectl.kubernetes.io/last-applied-configuration":   "{...}",
		"dns.nhn.no/override-ttl":                            string(make([]byte, maxAnnotationValueLen+1)),
	}
	got := FilterAnnotations(in)
	want := map[string]string{
		"ipam.vitistack.io/zone":                             "inet",
		"securitypolicies.vitistack.io/lists":                "expose-nhn-office-devops",
		"cert-manager.io/cluster-issuer":                     "letsencrypt-prod",
		"ako.vmware.com/l4rule":                              "my-rule",
		"nginx.ingress.kubernetes.io/whitelist-source-range": "10.0.0.0/8",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("FilterAnnotations = %v, want %v", got, want)
	}
	if FilterAnnotations(map[string]string{"foo": "bar"}) != nil {
		t.Error("no match should return nil")
	}
	if got := FilterPodAnnotations(map[string]string{
		"container.apparmor.security.beta.kubernetes.io/app": "runtime/default",
		"ipam.vitistack.io/zone":                             "inet",
	}); len(got) != 1 {
		t.Errorf("FilterPodAnnotations = %v, want only the apparmor key", got)
	}
}

func TestTrimPodKeepsSecurity(t *testing.T) {
	p := &corev1.Pod{
		Spec: corev1.PodSpec{
			HostNetwork: true,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:       ptr(true),
				SupplementalGroups: []int64{500, 100},
			},
			Volumes: []corev1.Volume{
				{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
				{Name: "root", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}},
			},
			Containers: []corev1.Container{{
				Name:            "app",
				SecurityContext: &corev1.SecurityContext{Privileged: ptr(true)},
				Ports: []corev1.ContainerPort{
					{ContainerPort: 8080},
					{ContainerPort: 53, HostPort: 53, Protocol: corev1.ProtocolUDP},
				},
			}},
		},
	}
	out, _ := TrimPod(p)
	pod := out.(*corev1.Pod)
	if len(pod.Spec.Volumes) != 1 || pod.Spec.Volumes[0].Name != "root" {
		t.Errorf("volumes = %+v, want only the hostPath one", pod.Spec.Volumes)
	}
	c := pod.Spec.Containers[0]
	if c.SecurityContext == nil || c.SecurityContext.Privileged == nil || !*c.SecurityContext.Privileged {
		t.Error("container securityContext should be kept")
	}
	if len(c.Ports) != 1 || c.Ports[0].HostPort != 53 {
		t.Errorf("ports = %+v, want only the hostPort one", c.Ports)
	}

	ps := PodSecurityOf(pod)
	if !ps.HostNetwork || ps.RunAsNonRoot == nil || !*ps.RunAsNonRoot {
		t.Errorf("pod security = %+v", ps)
	}
	if !reflect.DeepEqual(ps.SupplementalGroups, []int64{100, 500}) {
		t.Errorf("supplemental groups not sorted: %v", ps.SupplementalGroups)
	}
	if p.Spec.SecurityContext.SupplementalGroups[0] != 500 {
		t.Error("sorting must not mutate the cached pod")
	}
	if len(ps.HostPathVolumes) != 1 || ps.HostPathVolumes[0].Path != "/" {
		t.Errorf("host path volumes = %+v", ps.HostPathVolumes)
	}
}

func TestContainerSecurityOf(t *testing.T) {
	if containerSecurityOf(nil) != nil {
		t.Error("nil securityContext should give nil")
	}
	cs := containerSecurityOf(&corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"NET_RAW", "ALL"},
			Add:  []corev1.Capability{"NET_BIND_SERVICE"},
		},
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeLocalhost, LocalhostProfile: ptr("prof.json")},
	})
	if !reflect.DeepEqual(cs.CapabilitiesDrop, []string{"ALL", "NET_RAW"}) {
		t.Errorf("drop = %v", cs.CapabilitiesDrop)
	}
	if cs.SeccompProfile != "Localhost/prof.json" {
		t.Errorf("seccomp = %q", cs.SeccompProfile)
	}
	// Unset must stay distinguishable from false on the wire.
	b, _ := json.Marshal(cs)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["privileged"]; ok {
		t.Error("unset privileged should be omitted")
	}
	if v, ok := m["allow_privilege_escalation"]; !ok || v != false {
		t.Error("explicit false must be emitted")
	}
}

func TestNetworkPolicyDenies(t *testing.T) {
	in, eg := networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress
	tests := []struct {
		name           string
		spec           networkingv1.NetworkPolicySpec
		denyIn, denyEg bool
	}{
		{"default deny both", networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{in, eg}}, true, true},
		{"types unset, no rules", networkingv1.NetworkPolicySpec{}, true, false},
		{"allow some ingress", networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{in},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{}},
		}, false, false},
		{"egress only deny", networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{eg}}, false, true},
	}
	for _, tt := range tests {
		gotIn, gotEg := networkPolicyDenies(&networkingv1.NetworkPolicy{Spec: tt.spec})
		if gotIn != tt.denyIn || gotEg != tt.denyEg {
			t.Errorf("%s: got (%v,%v), want (%v,%v)", tt.name, gotIn, gotEg, tt.denyIn, tt.denyEg)
		}
	}
}

func TestDiscoverPolicyCRDs(t *testing.T) {
	disc := &fakediscovery.FakeDiscovery{Fake: &k8stesting.Fake{}}
	disc.Resources = []*metav1.APIResourceList{
		{GroupVersion: "crd.antrea.io/v1alpha1", APIResources: []metav1.APIResource{{Name: "clusternetworkpolicies"}}},
		{GroupVersion: "crd.antrea.io/v1beta1", APIResources: []metav1.APIResource{{Name: "networkpolicies"}, {Name: "clusternetworkpolicies"}}},
		{GroupVersion: "ako.vmware.com/v1alpha1", APIResources: []metav1.APIResource{{Name: "hostrules"}}},
	}
	got := DiscoverPolicyCRDs(disc)
	want := []DiscoveredPolicy{
		{schema.GroupVersionResource{Group: "crd.antrea.io", Version: "v1beta1", Resource: "networkpolicies"}, "AntreaNetworkPolicy"},
		{schema.GroupVersionResource{Group: "crd.antrea.io", Version: "v1beta1", Resource: "clusternetworkpolicies"}, "AntreaClusterNetworkPolicy"},
		{schema.GroupVersionResource{Group: "ako.vmware.com", Version: "v1alpha1", Resource: "hostrules"}, "HostRule"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DiscoverPolicyCRDs = %+v, want %+v", got, want)
	}
}

// Kind names must be unique: SPAM tombstones per (cluster, kind) on
// SNAPSHOT, so two CRDs sharing a kind would erase each other's rows.
func TestPolicyCRDKindsUnique(t *testing.T) {
	builtin := []string{
		"Container", "Service", "EndpointSlice", "Ingress", "IngressClass", "Namespace", "NetworkPolicy",
		"Gateway", "GatewayClass", "HTTPRoute", "GRPCRoute", "TLSRoute", "TCPRoute",
		"IngressRoute", "IngressRouteTCP", "IngressRouteUDP", "Snapshot",
	}
	seen := map[string]bool{}
	for _, k := range builtin {
		seen[k] = true
	}
	for _, p := range policyCRDs {
		if seen[p.Kind] {
			t.Errorf("duplicate record kind %q", p.Kind)
		}
		seen[p.Kind] = true
	}
}

func TestTrimPolicyCRD(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name":        "r",
			"annotations": map[string]any{"foo": "bar", "dns.nhn.no/ignore": "true"},
		},
		"spec":   map[string]any{"virtualhost": map[string]any{"wafPolicy": "NHN-enforcement-waf"}},
		"status": map[string]any{"status": "Accepted"},
	}}
	out, _ := TrimPolicyCRD(u)
	tu := out.(*unstructured.Unstructured)
	if _, ok := tu.Object["status"]; ok {
		t.Error("status should be dropped")
	}
	if UStr(tu.Object, "spec", "virtualhost", "wafPolicy") != "NHN-enforcement-waf" {
		t.Error("spec should be kept verbatim")
	}
	if a := tu.GetAnnotations(); len(a) != 1 || a["dns.nhn.no/ignore"] != "true" {
		t.Errorf("annotations = %v", a)
	}
}
