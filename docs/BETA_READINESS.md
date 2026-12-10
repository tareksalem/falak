# Falak — Honest Beta-Readiness Assessment

_Last updated: 2026-09-06 (Session 22). This is a candid engineering assessment of
what stands between the current `falak-v1` branch and a **public beta** — not a
marketing checklist. "Beta" here means: a stranger can install it, run a small
cluster, deploy real apps, and not hit data-loss or silent-wrong-behavior; rough
edges and missing features are acceptable, silent incorrectness is not._

Legend: 🟢 works (verified) · 🟡 exists, needs hardening/verification · 🔴 missing/blocker

---

## 1. What actually works today (verified this session)
- 🟢 Multi-node cluster: libp2p host, PSK + PKI two-step auth, gossip, delta sync + convergence burst (O13).
- 🟢 Capsule placement via gravity scoring; multi-replica anti-affinity spread across nodes (O9/O10/O16).
- 🟢 CRIU snapshot **capture + fast restore** on a single node (O7), with rootful Podman.
- 🟢 Crash detection → re-election → restore; single-winner election, no split-brain (O2–O6, O14/O14c).
- 🟢 Host-port publishing across cold start, capture, restore, and gossiped nodes (O15/O16).
- 🟡 Snapshot **replication** K-copies (O11) — just fixed (O19); **needs live re-verification** (Step 6).
- 🟡 Service mesh (VXLAN-over-libp2p, link-local DNS, TCP/UDP proxies, SWRR/blue-green/static strategies) — code complete, **not stress-tested this cycle**.
- 🟡 Graceful drain, SWIM health, phonebook, reconnector — work, but see churn issues below.

---

## 2. Blockers for beta (must fix — correctness / trust)
- 🔴 **CLI ↔ daemon API is plaintext** (`--insecure` everywhere; mTLS scaffold exists in `api/auth/mtls.go` but isn't the default path). Beta needs TLS on by default with a sane bootstrap, or an explicit localhost-only bind. Shipping a control API in the clear is not acceptable for "public."
- 🔴 **No API authn/authz** beyond the cluster PSK: no bearer tokens, no scopes/roles. Anyone who can reach `:9090` controls the cluster. Needs at least token auth for beta.
- 🟡→🔴 **O17 multi-replica FSM** (being fixed now): capsule-level FSM can't represent N replicas; it limps via a redundant mirror. In flight.
- 🔴 **O18 double-win / partition-heal**: two nodes committing the same replica is invisible to both the FSM and last-writer-wins `AssignReplica`. Needs a binding epoch/generation + a reconcile pass (detect `bound > desired` → yield loser). This is a real correctness gap under partitions — beta-blocking for a "distributed" product.
- 🔴 **Rootful-Podman + CRIU is a hard operational constraint.** Snapshots require the rootful socket and root daemon; rootless silently degrades to cold-start-every-time. Beta must either document this loudly as a requirement or make the no-snapshot path a first-class supported mode.
- 🟡 **Provider is reservation-blind**: gravity doesn't subtract in-flight placements, so rapid distinct-capsule deploys herd onto one node (seen live — 4 capsules all to node1). Needs pending-reservation accounting before beta or placement looks broken.

---

## 3. Known bugs / rough edges to close
- 🟡 **O1 phonebook convergence flake** under `-race` (`expected N got N-1`) — pre-existing integration-test flakiness; needs root-cause or quarantine before we claim a green suite.
- 🟡 **Ghost-node churn after restart**: wiping a node and restarting with a new key leaves stale prior identities that must quarantine out (self-heals, but noisy and confusing). Consider identity persistence or faster ghost eviction.
- 🟡 **O13 burst-sync unauth noise**: "rejected sync request from unauthenticated peer" spam during the join window; back off peers that reject as unauth.
- 🟡 `runtime/podman` live-socket test maps SIGKILL exit → Failed (pre-existing known failure).
- 🟡 Snapshot GC/TTL, `MaxPerCapsule` eviction, and standby-pin correctness — exist, need explicit verification.

---

## 4. Missing features expected of a beta orchestrator
- 🔴 **Persistent storage / volumes** for stateful capsules — not implemented. Big gap for real apps; at minimum host-path/named volumes.
- 🔴 **Packaging & operations**: no install artifacts (deb/rpm/OCI image), no systemd unit, no `make install`, config is all flags (no config file). A beta user shouldn't `go build` and `scp`.
- 🔴 **CLI restructure** (in progress): daemon/node/`--node` overload is confusing; needs the production command tree before public exposure.
- 🟡 **API hardening**: rate limiting, audit log, OpenAPI/reference docs, consistent error model, pagination on list endpoints.
- 🟡 **Observability**: no Prometheus/metrics endpoint, no daemon health/readiness endpoint, no tracing. Operators can't see inside a beta cluster.
- 🟡 **Ingress / external access story**: only per-replica host ports (NodePort-ish). No documented way to expose a service to the outside world cleanly.
- 🟡 **Autoscaling** (scaling monitor exists) and **rolling updates** (exist) — need real verification at scale.
- 🟡 **Multi-cluster isolation** — tested historically; re-verify for beta.

---

## 5. Testing & release hygiene
- 🔴 **Green CI**: the `-race` suite has a known flaky package (node integration / O1). Beta needs a reliably-green pipeline.
- 🔴 **Soak / chaos**: no long-running or fault-injection tests (kill-node loops, partition, disk-full, socket loss). The bugs found this session (O15/O16/O19) were all found by hand — that's a coverage signal.
- 🟡 **Upgrade path**: no daemon rolling-upgrade or state-migration test; capsule store has schema migrations (good) but no end-to-end upgrade test.
- 🔴 **Docs for humans**: install guide, concepts (capsule/orbit/gravity/snapshot), quickstart, API reference, troubleshooting. Today docs are internal (`.claude/`, `BUGS.md`, `RETEST.md`). A public beta needs a real README + getting-started.
- 🟡 **Spec stability**: CUE `#Capsule` schema and the gRPC/proto API need a documented compatibility promise for beta (even "no promises during beta" is a stated promise).

---

## 6. Suggested minimal path to a credible beta
1. **Correctness first**: land O17 (in progress); do O18 (binding epoch + reconcile); add reservation-aware gravity.
2. **Security baseline**: TLS-by-default (or localhost-bind default) + token auth for the API.
3. **Operability**: config file + systemd unit + `make install` + an OCI image; document the rootful-Podman/CRIU requirement prominently.
4. **CLI restructure** (proposal in flight) so the surface is coherent.
5. **Observability**: a metrics endpoint + daemon health endpoint.
6. **Green + soak**: de-flake the suite; add a kill-node/partition soak test.
7. **Docs**: README + quickstart + concepts + the RETEST guide generalized into a user guide.
8. _(Post-beta acceptable)_: persistent volumes, ingress, autoscaling polish, multi-arch.

**Honest one-liner:** the distributed core (placement, election, snapshots, mesh)
is genuinely working and impressive, but it is **not yet safe for strangers**:
the API is unauthenticated and plaintext, partitions can double-place, and there
is no packaging, docs, or observability. Those — not new features — are the real
gap to beta.
