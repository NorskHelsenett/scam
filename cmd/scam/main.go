package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/NorskHelsenett/scam/internal/collector"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	netinformers "k8s.io/client-go/informers/networking/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
)

// Populated at build time via -ldflags "-X main.version=... -X main.commit=...".
// See Dockerfile and .github/workflows/build-docker.yml.
var (
	version = "dev"
	commit  = "unknown"
)

func main() {
	var (
		kubeconfig  string
		showVersion bool
	)
	defaultKC := ""
	if h := homedir.HomeDir(); h != "" {
		defaultKC = filepath.Join(h, ".kube", "config")
	}
	flag.StringVar(&kubeconfig, "kubeconfig", defaultKC, "path to kubeconfig (ignored in-cluster)")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Parse()
	if showVersion {
		fmt.Printf("scam %s (%s)\n", version, commit)
		return
	}

	// CALLCENTER_URL is resolved after cluster identity detection so
	// the push loop can be started with the fully-configured logger.
	callcenterURL := strings.TrimSpace(os.Getenv("CALLCENTER_URL"))
	// A malformed endpoint is a config error to fail on at boot, not
	// something to retry against forever.
	for name, raw := range map[string]string{"CALLCENTER_URL": callcenterURL, envRorAPIEndpoint: rorEndpoint()} {
		if err := validateEndpointURL(raw); err != nil {
			collector.Log.Error("invalid endpoint configuration", "env", name, "err", err)
			os.Exit(1)
		}
	}

	cfg, err := loadConfig(kubeconfig)
	if err != nil {
		collector.Log.Error("load kube config", "err", err)
		os.Exit(1)
	}
	// Conservative defaults; on very large clusters the initial informer
	// LISTs are throttled by these — raise via env if cache sync is slow.
	cfg.QPS = envFloat32("KUBE_CLIENT_QPS", 5)
	cfg.Burst = envInt("KUBE_CLIENT_BURST", 10)

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		collector.Log.Error("build clientset", "err", err)
		os.Exit(1)
	}

	// Created before identity resolution so a SIGTERM while the
	// kube-system lookup is still retrying ends the process cleanly.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// ---- cluster identity --------------------------------------------------
	// See resolveCluster* helpers below for per-field priority.
	var ror rorIdentity
	if endpoint := rorEndpoint(); endpoint != "" {
		if apikey := resolveRorApiKey(clientset); apikey != "" {
			ror, _ = fetchRorIdentity(endpoint, apikey)
		}
	}

	clusterName := resolveClusterName(ror.Name)
	clusterID := resolveClusterID(func() string {
		return retryClusterID(ctx, func(ctx context.Context) (string, error) {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			ns, err := clientset.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
			if err != nil {
				return "", err
			}
			return string(ns.UID), nil
		}, sleepCtx)
	})
	if clusterID == "" {
		// Only reachable when ctx ended mid-retry: a normal termination.
		collector.Log.Info("shutdown before cluster_id resolved")
		return
	}
	environment := resolveEnvironment(ror.Environment)

	// LineCapture + JSON handler get installed here when CALLCENTER_URL is
	// set so every subsequent log line (informer setup, cache sync, the
	// initial snapshot) is buffered for push. PushLoop itself starts later
	// — once podInf exists — so the ACK-mismatch trigger has a snapshot
	// target to fire.
	//
	// Identity attrs are injected per-record via WithClusterAttrs rather
	// than Logger.With so rorIdentityLoop can swap them when the ROR
	// binding appears or changes after boot.
	logOpts := &slog.HandlerOptions{Level: slog.LevelInfo}
	var pushCapture *collector.LineCapture
	logDst := io.Writer(os.Stdout)
	if callcenterURL != "" {
		pushCapture = &collector.LineCapture{Stdout: os.Stdout}
		logDst = pushCapture
	}
	collector.Log = slog.New(collector.WithClusterAttrs(slog.NewJSONHandler(logDst, logOpts)))
	collector.LogLocal = collector.Log
	if pushCapture != nil {
		// Same stdout lock as the capture, so a LogLocal line can't
		// interleave with a large record being written.
		collector.LogLocal = slog.New(collector.WithClusterAttrs(slog.NewJSONHandler(pushCapture.Direct(), logOpts)))
	}
	collector.SetClusterAttrs(clusterAttrSet(clusterName, clusterID, environment, ror))

	// ---- startup banner ----------------------------------------------------
	printBanner(clusterName, clusterID, environment, ror.Slug, ror.UID, callcenterURL, version, commit)

	dynClient, err := dynamic.NewForConfig(cfg)
	if err != nil {
		collector.Log.Error("build dynamic client", "err", err)
		os.Exit(1)
	}
	discClient, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		collector.Log.Error("build discovery client", "err", err)
		os.Exit(1)
	}

	// Re-resolve the ROR identity in the background so a binding that
	// appears (or is renamed) after boot reaches the emitted records
	// without a restart.
	go rorIdentityLoop(ctx, clientset, clusterID, ror)

	var pushEndpoint string
	if callcenterURL != "" {
		base := strings.TrimRight(callcenterURL, "/")
		pushEndpoint = base + "/api/scam/callcenter"
		// Keep the server's session alive on quiet clusters — without
		// heartbeats, last_push_at only advances when we have actual
		// events to push, so a stable cluster falls out of the live
		// window and disappears from the UI.
		go collector.HeartbeatLoop(ctx, base+"/api/scam/heartbeat", clusterID, version, commit)
	}

	var synced atomic.Bool

	// ---- typed informers ------------------------------------------------
	factory := informers.NewSharedInformerFactoryWithOptions(clientset, 0)

	podInf := factory.Core().V1().Pods()
	_ = podInf.Informer().SetTransform(collector.TrimPod)
	collector.OnEvents(podInf.Informer(), &synced,
		func(event string, newP, oldP *corev1.Pod) { collector.EmitPod(event, newP, oldP) },
		collector.EmitPodDelete,
	)

	// ReplicaSet informer — used only as a lister so PodOwner() can resolve
	// the ReplicaSet → Deployment owner chain. No event handlers needed.
	rsInf := factory.Apps().V1().ReplicaSets()
	_ = rsInf.Informer().SetTransform(collector.TrimReplicaSet)
	collector.Refs.ReplicaSets = rsInf

	svcInf := factory.Core().V1().Services()
	_ = svcInf.Informer().SetTransform(collector.TrimService)
	collector.OnEvents(svcInf.Informer(), &synced,
		func(event string, s, _ *corev1.Service) { collector.EmitService(event, s) },
		collector.EmitServiceDelete,
	)

	esInf := factory.Discovery().V1().EndpointSlices()
	_ = esInf.Informer().SetTransform(collector.TrimEndpointSlice)
	collector.OnEvents(esInf.Informer(), &synced,
		func(event string, es, _ *discoveryv1.EndpointSlice) { collector.EmitEndpointSlice(event, es) },
		collector.EmitEndpointSliceDelete,
	)

	ingInf := factory.Networking().V1().Ingresses()
	_ = ingInf.Informer().SetTransform(collector.TrimIngress)
	_ = ingInf.Informer().AddIndexers(cache.Indexers{collector.BackendIndexName: collector.IngressBackendKeys})
	collector.OnEvents(ingInf.Informer(), &synced,
		func(event string, i, _ *networkingv1.Ingress) {
			collector.EmitIngress(event, i)
			collector.RefreshBackendServices(collector.IngressBackends(i))
		},
		collector.EmitIngressDelete,
	)

	nsInf := factory.Core().V1().Namespaces()
	_ = nsInf.Informer().SetTransform(collector.TrimNamespace)
	collector.OnEvents(nsInf.Informer(), &synced,
		func(event string, ns, _ *corev1.Namespace) { collector.EmitNamespace(event, ns) },
		collector.EmitNamespaceDelete,
	)

	// NetworkPolicy needs a ClusterRole rule added in 0.4.0: probe first
	// so a deployment still on the old RBAC skips it instead of hanging
	// in WaitForCacheSync.
	var npInf netinformers.NetworkPolicyInformer
	npGVR := networkingv1.SchemeGroupVersion.WithResource("networkpolicies")
	if err := collector.ListAllowed(ctx, dynClient, npGVR); err != nil {
		collector.Log.Warn("cannot list networkpolicies; skipping (update the ClusterRole)", "err", err)
	} else {
		npInf = factory.Networking().V1().NetworkPolicies()
		_ = npInf.Informer().SetTransform(collector.TrimNetworkPolicy)
		collector.OnEvents(npInf.Informer(), &synced,
			func(event string, np, _ *networkingv1.NetworkPolicy) { collector.EmitNetworkPolicy(event, np) },
			collector.EmitNetworkPolicyDelete,
		)
	}

	icInf := factory.Networking().V1().IngressClasses()
	_ = icInf.Informer().SetTransform(collector.TrimMeta)
	collector.OnEvents(icInf.Informer(), &synced,
		func(event string, ic, _ *networkingv1.IngressClass) { collector.EmitIngressClass(event, ic) },
		collector.EmitIngressClassDelete,
	)

	// ---- Gateway API + Traefik via dynamic informers ---
	var dynFactory dynamicinformer.DynamicSharedInformerFactory

	gwGVRs := collector.DiscoverGatewayAPI(discClient)
	gwInformers := map[string]cache.SharedIndexInformer{}
	trGVRs := collector.DiscoverTraefik(discClient)
	trInformers := map[string]cache.SharedIndexInformer{}
	policyCRDs := collector.DiscoverPolicyCRDs(discClient)
	var policySnaps []collector.PolicySnapshot

	if len(gwGVRs) > 0 || len(trGVRs) > 0 || len(policyCRDs) > 0 {
		dynFactory = dynamicinformer.NewDynamicSharedInformerFactory(dynClient, 0)
	}
	if len(gwGVRs) > 0 {
		for _, gvr := range gwGVRs {
			inf := dynFactory.ForResource(gvr).Informer()
			_ = inf.SetTransform(collector.TrimUnstructured)
			if collector.IsRouteGVR(gvr) {
				_ = inf.AddIndexers(cache.Indexers{collector.BackendIndexName: collector.RouteBackendKeys})
			}
			collector.OnEvents(inf, &synced,
				func(event string, u, _ *unstructured.Unstructured) {
					collector.EmitGatewayAPI(event, gvr, u)
					if collector.IsRouteGVR(gvr) {
						collector.RefreshBackendServices(collector.RouteBackends(u))
					}
				},
				func(u *unstructured.Unstructured) { collector.EmitGatewayAPIDelete(gvr, u) },
			)
			gwInformers[gvr.String()] = inf
		}
		collector.Refs.GWInformers = gwInformers
		collector.Log.Info("gateway API detected", "resources", collector.GvrStrings(gwGVRs))
	} else {
		collector.Log.Info("gateway API CRDs not installed; skipping")
	}
	if len(trGVRs) > 0 {
		for _, gvr := range trGVRs {
			inf := dynFactory.ForResource(gvr).Informer()
			_ = inf.SetTransform(collector.TrimUnstructured)
			_ = inf.AddIndexers(cache.Indexers{collector.BackendIndexName: collector.TraefikBackendKeys})
			collector.OnEvents(inf, &synced,
				func(event string, u, _ *unstructured.Unstructured) {
					collector.EmitTraefik(event, gvr, u)
					collector.RefreshBackendServices(collector.TraefikBackends(u))
				},
				func(u *unstructured.Unstructured) { collector.EmitTraefikDelete(gvr, u) },
			)
			trInformers[gvr.String()] = inf
		}
		collector.Refs.TRInformers = trInformers
		collector.Log.Info("traefik CRDs detected", "resources", collector.GvrStrings(trGVRs))
	} else {
		collector.Log.Info("traefik CRDs not installed; skipping")
	}
	for _, p := range policyCRDs {
		if err := collector.ListAllowed(ctx, dynClient, p.GVR); err != nil {
			collector.Log.Warn("cannot list policy CRD; skipping (update the ClusterRole)",
				"kind", p.Kind, "resource", p.GVR.String(), "err", err)
			continue
		}
		inf := dynFactory.ForResource(p.GVR).Informer()
		_ = inf.SetTransform(collector.TrimPolicyCRD)
		collector.OnEvents(inf, &synced,
			func(event string, u, _ *unstructured.Unstructured) { collector.EmitPolicyCRD(event, p, u) },
			func(u *unstructured.Unstructured) { collector.EmitPolicyCRDDelete(p, u) },
		)
		policySnaps = append(policySnaps, collector.PolicySnapshot{Policy: p, Inf: inf})
	}
	if len(policySnaps) > 0 {
		collector.Log.Info("policy CRDs watched", "count", len(policySnaps), "detected", collector.PolicyKinds(policyCRDs))
	} else {
		collector.Log.Info("no policy CRDs installed; skipping")
	}

	// ---- start + wait for sync -----------------------------------------
	factory.Start(ctx.Done())
	if dynFactory != nil {
		dynFactory.Start(ctx.Done())
	}

	collector.Refs.Services = svcInf
	collector.Refs.Ingresses = ingInf

	collector.Log.Info("waiting for cache sync")
	syncs := []cache.InformerSynced{
		podInf.Informer().HasSynced,
		rsInf.Informer().HasSynced,
		svcInf.Informer().HasSynced,
		esInf.Informer().HasSynced,
		ingInf.Informer().HasSynced,
		icInf.Informer().HasSynced,
		nsInf.Informer().HasSynced,
	}
	if npInf != nil {
		syncs = append(syncs, npInf.Informer().HasSynced)
	}
	for _, ps := range policySnaps {
		syncs = append(syncs, ps.Inf.HasSynced)
	}
	for _, inf := range gwInformers {
		syncs = append(syncs, inf.HasSynced)
	}
	for _, inf := range trInformers {
		syncs = append(syncs, inf.HasSynced)
	}
	if !cache.WaitForCacheSync(ctx.Done(), syncs...) {
		if ctx.Err() != nil {
			// SIGTERM/SIGINT during sync is a normal termination, not a
			// failure: exit 0 so it isn't counted as a crash.
			collector.Log.Info("shutdown during cache sync")
			return
		}
		collector.Log.Error("cache sync aborted")
		os.Exit(1)
	}

	// ---- initial full-state snapshot -----------------------------------
	// All tracked kinds emitted together inside a SNAPSHOT_BEGIN/_END
	// envelope so SPAM can tombstone whatever lingered from before this
	// process started. SnapshotLoop fires the periodic reconcile.
	rs := collector.SnapshotResources{
		Pods:           podInf,
		Services:       svcInf,
		EndpointSlices: esInf,
		Ingresses:      ingInf,
		IngressClasses: icInf,
		Namespaces:     nsInf,
		NetPolicies:    npInf,
		GatewayAPI:     collector.BuildDynamicSnapshots(gwGVRs, gwInformers),
		Traefik:        collector.BuildDynamicSnapshots(trGVRs, trInformers),
		Policies:       policySnaps,
	}
	// Open the live-event gate before emitting the initial snapshot, not
	// after: an event landing while the snapshot is being written is then
	// streamed (at worst duplicating a snapshot line for the same object
	// state) instead of being dropped until the next reconcile. The
	// periodic reconcile snapshot has always interleaved with live events
	// the same way.
	//
	// PushLoop starts before the init snapshot, not after: a large
	// cluster's snapshot is bigger than the push buffer, so it has to
	// drain while being written. SnapshotPace makes the snapshot wait
	// for the loop to catch up (bounded; see LineCapture.WaitForRoom).
	// The ACK-mismatch trigger reconciles against the now-synced caches,
	// covering every tracked kind.
	var pushDone chan struct{}
	if pushCapture != nil {
		collector.SnapshotPace = func(deadline time.Time) bool {
			return pushCapture.WaitForRoom(ctx, deadline)
		}
		pushDone = make(chan struct{})
		go func() {
			defer close(pushDone)
			collector.PushLoop(ctx, pushEndpoint, pushCapture, collector.ReconcileTrigger(rs))
		}()
	}

	synced.Store(true)
	collector.EmitFullSnapshot(rs, "init")
	collector.Log.Info("streaming events")
	go collector.SnapshotLoop(ctx, rs)

	<-ctx.Done()
	collector.Log.Info("shutdown")
	if pushDone != nil {
		// Let the push loop's final flush finish; returning from main
		// would kill it mid-request. It bounds itself by
		// ShutdownFlushTimeout; the extra second covers the handoff.
		select {
		case <-pushDone:
		case <-time.After(collector.ShutdownFlushTimeout + time.Second):
			collector.LogLocal.Warn("shutdown: push flush did not finish in time")
		}
	}
}

// validateEndpointURL accepts an empty value (feature disabled) or an
// absolute http(s) URL with a host. Plain http is allowed: in-cluster
// SPAM and ROR endpoints are commonly reached over http.
func validateEndpointURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("missing host")
	}
	return nil
}

const (
	clusterIDRetryMin = 1 * time.Second
	clusterIDRetryMax = 1 * time.Minute
)

// retryClusterID calls fetch until it yields the kube-system UID,
// backing off from clusterIDRetryMin to clusterIDRetryMax and logging
// every failure. cluster_id is the join key on every record and the
// heartbeat session key, so running without it is not an option; a
// transient API error at boot must not leave it empty for the life of
// the process. Returns "" only when ctx ends first. wait sleeps for d
// and reports false if ctx ended.
func retryClusterID(ctx context.Context, fetch func(context.Context) (string, error), wait func(context.Context, time.Duration) bool) string {
	delay := clusterIDRetryMin
	for attempt := 1; ; attempt++ {
		uid, err := fetch(ctx)
		if err == nil && uid != "" {
			if attempt > 1 {
				collector.Log.Info("cluster_id resolved", "attempts", attempt)
			}
			return uid
		}
		if err == nil {
			err = errors.New("kube-system namespace has no uid")
		}
		collector.Log.Warn("cluster_id: kube-system lookup failed, retrying",
			"attempt", attempt, "retry_in", delay, "err", err)
		if !wait(ctx, delay) {
			return ""
		}
		delay = min(delay*2, clusterIDRetryMax)
	}
}

// sleepCtx waits d, returning false if ctx ends first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// rorSlug is included as a separate banner line (when non-empty) so an
// operator can tell at a glance whether the ROR binding succeeded \u2014
// cluster_id is always the kube-system UID now and won't reveal that.
func printBanner(clusterName, clusterID, environment, rorSlug, rorUID, callcenter, version, commit string) {
	title := "SCAM \u2014 SPAM Cluster Agent Metadata"
	lines := []string{
		fmt.Sprintf("version:     %s (%s)", version, commit),
		fmt.Sprintf("cluster:     %s", clusterName),
		fmt.Sprintf("cluster_id:  %s", clusterID),
		fmt.Sprintf("environment: %s", environment),
	}
	if rorSlug != "" {
		lines = append(lines, fmt.Sprintf("ror_slug:    %s", rorSlug))
	}
	// Only worth a line once it diverges from the slug (i.e. after ROR's
	// identifier migration) \u2014 that's the UID SPAM matches ACL grants by.
	if rorUID != "" && rorUID != rorSlug {
		lines = append(lines, fmt.Sprintf("ror_uid:     %s", rorUID))
	}
	lines = append(lines, fmt.Sprintf("callcenter:  %s", callcenter))

	maxW := utf8.RuneCountInString(title)
	for _, l := range lines {
		if w := utf8.RuneCountInString(l); w > maxW {
			maxW = w
		}
	}

	hr := strings.Repeat("\u2500", maxW+2)
	pad := func(s string) string {
		return s + strings.Repeat(" ", maxW-utf8.RuneCountInString(s))
	}

	fmt.Fprintf(os.Stderr, "\u250c%s\u2510\n", hr)
	fmt.Fprintf(os.Stderr, "\u2502 %s \u2502\n", pad(title))
	fmt.Fprintf(os.Stderr, "\u251c%s\u2524\n", hr)
	fmt.Fprintf(os.Stderr, "\u2502 %s \u2502\n", pad(""))
	for _, l := range lines {
		fmt.Fprintf(os.Stderr, "\u2502 %s \u2502\n", pad(l))
	}
	fmt.Fprintf(os.Stderr, "\u2514%s\u2518\n", hr)
}

// resolveClusterName priority:
//  1. ROR cluster object's display name (when fetched)
//  2. CLUSTER_NAME env var (set in helm chart) — may be empty if unset
func resolveClusterName(rorName string) string {
	if rorName != "" {
		return rorName
	}
	return os.Getenv("CLUSTER_NAME")
}

// resolveClusterID priority:
//  1. CLUSTER_ID env var (explicit override)
//  2. kube-system namespace UID — the Kubernetes-canonical
//     "this install" fingerprint (k8s.cluster.uid); stable for the
//     cluster's lifespan and the join key SPAM uses across sources.
//
// The ROR slug is intentionally *not* part of this chain — it's ROR
// binding metadata, not cluster identity, and is emitted separately
// under ror_metadata.cluster_id.
//
// kubeSystemUID is a thunk so the API call is skipped when CLUSTER_ID
// already satisfies the lookup.
func resolveClusterID(kubeSystemUID func() string) string {
	if v := strings.TrimSpace(os.Getenv("CLUSTER_ID")); v != "" {
		return v
	}
	return kubeSystemUID()
}

// resolveEnvironment priority:
//  1. ROR cluster object's environment field (when fetched successfully)
//  2. ENVIRONMENT env var — may be empty if unset
func resolveEnvironment(rorEnv string) string {
	if rorEnv != "" {
		return rorEnv
	}
	return os.Getenv("ENVIRONMENT")
}

// envFloat32 / envInt parse positive numeric tuning overrides from the
// environment; unset, invalid, or non-positive values yield the default.
func envFloat32(name string, def float32) float32 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 32)
	if err != nil || v <= 0 {
		collector.Log.Warn("invalid env override, using default", "name", name, "value", raw, "default", def)
		return def
	}
	return float32(v)
}

func envInt(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		collector.Log.Warn("invalid env override, using default", "name", name, "value", raw, "default", def)
		return def
	}
	return v
}

func loadConfig(kubeconfig string) (*rest.Config, error) {
	if c, err := rest.InClusterConfig(); err == nil {
		return c, nil
	}
	if kubeconfig == "" {
		return nil, fmt.Errorf("no in-cluster config and no kubeconfig given")
	}
	return clientcmd.BuildConfigFromFlags("", kubeconfig)
}
