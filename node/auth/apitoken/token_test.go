package apitoken

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/tareksalem/falak/node/auth/clusterkeys"
)

// provider serves a fixed set of cluster keys, modelling a node that has joined
// some clusters and can verify tokens for them offline.
type provider struct{ keys map[string]*clusterkeys.APITokenKey }

func (p provider) APITokenKey(cluster string) (*clusterkeys.APITokenKey, bool) {
	k, ok := p.keys[cluster]
	return k, ok
}

func keyFor(t *testing.T, cluster string) *clusterkeys.APITokenKey {
	t.Helper()
	k, err := clusterkeys.DeriveAPITokenKey([]byte("mysupersecretkey1234567890123456"), cluster)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	return k
}

func TestMintVerify_RoundTrip(t *testing.T) {
	const cluster = "test/dc1/prod"
	key := keyFor(t, cluster)
	now := time.Unix(1_700_000_000, 0)

	tok, err := Mint(key, Claims{
		TokenID: "01J", ClusterPath: cluster, Subject: "admin",
		Scopes: []string{"admin", "read"}, IssuedAt: now.Unix(),
		ExpiresAt: now.Add(24 * time.Hour).Unix(), IssuerNodeID: "node-a",
	})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !strings.HasPrefix(tok, TokenPrefix) {
		t.Fatalf("token missing prefix: %q", tok)
	}

	p := provider{keys: map[string]*clusterkeys.APITokenKey{cluster: keyFor(t, cluster)}}
	claims, err := Verify(tok, p, now, DefaultSkew)
	if err != nil {
		t.Fatalf("verify (independently-derived key must accept): %v", err)
	}
	if claims.Subject != "admin" || claims.ClusterPath != cluster {
		t.Fatalf("claims = %+v", claims)
	}
	if len(claims.Scopes) != 2 {
		t.Fatalf("scopes = %v", claims.Scopes)
	}
}

func TestVerify_RejectsTamperedClaims(t *testing.T) {
	const cluster = "test/dc1/prod"
	key := keyFor(t, cluster)
	now := time.Unix(1_700_000_000, 0)
	tok, err := Mint(key, Claims{TokenID: "1", ClusterPath: cluster, Subject: "ci", Scopes: []string{"read"}, IssuedAt: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	p := provider{keys: map[string]*clusterkeys.APITokenKey{cluster: key}}

	// Swap the claims blob for one that escalates scope to admin, keeping the
	// original signature — must fail (sig is over the canonical form).
	rest := strings.TrimPrefix(tok, TokenPrefix)
	dot := strings.IndexByte(rest, '.')
	sigPart := rest[dot+1:]
	forged := TokenPrefix + base64.RawURLEncoding.EncodeToString(
		[]byte(`{"v":1,"tid":"1","cp":"test/dc1/prod","sub":"ci","scp":["admin"],"iat":1700000000,"exp":0,"iss":""}`),
	) + "." + sigPart
	if _, err := Verify(forged, p, now, DefaultSkew); err == nil {
		t.Fatal("tampered claims (scope escalation) must fail verification")
	}
}

func TestVerify_WrongClusterAndExpiry(t *testing.T) {
	const cluster = "test/dc1/prod"
	key := keyFor(t, cluster)
	now := time.Unix(1_700_000_000, 0)

	tok, _ := Mint(key, Claims{TokenID: "1", ClusterPath: cluster, Subject: "ci", Scopes: []string{"read"}, IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Hour).Unix()})

	// Node serves a DIFFERENT cluster → no key for this token's cluster.
	other := provider{keys: map[string]*clusterkeys.APITokenKey{"test/dc1/staging": keyFor(t, "test/dc1/staging")}}
	if _, err := Verify(tok, other, now, DefaultSkew); err == nil {
		t.Fatal("token for a cluster this node doesn't serve must fail")
	}

	// Cross-cluster forgery: a staging key cannot sign a prod-cluster token that
	// a prod node accepts (keys differ per cluster).
	stagingTok, _ := Mint(keyFor(t, "test/dc1/staging"), Claims{TokenID: "x", ClusterPath: cluster, Subject: "evil", Scopes: []string{"admin"}, IssuedAt: now.Unix()})
	prod := provider{keys: map[string]*clusterkeys.APITokenKey{cluster: key}}
	if _, err := Verify(stagingTok, prod, now, DefaultSkew); err == nil {
		t.Fatal("token signed by another cluster's key must fail")
	}

	// Expiry: 1s past expiry beyond skew → fail; within skew → ok.
	p := provider{keys: map[string]*clusterkeys.APITokenKey{cluster: key}}
	past := time.Unix(now.Add(time.Hour).Unix(), 0).Add(2 * time.Second)
	if _, err := Verify(tok, p, past, time.Second); err == nil {
		t.Fatal("token past expiry+skew must fail")
	}
	if _, err := Verify(tok, p, time.Unix(now.Add(time.Hour).Unix(), 0).Add(30*time.Second), DefaultSkew); err != nil {
		t.Fatalf("token within skew must pass: %v", err)
	}
}

func TestVerify_RejectsNonFalakAndMalformed(t *testing.T) {
	p := provider{keys: map[string]*clusterkeys.APITokenKey{}}
	for _, bad := range []string{"", "bearerxyz", "flk_v1_onlyclaims", TokenPrefix + "!!!.@@@"} {
		if _, err := Verify(bad, p, time.Now(), DefaultSkew); err == nil {
			t.Errorf("must reject %q", bad)
		}
	}
}
