package collector

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	coreinformers "k8s.io/client-go/informers/core/v1"
)

// EmitNamespace emits a Namespace record. Its labels carry the Pod
// Security Admission levels (pod-security.kubernetes.io/enforce|audit|
// warn) and the kubernetes.io/metadata.name key that NetworkPolicy
// namespaceSelectors match on, so a consumer can resolve both.
func EmitNamespace(event string, ns *corev1.Namespace) {
	Log.Info(event,
		"kind", "Namespace",
		"event_id", NextEventID(),
		"api_version", "v1",
		"uid", string(ns.UID),
		"name", ns.Name,
		"labels", ns.Labels,
		"annotations", ns.Annotations,
		"phase", string(ns.Status.Phase),
	)
}

func EmitNamespaceDelete(ns *corev1.Namespace) {
	Log.Info("DELETE",
		"kind", "Namespace",
		"event_id", NextEventID(),
		"api_version", "v1",
		"uid", string(ns.UID),
		"name", ns.Name,
	)
}

func EmitNamespaceSnapshot(inf coreinformers.NamespaceInformer, snapshotID string) {
	list, err := inf.Lister().List(labels.Everything())
	if err != nil {
		Log.Error("snapshot: list namespaces", "err", err)
		return
	}
	DumpSorted("Namespace", list,
		func(a, b *corev1.Namespace) bool { return a.Name < b.Name },
		func(ns *corev1.Namespace) int { EmitNamespace("INITIAL", ns); return 1 })
	emitSnapshotKeys(snapshotID, "Namespace", uidKeys(list))
}
