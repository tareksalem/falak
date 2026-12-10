package node

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// TestConvergence3Node_FlakeHunt is a fast, focused repro harness for the O1
// phonebook-convergence flake ("expected N got N-1"). It isolates the initial
// join→converge phase (no slow SWIM-removal phase) and asserts convergence
// under a deliberately tight window so a rare convergence-tail miss trips
// often enough to catch with -v logs.
//
// It is gated behind FALAK_FLAKE_HUNT=1 so it NEVER runs in the normal suite
// (its tight timeout would make it flaky by design). To hunt:
//
//	FALAK_FLAKE_HUNT=1 go test -v -run TestConvergence3Node_FlakeHunt \
//	    -count=50 -failfast ./node/
//
// On failure the per-node dump below names exactly which node is missing
// which peer, which (with -v daemon logs) pins the losing seam.
func TestConvergence3Node_FlakeHunt(t *testing.T) {
	if os.Getenv("FALAK_FLAKE_HUNT") != "1" {
		t.Skip("flake-hunt harness; set FALAK_FLAKE_HUNT=1 to run")
	}
	const cluster = "test/dc1/flakehunt"

	n1 := testNode(t, "fh1", 0)
	joinCluster(t, n1, cluster)
	bootstrap := getBootstrapAddr(n1)
	if bootstrap == "" {
		t.Fatal("no bootstrap addr")
	}

	n2 := testNode(t, "fh2", 0)
	joinCluster(t, n2, cluster, bootstrap)

	n3 := testNode(t, "fh3", 0)
	joinCluster(t, n3, cluster, bootstrap)

	// Tight window: all three must see all three quickly.
	const window = 6 * time.Second
	nodes := map[string]*Node{"fh1": n1, "fh2": n2, "fh3": n3}
	idToName := map[string]string{
		n1.ID().String(): "fh1",
		n2.ID().String(): "fh2",
		n3.ID().String(): "fh3",
	}

	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		converged := true
		for _, n := range nodes {
			entries, _ := n.Phonebook().GetByCluster(cluster)
			if len(entries) != 3 {
				converged = false
				break
			}
		}
		if converged {
			return // success
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Timed out: dump exactly who is missing whom (by node ID → name).
	for name, n := range nodes {
		entries, _ := n.Phonebook().GetByCluster(cluster)
		seen := make(map[string]bool)
		for _, e := range entries {
			seen[e.NodeID] = true
		}
		missing := []string{}
		for id, other := range idToName {
			if !seen[id] {
				missing = append(missing, other)
			}
		}
		t.Logf("node %s: %d/3 entries, missing=%v", name, len(entries), missing)
	}
	t.Fatalf("3-node convergence did not reach 3/3 on all nodes within %v", window)
}

// TestConvergence5Node_FlakeHunt mirrors the 3-node harness at the higher join
// pressure of the 5-node cluster (near-simultaneous joins through one voucher,
// where fan-out push and sync rate-limiting contend most). Same env gate.
//
//	FALAK_FLAKE_HUNT=1 go test -v -run TestConvergence5Node_FlakeHunt \
//	    -count=40 -failfast ./node/
func TestConvergence5Node_FlakeHunt(t *testing.T) {
	if os.Getenv("FALAK_FLAKE_HUNT") != "1" {
		t.Skip("flake-hunt harness; set FALAK_FLAKE_HUNT=1 to run")
	}
	const cluster = "test/dc1/flakehunt5"
	const size = 5

	nodes := make([]*Node, size)
	idToName := make(map[string]string, size)

	nodes[0] = testNode(t, "fh5_1", 0)
	joinCluster(t, nodes[0], cluster)
	idToName[nodes[0].ID().String()] = "fh5_1"
	bootstrap := getBootstrapAddr(nodes[0])
	if bootstrap == "" {
		t.Fatal("no bootstrap addr")
	}

	// Join the rest with the same 500ms spacing the real 5-node test uses.
	for i := 1; i < size; i++ {
		name := fmt.Sprintf("fh5_%d", i+1)
		nodes[i] = testNode(t, name, 0)
		joinCluster(t, nodes[i], cluster, bootstrap)
		idToName[nodes[i].ID().String()] = name
		time.Sleep(500 * time.Millisecond)
	}

	const window = 12 * time.Second
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		converged := true
		for _, n := range nodes {
			entries, _ := n.Phonebook().GetByCluster(cluster)
			if len(entries) != size {
				converged = false
				break
			}
		}
		if converged {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}

	for i, n := range nodes {
		entries, _ := n.Phonebook().GetByCluster(cluster)
		seen := make(map[string]bool)
		for _, e := range entries {
			seen[e.NodeID] = true
		}
		missing := []string{}
		for id, other := range idToName {
			if !seen[id] {
				missing = append(missing, other)
			}
		}
		t.Logf("node %s: %d/%d entries, missing=%v", idToName[nodes[i].ID().String()], len(entries), size, missing)
	}
	t.Fatalf("5-node convergence did not reach %d/%d on all nodes within %v", size, size, window)
}
