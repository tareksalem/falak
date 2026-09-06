package capsule

import (
	"fmt"

	enums "github.com/tareksalem/falak/capsule/enums"
	"go.uber.org/zap"
)

// advanceOutcome classifies a capsule-level lifecycle fire for the
// multi-replica rollup (O17). One stateless FSM exists per capsule, but N
// replicas each fire capsule-level triggers (election_won, execution_started,
// container_ready, node_failed, election_started). The 2nd+ fire from an
// already-advanced state is a sibling redundancy, not a bug — but a fire from
// a genuinely wrong state IS a bug and must surface. This enum is the vocabulary
// the classifier speaks. See .claude/plans/multireplica-fsm-rollup.md.
type advanceOutcome int

const (
	// advanceOutcomeAdvance means the fire is a legal forward transition and
	// should be applied.
	advanceOutcomeAdvance advanceOutcome = iota
	// advanceOutcomeRedundant means a sibling replica already advanced the
	// capsule past this point; the fire is a harmless no-op.
	advanceOutcomeRedundant
	// advanceOutcomeIllegal means the fire is genuinely wrong for the current
	// state (e.g. won-without-election, won-after-stop, ready-without-executing)
	// and must be surfaced as an error rather than silently swallowed.
	advanceOutcomeIllegal
)

// rollupSpec declares, for one trigger, the single state it legally advances
// from, the states from which it is a redundant sibling no-op, and the states
// from which it is a genuine bug. The three sets partition the eight capsule
// statuses exhaustively so classification never falls through.
type rollupSpec struct {
	advanceFrom enums.CapsuleStatus
	redundant   []enums.CapsuleStatus
	illegal     []enums.CapsuleStatus
}

// buildRollupTable materializes the per-(trigger,state) classification from the
// declarative specs. It is the ONE place that encodes the rollup semantics; the
// wrappers on Manager route every capsule-level fire through it via
// advanceCapsule. The specs mirror the table in
// .claude/plans/multireplica-fsm-rollup.md verbatim.
func buildRollupTable() map[string]map[enums.CapsuleStatus]advanceOutcome {
	e := enums.CapsuleStatusEnum
	specs := map[string]rollupSpec{
		// A won election advances Electing→Assigned. Once assigned/executing/
		// running a sibling replica already won for the capsule (redundant).
		// From created/announced it is won-without-election; from stopping/
		// stopped it is won-after-stop — both real bugs.
		TriggerElectionWon: {
			advanceFrom: e.Electing(),
			redundant:   []enums.CapsuleStatus{e.Assigned(), e.Executing(), e.Running()},
			illegal:     []enums.CapsuleStatus{e.Created(), e.Announced(), e.Stopping(), e.Stopped()},
		},
		// Execution starts Assigned→Executing. Already executing/running is a
		// sibling redundancy; everything else is out of order.
		TriggerExecutionStart: {
			advanceFrom: e.Assigned(),
			redundant:   []enums.CapsuleStatus{e.Executing(), e.Running()},
			illegal:     []enums.CapsuleStatus{e.Created(), e.Announced(), e.Electing(), e.Stopping(), e.Stopped()},
		},
		// Container-ready advances Executing→Running. Already running is a
		// sibling redundancy; ready-without-executing (from assigned) and all
		// earlier/terminal states are bugs.
		TriggerContainerReady: {
			advanceFrom: e.Executing(),
			redundant:   []enums.CapsuleStatus{e.Running()},
			illegal:     []enums.CapsuleStatus{e.Created(), e.Announced(), e.Electing(), e.Assigned(), e.Stopping(), e.Stopped()},
		},
		// A lost node downgrades Running→Announced so a fresh election can
		// re-place it. If the capsule is already Announced/Electing/Assigned/
		// Executing a sibling replica's crash already downgraded it (redundant).
		// From created/stopping/stopped there is nothing running to fail.
		TriggerNodeFailed: {
			advanceFrom: e.Running(),
			redundant:   []enums.CapsuleStatus{e.Announced(), e.Electing(), e.Assigned(), e.Executing()},
			illegal:     []enums.CapsuleStatus{e.Created(), e.Stopping(), e.Stopped()},
		},
		// Starting an election advances Announced→Electing. If the capsule is
		// already electing/assigned/executing/running a sibling replica's round
		// already moved it forward (redundant). From created/stopping/stopped
		// an election makes no sense.
		TriggerElectionStarted: {
			advanceFrom: e.Announced(),
			redundant:   []enums.CapsuleStatus{e.Electing(), e.Assigned(), e.Executing(), e.Running()},
			illegal:     []enums.CapsuleStatus{e.Created(), e.Stopping(), e.Stopped()},
		},
	}

	table := make(map[string]map[enums.CapsuleStatus]advanceOutcome, len(specs))
	for trigger, spec := range specs {
		byState := make(map[enums.CapsuleStatus]advanceOutcome, 8)
		byState[spec.advanceFrom] = advanceOutcomeAdvance
		for _, s := range spec.redundant {
			byState[s] = advanceOutcomeRedundant
		}
		for _, s := range spec.illegal {
			byState[s] = advanceOutcomeIllegal
		}
		table[trigger] = byState
	}
	return table
}

// capsuleRollupTable is the classification for the multi-replica rollup
// triggers. Triggers absent from this table (e.g. the scale triggers) fall
// back to a permit-check in advanceCapsule.
var capsuleRollupTable = buildRollupTable()

// classifyRollup returns how a capsule-level fire of trigger from state should
// be treated, and whether trigger is a rollup trigger at all. When ok is false
// the trigger has no rollup semantics and the caller applies its own fallback
// (a permit-check). classifyRollup is a pure function of (trigger, state) so it
// can be exhaustively table-tested.
func classifyRollup(trigger string, state enums.CapsuleStatus) (advanceOutcome, bool) {
	byState, ok := capsuleRollupTable[trigger]
	if !ok {
		return advanceOutcomeAdvance, false
	}
	// The specs partition all eight statuses, so a valid state always resolves.
	// An unknown/invalid state falls through to illegal defensively.
	outcome, ok := byState[state]
	if !ok {
		return advanceOutcomeIllegal, true
	}
	return outcome, true
}

// advanceCapsule is the single seam for capsule-level lifecycle fires under the
// multi-replica rollup (O17). It classifies (trigger, currentState) and then:
//
//   - advance   → fires the transition through Manager.Fire (kind-gated as usual).
//   - redundant → logs at Debug and returns nil; a sibling replica already
//     advanced the capsule past this point, so there is nothing to do.
//   - illegal   → logs at Warn and returns an error; this is a genuine bug
//     (won-without-election, won-after-stop, ready-without-executing) that must
//     surface rather than be swallowed with the sibling noise.
//
// For triggers with no rollup semantics (the scale triggers) it falls back to a
// permit-check: a permitted fire advances, otherwise it is illegal. This keeps
// advanceCapsule the ONE place that decides how a capsule-level fire is handled,
// replacing the scattered "fire + swallow at Debug/Warn" the wrappers used to do.
//
// O18 (out of scope here): a double-win / partition-heal where two nodes commit
// the same replicaID is invisible to this classifier — it is a per-replica
// binding problem, not a capsule-FSM one. Tracked as a follow-up in the plan.
func (m *Manager) advanceCapsule(id CapsuleID, trigger string) error {
	lc := m.getLifecycle(id)
	if lc == nil {
		return fmt.Errorf("capsule %s not found", id)
	}
	state := lc.State()

	outcome, inTable := classifyRollup(trigger, state)
	if !inTable {
		// Non-rollup trigger (scale): advance if the FSM permits it, else it is
		// an illegal fire for the current state.
		if lc.CanFire(trigger) {
			outcome = advanceOutcomeAdvance
		} else {
			outcome = advanceOutcomeIllegal
		}
	}

	switch outcome {
	case advanceOutcomeRedundant:
		m.logger.Debug("capsule rollup fire is a redundant no-op (sibling replica already advanced)",
			zap.String("capsule_id", id.String()),
			zap.String("from", string(state)),
			zap.String("trigger", trigger))
		return nil
	case advanceOutcomeIllegal:
		m.logger.Warn("illegal capsule lifecycle transition",
			zap.String("capsule_id", id.String()),
			zap.String("from", string(state)),
			zap.String("trigger", trigger))
		return fmt.Errorf("capsule %s: illegal transition %q from state %q", id, trigger, state)
	default:
		return m.Fire(id, trigger)
	}
}
