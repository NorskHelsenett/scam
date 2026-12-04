package collector

import (
	"os"
	"strings"
	"sync"
)

// defaultAnnotationPrefixes are the annotation key prefixes kept on
// cached objects and emitted under `annotations`. Everything else is
// dropped before the object enters the informer cache.
//
// Annotations are allowlisted, never passed through wholesale: some
// carry large blobs (kubectl.kubernetes.io/last-applied-configuration)
// or values that shouldn't leave the cluster. The prefixes below are the
// ones that decide how a workload is exposed and who may reach it:
//
//   - ipam.vitistack.io/, gatewayapi-operator.vitistack.io/,
//     securitypolicies.vitistack.io/ — NHN Viti publishing: network zone
//     (hnet-private | hnet-public | inet), operator-managed Gateway, TLS
//     issuer, and the route ACL (expose lists, CIDRs, countries,
//     default-action). See docs.nhn.no k8s/brukerdokumentasjon/lb/viti.
//   - dns.nhn.no/ — split-DNS infrastructure (helsenett / internett).
//   - cert-manager.io/ — which issuer (internpki vs letsencrypt) signs TLS.
//   - ako.vmware.com/l4rule, aviinfrasetting.ako.vmware.com/, gslb.nhn.no/
//     — NHN Tanzu (AVI) L4 publishing and GSLB membership. Only the l4rule
//     key of ako.vmware.com/: AKO itself writes state annotations under
//     that prefix (host-fqdn-vs-uuid-map, ...), and SPAM rewrites a row on
//     every byte change, so controller-written keys must stay out.
//   - external-dns.alpha.kubernetes.io/ — public DNS names.
//   - nginx.ingress.kubernetes.io/, traefik.ingress.kubernetes.io/ —
//     ingress-controller allowlists, auth, middlewares. Keys ending in
//     "-snippet" are dropped: raw config that can embed credentials.
//   - service.beta.kubernetes.io/ — cloud LB internal/external switches.
//   - pod-security.kubernetes.io/ — Pod Security Admission (on Namespace
//     these are labels; some tooling also writes them as annotations).
//
// Operators can add prefixes with SCAM_ANNOTATION_PREFIXES (comma list).
var defaultAnnotationPrefixes = []string{
	"ipam.vitistack.io/",
	"gatewayapi-operator.vitistack.io/",
	"securitypolicies.vitistack.io/",
	"dns.nhn.no/",
	"cert-manager.io/",
	"ako.vmware.com/l4rule",
	"aviinfrasetting.ako.vmware.com/",
	"gslb.nhn.no/",
	"external-dns.alpha.kubernetes.io/",
	"nginx.ingress.kubernetes.io/",
	"traefik.ingress.kubernetes.io/",
	"service.beta.kubernetes.io/",
	"pod-security.kubernetes.io/",
}

// podAnnotationPrefixes are kept on Pods only: legacy per-container
// AppArmor/seccomp settings that predate the securityContext fields and
// are still what the NHN Kyverno "Restrict AppArmor" policy inspects.
var podAnnotationPrefixes = []string{
	"container.apparmor.security.beta.kubernetes.io/",
	"seccomp.security.alpha.kubernetes.io/",
}

// maxAnnotationValueLen caps a single kept value. The allowlisted keys
// hold short settings; anything longer is not one of those and would
// only bloat the cache and the record.
const maxAnnotationValueLen = 1024

var (
	annotationPrefixesOnce sync.Once
	annotationPrefixes     []string
)

func resolveAnnotationPrefixes() []string {
	annotationPrefixesOnce.Do(func() {
		annotationPrefixes = append([]string(nil), defaultAnnotationPrefixes...)
		for _, p := range strings.Split(os.Getenv("SCAM_ANNOTATION_PREFIXES"), ",") {
			if p = strings.TrimSpace(p); p != "" {
				annotationPrefixes = append(annotationPrefixes, p)
			}
		}
	})
	return annotationPrefixes
}

// FilterAnnotations returns the subset of in whose keys start with an
// allowlisted prefix, or nil when nothing matches.
func FilterAnnotations(in map[string]string) map[string]string {
	return filterByPrefix(in, resolveAnnotationPrefixes())
}

// FilterPodAnnotations is FilterAnnotations for Pods: only the
// security-profile prefixes are kept.
func FilterPodAnnotations(in map[string]string) map[string]string {
	return filterByPrefix(in, podAnnotationPrefixes)
}

func filterByPrefix(in map[string]string, prefixes []string) map[string]string {
	var out map[string]string
	for k, v := range in {
		if len(v) > maxAnnotationValueLen || strings.HasSuffix(k, "-snippet") {
			continue
		}
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				if out == nil {
					out = make(map[string]string)
				}
				out[k] = v
				break
			}
		}
	}
	return out
}
