package collector

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
)

// These tests change the informer cache from inside the snapshot pacer,
// which runs between a kind's List and each record it emits: exactly
// the window in which a live event can land while a paced snapshot is
// waiting for the push buffer to drain.

type parsedRec struct {
	Msg        string            `json:"msg"`
	Kind       string            `json:"kind"`
	UID        string            `json:"uid"`
	PodUID     string            `json:"pod_uid"`
	TargetKind string            `json:"target_kind"`
	Keys       []string          `json:"resource_keys"`
	Labels     map[string]string `json:"labels"`
}

func parseRecs(t *testing.T, raw []json.RawMessage) []parsedRec {
	t.Helper()
	out := make([]parsedRec, 0, len(raw))
	for _, r := range raw {
		var p parsedRec
		if err := json.Unmarshal(r, &p); err != nil {
			t.Fatalf("bad record %s: %v", r, err)
		}
		out = append(out, p)
	}
	return out
}

// pacedSnapshot runs a reconcile snapshot of rs with hook called on the
// pacer's nth call (1-based), and returns the records it logged.
func pacedSnapshot(t *testing.T, rs SnapshotResources, nth int, hook func()) []parsedRec {
	t.Helper()
	lc := newCapture()
	captureLog(t, lc)
	calls := 0
	SnapshotPace = func(time.Time) bool {
		calls++
		if calls == nth {
			hook()
		}
		return true
	}
	t.Cleanup(func() { SnapshotPace = nil })
	EmitFullSnapshot(rs, "reconcile")
	if calls < nth {
		t.Fatalf("pacer called %d times, hook wanted call %d", calls, nth)
	}
	return parseRecs(t, lc.Flush())
}

func snapshotKeys(t *testing.T, recs []parsedRec, targetKind string) []string {
	t.Helper()
	for _, r := range recs {
		if r.Msg == "SNAPSHOT" && r.TargetKind == targetKind {
			keys := slices.Clone(r.Keys)
			slices.Sort(keys)
			return keys
		}
	}
	t.Fatalf("no SNAPSHOT for %s", targetKind)
	return nil
}

func svc(name, uid string) *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, UID: types.UID(uid)}}
}

func serviceInformer(objs ...*corev1.Service) coreinformers.ServiceInformer {
	inf := informers.NewSharedInformerFactory(fake.NewClientset(), 0).Core().V1().Services()
	for _, o := range objs {
		_ = inf.Informer().GetIndexer().Add(o)
	}
	return inf
}

func TestPacedSnapshotDeleteIsNotResurrected(t *testing.T) {
	a, b, c := svc("a", "uid-a"), svc("b", "uid-b"), svc("c", "uid-c")
	inf := serviceInformer(a, b, c)
	// Call 2 is after "a" is emitted and before "b": b was listed, then
	// deleted, and its live DELETE pushed.
	recs := pacedSnapshot(t, SnapshotResources{Services: inf}, 2, func() {
		_ = inf.Informer().GetIndexer().Delete(b)
		EmitServiceDelete(b)
	})

	deleteAt := -1
	for i, r := range recs {
		if r.Kind == "Service" && r.UID == "uid-b" {
			switch r.Msg {
			case "DELETE":
				deleteAt = i
			case "INITIAL":
				if deleteAt >= 0 {
					t.Fatalf("INITIAL for deleted uid-b at %d, after its DELETE at %d", i, deleteAt)
				}
				t.Fatalf("INITIAL for uid-b emitted from the stale list")
			}
		}
	}
	if deleteAt < 0 {
		t.Fatal("live DELETE missing")
	}
	if got := snapshotKeys(t, recs, "Service"); !reflect.DeepEqual(got, []string{"uid-a", "uid-c"}) {
		t.Errorf("SNAPSHOT keys = %v, want [uid-a uid-c]", got)
	}
}

func TestPacedSnapshotAddIsKept(t *testing.T) {
	a, b := svc("a", "uid-a"), svc("b", "uid-b")
	inf := serviceInformer(a, b)
	d := svc("d", "uid-d")
	recs := pacedSnapshot(t, SnapshotResources{Services: inf}, 1, func() {
		_ = inf.Informer().GetIndexer().Add(d)
		EmitService("ADD", d)
	})
	// d's live ADD went out earlier; leaving it out of the key list
	// would have SPAM tombstone it.
	if got := snapshotKeys(t, recs, "Service"); !reflect.DeepEqual(got, []string{"uid-a", "uid-b", "uid-d"}) {
		t.Errorf("SNAPSHOT keys = %v, want [uid-a uid-b uid-d]", got)
	}
}

func TestPacedSnapshotRecreatedObject(t *testing.T) {
	a, b := svc("a", "uid-a"), svc("b", "uid-b")
	inf := serviceInformer(a, b)
	b2 := svc("b", "uid-b2") // same name, new object
	recs := pacedSnapshot(t, SnapshotResources{Services: inf}, 1, func() {
		_ = inf.Informer().GetIndexer().Delete(b)
		EmitServiceDelete(b)
		_ = inf.Informer().GetIndexer().Add(b2)
		EmitService("ADD", b2)
	})
	for _, r := range recs {
		if r.Msg == "INITIAL" && r.UID == "uid-b" {
			t.Fatal("INITIAL for the replaced uid-b")
		}
	}
	if got := snapshotKeys(t, recs, "Service"); !reflect.DeepEqual(got, []string{"uid-a", "uid-b2"}) {
		t.Errorf("SNAPSHOT keys = %v, want [uid-a uid-b2]", got)
	}
}

func TestPacedSnapshotEmitsCurrentState(t *testing.T) {
	a := svc("a", "uid-a")
	inf := serviceInformer(a)
	recs := pacedSnapshot(t, SnapshotResources{Services: inf}, 1, func() {
		upd := a.DeepCopy()
		upd.Labels = map[string]string{"rev": "2"}
		_ = inf.Informer().GetIndexer().Update(upd)
	})
	for _, r := range recs {
		if r.Msg == "INITIAL" && r.UID == "uid-a" {
			if r.Labels["rev"] != "2" {
				t.Errorf("INITIAL carries stale labels %v", r.Labels)
			}
			return
		}
	}
	t.Fatal("no INITIAL for uid-a")
}

func TestPacedSnapshotPodDelete(t *testing.T) {
	pod := func(name, uid string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, UID: types.UID(uid)},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "img:1"}}},
		}
	}
	a, b := pod("a", "pod-a"), pod("b", "pod-b")
	inf := informers.NewSharedInformerFactory(fake.NewClientset(), 0).Core().V1().Pods()
	_ = inf.Informer().GetIndexer().Add(a)
	_ = inf.Informer().GetIndexer().Add(b)

	recs := pacedSnapshot(t, SnapshotResources{Pods: inf}, 2, func() {
		_ = inf.Informer().GetIndexer().Delete(b)
		EmitPodDelete(b)
	})
	for _, r := range recs {
		if r.Kind == "Container" && r.Msg == "INITIAL" && r.PodUID == "pod-b" {
			t.Fatal("Container INITIAL for deleted pod-b")
		}
	}
	if got := snapshotKeys(t, recs, "Container"); !reflect.DeepEqual(got, []string{"pod-a/app"}) {
		t.Errorf("SNAPSHOT keys = %v, want [pod-a/app]", got)
	}
}

func TestPacedSnapshotPolicyCRDDelete(t *testing.T) {
	obj := func(name, uid string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
		u.SetNamespace("ns")
		u.SetName(name)
		u.SetUID(types.UID(uid))
		return u
	}
	a, b := obj("a", "uid-a"), obj("b", "uid-b")
	inf := cache.NewSharedIndexInformer(&cache.ListWatch{}, &unstructured.Unstructured{}, 0, cache.Indexers{})
	_ = inf.GetIndexer().Add(a)
	_ = inf.GetIndexer().Add(b)
	pol := DiscoveredPolicy{
		GVR:  schema.GroupVersionResource{Group: "crd.antrea.io", Version: "v1beta1", Resource: "networkpolicies"},
		Kind: "AntreaNetworkPolicy",
	}
	recs := pacedSnapshot(t, SnapshotResources{Policies: []PolicySnapshot{{Policy: pol, Inf: inf}}}, 1, func() {
		_ = inf.GetIndexer().Delete(b)
		EmitPolicyCRDDelete(pol, b)
	})
	for _, r := range recs {
		if r.Msg == "INITIAL" && r.UID == "uid-b" {
			t.Fatal("INITIAL for deleted uid-b")
		}
	}
	if got := snapshotKeys(t, recs, "AntreaNetworkPolicy"); !reflect.DeepEqual(got, []string{"uid-a"}) {
		t.Errorf("SNAPSHOT keys = %v, want [uid-a]", got)
	}
}
