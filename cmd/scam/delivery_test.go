package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestRetryClusterID(t *testing.T) {
	t.Run("retries with backoff until resolved", func(t *testing.T) {
		calls := 0
		fetch := func(context.Context) (string, error) {
			calls++
			switch calls {
			case 1:
				return "", errors.New("connection refused")
			case 2:
				return "", nil // answered without a uid
			case 3:
				return "", errors.New("timeout")
			}
			return "kube-uid-test", nil
		}
		var waits []time.Duration
		wait := func(_ context.Context, d time.Duration) bool { waits = append(waits, d); return true }

		if got := retryClusterID(context.Background(), fetch, wait); got != "kube-uid-test" {
			t.Fatalf("got %q", got)
		}
		if want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}; !reflect.DeepEqual(waits, want) {
			t.Errorf("waits = %v, want %v", waits, want)
		}
	})

	t.Run("backoff is capped", func(t *testing.T) {
		calls := 0
		fetch := func(context.Context) (string, error) {
			calls++
			if calls > 10 {
				return "kube-uid-test", nil
			}
			return "", errors.New("down")
		}
		var last time.Duration
		wait := func(_ context.Context, d time.Duration) bool { last = d; return true }
		retryClusterID(context.Background(), fetch, wait)
		if last != clusterIDRetryMax {
			t.Errorf("last wait = %v, want cap %v", last, clusterIDRetryMax)
		}
	})

	t.Run("first try succeeds without waiting", func(t *testing.T) {
		wait := func(context.Context, time.Duration) bool { t.Fatal("unexpected wait"); return false }
		got := retryClusterID(context.Background(), func(context.Context) (string, error) { return "kube-uid-test", nil }, wait)
		if got != "kube-uid-test" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("cancel ends the retry with empty", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		fetch := func(context.Context) (string, error) { return "", errors.New("down") }
		if got := retryClusterID(ctx, fetch, sleepCtx); got != "" {
			t.Fatalf("got %q, want empty after cancel", got)
		}
	})
}

func TestMergeRorIdentity(t *testing.T) {
	prev := rorIdentity{UID: "uid-a", Slug: "slug-a", Name: "Cluster A", Environment: "prod"}
	cases := []struct {
		name      string
		prev      rorIdentity
		fetched   rorIdentity
		clusterOK bool
		want      rorIdentity
	}{
		{
			name:      "full lookup replaces",
			prev:      prev,
			fetched:   rorIdentity{UID: "uid-a", Slug: "slug-a2", Name: "Cluster A renamed", Environment: "qa"},
			clusterOK: true,
			want:      rorIdentity{UID: "uid-a", Slug: "slug-a2", Name: "Cluster A renamed", Environment: "qa"},
		},
		{
			name:      "full lookup may legitimately clear a field",
			prev:      prev,
			fetched:   rorIdentity{UID: "uid-a", Slug: "slug-a", Name: "Cluster A"},
			clusterOK: true,
			want:      rorIdentity{UID: "uid-a", Slug: "slug-a", Name: "Cluster A"},
		},
		{
			name: "partial lookup keeps name, env and slug",
			prev: prev,
			// fetchRorIdentity falls back to the self name as slug.
			fetched:   rorIdentity{UID: "uid-a", Slug: "self-name"},
			clusterOK: false,
			want:      prev,
		},
		{
			name:      "partial lookup for another cluster does not carry fields over",
			prev:      prev,
			fetched:   rorIdentity{UID: "uid-b", Slug: "self-b"},
			clusterOK: false,
			want:      rorIdentity{UID: "uid-b", Slug: "self-b"},
		},
		{
			name:      "partial lookup with nothing before",
			prev:      rorIdentity{},
			fetched:   rorIdentity{UID: "uid-a", Slug: "self-name"},
			clusterOK: false,
			want:      rorIdentity{UID: "uid-a", Slug: "self-name"},
		},
		{
			name:      "zero result (self failed) keeps prev",
			prev:      prev,
			fetched:   rorIdentity{},
			clusterOK: false,
			want:      prev,
		},
		{
			name:      "zero result with nothing before stays zero",
			prev:      rorIdentity{},
			fetched:   rorIdentity{},
			clusterOK: false,
			want:      rorIdentity{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mergeRorIdentity(tc.prev, tc.fetched, tc.clusterOK); got != tc.want {
				t.Errorf("merge = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestSleepCtx(t *testing.T) {
	if !sleepCtx(context.Background(), time.Millisecond) {
		t.Error("want true after the wait")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepCtx(ctx, time.Hour) {
		t.Error("want false when ctx is done")
	}
}
