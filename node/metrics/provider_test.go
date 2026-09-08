package metrics

import (
	"testing"
	"time"

	"github.com/tareksalem/falak/node/phonebook"
)

// fakeReservations is a static ReservationReader for the buildState read-path
// tests.
type fakeReservations struct {
	cpu int32
	mem int64
}

func (f fakeReservations) Reserved() (int32, int64) { return f.cpu, f.mem }

// applyProviderOptions builds a Provider with the metrics-package defaults
// (neutralReliability = 1.0) and then applies the given options, mirroring
// what NewProvider does without requiring a Manager or phonebook. This keeps
// the buildState read-path tests deterministic and dependency-free.
func applyProviderOptions(opts ...ProviderOption) *Provider {
	p := &Provider{
		capsuleCounts:               noCapsuleCounts{},
		neutralReliability:          1.0,
		neutralExecutionReliability: 0.8,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// TestBuildStateReliabilityPrior verifies the optimistic reliability prior
// (O9-B): nodes with no connection history get the neutral prior, nodes with
// history keep their honest measured SuccessRate, and the option overrides the
// default. See provider.go buildState for the rationale.
func TestBuildStateReliabilityPrior(t *testing.T) {
	const clusterPath = "/falak/test"
	const nodeID = "node-1"

	tests := []struct {
		name      string
		opts      []ProviderOption
		entry     *phonebook.Entry
		wantScore float64
	}{
		{
			name: "fresh node with no connection history uses neutral default",
			entry: &phonebook.Entry{
				ConnectionAttempts: 0,
				SuccessRate:        0,
			},
			wantScore: 1.0,
		},
		{
			name: "node with history uses honest success rate",
			entry: &phonebook.Entry{
				ConnectionAttempts: 4,
				SuccessRate:        0.5,
			},
			wantScore: 0.5,
		},
		{
			name: "node with history and zero success rate stays zero",
			entry: &phonebook.Entry{
				ConnectionAttempts: 3,
				SuccessRate:        0,
			},
			wantScore: 0,
		},
		{
			name: "WithNeutralReliability override respected for zero-attempt node",
			opts: []ProviderOption{WithNeutralReliability(0.7)},
			entry: &phonebook.Entry{
				ConnectionAttempts: 0,
				SuccessRate:        0,
			},
			wantScore: 0.7,
		},
		{
			name: "override does not apply once node has history",
			opts: []ProviderOption{WithNeutralReliability(0.7)},
			entry: &phonebook.Entry{
				ConnectionAttempts: 2,
				SuccessRate:        0.9,
			},
			wantScore: 0.9,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := applyProviderOptions(tt.opts...)
			storedBefore := tt.entry.SuccessRate

			state := p.buildState(nodeID, clusterPath, tt.entry, Snapshot{})

			if state.ReliabilityScore != tt.wantScore {
				t.Fatalf("ReliabilityScore = %v, want %v", state.ReliabilityScore, tt.wantScore)
			}
			// The read path must never mutate the stored SuccessRate; that
			// field feeds health/eviction/sync and has to stay honest.
			if tt.entry.SuccessRate != storedBefore {
				t.Fatalf("stored SuccessRate mutated: got %v, want %v",
					tt.entry.SuccessRate, storedBefore)
			}
		})
	}
}

// TestBuildStateReservationDebit verifies reservation-aware gravity (M1): the
// pending-win reservation is subtracted from advertised free CPU/mem at the
// read seam, clamped at >= 0, for both the fresh-snapshot and the
// phonebook-capabilities fallback resource sources; and the snapshot/entry are
// never mutated.
func TestBuildStateReservationDebit(t *testing.T) {
	const clusterPath = "/falak/test"
	const nodeID = "node-1"

	freshSnap := Snapshot{
		CapturedAt: time.Unix(1_700_000_000, 0),
		CPU:        CPUStats{Cores: 8, UsedPercent: 0}, // 8 free cores
		Memory:     MemoryStats{TotalMB: 16000, AvailableMB: 16000},
		Disk:       DiskStats{TotalMB: 100000, FreeMB: 100000},
	}
	capsEntry := &phonebook.Entry{
		ConnectionAttempts: 5,
		SuccessRate:        1,
		Capabilities:       &phonebook.Capabilities{CPUCores: 4, MemoryMB: 8000, DiskGB: 50},
	}

	tests := []struct {
		name       string
		snap       Snapshot
		entry      *phonebook.Entry
		res        ReservationReader
		wantCPU    int32
		wantMemory int64
	}{
		{
			name:       "no reservation reader leaves fresh headroom untouched",
			snap:       freshSnap,
			entry:      &phonebook.Entry{ConnectionAttempts: 5, SuccessRate: 1},
			res:        nil,
			wantCPU:    8,
			wantMemory: 16000,
		},
		{
			name:       "reservation debits fresh-snapshot headroom",
			snap:       freshSnap,
			entry:      &phonebook.Entry{ConnectionAttempts: 5, SuccessRate: 1},
			res:        fakeReservations{cpu: 3, mem: 4000},
			wantCPU:    5,
			wantMemory: 12000,
		},
		{
			name:       "reservation debits phonebook-capabilities fallback headroom",
			snap:       Snapshot{}, // no fresh metrics -> capabilities fallback
			entry:      capsEntry,
			res:        fakeReservations{cpu: 1, mem: 2000},
			wantCPU:    3,
			wantMemory: 6000,
		},
		{
			name:       "over-reservation clamps headroom at zero",
			snap:       freshSnap,
			entry:      &phonebook.Entry{ConnectionAttempts: 5, SuccessRate: 1},
			res:        fakeReservations{cpu: 100, mem: 999999},
			wantCPU:    0,
			wantMemory: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var opts []ProviderOption
			if tt.res != nil {
				opts = append(opts, WithReservations(tt.res))
			}
			p := applyProviderOptions(opts...)

			state := p.buildState(nodeID, clusterPath, tt.entry, tt.snap)

			if state.Resources.CPUCoresFree != tt.wantCPU {
				t.Fatalf("CPUCoresFree = %d, want %d", state.Resources.CPUCoresFree, tt.wantCPU)
			}
			if state.Resources.MemoryMBFree != tt.wantMemory {
				t.Fatalf("MemoryMBFree = %d, want %d", state.Resources.MemoryMBFree, tt.wantMemory)
			}
			// The read path must never mutate the source snapshot.
			if !tt.snap.CapturedAt.IsZero() && tt.snap.CPU.Cores != 8 {
				t.Fatalf("source snapshot mutated: CPU.Cores = %d", tt.snap.CPU.Cores)
			}
		})
	}
}

// TestNewProviderDefaultNeutralReliability confirms NewProvider seeds the
// optimistic prior at 1.0 so the default behavior matches the gravity
// factorReliability documentation without any option.
func TestNewProviderDefaultNeutralReliability(t *testing.T) {
	t.Parallel()
	p := NewProvider(nil, nil, "node-1")
	if p.neutralReliability != 1.0 {
		t.Fatalf("default neutralReliability = %v, want 1.0", p.neutralReliability)
	}
}
