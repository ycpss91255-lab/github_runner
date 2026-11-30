package listener

import (
	"testing"

	"github.com/actions/scaleset"
)

// holdCharge puts a charge in the ledger as a runner named name, for tests
// that need a runner already holding budget.
func holdCharge(l *Listener, name string, w ledgerWorker) uint64 {
	token, ok := l.ledger.dispatch(name, w)
	if !ok {
		panic("holdCharge: name already held: " + name)
	}
	return token
}

func jobStarted(jobID, runner string, labels ...string) *scaleset.JobStarted {
	js := &scaleset.JobStarted{RunnerName: runner}
	js.JobID = jobID
	js.RequestLabels = labels
	return js
}

func jobCompleted(jobID string) *scaleset.JobCompleted {
	jc := &scaleset.JobCompleted{}
	jc.JobID = jobID
	return jc
}

// Review round 3 (#192): the charge lifecycle must not depend on the order its
// events arrive in. Each case replays one order over the ledger and expects
// literal outcomes: nothing known for a started or completed job, nothing
// committed once every worker exited, and a replacement worker never released
// by an older exit.
func TestLedgerOrderInsensitive(t *testing.T) {
	cpu := jobSize{cores: 4, gb: 16}
	one := jobSize{cores: 1, gb: 4}
	resizeTo := func(s jobSize) func(ledgerWorker) ledgerWorker {
		return func(w ledgerWorker) ledgerWorker { w.size = s; return w }
	}
	big := func() []*scaleset.JobAssigned { return []*scaleset.JobAssigned{assigned(1, "job", "cpu-cores-4")} }
	started := func() []*scaleset.JobStarted { return []*scaleset.JobStarted{jobStarted("job", "r", "cpu-cores-1")} }
	done := func() []*scaleset.JobCompleted { return []*scaleset.JobCompleted{jobCompleted("job")} }

	tests := []struct {
		name      string
		run       func(g *ledger) (held jobSize)
		wantKnown int
		wantHeld  jobSize
	}{
		{"assign then start then exit", func(g *ledger) jobSize {
			g.noteEnvelope(big(), nil, nil)
			tok, _ := g.dispatch("r", ledgerWorker{size: cpu})
			g.noteEnvelope(nil, started(), nil)
			g.started("r", resizeTo(one))
			held := g.committedSize()
			g.exit("r", tok)
			return held
		}, 0, one},
		{"start before assign", func(g *ledger) jobSize {
			g.noteEnvelope(nil, started(), nil)
			g.noteEnvelope(big(), nil, nil)
			return jobSize{}
		}, 0, jobSize{}},
		{"assign start complete in one envelope", func(g *ledger) jobSize {
			g.noteEnvelope(big(), started(), done())
			return jobSize{}
		}, 0, jobSize{}},
		{"exit before start", func(g *ledger) jobSize {
			g.noteEnvelope(big(), nil, nil)
			tok, _ := g.dispatch("r", ledgerWorker{size: cpu})
			g.exit("r", tok)
			g.started("r", resizeTo(one))
			g.noteEnvelope(nil, started(), nil)
			return g.committedSize()
		}, 0, jobSize{}},
		{"duplicate dispatch refused", func(g *ledger) jobSize {
			g.dispatch("r", ledgerWorker{size: cpu})
			if _, ok := g.dispatch("r", ledgerWorker{size: cpu}); ok {
				t.Error("a name already held was dispatched again")
			}
			return g.committedSize()
		}, 0, cpu},
		{"stale exit after replacement", func(g *ledger) jobSize {
			old, _ := g.dispatch("r", ledgerWorker{size: cpu})
			g.exit("r", old)
			g.dispatch("r", ledgerWorker{size: one})
			g.exit("r", old)
			return g.committedSize()
		}, 0, one},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newLedger()
			held := tc.run(g)
			if held != tc.wantHeld {
				t.Errorf("held = %+v, want %+v", held, tc.wantHeld)
			}
			if len(g.known) != tc.wantKnown {
				t.Errorf("known assignments = %d, want %d", len(g.known), tc.wantKnown)
			}
			for name, w := range g.workers {
				g.exit(name, w.token)
			}
			if got := g.committedSize(); got != (jobSize{}) {
				t.Errorf("committed after every exit = %+v, want 0", got)
			}
		})
	}
}


// Review round 3 (#192): when a later good probe omits the pinned card, the
// ledger keeps the budget it stored for that card.
func TestLedgerGPUBudgetStored(t *testing.T) {
	g := newLedger()
	g.dispatch("r", ledgerWorker{gpu: 0, vramGB: 16, totalMiB: 32768})
	if got := g.vramCommitted(0); got != 16 {
		t.Fatalf("card 0 committed = %d, want 16", got)
	}
	if got := g.vramCommitted(1); got != 0 {
		t.Fatalf("card 1 committed = %d, want 0", got)
	}
	g.dispatch("loose", ledgerWorker{gpu: -1})
	if got := g.vramByGPU()[-1]; got != 1 {
		t.Errorf("unpinned holders = %d, want 1", got)
	}
}
