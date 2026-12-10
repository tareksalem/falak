package capsule

import (
	"context"
	"testing"

	enums "github.com/tareksalem/falak/capsule/enums"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestClassifyRollup_Table exhaustively checks the multi-replica rollup
// classifier over every (trigger × state) pair for the five rollup triggers,
// asserting the advance / redundant / illegal partition matches the plan table
// in .claude/plans/multireplica-fsm-rollup.md verbatim.
func TestClassifyRollup_Table(t *testing.T) {
	e := enums.CapsuleStatusEnum
	created := e.Created()
	announced := e.Announced()
	electing := e.Electing()
	assigned := e.Assigned()
	executing := e.Executing()
	running := e.Running()
	stopping := e.Stopping()
	stopped := e.Stopped()

	allStates := []enums.CapsuleStatus{created, announced, electing, assigned, executing, running, stopping, stopped}

	// want[trigger][state] = expected outcome. Built directly from the plan
	// table so the test is a second, independent encoding of the same truth.
	want := map[string]map[enums.CapsuleStatus]advanceOutcome{
		TriggerElectionWon: {
			created: advanceOutcomeIllegal, announced: advanceOutcomeIllegal,
			electing: advanceOutcomeAdvance,
			assigned: advanceOutcomeRedundant, executing: advanceOutcomeRedundant, running: advanceOutcomeRedundant,
			stopping: advanceOutcomeIllegal, stopped: advanceOutcomeIllegal,
		},
		TriggerExecutionStart: {
			created: advanceOutcomeIllegal, announced: advanceOutcomeIllegal, electing: advanceOutcomeIllegal,
			assigned:  advanceOutcomeAdvance,
			executing: advanceOutcomeRedundant, running: advanceOutcomeRedundant,
			stopping:  advanceOutcomeIllegal, stopped: advanceOutcomeIllegal,
		},
		TriggerContainerReady: {
			created: advanceOutcomeIllegal, announced: advanceOutcomeIllegal, electing: advanceOutcomeIllegal, assigned: advanceOutcomeIllegal,
			executing: advanceOutcomeAdvance,
			running:   advanceOutcomeRedundant,
			stopping:  advanceOutcomeIllegal, stopped: advanceOutcomeIllegal,
		},
		TriggerNodeFailed: {
			created:  advanceOutcomeIllegal,
			announced: advanceOutcomeRedundant, electing: advanceOutcomeRedundant, assigned: advanceOutcomeRedundant, executing: advanceOutcomeRedundant,
			running:  advanceOutcomeAdvance,
			stopping: advanceOutcomeIllegal, stopped: advanceOutcomeIllegal,
		},
		TriggerElectionStarted: {
			created:   advanceOutcomeIllegal,
			announced: advanceOutcomeAdvance,
			electing:  advanceOutcomeRedundant, assigned: advanceOutcomeRedundant, executing: advanceOutcomeRedundant, running: advanceOutcomeRedundant,
			stopping:  advanceOutcomeIllegal, stopped: advanceOutcomeIllegal,
		},
	}

	for trigger, byState := range want {
		for _, state := range allStates {
			got, ok := classifyRollup(trigger, state)
			if !ok {
				t.Errorf("classifyRollup(%q, %q): expected trigger to be a rollup trigger", trigger, state)
				continue
			}
			if got != byState[state] {
				t.Errorf("classifyRollup(%q, %q) = %v, want %v", trigger, state, got, byState[state])
			}
		}
	}
}

// TestClassifyRollup_NonRollupTrigger verifies the scale triggers are not part
// of the rollup table, so advanceCapsule falls back to a permit-check for them.
func TestClassifyRollup_NonRollupTrigger(t *testing.T) {
	for _, trigger := range []string{TriggerScaleUpNeeded, TriggerScaleDownNeeded, TriggerAnnounce, TriggerElectionTimeout} {
		if _, ok := classifyRollup(trigger, enums.CapsuleStatusEnum.Running()); ok {
			t.Errorf("classifyRollup(%q, running): expected NOT to be a rollup trigger", trigger)
		}
	}
}

// TestAdvanceCapsule_ThreeReplicasElectionWon models the core O17 scenario: a
// single capsule FSM, three replicas each firing election_won. The first fire
// advances Electing→Assigned; the 2nd and 3rd are redundant sibling no-ops that
// return nil, log at Debug (never Warn), and leave the capsule at Assigned.
// All three per-replica bindings are recorded via AssignReplica.
func TestAdvanceCapsule_ThreeReplicasElectionWon(t *testing.T) {
	obsCore, logs := observer.New(zapcore.DebugLevel)
	mgr := NewManager(WithManagerLogger(zap.New(obsCore)))

	c, err := mgr.Create(context.Background(), "test/dc1/cluster", CapsuleSpec{
		Name: "multi", Image: "img", Orbit: "api",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Create auto-announces; drive Announced → Electing so the first win is a
	// legal advance.
	if err := mgr.StartElection(c.ID); err != nil {
		t.Fatalf("StartElection failed: %v", err)
	}
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Electing() {
		t.Fatalf("setup: expected Electing, got %s", got)
	}

	// Each replica records its durable binding, then advances the capsule FSM.
	replicas := []struct {
		id   ReplicaID
		node string
	}{
		{"0", "node-a"},
		{"1", "node-b"},
		{"2", "node-c"},
	}
	for i, r := range replicas {
		if err := mgr.AssignReplica(c.ID, r.id, r.node); err != nil {
			t.Fatalf("AssignReplica(%s) failed: %v", r.id, err)
		}
		if err := mgr.WinElection(c.ID); err != nil {
			t.Errorf("replica %d WinElection should be nil (advance or redundant), got %v", i, err)
		}
	}

	// Capsule ends at Assigned — the first win advanced it, the rest were no-ops.
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Assigned() {
		t.Errorf("capsule should end at Assigned, got %s", got)
	}

	// All three bindings recorded.
	stored := mgr.Get(c.ID)
	if len(stored.Replicas) != 3 {
		t.Fatalf("expected 3 replica bindings, got %d", len(stored.Replicas))
	}
	for _, r := range replicas {
		found := false
		for _, got := range stored.Replicas {
			if got.ReplicaID == r.id && got.NodeID == r.node {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("binding for replica %s -> %s not recorded", r.id, r.node)
		}
	}

	// The redundant siblings must NOT produce any Warn (that level is reserved
	// for genuinely illegal transitions). Exactly the two redundant fires log
	// the Debug no-op message.
	if warns := logs.FilterLevelExact(zapcore.WarnLevel).Len(); warns != 0 {
		t.Errorf("expected zero Warn logs from redundant sibling wins, got %d", warns)
	}
	if noops := logs.FilterMessage("capsule rollup fire is a redundant no-op (sibling replica already advanced)").Len(); noops != 2 {
		t.Errorf("expected 2 redundant-no-op Debug logs, got %d", noops)
	}
}

// TestAdvanceCapsule_WonWithoutElection verifies a genuinely illegal
// election_won (from Announced — no election ran) still surfaces as an error and
// logs at Warn. This is the bug the previous Warn caught by accident; O17 must
// not throw it out with the sibling-redundancy noise.
func TestAdvanceCapsule_WonWithoutElection(t *testing.T) {
	obsCore, logs := observer.New(zapcore.DebugLevel)
	mgr := NewManager(WithManagerLogger(zap.New(obsCore)))

	c, err := mgr.Create(context.Background(), "test/dc1/cluster", CapsuleSpec{
		Name: "no-election", Image: "img", Orbit: "api",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	// Create auto-announces; the capsule is at Announced, no election started.
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Announced() {
		t.Fatalf("setup: expected Announced, got %s", got)
	}

	if err := mgr.WinElection(c.ID); err == nil {
		t.Error("WinElection from Announced (won-without-election) must return an error")
	}
	// State unchanged — an illegal fire does not transition.
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Announced() {
		t.Errorf("state should be unchanged after illegal fire, got %s", got)
	}
	if warns := logs.FilterMessage("illegal capsule lifecycle transition").Len(); warns != 1 {
		t.Errorf("expected 1 Warn for the illegal transition, got %d", warns)
	}
}

// TestAdvanceCapsule_WonAfterStop verifies the second illegal election_won case
// from the plan: a win arriving after the capsule reached a terminal state
// (won-after-stop) surfaces as an error.
func TestAdvanceCapsule_WonAfterStop(t *testing.T) {
	mgr := NewManager()
	c, err := mgr.Create(context.Background(), "test/dc1/cluster", CapsuleSpec{
		Name: "stopped-app", Image: "img", Orbit: "api",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	// Drive to Stopped: Announced -> Electing -> Assigned -> Executing ->
	// Running -> Stopping -> Stopped.
	for _, step := range []func(CapsuleID) error{
		mgr.StartElection, mgr.WinElection, mgr.StartExecution, mgr.MarkRunning,
		mgr.StopCapsule, mgr.MarkStopped,
	} {
		if err := step(c.ID); err != nil {
			t.Fatalf("setup step failed: %v", err)
		}
	}
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Stopped() {
		t.Fatalf("setup: expected Stopped, got %s", got)
	}

	if err := mgr.WinElection(c.ID); err == nil {
		t.Error("WinElection from Stopped (won-after-stop) must return an error")
	}
}

// TestAdvanceCapsule_ContainerReadyWithoutExecuting verifies ready-without-
// executing (container_ready from Assigned) surfaces as an error — the FSM
// requires an Executing state before Running.
func TestAdvanceCapsule_ContainerReadyWithoutExecuting(t *testing.T) {
	mgr := NewManager()
	c, err := mgr.Create(context.Background(), "test/dc1/cluster", CapsuleSpec{
		Name: "ready-app", Image: "img", Orbit: "api",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := mgr.StartElection(c.ID); err != nil {
		t.Fatalf("StartElection failed: %v", err)
	}
	if err := mgr.WinElection(c.ID); err != nil {
		t.Fatalf("WinElection failed: %v", err)
	}
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Assigned() {
		t.Fatalf("setup: expected Assigned, got %s", got)
	}

	if err := mgr.MarkRunning(c.ID); err == nil {
		t.Error("MarkRunning from Assigned (ready-without-executing) must return an error")
	}
}

// TestAdvanceCapsule_ScaleFallback verifies the non-rollup scale triggers use
// the permit-check fallback: ScaleUp/ScaleDown advance from Running and surface
// an error from a state where the FSM does not permit them.
func TestAdvanceCapsule_ScaleFallback(t *testing.T) {
	mgr := NewManager()
	c, err := mgr.Create(context.Background(), "test/dc1/cluster", CapsuleSpec{
		Name: "scale-app", Image: "img", Orbit: "api",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// From Announced the FSM does not permit ScaleUp -> illegal via fallback.
	if err := mgr.ScaleUp(c.ID); err == nil {
		t.Error("ScaleUp from Announced should be rejected (permit-check fallback)")
	}

	// Drive to Running, then ScaleUp advances Running -> Announced.
	for _, step := range []func(CapsuleID) error{
		mgr.StartElection, mgr.WinElection, mgr.StartExecution, mgr.MarkRunning,
	} {
		if err := step(c.ID); err != nil {
			t.Fatalf("setup step failed: %v", err)
		}
	}
	if err := mgr.ScaleUp(c.ID); err != nil {
		t.Errorf("ScaleUp from Running should advance, got %v", err)
	}
	if got, _ := mgr.Status(c.ID); got != enums.CapsuleStatusEnum.Announced() {
		t.Errorf("expected Announced after ScaleUp, got %s", got)
	}

	// Fresh capsule for the ScaleDown (Running -> Stopping) path.
	c2, err := mgr.Create(context.Background(), "test/dc1/cluster", CapsuleSpec{
		Name: "scale-down-app", Image: "img", Orbit: "api",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	for _, step := range []func(CapsuleID) error{
		mgr.StartElection, mgr.WinElection, mgr.StartExecution, mgr.MarkRunning,
	} {
		if err := step(c2.ID); err != nil {
			t.Fatalf("setup step failed: %v", err)
		}
	}
	if err := mgr.ScaleDown(c2.ID); err != nil {
		t.Errorf("ScaleDown from Running should advance, got %v", err)
	}
	if got, _ := mgr.Status(c2.ID); got != enums.CapsuleStatusEnum.Stopping() {
		t.Errorf("expected Stopping after ScaleDown, got %s", got)
	}
}
