package listener

import (
	"sync"

	"github.com/actions/scaleset"
)

// retiredCap bounds how many started or completed job ids the ledger
// remembers: the most recent retiredCap of them. A retired id only has to
// outlive the redelivery of its own assignment, so the oldest are forgotten
// first, and an assignment replayed after its id was forgotten is known again.
const retiredCap = 4096

// ledgerWorker is what one runner currently holds: a reactive size, or VRAM
// on one GPU.
type ledgerWorker struct {
	token    uint64
	size     jobSize
	budget   jobSize // the host budget of the probe that admitted it; zero when none, kept so a re-attribution clamps to the same snapshot
	gpu      int     // pinned GPU index, or -1 when not pinned
	vramGB   int64   // GiB charged on gpu
	totalMiB int64   // the pinned card's total VRAM, kept so a probe that omits the card cannot change a clamp
}

// ledger owns the charge lifecycle of every runner (#192): a job becomes a
// known assignment, a runner is charged for it, the job starts and the charge
// is re-attributed, then the runner exits. One mutex guards all of it and the
// committed totals are sums over the held workers, never incremental
// counters, so no order of these events can leave a total negative or
// stranded:
//
//   - a started or completed job id is retired first, as a set, and while it
//     is among the most recent retiredCap retired ids it cannot re-enter the
//     known assignments;
//   - a runner name already held is refused, so a redelivered assignment
//     cannot overwrite a live record;
//   - an exit removes a record only when it still carries the exiting
//     worker's token, so a stale exit cannot delete a replacement.
type ledger struct {
	mu           sync.Mutex
	known        map[string][]string // job id -> labels of assignments not yet started or completed
	retired      map[string]struct{}
	retiredOrder []string
	workers      map[string]*ledgerWorker // JIT runner name -> current charge
	nextToken    uint64
}

func newLedger() *ledger {
	return &ledger{
		known:   make(map[string][]string),
		retired: make(map[string]struct{}),
		workers: make(map[string]*ledgerWorker),
	}
}

// noteEnvelope applies one envelope's job events in a single critical
// section: the started and completed ids are retired first, then only the
// assignments not retired are recorded, whatever order the envelope listed
// them in. A started job is retired whether or not this listener holds the
// runner that took it: the job is no longer waiting for a runner, so it stops
// sizing the next one. Charges are not touched here.
func (g *ledger) noteEnvelope(assigned []*scaleset.JobAssigned, started []*scaleset.JobStarted, completed []*scaleset.JobCompleted) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, js := range started {
		if js != nil {
			g.retire(js.JobID)
		}
	}
	for _, jc := range completed {
		if jc != nil {
			g.retire(jc.JobID)
		}
	}
	for _, job := range assigned {
		if job == nil {
			continue
		}
		if _, gone := g.retired[job.JobID]; !gone {
			g.known[job.JobID] = job.RequestLabels
		}
	}
}

// retire forgets a job's assignment and remembers its id. g.mu is held.
func (g *ledger) retire(jobID string) {
	delete(g.known, jobID)
	if _, seen := g.retired[jobID]; seen {
		return
	}
	g.retired[jobID] = struct{}{}
	g.retiredOrder = append(g.retiredOrder, jobID)
	if len(g.retiredOrder) > retiredCap {
		delete(g.retired, g.retiredOrder[0])
		g.retiredOrder = g.retiredOrder[1:]
	}
}

// knownDeclared is the largest declared size among the known assignments
// (defaultJob when there are none) with their label sets, for the GPU gate.
func (g *ledger) knownDeclared() (jobSize, [][]string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.known) == 0 {
		return defaultJob, nil
	}
	var cost jobSize
	sets := make([][]string, 0, len(g.known))
	for _, labels := range g.known {
		s := jobSizeOf(labels)
		cost.cores, cost.gb = max(cost.cores, s.cores), max(cost.gb, s.gb)
		sets = append(sets, labels)
	}
	return cost, sets
}

// dispatch records the charge of the runner named name. It refuses a name that
// is already held (a duplicate or redelivered assignment) without changing
// anything; the caller then drops the runner.
func (g *ledger) dispatch(name string, w ledgerWorker) (token uint64, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, held := g.workers[name]; held {
		return 0, false
	}
	g.nextToken++
	w.token = g.nextToken
	g.workers[name] = &w
	return w.token, true
}

// started replaces the charge of the runner named name with what resize makes
// of its current record. It reports false for a runner the ledger does not
// hold, leaving every charge unchanged.
func (g *ledger) started(name string, resize func(ledgerWorker) ledgerWorker) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	w, ok := g.workers[name]
	if !ok {
		return false
	}
	token := w.token
	*w = resize(*w)
	w.token = token
	return true
}

// exit releases the charge of the runner named name, only when the record is
// still the exiting worker's own.
func (g *ledger) exit(name string, token uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if w, ok := g.workers[name]; ok && w.token == token {
		delete(g.workers, name)
	}
}

// committedSize is the size committed to held runners.
func (g *ledger) committedSize() jobSize {
	g.mu.Lock()
	defer g.mu.Unlock()
	var sum jobSize
	for _, w := range g.workers {
		sum = sum.plus(w.size)
	}
	return sum
}

// vramByGPU sums the VRAM, in GiB, held per GPU index. Key -1 counts the
// runners holding every GPU because they were not pinned, one each.
func (g *ledger) vramByGPU() map[int]int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	sums := make(map[int]int64)
	for _, w := range g.workers {
		if w.gpu < 0 {
			sums[-1]++
		} else if w.vramGB > 0 {
			sums[w.gpu] += w.vramGB
		}
	}
	return sums
}

// vramCommitted is the VRAM, in GiB, committed on GPU gpu.
func (g *ledger) vramCommitted(gpu int) int64 {
	return g.vramByGPU()[gpu]
}
