# Falak — Public Beta Roadmap

Actionable plan to take `falak-v1` to a **public beta**. Companion to
[`BETA_READINESS.md`](./BETA_READINESS.md) (the honest assessment) — this doc turns
that assessment into architecture + tasks + progress tracking.

**Status legend:** ⬜ not started · 🔄 in progress · ✅ done · ⏸ deferred (post-beta)
Each task links its design plan (`.claude/plans/*.md`, local-only) or bug id
(`docs/BUGS.md`) where one exists.

**Milestones are ordered most-important → least-important** — this list _is_ the
priority. Do them roughly top-to-bottom; the four marked **blocker** gate the beta.

## Milestone summary (in priority order)

| # | Milestone | Theme | Status | Gate to beta |
|---|---|---|---|---|
| M0 | In-flight correctness | finish this session's fixes | 🔄 | **yes (blocker)** |
| M1 | Correctness & HA safety | partitions, placement fairness | ⬜ | **yes (blocker)** |
| M2 | Security baseline | TLS + token auth | 🔄 built; smoke test pending | **yes (blocker)** |
| M3 | Testing & release hygiene | green + soak (proves M0–M2) | ⬜ | **yes (blocker)** |
| M4 | Operability & CLI | command tree + packaging (can install?) | 🔄 | yes |
| M5 | Docs | user-facing docs (can learn it?) | ⬜ | yes |
| M6 | Observability | metrics + health endpoints | ⬜ | wanted |
| M7 | Storage | persistent volumes | ⬜ | wanted (can ship stateless-first) |
| P | Post-beta | ingress, autoscale, dashboard | ⏸ | no |

_Why this order:_ correctness first (M0/M1) — never ship wrong behavior; then
security (M2) — a public endpoint must not be trivially owned; then testing (M3) —
it proves M0–M2 hold and stops regressions; then the ship-ability basics, install
(M4) and docs (M5); observability (M6) matters but basic logging degrades OK for a
beta; storage (M7) is a big feature a beta can ship without (stateless-first, with
volumes flagged as coming).

Carried over from `.claude/PROGRESS.md` "Next Steps" (pre-beta backlog): **storage
module** → M7, **bearer tokens + scopes** → M2, **API hardening (rate-limit, audit,
OpenAPI)** → M2/M6, **web dashboard** → Post-beta, **auth-hardening tests** → M3,
**macOS/Windows VM manager** → Post-beta.

---

## M0 — In-flight correctness (finish what's open)
_Goal: no known incorrectness in the single-cluster happy path + this session's fixes verified._

- ✅ O15 — host-port re-published across snapshot restore. (commit 4f1913d)
- ✅ O16 — full runtime config (ports, health, etc.) survives gossip. (4f1913d; live-verified)
- ✅ O19 — snapshot replication transfers the single-file archive. (ebc392c)
- 🔄 O17 — capsule FSM as a disciplined rollup for multi-replica. [`multireplica-fsm-rollup.md`]
- ⬜ Live re-verify O19 (RETEST Step 6): archive present on ≥2 nodes; `transfer: received snapshot`, no shortfall.
- ⬜ Live re-verify O14/O14c (RETEST Step 5) + O5b (Step 7) on the current binary.

## M1 — Correctness & HA safety  ← **beta blocker**
_Goal: safe under partitions and honest placement. Architecture: per-replica binding is
the source of truth (`ReplicaState`); make it authoritative and fair._

- 🔄 **O18 double-win / partition-heal** — binding epoch. Monotonic per-(capsule,replica)
  epoch leads the binding comparator; frozen at win, mirrored identically, detected via
  epoch-aware `MergeReplica`, resolved via the O14c yield (loser stops through the O2
  ignore-set). Group-claim epoch fast-follow landed too. **DONE + code-review-hardened**
  (6 findings resolved), unit-tested. ✅ Reconcile **backstop** landed: a low-frequency
  jittered, batched loop in `CapsuleHandler` re-announces held bindings through the same
  status→`MergeReplica` seam, so a quiescent post-heal mesh still resolves a double-win
  (primary + backstop share one comparator → cannot disagree). Plans:
  `o18-binding-epoch.md`, `o18-reconcile-backstop.md`.
- ✅ **Reservation-aware gravity** (commit a579d82). `node/reservation.Tracker` reserves the
  capsule's requested CPU/mem on local ElectionWon, releases on Running (double-count guard)
  + terminal outcomes, TTL backstop; provider subtracts live reservations from free headroom
  at the gravity read seam. Stops the burst-herding onto one node.
- 🔄 Snapshot GC/TTL + `MaxPerCapsule` eviction + standby-pin. ✅ The store's eviction
  primitives (`EvictExpired`, `EvictOverCap`, pinned-standby protection) are now driven by
  a periodic `snapshot.Collector` wired into the node (TTL sweep + per-capsule cap trim +
  on-disk archive reclamation; in-use/pinned protected). Previously dead code — nothing
  called them, so snapshots grew unbounded. Unit-tested (GC sweep, over-cap, protection,
  start/stop). ⬜ Remaining: a live check on a real daemon (disk actually bounded over time).
- 🔄 De-flake / root-cause **O1** phonebook convergence (`expected N got N-1`). ✅ Root-caused:
  the delta-sync watermark (`lastSync`) was keyed per-**cluster** and advanced to the responding
  peer's "now" on every sync, while the burst loop round-robins peers — so a member a node missed
  (push failed + full-sync predated the peer knowing it) was silently filtered out of all later
  deltas until an unrelated `LastSeen` bump re-included it. Fixed by keying the watermark per
  **(cluster, peer)** (`node/sync/syncer.go`); this also closes a latent cross-peer clock-skew
  drop. Deterministic regression test (`lastsync_test.go`) fails on the old keying, passes on the
  fix. ✅ Slow lane verified green over repeats: 3-node ×8, 5-node ×8, 10-node ×3 all PASS
  (plus the env-gated fast harness `TestConvergence{3,5}Node_FlakeHunt` 60×/40× clean).
- 🔄 Ghost-node churn. ✅ Fixed anti-entropy **resurrection**: after a node SWIM-removed a
  dead peer, a lagging peer re-gossiped it and every `phonebook.Add` path (sync
  `processMember`, Layer-1 push, gossip-announce subscriber) re-inserted it (the
  `TestTenNodeCluster` "expected 7 got 8" flake). Fixed with a phonebook removal **tombstone**:
  armed at the authoritative death-removal site (`health/monitor.go` quarantine-timeout),
  `Add` refuses a tombstoned re-insert for a grace window; a legitimate rejoin clears it via
  the fan-out push (non-voucher peers) and `MemberAdmitted` (voucher). Heuristic evictions
  (connection-failure, multiaddr-collision) deliberately do NOT tombstone, so a transiently
  unreachable live node is never suppressed. Also preserved locally-derived SWIM status in the
  syncer's delta-update (was overwriting it, delaying a dying node's own removal). Architect-
  reviewed (REDESIGN → approved shape); deterministic regression tests fail without the fix.
  Plan: `ghost-node-tombstone.md`. ⬜ Remaining: the restart-with-new-key case (old identity
  is now SWIM-killed and tombstone-suppressed, so it no longer resurrects; faster eviction /
  identity persistence still a nice-to-have).
- ⬜ **SWIM failure-detection latency under libp2p dial backoff** (observed, not yet fixed).
  An ungraceful peer kill is detected via probe-failure score escalation, but libp2p suppresses
  repeat dials to a down peer ("dial backoff"), so failed probes accumulate slowly: in a 3-node
  cluster under heavy parallel test load, a killed peer reached `suspected` only ~+45s and
  `quarantined` ~+55s, so phonebook removal landed past the old 60s `TestThreeNodeCluster_DropOne`
  deadline (now aligned to 90s to match the 5/10-node drop tests, commit `994b93d`). Not a
  correctness bug — the node IS detected and removed — but detection is slower than desirable and
  load-sensitive. Options to investigate: probe through a fresh dial / reset backoff on the SWIM
  probe path, count a dial-backoff error as a probe failure immediately (don't wait for a dial
  attempt that backoff skips), or an indirect-probe (SWIM ping-req) fan-out so one peer's backoff
  doesn't stall escalation. Graceful drain is unaffected (sub-second via `NodeDeparting`); this is
  the ungraceful-crash path only.

## M2 — Security baseline  ← **beta blocker**  (🔄 built; live smoke test pending)
_Goal: a stranger exposing `:9090` is not instantly owned. Architecture: TLS on the API by
default; token auth layered on the existing mTLS interceptors (`api/auth/`)._
_Design: [`api-security-m2.md`]. Trust model + operator runbook + smoke test:
[`security-model.md`](security-model.md)._

- ✅ **TLS + token secure-by-default** — when a cluster is joined the API serves TLS (x509 CA
  derived from the cluster root key, `node/auth/certs/tls_ca.go`) + bearer-token authz + audit
  with no flags. The co-located CLI stays zero-config: the daemon records the CA + bootstrap
  token in the local daemon registry and the CLI auto-reads them. `--api-secure=false` opts
  out; no `--cluster` serves plaintext on loopback. Safe-default bind (`127.0.0.1`) + WARN on
  plaintext network exposure also in place. (Config-file daemon path still plaintext — follow-up.)
- ✅ **Bearer tokens + scopes** — offline-verifiable Ed25519 tokens
  (`node/auth/apitoken`), nested scopes read/deploy/admin, default-deny table with a
  "every registered method classified" test (`api/auth/authz.go`). Mint via
  `falak token create` (offline, from the PSK); bootstrap-admin token minted on secure start.
- ✅ **Audit log for control-plane mutations** — mutation-only audit interceptor
  (`api/auth/audit.go`) records subject/scopes/method/source/result.
- ✅ **REST parity** — grpc-gateway dials back through loopback so REST enforces the same
  authn/authz/audit as gRPC (was an in-process bypass); regression-guarded.
- ✅ **Trust model documented** — [`security-model.md`](security-model.md).
- ⬜ **Live smoke test** — run the runbook in `security-model.md` against a real daemon
  (validates key lifecycle, TLS leaf, CA file, bootstrap token, CLI over TLS). Unit +
  integration tests are green but the daemon wiring is not yet exercised end to end.

## M3 — Testing & release hygiene  ← **beta blocker**
_Goal: reliably green + proven under failure. Ranked here because it proves M0–M2
actually hold and stops regressions — the correctness/trust work is worthless if it
silently rots._

- ✅ **Green `-race` suite (fast lane)** — `-short` now skips ALL slow multi-node gossip
  integration tests: the original 7 SWIM tests (60d9e94) plus 9 more real-node gossip tests
  that were missing the `testing.Short()` guard and were the source of the intermittent
  `-short -race` flake (capsule-group ×3, capsule lifecycle/withdrawal ×2, election ×3, metrics
  gossip ×1). Live-socket Podman tests already skip cleanly via `skipIfNoPodman`. The full
  (non-`-short`) suite still runs everything; ⬜ harden those gossip tests so the full lane is
  also reliably green (chaos/soak below drives that).
- ⬜ **Chaos / soak** — kill-node loop, partition, disk-full, socket-loss harness. (Every
  bug this session — O15/O16/O19 — was found by hand; automate that.)
- ⬜ **Upgrade test** — rolling daemon upgrade + capsule-store schema migration end to end.
- ⬜ Automated auth-hardening tests (carried from PROGRESS deferred).

## M4 — Operability & CLI  (🔄 plan ready)  ← beta blocker (can a stranger install & run it?)
_Goal: installable, coherent, runs under systemd. Architecture in [`cli-restructure.md`]._

- 🔄 **CLI restructure** — `daemon`→`agent`, `--node`→`--agent`, `node`=members only; env
  vars (`FALAK_ADDR`/…); `--address`/`--tls-skip-verify` renames; XDG config; back-compat
  aliases; keep multi-agent-per-host (user decision). [`cli-restructure.md`]
- ⬜ **Config-file-first agent** — push `agent run`'s ~25 flags into the CUE `--config` file,
  flags as overrides (unmaintainable in a systemd unit otherwise).
- ⬜ **Packaging** — `Makefile` (`build`/`install` → `/usr/local/bin/falak`), `systemd`
  unit (`packaging/falak.service`, runs `agent run --config /etc/falak/node.cue` as root
  w/ rootful Podman socket), and an **OCI image**.
- ⬜ Prominently document the **rootful-Podman + CRIU requirement** (and the no-snapshot
  degraded mode) in install docs.

## M5 — Docs  ← beta blocker (can a stranger learn it?)
_Goal: a stranger can get started. Move from internal (`.claude/`, `BUGS`, `RETEST`) to public._

- ⬜ Top-level `README.md` (what/why, quickstart).
- ⬜ Concepts guide (capsule / orbit / gravity / momentum / snapshot / agent / cluster).
- ⬜ Install guide (rootful Podman + CRIU, `make install`, systemd) + generalize `RETEST.md`
  into a user "getting started / operations" guide.
- ⬜ API reference (OpenAPI export from the gRPC/HTTP surface) + CUE `#Capsule` schema doc.
- ⬜ Beta compatibility statement (what stability is / isn't promised during beta).

## M6 — Observability  ← wanted (basic logging degrades OK for beta)
_Goal: operators can see inside a cluster. Architecture: reuse the metrics subsystem
(`node/metrics`, SQLite + gopsutil) and expose it._

- ⬜ **Prometheus `/metrics`** endpoint on the API (placement, election, snapshot, runtime, SWIM).
- ⬜ **Daemon health/readiness** endpoints (distinct from cluster-member health) for liveness probes.
- ⬜ Log-level hygiene (the deferred per-probe Debug logging, event-bus payload in published logs).

## M7 — Storage (persistent volumes)  ← wanted (a beta can ship stateless-first)
_Goal: stateful capsules. Plan already drafted: [`storage-module.md`]. Ranked last of the
pre-beta set because a beta can ship stateless-only with volumes flagged as coming._

- ⬜ Implement the storage module per `storage-module.md` — host-path / named volumes at
  minimum; volume lifecycle tied to capsule; interaction with snapshot restore + placement
  (a stateful replica is pinned to where its volume lives).
- ⬜ CUE spec + proto + gossip for volume declarations; runtime mount wiring.

## P — Post-beta (explicitly deferred)
- ⏸ Ingress / external service exposure beyond per-replica host ports.
- ⏸ Autoscaling polish + scheduling niceties (priority/preemption, quotas, bin-packing quality).
- ⏸ Web dashboard on the API + SSE (carried from PROGRESS).
- ⏸ macOS/Windows custom VM manager (Podman Machine for now; carried from PROGRESS).
- ⏸ Multi-arch builds; containerd runtime backend; gVisor C/R when it matures.

---

## Progress log
_Append dated one-liners as tasks move; keep the checkboxes above as the source of truth._

- 2026-09-06 (S22): M0 — O15/O16/O19 fixed & committed (4f1913d, ebc392c); O16 live-verified;
  O17 disciplined-rollup fixed & committed (09af1e4). M4 CLI restructure plan approved & written
  (`cli-restructure.md`), not yet implemented. Roadmap created (251cd09) and reordered by priority.
- 2026-09-06 (S22): M1 — reservation-aware gravity committed (a579d82). O18 binding-epoch design
  approved (`o18-binding-epoch.md`), implementing next in main tree. M2 security design banked
  (`api-security-m2.md`), implementation deferred (sequences against M4 CLI, shared cmd/falak/).
