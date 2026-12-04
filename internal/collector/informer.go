package collector

import (
	"sort"
	"sync/atomic"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
)

// OnEvents registers Add, Update, and Delete handlers on inf that gate on
// synced (dropping events during the initial sync window), type-assert to T,
// and dispatch through the callbacks.
func OnEvents[T any](inf cache.SharedIndexInformer, synced *atomic.Bool,
	addUpdate func(event string, newObj, oldObj T),
	del func(T),
) {
	var zero T
	_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if !synced.Load() {
				return
			}
			if t, ok := obj.(T); ok {
				addUpdate("ADD", t, zero)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			if !synced.Load() {
				return
			}
			newT, ok := newObj.(T)
			if !ok {
				return
			}
			oldT, _ := oldObj.(T)
			addUpdate("UPDATE", newT, oldT)
		},
		DeleteFunc: func(obj any) {
			if !synced.Load() {
				return
			}
			t, ok := extractDeleted[T](obj)
			if !ok {
				return
			}
			del(t)
		},
	})
}

func extractDeleted[T any](obj any) (T, bool) {
	if t, ok := obj.(T); ok {
		return t, true
	}
	if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		if t, ok := tomb.Obj.(T); ok {
			return t, true
		}
	}
	var zero T
	return zero, false
}

// DumpSorted emits the initial snapshot for a single kind: sort, walk, emit,
// log the counts.
//
// current re-reads each item just before it is emitted. A paced snapshot
// can take minutes (see snapshotPaceBudget), during which the list goes
// stale: emitting a listed object that was deleted meanwhile would
// resurrect it in SPAM after its live DELETE. current returns the cached
// object as it is now, or false if it is gone or was replaced (new UID);
// nil means emit the listed item as is.
func DumpSorted[T any](kind string, items []T, less func(a, b T) bool, current func(T) (T, bool), emit func(T) int) {
	sort.Slice(items, func(i, j int) bool { return less(items[i], items[j]) })
	emitted, gone := 0, 0
	for _, it := range items {
		paceSnapshot()
		if current != nil {
			cur, ok := current(it)
			if !ok {
				gone++
				continue
			}
			it = cur
		}
		emitted += emit(it)
	}
	Log.Info("initial snapshot", "kind", kind, "cached", len(items), "emitted", emitted, "gone", gone)
}

// snapshotKind writes one kind's part of a full snapshot: an INITIAL per
// cached object (re-read before emitting, see DumpSorted), then the
// SNAPSHOT key list from a fresh read of the cache taken after the
// INITIALs. The fresh read matters because SPAM tombstones every row of
// the kind missing from the key list: an object added while the
// snapshot was paced already went out as a live ADD and must be listed,
// and one deleted meanwhile is left out, its live DELETE having
// tombstoned it already.
func snapshotKind[T metav1.Object](snapshotID, kind, targetKind string, idx cache.Indexer,
	less func(a, b T) bool, emit func(T) int, keys func([]T) []string,
) {
	DumpSorted(kind, indexerList[T](idx), less, currentIn[T](idx), emit)
	emitSnapshotKeys(snapshotID, targetKind, keys(indexerList[T](idx)))
}

// indexerList returns the informer cache's objects of type T.
func indexerList[T any](idx cache.Indexer) []T {
	objs := idx.List()
	out := make([]T, 0, len(objs))
	for _, o := range objs {
		if t, ok := o.(T); ok {
			out = append(out, t)
		}
	}
	return out
}

// currentIn re-reads an object from idx by its cache key (namespace/name,
// or name when cluster-scoped). An object that is gone, or whose UID
// changed (deleted and recreated under the same name), reports false;
// the recreated one is not in this snapshot's list and its live ADD
// already carried it.
func currentIn[T metav1.Object](idx cache.Indexer) func(T) (T, bool) {
	return func(o T) (T, bool) {
		var zero T
		key := o.GetName()
		if ns := o.GetNamespace(); ns != "" {
			key = ns + "/" + key
		}
		obj, ok, err := idx.GetByKey(key)
		if err != nil || !ok {
			return zero, false
		}
		t, ok := obj.(T)
		if !ok || t.GetUID() != o.GetUID() {
			return zero, false
		}
		return t, true
	}
}
