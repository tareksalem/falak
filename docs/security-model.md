# Falak Security Model (M2)

This document describes Falak's three-layer trust model and how to operate the
secured API. It is the reference for M2 ("Security baseline") in
[`BETA_ROADMAP.md`](BETA_ROADMAP.md).

## Three layers of trust

Falak separates *three distinct questions*, each answered by its own mechanism.
Conflating them is the usual source of security bugs, so they are kept apart:

| Question | Mechanism | Secret / material |
|----------|-----------|-------------------|
| **Who may join the cluster?** (admission) | Pre-shared key (PSK) challenge + per-node PKI certificates | cluster PSK |
| **Who may call the API, and for what?** (authorization) | Bearer tokens with nested scopes | PSK-derived token-signing key |
| **Is the transport confidential + authentic?** | TLS on the API listener | PSK-derived x509 cluster CA |

All three anchor to the **cluster PSK**. Holding the PSK is equivalent to full
cluster control: it admits nodes, mints API tokens, and reconstructs the TLS
CA. Guard it accordingly. The PSK itself is **zeroed in memory** immediately
after the node derives its long-lived keys (root key, HMAC key, API-token key)
via HKDF with domain-separated `info` strings, so the raw PSK does not linger.

### Layer 1 — Cluster admission (PSK + PKI)

Unchanged from M0/M1. A node joining a cluster proves knowledge of the PSK
(challenge-response), then participates in the certificate consensus. This
governs *mesh membership*, not API access.

### Layer 2 — API authorization (bearer tokens + scopes)

API calls carry a bearer token in the `Authorization: Bearer <token>` header
(HTTP) or the `authorization` gRPC metadata key.

- **Token format**: `flk_v1_<base64url(claims-json)>.<base64url(signature)>`.
  Claims: version, token id, cluster path, subject, scopes, issued-at,
  expires-at (0 = non-expiring), issuer. Signed with Ed25519 over a canonical,
  length-prefixed encoding (scopes sorted so the signed form is
  order-independent).
- **Offline verification**: any node in the cluster verifies a token with no
  network round-trip and no central store — it re-derives the signing key from
  the PSK it already holds. There is deliberately **no token database**.
- **Scopes are nested**: `admin ⊇ deploy ⊇ read`. A higher scope satisfies any
  lower requirement.
  - `read` — Get / List / Watch / Logs / Members / Health / Info / Version
  - `deploy` — capsule + service mutations (Create / Update / Delete / Apply / RebindBackend)
  - `admin` — cluster membership (Join / Leave) and anything unclassified
- **Default-deny**: every gRPC method is explicitly classified in
  `api/auth/authz.go`; a method *absent* from the table requires `admin` (fail
  closed). A unit test (`TestEveryRegisteredMethodClassified`) iterates the registered
  service descriptors and fails if any RPC is unclassified, so a new endpoint
  can never silently ship unprotected.

### Layer 3 — Transport (TLS)

When `--api-secure` is set, the API listener serves TLS (ALPN: `h2` for gRPC,
`http/1.1` for REST). The server certificate is an ephemeral leaf issued by a
**deterministic** x509 CA whose key *is* the cluster Ed25519 root key — so every
node in a cluster reconstructs the identical CA, and a client that trusts the CA
trusts every node's API. The CA certificate (public) is written to
`<data-dir>/api-ca.pem` for clients to pin.

The REST gateway dials **back** through the loopback gRPC server, so REST and
native gRPC traverse the *same* authn/authz/audit interceptor chain — there is
no in-process bypass. (Regression-guarded by
`api/grpc/gateway_authz_test.go`.)

## Posture: secure is opt-in (for now)

The daemon defaults to **plaintext + unauthenticated** on `:9090` — the
local/dev default. This is safe only on a trusted loopback/host. `--api-secure`
turns on all three of TLS + token authz + audit together; there is no
half-secured mode, and enabling it on a failed cluster join is a hard error
(never a silent plaintext fallback).

> Beta note: TLS-by-default (or localhost-only default bind) is the intended
> end state. Today the operator must pass `--api-secure` explicitly. The
> config-file daemon path does not yet wire `--api-secure` (multi-cluster key
> selection is a follow-up); use the flag-based `falak daemon start`.

## Audit

Every **mutating** API call (anything requiring `deploy` or `admin`) is recorded
by the audit interceptor: timestamp, subject, scopes, token id, method, source
address, and result code. Reads are not audited. The beta sink is a structured
log line under the `audit` logger; a rotated file + event-bus fan-out is a
documented follow-up.

## Operator runbook

### 1. Start a secured daemon

```bash
falak daemon start \
  --name node1 --port 4001 \
  --cluster us-east/dc1/prod --psk "$PSK" \
  --api-listen :9090 \
  --api-secure \
  --api-tls-san node1.internal          # extra cert SANs as needed (repeatable)
```

On startup the daemon writes, under `<data-dir>`:

- `api-ca.pem` — the cluster TLS CA cert (public; pin this in clients)
- `bootstrap-admin.token` — an admin-scoped bearer token (0600)

and logs a ready-to-run `falak config set-context ... --set-current` line.

### 2. Point the CLI at it

```bash
falak config set-context secure \
  --endpoint localhost:9090 \
  --ca-cert  ~/.local/share/falak/node1/api-ca.pem \
  --token    "$(cat ~/.local/share/falak/node1/bootstrap-admin.token)" \
  --set-current

falak node list          # now authenticated over TLS
```

### 3. Mint scoped tokens for others (offline)

```bash
# A deploy token for CI, valid 24h:
falak token create \
  --cluster us-east/dc1/prod --psk "$PSK" \
  --subject ci --scope deploy --ttl 24h

# A read-only token for a dashboard:
falak token create \
  --cluster us-east/dc1/prod --psk-file ./psk \
  --subject dashboard --scope read
```

The PSK is read from `--psk`, `--psk-file`, or `FALAK_PSK` (in that order).
Minting is offline — no daemon required — because anyone with the PSK already
has full control.

## Smoke test (validates the whole secure path end to end)

Unit + integration tests cover the crypto, the scope table, and the REST/gRPC
interceptor path, but the *daemon wiring* (key derivation lifecycle, TLS leaf,
CA file, bootstrap token, CLI over TLS) must be validated against a running
daemon. Run this once after any change to the secure wiring:

```bash
export PSK=test-psk-do-not-use-in-prod
DATA=$(mktemp -d)

# 1. Start a secured single node.
falak daemon start --name smoke --port 4101 \
  --cluster test/dc1/smoke --psk "$PSK" \
  --data-dir "$DATA" --api-listen :9190 --api-secure &
sleep 2

# 2. Files exist.
test -f "$DATA/api-ca.pem"           && echo "OK: CA cert written"
test -f "$DATA/bootstrap-admin.token" && echo "OK: bootstrap token written"

# 3. Plaintext / no-token calls are refused.
#    (a) HTTP with no token -> 401
curl -sk https://localhost:9190/v1alpha1/system/info -o /dev/null -w "no-token: %{http_code}\n"
#    (b) plaintext against a TLS port -> fails handshake
curl -s  http://localhost:9190/v1alpha1/system/info -o /dev/null -w "plaintext: %{http_code}\n" || echo "plaintext refused (expected)"

# 4. Authenticated call succeeds.
TOK=$(cat "$DATA/bootstrap-admin.token")
curl -s --cacert "$DATA/api-ca.pem" \
  -H "Authorization: Bearer $TOK" \
  https://localhost:9190/v1alpha1/system/info -w "\nadmin: %{http_code}\n"

# 5. A read token is refused a mutation (403); an admin token is not.
READ=$(falak token create --cluster test/dc1/smoke --psk "$PSK" --subject t --scope read)
curl -s --cacert "$DATA/api-ca.pem" -H "Authorization: Bearer $READ" \
  -X POST https://localhost:9190/v1alpha1/capsules -d '{}' -o /dev/null -w "read-mutation: %{http_code}\n"  # expect 403

# 6. CLI over TLS.
falak config set-context smoke --endpoint localhost:9190 \
  --ca-cert "$DATA/api-ca.pem" --token "$TOK" --set-current
falak node list

kill %1
```

Expected: CA + token files present; no-token → 401; plaintext refused; admin →
200; read token on a mutation → 403; `falak node list` returns the node.
