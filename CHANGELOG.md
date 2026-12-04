# Changelog

All notable changes to this project are documented here.

**How releases work:** the top `## [X.Y.Z]` entry below is the *next*
release. Bump it (and write the notes) in a PR; when that PR merges to
`main`, CI tags `vX.Y.Z` and publishes the GitHub Release using this
section as the notes, plus the matching image and Helm chart. You never
create tags by hand.

## [0.4.0] - 2026-12-04

### Features

- Security posture on Container records: `security_context` (privileged,
  privilege escalation, run-as-non-root/user/group, read-only root
  filesystem, capabilities, seccomp, AppArmor, procMount, SELinux type),
  `host_ports`, and `pod_security` (service account and token automount,
  host network/PID/IPC/users, pod security context, sysctls, hostPath
  volumes). Unset settings are omitted so they stay distinct from `false`.
- Allowlisted `annotations` on Service, Ingress, Gateway, routes, Traefik
  routes and the new kinds. The default list covers the NHN publishing
  annotations from docs.nhn.no (`ipam.vitistack.io/zone`,
  `securitypolicies.vitistack.io/*`, `gatewayapi-operator.vitistack.io/*`,
  `dns.nhn.no/*`, `cert-manager.io/*`, AKO/AVI) plus nginx/Traefik ingress
  and cloud LB keys. Extend with `SCAM_ANNOTATION_PREFIXES`.
- New record kinds: `Namespace` (Pod Security Admission labels) and
  `NetworkPolicy` (with `denies_all_ingress` / `denies_all_egress`).
- New generic policy CRD kinds, watched when installed: Antrea and Cilium
  network policies, AKO `HostRule` / `HTTPRule` / `L4Rule` (WAF, access
  datascripts), Envoy Gateway `SecurityPolicy` / `ClientTrafficPolicy`,
  and `BackendTLSPolicy`. `spec` is passed through verbatim.
- Service records gain `load_balancer_class`,
  `load_balancer_source_ranges` and `external_traffic_policy`; Gateway
  listeners gain `tls_mode`, `certificate_refs` and `allowed_routes_from`.
- The heartbeat reports delivery health: `push_buffer_records`,
  `push_buffer_bytes`, `push_dropped_total`, `push_rejected_total`,
  `push_consecutive_failures` and `last_push_success_unix`. These fields
  are additive.

### Changes

- Push batches are capped at 4 MiB as well as 2,000 records, to stay
  under SPAM's 10 MiB request limit now that records can carry policy
  specs.
- NetworkPolicy and policy CRDs are probed with a one-item list before
  they are watched; if the ClusterRole doesn't grant them the agent logs
  a warning and skips them instead of hanging in cache sync.

### Fixes

- Shutdown no longer cuts off the final push: `main` waits for the push
  loop's last flush (bounded by the 10s shutdown flush timeout). A
  SIGTERM during cache sync or the cluster_id lookup now exits 0 instead
  of 1.
- Push backoff grows as intended (30s, 1m, 2m, 4m, then 5m). It used to
  count itself down to zero and restart at 30s on every retry.
- Buffer overflow is no longer silent. Dropped records are counted and
  logged, and a reconcile snapshot is fired once the buffer drains
  (subject to the cooldown). The buffer is bounded by bytes (24 MiB) as
  well as records (now 20,000).
- The startup snapshot no longer overruns the buffer on large clusters.
  The push loop starts before the snapshot, a full batch wakes it at once
  instead of at the next 30s tick, and the snapshot waits for the buffer
  to drain (at most 2 minutes per snapshot, and never while the push loop
  is backing off).
- A record SPAM refuses (400 or 413) no longer blocks the queue forever:
  the batch is bisected, the bad record is dropped with an error log, and
  the rest are delivered in order. 5xx and network errors are still
  retried.
- cluster_id is retried with backoff (1s up to 1m) until the kube-system
  lookup succeeds. A transient API error at boot used to leave it empty
  for the life of the process.
- A ROR refresh whose `/v1/clusters` lookup fails no longer blanks the
  cluster name and environment: for the same cluster UID, the previous
  values are kept.
- A paced snapshot no longer works from a stale list. Each object is
  re-read from the informer cache just before its INITIAL is written:
  one deleted (or recreated with a new UID) in the meantime is skipped,
  and an updated one is sent as it is now. The SNAPSHOT key list is taken
  from a fresh read after the INITIALs, so objects added meanwhile (already
  sent as live ADDs) are not tombstoned. A deleted object can no longer be
  resurrected by an INITIAL arriving after its DELETE.
- `snapshot_type: "init"` is sent at most once per process. Every other
  snapshot, including the overflow reconcile, is `"reconcile"`, which SPAM
  relies on to reset its ACK watermark only on a real restart.
- Container records no longer lose the `registry` when the image spec
  names no registry but has a dot further down the path
  (`org/sub.team/app`): the registry is now detected from the first path
  component only, and the repo is taken from the resolved imageID.
- Traefik `hosts` no longer drops a `HostRegexp` whose pattern contains
  a `)` (such as `example\.(com|org)`), and now also reads
  `HostSNIRegexp` and Traefik v2 double-quoted arguments.
- Gateway API backend `weight` keeps an explicit `0` (backend disabled)
  instead of omitting it, which read as the default weight 1.

### Upgrade notes

- Upgrade SPAM first, to a build with SPAM #183 and #184. Older SPAM
  rejects the new kinds (harmless, but counted as rejected) and answers
  every restart and every quiet period with needless reconcile snapshots.
- The ClusterRole gains `networkpolicies` and the policy CRD groups.
  Update it with the image (the Helm chart does this).

### Build

- Upgrade Go to 1.27.4 (`go.mod`, Docker base image, devcontainer).
- Upgrade `github.com/NorskHelsenett/ror` to v1.26.8 and the Kubernetes
  client libraries (`k8s.io/api`, `apimachinery`, `client-go`) to v0.37.3,
  plus all indirect dependencies. `k8s.io/kube-openapi` is held at the
  revision ror requires: newer revisions move to `structured-merge-diff/v7`,
  which `apimachinery` v0.37 does not build against.

### CI

- New `Test` workflow: gofmt, `go vet` and `go test -race` on every PR and
  on main. The suite includes a fake SPAM that applies SPAM's ingest and
  ACK rules, before and after SPAM #184.
- Bump pinned actions to their latest releases (`actions/checkout` v7,
  `azure/setup-helm` v5, `docker/*` v4–v7); `docker/metadata-action` is
  now pinned by SHA too. These run on Node 24.
- Disable the build-push job summary and build-record upload, which call
  GitHub-only APIs, so image builds behave the same on Forgejo.

### Maintenance

- CI installs a pinned, checksum-verified yq instead of the `latest`
  release before it rewrites and pushes the Helm chart.
- The Helm chart declares `license: MIT`.
- Tests for the KUBE_CLIENT_QPS/BURST and ROR_REFRESH_INTERVAL parsing.
- `UInt32` is renamed `Int32` to match the signed type it returns.

## [0.3.0] - 2026-06-17

### Features

- Agent health heartbeat: the periodic liveness heartbeat now carries a
  self-metrics report — version, commit, Go version, uptime, goroutines,
  heap/RSS memory, cumulative CPU seconds, and GC stats — so the fleet can
  be observed (totals, memory/CPU usage, version spread) and outlier
  agents spotted across many clusters. Cadence is `HEARTBEAT_INTERVAL`
  (default 5m). The body is additive, so older SPAM ignores the new
  fields; it keeps keying the session on the kube-system `cluster_id`.

## [0.2.0] - 2026-06-16

### Features

- ROR `cluster_uid` now carries the cluster's real ROR UUID, resolved from
  `/v2/self` `user.uid`, kept distinct from the human-readable slug in
  `cluster_id`.

### Build

- Upgrade `github.com/NorskHelsenett/ror` to v1.19.4 and the Go base image
  to 1.26.4.

### CI

- CHANGELOG-driven releases: merging a version bump to `main` tags and
  publishes the release; the shared reusable build powers both dev and
  release image builds.
- PR guard (`changelog-check`): every PR into `main` must add a new,
  unreleased `## [X.Y.Z]` section, so a release tag can never be
  overwritten or silently skipped.
