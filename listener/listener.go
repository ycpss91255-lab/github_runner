// Package listener is the provisioning glue between the official Runner Scale
// Set Client (github.com/actions/scaleset, ADR-0001 Phase 4) and the per-job
// container provisioner (lib/runner-container.sh, Phase 3). The GitHub client
// owns the outbound long-poll scale-set session protocol. This package
// reconciles Statistics.TotalAssignedJobs against the local runner pool and
// starts single-use, rootless containers for GitHub to dispatch jobs to.
package listener

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
)

// defaultReapInterval is how often the periodic orphan sweep runs (#105) when
// a Reaper is configured but no interval is set.
const defaultReapInterval = 5 * time.Minute

// defaultPoolBound is the worker-pool ceiling used when no MaxRunners is
// configured -- a sane, conservative concurrency default so an unconfigured
// listener still bounds in-flight jobs rather than spawning unboundedly.
const defaultPoolBound = 1

// defaultCapacityReportInterval is how often the periodic capacity/in-flight
// snapshot is emitted (#131) when a JobLogger is configured but no interval is
// set.
const defaultCapacityReportInterval = 30 * time.Second

// Session is the subset of the official scale-set message session
// (*scaleset.MessageSessionClient) the listener drives. Defining it as an
// interface here -- rather than taking the concrete client -- is the seam that
// makes the loop unit-testable without a live GitHub scale set: tests inject a
// fake, production injects the real client. The compile-time assertion below
// proves the real client satisfies it, so the two are interchangeable.
type Session interface {
	// GetMessage long-polls for the next scale-set message, reporting the
	// resolved runner pool bound as maxCapacity.
	GetMessage(ctx context.Context, lastMessageID int, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error)
	// AcquireJobs claims available request IDs for this session.
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
	// DeleteMessage acks a processed message so the long-poll does not
	// redeliver it.
	DeleteMessage(ctx context.Context, messageID int) error
	// Session returns the current session metadata (id, scale set, statistics).
	Session() scaleset.RunnerScaleSetSession
	// Close tears the session down -- always called when the loop exits, clean
	// or error, so a crashed job never strands the scale-set session.
	Close(ctx context.Context) error
}

// The official client must be drop-in for the Session seam, so production can
// hand a *scaleset.MessageSessionClient straight into New.
var _ Session = (*scaleset.MessageSessionClient)(nil)

// ProvisionRequest is everything the per-job container provisioner needs to run
// exactly one ephemeral job: the single-use JIT config minted for it, the
// container image to run it in, and the job's identity (for logging / the
// runner dir name). It is the in-Go shape of the arguments the Phase 3
// runner_container_run shell seam consumes.
type ProvisionRequest struct {
	JobID            string   // GitHub job id (assigned message JobID)
	RequestID        int64    // scale-set runner request ID from the assignment
	Labels           []string // the job's requested labels
	EncodedJITConfig string   // single-use server-minted JIT config for this job
	Image            string   // container image to run the job in
	// Devices are the host device nodes this runner type declares for precise
	// --device passthrough (no --privileged -- #117). Empty for a plain CPU type.
	Devices []string
	// Runtime is the container runtime / hardware shim this runner type declares
	// (e.g. "nvidia" for the GPU stack). Non-empty becomes exactly one
	// --runtime <value> on the container run; empty leaves the engine default.
	Runtime string
	// BuildTool is the daemonless image builder this runner type offers jobs
	// ("kaniko"/"buildkit"), or empty for none -- routes build jobs to the
	// daemonless build seam (#119).
	BuildTool string
	// DockerSocket is the host Docker socket path to mount for this job.
	// Empty disables the mount.
	DockerSocket string
	// JobWorkDir is the absolute same-path work folder for socket jobs.
	JobWorkDir string
	// GPU is the index of the GPU a vram-mode job is pinned to (#180), or -1
	// when the job is not pinned (a cpu job, or the GPU fail-safe with no
	// reading). A pinned job sees only this GPU (NVIDIA_VISIBLE_DEVICES and
	// its device node alone).
	GPU int
	// GPUFallback reports an unpinned job in VRAM mode.
	GPUFallback bool
	// VRAMGB is the VRAM, in GiB, charged for the job on that GPU; 0 when
	// not pinned. Recorded in the job's ledger record.
	VRAMGB int64
	// VRAMTotalMiB is the total memory, in MiB, of the card the job is
	// pinned to (#185); 0 when not pinned.
	VRAMTotalMiB int64
}

// Provisioner runs one ephemeral job in a throwaway container. The production
// implementation (ContainerProvisioner) shells out to lib/runner-container.sh;
// tests inject a recording mock. Provision returns the job's error (a non-zero
// container exit) so the listener can surface it and tear down.
type Provisioner interface {
	Provision(ctx context.Context, req ProvisionRequest) error
}

// JITConfigMinter mints the single-use, server-side JIT config a given runner
// consumes once (`run.sh --jitconfig <encoded>`) and then de-registers. The
// production implementation (ClientJITMinter, wired in main.go) calls the
// scale-set Go client's GenerateJitRunnerConfig -- a method on *Client, not on
// the message session -- so it is injected here as its own seam, mirroring the
// Session / Provisioner pattern, and mocked in tests. ADR-0001/ADR-0003 put
// minting on the Go side of the boundary; nothing in bash mints any more.
type JITConfigMinter interface {
	// Mint returns the encoded JIT config for a runner named name with the
	// given labels (the job's requested labels). An empty workFolder uses _work.
	Mint(ctx context.Context, name string, labels []string, workFolder string) (string, error)
}

// Reaper sweeps orphaned containers no longer tracked by the listener (#105),
// keyed by the managed-by label. The production implementation shells out to
// the bash reaper (lib/runner-reaper.sh, ADR-0003: reaping is bash's job); the
// listener invokes it on startup and on an interval, passing the job ids it is
// currently tracking so their live containers are spared. Tests inject a fake.
type Reaper interface {
	// Reap removes labelled containers whose job id is NOT in tracked.
	Reap(ctx context.Context, tracked []string) error
}

// DeviceDetector reports how many host devices (e.g. GPUs) are available, so
// the worker-pool bound can auto-size to hardware rather than a hardcoded
// number (#103). It is a seam: the production implementation enumerates real
// devices, tests inject a stub. DetectDevices returns the count, or an error
// when detection is unavailable (the caller then falls back to a sane default).
type DeviceDetector interface {
	DetectDevices() (int, error)
}

// HostProbe reads the host's current free headroom per resource. Unlike
// DeviceDetector (call-once sizing), it is called once per admission decision so
// reactive live-admission (ADR-0005, #163) can gate each job against a live
// reading. The production implementation is a thin shell-out; tests inject a
// stub.
type HostProbe interface {
	Probe(ctx context.Context) (HostResources, error)
}

// Config holds the listener's static knobs.
type Config struct {
	// RequestTimeout bounds each AcquireJobs and Mint request. Zero defaults
	// to 30 seconds.
	RequestTimeout time.Duration
	// DeviceDetector, when set and no explicit MaxRunners overrides it,
	// auto-sizes the worker-pool bound from the detected device count (#103).
	// A detection error or a non-positive count falls back to defaultPoolBound.
	DeviceDetector DeviceDetector
	// HostProbe, when set, drives reactive live-admission (ADR-0005, #163): the
	// listener admits each job only while every resource keeps Reserve headroom
	// free. Mutually exclusive with DeviceDetector (a type is reactive OR
	// device-sized). Nil = no reactive gate.
	HostProbe HostProbe
	// GPUProbe, when set, drives shared-GPU admission by declared VRAM (#180,
	// ADR-0007): each job declares vram-gb-<N> (none = the whole GPU) and is
	// pinned to a GPU whose committed VRAM plus its declaration fits the
	// budget and whose live free VRAM keeps Reserve. Takes precedence over
	// HostProbe; a type sets one or the other.
	GPUProbe GPUProbe
	// Reserve is the percent of each resource reactive admission keeps free.
	// Zero falls back to defaultReservePercent (defaultVRAMReservePercent with
	// a GPUProbe). Ignored when neither probe is set.
	Reserve int
	// Reaper, when set, sweeps orphaned containers on startup and on
	// ReapInterval (#105), sparing the listener's currently-tracked jobs. Nil
	// disables reaping.
	Reaper Reaper
	// ReapInterval is the periodic orphan-sweep cadence; zero falls back to
	// defaultReapInterval. Ignored when Reaper is nil.
	ReapInterval time.Duration
	// Image is the container image every ephemeral job runs in (passed to the
	// Phase 3 provisioner).
	Image string
	// Devices are this runner type's host device nodes for precise --device
	// passthrough (#117); empty for a plain CPU type. Carried into every
	// ProvisionRequest so the bash provisioner passes exactly these as --device.
	Devices []string
	// Runtime is this type's container runtime / hardware shim (e.g. "nvidia"),
	// carried into every ProvisionRequest so the bash provisioner adds exactly
	// one --runtime <value>. Empty = the engine default, no flag.
	Runtime string
	// BuildTool is this type's daemonless image builder ("kaniko"/"buildkit"),
	// carried into every ProvisionRequest to route build jobs to the daemonless
	// seam (#119). Empty = none.
	BuildTool string
	// DockerSocket is this runner type's opt-in host Docker socket path,
	// carried into every ProvisionRequest. Empty disables the mount.
	DockerSocket string
	// MaxRunners is the worker-pool bound: the ceiling on concurrently-
	// provisioned runners and the max capacity advertised to GitHub.
	// Zero falls back to defaultPoolBound. When DeviceDetector is set (#103) the
	// detected device count overrides this.
	MaxRunners int
	// OnJobErr is called with a job's ProvisionRequest and the error when its
	// container exits non-zero. A per-job failure is an isolated outcome -- it
	// is reported here and the loop continues; it never ends the loop or closes
	// the session. Nil falls back to a log.Printf default.
	OnJobErr func(req ProvisionRequest, err error)
	// JobLogger, when set, receives a structured record per finished job (id,
	// image, exit, duration) and a periodic capacity/in-flight snapshot (#131),
	// for the ephemeral path's journald audit sink. Nil disables structured
	// logging (the plain log.Printf lines remain).
	JobLogger JobLogger
	// CapacityReportInterval is the cadence of the periodic capacity/in-flight
	// snapshot (#131); zero falls back to defaultCapacityReportInterval. Ignored
	// when JobLogger is nil.
	CapacityReportInterval time.Duration
}

// Listener pairs an injected scale-set Session with a Provisioner and runs the
// demand->provision loop. Provisioning is concurrent: each acquired job runs in
// its own goroutine bounded by a worker-pool semaphore (#101), so the listen
// loop keeps long-polling instead of blocking on any single job for its whole
// duration. The pool bound is the listener's concurrency ceiling.
type Listener struct {
	session Session
	minter  JITConfigMinter
	prov    Provisioner
	cfg     Config

	bound    int           // worker-pool ceiling (max concurrent provisions)
	sem      chan struct{} // counting semaphore: one token per in-flight slot
	wg       sync.WaitGroup
	inFlight atomic.Int64 // jobs currently being provisioned (locally derived capacity, #102)
	// committedCores and committedGB sum the sizes running jobs declared
	// (ADR-0006), charged at dispatch and released when the job exits.
	// last holds the latest probe, used to clamp a declared size (cpu-cores-all,
	// ram-gb-all, or a value above the host) to the budgets.
	committedCores atomic.Int64
	committedGB    atomic.Int64
	last           atomic.Pointer[HostResources]

	// Reactive live-admission (ADR-0005, #163): when probe is set, each job is
	// admitted only while every resource keeps reserve headroom free; a job that
	// does not fit ends the reconcile round and is retried on the next message
	// (#192). Nil probe = the fixed/device ceiling path (probe-less).
	probe   HostProbe
	reserve float64 // fraction in [0,1]; the per-resource headroom kept free

	// Shared-GPU admission (#180): gpuProbe reads per-GPU VRAM; committedVRAM
	// sums, per GPU index, the GiB running jobs were charged at dispatch, and
	// lastGPUs is the latest good reading, the fail-safe's GPU list when the
	// probe errors. All guarded by vramMu.
	gpuProbe      GPUProbe
	vramMu        sync.Mutex
	committedVRAM map[int]int64
	lastGPUs      []GPU

	reapMu    sync.Mutex     // keeps new socket workdirs out of a sweep with an older tracked snapshot
	trackedMu sync.Mutex     // guards tracked
	tracked   map[string]int // canonical job id -> count of in-flight jobs sharing it (spared by the reaper, #105/#147)

	assignedMu sync.Mutex
	assigned   map[string]struct{} // raw JobIDs reserved for minting or provisioning

	// workMu guards workers and known (#192). workers holds each in-flight
	// runner's CURRENT charge by JIT runner name (the job id passed to Mint), so
	// JobStarted can re-attribute it and exit releases what is held now. known
	// holds the labels of every assignment seen and not yet started or
	// completed: a runner is minted before GitHub says which job it takes, so it
	// is charged the largest of these.
	workMu  sync.Mutex
	workers map[string]*workerCharge
	known   map[string][]string
}

// workerCharge is what one runner currently holds: a reactive size, or VRAM on
// a GPU.
type workerCharge struct {
	size     jobSize
	gpu      int
	vramGB   int64
	totalMiB int64 // the pinned card's total VRAM, kept for re-attribution when a probe omits the card
}

// New wires a Session + JITConfigMinter + Provisioner + Config into a Listener.
// The worker-pool bound is resolved by resolveBound (explicit MaxRunners >
// auto-detected device count > defaultPoolBound), and the bounding semaphore is
// sized to it.
func New(session Session, minter JITConfigMinter, prov Provisioner, cfg Config) *Listener {
	bound := resolveBound(cfg)
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 30 * time.Second
	}
	reserve := float64(defaultReservePercent) / 100
	if cfg.GPUProbe != nil {
		reserve = float64(defaultVRAMReservePercent) / 100
	}
	if cfg.Reserve > 0 {
		reserve = float64(cfg.Reserve) / 100
		if cfg.GPUProbe != nil {
			reserve = max(reserve, float64(minVRAMReservePercent)/100)
		}
	}
	return &Listener{
		session:       session,
		minter:        minter,
		prov:          prov,
		cfg:           cfg,
		bound:         bound,
		sem:           make(chan struct{}, bound),
		probe:         cfg.HostProbe,
		gpuProbe:      cfg.GPUProbe,
		committedVRAM: make(map[int]int64),
		reserve:       reserve,
		tracked:       make(map[string]int),
		assigned:      make(map[string]struct{}),
		workers:       make(map[string]*workerCharge),
		known:         make(map[string][]string),
	}
}

// resolveBound picks the worker-pool bound with a clear precedence (#103):
//
//  1. an explicit Config.MaxRunners (> 0) -- an operator override always wins;
//  2. otherwise the auto-detected host device count, when a DeviceDetector is
//     supplied and reports a positive count;
//  3. a reactive type (HostProbe set) or a vram type (GPUProbe set, #180) sizes
//     the SAFETY ceiling from the host CPU count -- the reactive or VRAM gate
//     is the real limiter, this only bounds goroutines;
//  4. otherwise defaultPoolBound -- the sane fallback when detection is absent,
//     errors, or reports a non-positive count (a zero bound would offer no
//     capacity and never run a job).
func resolveBound(cfg Config) int {
	if cfg.MaxRunners > 0 {
		return cfg.MaxRunners
	}
	if cfg.DeviceDetector != nil {
		if n, err := cfg.DeviceDetector.DetectDevices(); err == nil && n > 0 {
			return n
		}
	}
	if cfg.HostProbe != nil || cfg.GPUProbe != nil {
		if n := runtime.NumCPU(); n > 0 {
			return n
		}
	}
	return defaultPoolBound
}

// Listen advertises the resolved pool bound on every poll. It reconciles
// assigned demand at startup, on messages with statistics, and on empty polls.
// It acknowledges each envelope before acquiring its available jobs in one
// bounded request, even during shutdown. New runners pass local admission before
// minting and dispatch. Mint errors end Listen; provisioning failures are
// reported per runner. On exit, Listen drains workers and closes the session.
func (l *Listener) Listen(ctx context.Context) (err error) {
	defer func() {
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			err = nil
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		closeErr := l.session.Close(closeCtx)
		if err == nil {
			err = closeErr
		}
	}()

	// Startup orphan sweep (#105): clear any labelled leftovers from a previous
	// crash before we begin (nothing is tracked yet, so all are orphans), then
	// start the periodic sweep. stopReaper joins the periodic goroutine on exit.
	l.reap(ctx)
	backgroundCtx, stopBackground := context.WithCancel(ctx)
	stopReaper := l.startReaper(backgroundCtx)

	// Periodic capacity/in-flight reporting (#131): emit a structured snapshot of
	// pool occupancy on an interval for the journald audit sink. stopReporter
	// joins the goroutine on exit. No-op when no JobLogger is configured.
	stopReporter := l.startCapacityReporter(backgroundCtx)
	defer func() {
		l.wg.Wait()
		stopBackground()
		stopReporter()
		stopReaper()
	}()

	latest := l.session.Session().Statistics
	if err := l.reconcile(ctx, latest, nil); err != nil {
		return err
	}

	lastMessageID := 0

	for {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}

		// The protocol gets the pool ceiling. Live headroom gates dispatch
		// locally and is recorded separately in capacity snapshots.
		msg, gerr := l.session.GetMessage(ctx, lastMessageID, l.bound)
		if gerr != nil {
			// Non-cancellation poll errors end the session and surface to the caller.
			return gerr
		}
		if msg == nil {
			if err := l.reconcile(ctx, latest, nil); err != nil {
				return err
			}
			continue
		}

		if err := l.session.DeleteMessage(ctx, msg.MessageID); err != nil {
			return err
		}
		lastMessageID = msg.MessageID
		// Record the envelope's assignments before retiring started and
		// completed jobs, so a job assigned and started in one envelope is not
		// left in the known set (#192).
		l.noteAssigned(msg.JobAssignedMessages)
		l.handleJobStarted(msg.JobStartedMessages)
		l.handleJobCompleted(msg.JobCompletedMessages)
		if err := l.acquire(ctx, msg.JobAvailableMessages); err != nil {
			return err
		}
		// Every envelope retries admission: a JobStarted or JobCompleted frees
		// budget even when it carries no fresh statistics (#192).
		if msg.Statistics != nil {
			latest = msg.Statistics
		}
		if err := l.dispatch(ctx, latest, msg.JobAssignedMessages); err != nil {
			return err
		}
	}
}

// acquire claims one batch of valid request IDs from the acknowledged
// envelope's availability events.
func (l *Listener) acquire(ctx context.Context, jobs []*scaleset.JobAvailable) error {
	var requestIDs []int64
	for _, job := range jobs {
		if job != nil && job.RunnerRequestID > 0 {
			requestIDs = append(requestIDs, job.RunnerRequestID)
		}
	}
	if len(requestIDs) == 0 {
		return nil
	}
	requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.cfg.RequestTimeout)
	defer cancel()
	_, err := l.session.AcquireJobs(requestCtx, requestIDs)
	return err
}

type assignedRequest struct {
	ProvisionRequest
	rawJobID string
}

func (l *Listener) reserveAssignment(rawJobID string) bool {
	l.assignedMu.Lock()
	defer l.assignedMu.Unlock()
	if _, exists := l.assigned[rawJobID]; exists {
		return false
	}
	l.assigned[rawJobID] = struct{}{}
	return true
}

func (l *Listener) releaseAssignment(rawJobID string) {
	l.assignedMu.Lock()
	delete(l.assigned, rawJobID)
	l.assignedMu.Unlock()
}

// reconcile takes one snapshot of the shortfall. Workers count from dispatch
// through exit, including any time the runner spends waiting for a job. An
// assignment can supply metadata for one of the new runners.
func (l *Listener) reconcile(ctx context.Context, stats *scaleset.RunnerScaleSetStatistic, jobs []*scaleset.JobAssigned) error {
	l.noteAssigned(jobs)
	return l.dispatch(ctx, stats, jobs)
}

// dispatch mints runners for the shortfall against stats; the caller has
// already recorded jobs as known.
func (l *Listener) dispatch(ctx context.Context, stats *scaleset.RunnerScaleSetStatistic, jobs []*scaleset.JobAssigned) error {
	if stats == nil {
		return nil
	}
	shortfall := min(max(stats.TotalAssignedJobs, 0), l.bound) - int(l.inFlight.Load())
	if shortfall <= 0 {
		return nil
	}
	var pending []*scaleset.JobAssigned
	for _, job := range jobs {
		if job == nil {
			continue
		}
		if !l.reserveAssignment(job.JobID) {
			log.Printf("skipping duplicate assignment for job %q", job.JobID)
			continue
		}
		pending = append(pending, job)
		if len(pending) == shortfall {
			break
		}
	}
	defer func() {
		for _, job := range pending {
			l.releaseAssignment(job.JobID)
		}
	}()

	for range shortfall {
		if ctx.Err() != nil {
			return nil
		}
		// The runner is minted before GitHub says which job it takes, so it is
		// charged the largest declaration among the assignments known not to
		// have started, the default when there is none (ADR-0006, #192).
		// JobStarted corrects the charge once the real job is known.
		cost, labelSets := l.knownCost()
		if l.gpuProbe == nil && l.probe != nil && !l.admitOne(ctx, cost) {
			return nil
		}
		// Acquire a worker slot (back-pressure when the pool is full). Honour
		// cancellation so shutdown does not block forever waiting for a slot.
		select {
		case l.sem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		if ctx.Err() != nil {
			<-l.sem
			return nil
		}

		gpu, minor, vramGB, vramTotalMiB := -1, -1, int64(0), int64(0)
		if l.gpuProbe != nil {
			var ok bool
			gpu, minor, vramGB, vramTotalMiB, ok = l.admitGPU(ctx, labelSets...)
			if !ok || ctx.Err() != nil {
				<-l.sem
				return nil
			}
		}

		// Charge only now, after the slot and the ctx check (#177), so a
		// cancelled admission never holds a size or VRAM.
		var charged jobSize
		if l.gpuProbe != nil {
			l.chargeGPU(gpu, vramGB)
		} else if l.probe != nil {
			charged = l.charge(cost)
		}

		var job scaleset.JobAssigned
		hasAssignment := len(pending) > 0
		if hasAssignment {
			job = *pending[0]
		} else {
			job.JobID = "runner-" + uuid.NewString()
		}
		jobID := canonicalJobID(job.JobID)
		req := assignedRequest{
			rawJobID: job.JobID,
			ProvisionRequest: ProvisionRequest{
				JobID:        jobID,
				RequestID:    job.RunnerRequestID,
				Labels:       job.RequestLabels,
				Image:        l.cfg.Image,
				Devices:      gpuDevices(l.cfg.Devices, minor),
				Runtime:      l.cfg.Runtime,
				BuildTool:    l.cfg.BuildTool,
				DockerSocket: l.cfg.DockerSocket,
				GPU:          gpu,
				GPUFallback:  l.gpuProbe != nil && gpu < 0,
				VRAMGB:       vramGB,
				VRAMTotalMiB: vramTotalMiB,
			},
		}
		if l.cfg.DockerSocket != "" {
			workDir, err := socketJobWorkDir(jobID)
			if err != nil {
				<-l.sem
				l.release(charged)
				if l.gpuProbe != nil {
					l.releaseGPU(gpu, vramGB)
				}
				if hasAssignment {
					pending = pending[1:]
					l.releaseAssignment(req.rawJobID)
				}
				l.reportJobErr(req.ProvisionRequest, err)
				continue
			}
			req.JobWorkDir = workDir
		}
		// Once minting starts, finish the bounded request and dispatch on
		// success even if shutdown begins during the request.
		requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.cfg.RequestTimeout)
		jit, err := l.minter.Mint(requestCtx, job.JobID, job.RequestLabels, req.JobWorkDir)
		cancel()
		if err != nil {
			<-l.sem
			l.release(charged)
			if l.gpuProbe != nil {
				l.releaseGPU(gpu, vramGB)
			}
			return err
		}
		req.EncodedJITConfig = jit
		if hasAssignment {
			pending = pending[1:]
		}
		l.wg.Add(1)
		l.inFlight.Add(1)
		l.track(req.JobID)
		l.workMu.Lock()
		l.workers[req.rawJobID] = &workerCharge{size: charged, gpu: gpu, vramGB: vramGB, totalMiB: vramTotalMiB}
		l.workMu.Unlock()
		go func(req assignedRequest, hasAssignment bool) {
			defer l.wg.Done()
			defer l.inFlight.Add(-1)
			defer func() { <-l.sem }()
			defer l.releaseWorker(req.rawJobID)
			if hasAssignment {
				defer l.releaseAssignment(req.rawJobID)
			}
			defer l.untrack(req.JobID)
			// Time the job so the structured per-job record carries its duration
			// (#131). The container exit status comes from the Provision result:
			// 0 on success, the propagated container code on a non-zero exit.
			start := time.Now()
			err := l.prov.Provision(ctx, req.ProvisionRequest)
			l.logJobCompleted(req.ProvisionRequest, err, time.Since(start))
			if err != nil {
				l.reportJobErr(req.ProvisionRequest, err)
			}
		}(req, hasAssignment)
	}
	return nil
}

// reportJobErr surfaces a per-job failure, via the injected OnJobErr hook or a
// log.Printf default.
func (l *Listener) reportJobErr(req ProvisionRequest, err error) {
	if l.cfg.OnJobErr != nil {
		l.cfg.OnJobErr(req, err)
		return
	}
	log.Printf("job %s failed (isolated, listener continues): %v", req.JobID, err)
}

// logJobCompleted emits the structured per-job record (#131) when a JobLogger is
// configured: the job's id, image, container exit status, and wall-clock
// duration. A nil JobLogger makes this a no-op.
func (l *Listener) logJobCompleted(req ProvisionRequest, err error, dur time.Duration) {
	if l.cfg.JobLogger == nil {
		return
	}
	l.cfg.JobLogger.JobCompleted(JobRecord{
		JobID:    req.JobID,
		Image:    req.Image,
		Exit:     exitCodeFromErr(err),
		Duration: dur,
	})
}

// startCapacityReporter launches the periodic capacity/in-flight snapshot (#131)
// on its own goroutine, ticking every CapacityReportInterval until the context
// is done, so live pool occupancy is observable in the journal. It is a no-op
// when no JobLogger is configured. The returned stop function joins the
// goroutine so a clean shutdown waits for any in-progress report.
func (l *Listener) startCapacityReporter(ctx context.Context) (stop func()) {
	if l.cfg.JobLogger == nil {
		return func() {}
	}
	interval := l.cfg.CapacityReportInterval
	if interval <= 0 {
		interval = defaultCapacityReportInterval
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				l.reportCapacity()
			}
		}
	}()
	return func() { <-done }
}

// reportCapacity emits one capacity/in-flight snapshot (#131): the pool bound,
// the current in-flight count, and the estimated local admission headroom.
func (l *Listener) reportCapacity() {
	inFlight := int(l.inFlight.Load())
	l.cfg.JobLogger.CapacityReport(CapacityRecord{
		Bound:    l.bound,
		InFlight: inFlight,
		Capacity: l.capacityFor(inFlight),
	})
}

var socketJobIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// socketJobWorkDir names the work folder before minting. The provisioner
// creates it after the job is tracked, so the orphan sweep can spare it.
func socketJobWorkDir(jobID string) (string, error) {
	if jobID == "." || jobID == ".." || !socketJobIDPattern.MatchString(jobID) {
		return "", errors.New("invalid job ID for Docker socket work directory")
	}
	root := os.Getenv("RUNNER_WORK_ROOT")
	if root == "" {
		home := os.Getenv("RUNNER_HOME")
		if home == "" {
			// The installed binary (bin/) and provisioning script (listener/)
			// both sit one level below the default runner state tree's parent.
			exe, err := os.Executable()
			if err != nil {
				return "", err
			}
			home = filepath.Join(filepath.Dir(exe), "..", "runners")
		}
		root = strings.TrimSuffix(home, "/") + "/work"
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", errors.New("Docker socket work root must be absolute and normalized")
	}
	var suffix [8]byte
	rand.Read(suffix[:])
	return filepath.Join(root, "jit-"+jobID+"."+hex.EncodeToString(suffix[:])), nil
}

// canonicalJobID normalizes the attacker-influenced scale-set JobID to the SAME
// canonical form the per-job container's job-id label carries (#138). The label
// is produced by lib/runner-container.sh runner_job_id_label = `tr -d
// '[:cntrl:]'`, and the reaper reads that sanitized label back and EXACT-string
// compares it against the tracked set (lib/runner-reaper.sh
// _runner_reaper_is_tracked). If the Go tracked key kept the RAW JobID while the
// label was stripped, a JobID with a control char (e.g. "job\tA") would yield
// tracked="job\tA" but label="jobA" -- never equal -- so the reaper would treat
// the live, in-flight job's own container as an orphan and rm -f it mid-run. We
// canonicalize once here, at ingestion, so the Go tracked set, the script argv,
// and the resulting container label all derive from one identical string and
// the "reaper spares tracked jobs" invariant (#105) holds. The strip mirrors the
// label sanitizer exactly (control chars only); that is what the reaper compares.
func canonicalJobID(jobID string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, jobID)
}

// track / untrack maintain the set of in-flight job ids the reaper must spare
// (#105): a job's container is only an orphan once the job is no longer tracked.
//
// tracked is REFERENCE-COUNTED, not a presence set (#147). canonicalJobID is
// many-to-one: two distinct raw scale-set JobIDs differing only by a control
// char canonicalize to the same key, yet start two SEPARATE live containers
// (the container-name sanitizer maps the control char to '-', so the names
// differ -- lib/runner-container.sh:83 -- while the job-id LABEL the reaper
// compares is identical -- lib/runner-container.sh:99). Both jobs are therefore
// in-flight at once under one key. With a presence set + unconditional delete,
// the first sibling's untrack would expose the still-running other to the
// reaper (rm -f mid-job). Counting keeps the key tracked until the LAST live
// job sharing it finishes.
func (l *Listener) track(jobID string) {
	if l.cfg.DockerSocket != "" {
		l.reapMu.Lock()
		defer l.reapMu.Unlock()
	}
	l.trackedMu.Lock()
	l.tracked[jobID]++
	l.trackedMu.Unlock()
}

func (l *Listener) untrack(jobID string) {
	l.trackedMu.Lock()
	if l.tracked[jobID] <= 1 {
		delete(l.tracked, jobID)
	} else {
		l.tracked[jobID]--
	}
	l.trackedMu.Unlock()
}

// trackedJobIDs snapshots the currently in-flight job ids, handed to the reaper
// so their live containers are spared. A key is present iff at least one job
// sharing it is still in-flight (count > 0).
func (l *Listener) trackedJobIDs() []string {
	l.trackedMu.Lock()
	defer l.trackedMu.Unlock()
	ids := make([]string, 0, len(l.tracked))
	for id, n := range l.tracked {
		if n > 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

// reap runs one orphan sweep (#105) if a Reaper is configured, passing the
// currently-tracked job ids so live containers are spared. A reaper error is
// logged and swallowed -- a failed sweep must never end the listen loop.
func (l *Listener) reap(ctx context.Context) {
	if l.cfg.Reaper == nil {
		return
	}
	l.reapMu.Lock()
	defer l.reapMu.Unlock()
	if err := l.cfg.Reaper.Reap(ctx, l.trackedJobIDs()); err != nil {
		log.Printf("orphan reap failed (sweep skipped, listener continues): %v", err)
	}
}

// startReaper launches the periodic orphan sweep (#105) on its own goroutine,
// ticking every ReapInterval until the context is done. It is a no-op when no
// Reaper is configured. The returned stop function joins the goroutine, so a
// clean shutdown waits for any in-progress sweep.
func (l *Listener) startReaper(ctx context.Context) (stop func()) {
	if l.cfg.Reaper == nil {
		return func() {}
	}
	interval := l.cfg.ReapInterval
	if interval <= 0 {
		interval = defaultReapInterval
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				l.reap(ctx)
			}
		}
	}()
	return func() { <-done }
}

// capacityFor estimates spare local capacity for snapshots. For a reactive type it
// is derived from a live probe (ADR-0005, #163): how many more jobs fit while
// every resource keeps reserve headroom, capped by the safety ceiling -- a batch
// far from the line, 1 near it (source-level serialization), 0 over it, and a
// conservative 1 if the probe fails (never 0, which would starve). Otherwise it
// is the pool bound less the local in-flight count (#102), clamped to [0, bound],
// computed purely from local occupancy -- never the server's TotalAssignedJobs.
func (l *Listener) capacityFor(inFlight int) int {
	if l.gpuProbe != nil {
		return l.vramCapacity(context.Background(), inFlight)
	}
	if l.probe != nil {
		return l.reactiveCapacity(context.Background())
	}
	spare := l.bound - inFlight
	if spare < 0 {
		return 0
	}
	return spare
}

// reactiveCapacity estimates how many more default jobs can fit.
func (l *Listener) reactiveCapacity(ctx context.Context) int {
	h, err := l.probe.Probe(ctx)
	if err != nil {
		return 1
	}
	l.last.Store(&h)
	return admitCount(h, l.committedSize(), l.reserve, l.bound)
}

// admitOne is the per-job reactive gate (#163, #192): one probe, then it
// reports whether admitting one more job keeps every resource at/above the
// reserve. A job that does not fit is not admitted this round; the message loop
// keeps polling and the next dispatch decision re-probes. It fails safe -- a
// probe error admits (the semaphore ceiling is the backstop, and stranding
// acquired work is worse than a brief over-admit).
func (l *Listener) admitOne(ctx context.Context, cost jobSize) bool {
	h, err := l.probe.Probe(ctx)
	if err != nil {
		return true
	}
	l.last.Store(&h)
	return admits(h, l.committedSize(), clampSize(h, cost, l.reserve), l.reserve)
}

// charge commits an admitted job's declared size, clamped to the latest
// probe's budgets so a whole-host declaration holds exactly the whole budget,
// and returns the amount to release when the job exits. If no probe has
// succeeded, retain the declared cost so the job is fully accounted for once
// probing recovers.
func (l *Listener) charge(cost jobSize) jobSize {
	charged := cost
	if h := l.last.Load(); h != nil {
		charged = clampSize(*h, cost, l.reserve)
	}
	l.committedCores.Add(charged.cores)
	l.committedGB.Add(charged.gb)
	return charged
}

// noteAssigned records the labels of assignments not yet started (#192).
func (l *Listener) noteAssigned(jobs []*scaleset.JobAssigned) {
	l.workMu.Lock()
	defer l.workMu.Unlock()
	for _, job := range jobs {
		if job != nil {
			l.known[job.JobID] = job.RequestLabels
		}
	}
}

// knownCost is the size a new runner is charged: the largest declared size
// among the known not-yet-started assignments (defaultJob when none), plus
// those assignments' label sets for the GPU gate.
func (l *Listener) knownCost() (jobSize, [][]string) {
	l.workMu.Lock()
	defer l.workMu.Unlock()
	if len(l.known) == 0 {
		return defaultJob, nil
	}
	var cost jobSize
	sets := make([][]string, 0, len(l.known))
	for _, labels := range l.known {
		s := jobSizeOf(labels)
		cost.cores, cost.gb = max(cost.cores, s.cores), max(cost.gb, s.gb)
		sets = append(sets, labels)
	}
	return cost, sets
}

// handleJobStarted re-attributes each started job's runner to the size the job
// really declared (#192): the runner was charged the largest known declaration
// when it was minted. A runner this listener does not hold is ignored.
func (l *Listener) handleJobStarted(started []*scaleset.JobStarted) {
	for _, js := range started {
		if js == nil {
			continue
		}
		l.workMu.Lock()
		delete(l.known, js.JobID)
		w, ok := l.workers[js.RunnerName]
		if !ok {
			l.workMu.Unlock()
			log.Printf("job started on unknown runner %q: charge left unchanged", js.RunnerName)
			continue
		}
		switch {
		case l.gpuProbe != nil:
			l.reattributeGPU(w, js.RequestLabels)
		case l.probe != nil:
			size := jobSizeOf(js.RequestLabels)
			if h := l.last.Load(); h != nil {
				size = clampSize(*h, size, l.reserve)
			}
			l.committedCores.Add(size.cores - w.size.cores)
			l.committedGB.Add(size.gb - w.size.gb)
			w.size = size
		}
		l.workMu.Unlock()
	}
}

// reattributeGPU moves a pinned runner's VRAM charge to the started job's
// declaration, on the same card. workMu is held.
func (l *Listener) reattributeGPU(w *workerCharge, labels []string) {
	if w.gpu < 0 {
		return
	}
	l.vramMu.Lock()
	defer l.vramMu.Unlock()
	gb := int64(jobVRAM(labels, int(wholeGPU)))
	total := w.totalMiB
	for _, g := range l.lastGPUs {
		if g.Index == w.gpu && total == 0 {
			total = g.TotalMiB
		}
	}
	if total > 0 {
		gb = min(gb, int64(vramBudget(GPU{TotalMiB: total}, l.reserve)))
	}
	l.committedVRAM[w.gpu] += gb - w.vramGB
	if l.committedVRAM[w.gpu] <= 0 {
		delete(l.committedVRAM, w.gpu)
	}
	w.vramGB = gb
}

// handleJobCompleted forgets assignments that finished without a runner of
// ours seeing them start.
func (l *Listener) handleJobCompleted(done []*scaleset.JobCompleted) {
	l.workMu.Lock()
	defer l.workMu.Unlock()
	for _, jc := range done {
		if jc != nil {
			delete(l.known, jc.JobID)
		}
	}
}

// releaseWorker returns what a runner holds NOW when it exits.
func (l *Listener) releaseWorker(name string) {
	l.workMu.Lock()
	w := l.workers[name]
	delete(l.workers, name)
	l.workMu.Unlock()
	if w == nil {
		return
	}
	l.release(w.size)
	if l.gpuProbe != nil {
		l.releaseGPU(w.gpu, w.vramGB)
	}
}

// release returns a job's charged size when it exits or fails to start.
func (l *Listener) release(charged jobSize) {
	l.committedCores.Add(-charged.cores)
	l.committedGB.Add(-charged.gb)
}

// committedSize is the total size committed to running jobs.
func (l *Listener) committedSize() jobSize {
	return jobSize{cores: l.committedCores.Load(), gb: l.committedGB.Load()}
}

// admitGPU is the per-job shared-GPU gate (#180, ADR-0007, #192): one probe and
// one pickGPU, returning the GPU index, device minor and GiB to charge there,
// plus that card's total MiB (#185; 0 when not pinned). The total is taken from
// the selected reading under the same lock, never looked up later in a snapshot
// the capacity reporter may have replaced. It returns false when no GPU can
// take the job's declared VRAM this round; the next dispatch decision re-probes.
//
// It fails safe when the probe errors: whole-GPU, one job per GPU, over the
// last good GPU list (only a GPU with nothing committed takes a job, charged
// its whole budget). With no reading ever, it admits only while nothing is in
// flight, and the unpinned job holds the host until it exits.
// Run serializes dispatch, so only releases can change commitments between
// this selection and chargeGPU.
func (l *Listener) admitGPU(ctx context.Context, labelSets ...[]string) (gpu, minor int, gb, totalMiB int64, ok bool) {
	// The largest declaration among the label sets (#192); no set means a
	// whole GPU.
	want := int64(0)
	for _, labels := range labelSets {
		want = max(want, int64(jobVRAM(labels, int(wholeGPU))))
	}
	if want == 0 {
		want = wholeGPU
	}
	gpus, err := l.gpuProbe.Probe(ctx)
	l.vramMu.Lock()
	defer l.vramMu.Unlock()
	if err == nil && len(gpus) > 0 {
		l.lastGPUs = gpus
	} else {
		gpus, want = idleReadings(l.lastGPUs), wholeGPU
	}
	if l.committedVRAM[-1] != 0 {
		return 0, 0, 0, 0, false
	}
	switch {
	case len(gpus) > 0:
		selected, cost, fits := pickGPU(gpus, l.committedVRAM, want, l.reserve)
		if !fits {
			return 0, 0, 0, 0, false
		}
		return selected.Index, selected.Minor, cost, selected.TotalMiB, true
	case l.inFlight.Load() == 0:
		return -1, -1, 0, 0, true
	}
	return 0, 0, 0, 0, false
}

// idleReadings returns the GPUs with their stale live usage dropped, for the
// fail-safe: without a fresh reading only the committed VRAM is known.
func idleReadings(gpus []GPU) []GPU {
	out := make([]GPU, len(gpus))
	for i, g := range gpus {
		g.UsedMiB, g.FreeMiB = 0, g.TotalMiB
		out[i] = g
	}
	return out
}

// chargeGPU commits gb GiB on GPU gpu at dispatch. An unpinned job (gpu < 0)
// holds every GPU until it exits, even if the probe recovers.
func (l *Listener) chargeGPU(gpu int, gb int64) {
	if gpu < 0 {
		gb = 1
	}
	l.vramMu.Lock()
	l.committedVRAM[gpu] += gb
	l.vramMu.Unlock()
}

// releaseGPU returns a job's charged VRAM when it exits or fails to start.
func (l *Listener) releaseGPU(gpu int, gb int64) {
	if gpu < 0 {
		gb = 1
	}
	l.vramMu.Lock()
	if l.committedVRAM[gpu] -= gb; l.committedVRAM[gpu] <= 0 {
		delete(l.committedVRAM, gpu)
	}
	l.vramMu.Unlock()
}

// vramCommitted is the VRAM, in GiB, committed to running jobs on GPU gpu.
func (l *Listener) vramCommitted(gpu int) int64 {
	l.vramMu.Lock()
	defer l.vramMu.Unlock()
	return l.committedVRAM[gpu]
}

// vramCapacity estimates how many GPUs can take another minimum-size job,
// constrained by free worker slots and the same fallback as admission.
func (l *Listener) vramCapacity(ctx context.Context, inFlight int) int {
	slots := l.bound - inFlight
	if slots <= 0 {
		return 0
	}
	gpus, err := l.gpuProbe.Probe(ctx)
	l.vramMu.Lock()
	defer l.vramMu.Unlock()
	want := int64(1)
	if err != nil || len(gpus) == 0 {
		gpus, want = idleReadings(l.lastGPUs), wholeGPU
	} else {
		l.lastGPUs = gpus
	}
	if l.committedVRAM[-1] != 0 {
		return 0
	}
	if len(gpus) == 0 && inFlight == 0 {
		return 1
	}
	n := 0
	for _, g := range gpus {
		if _, _, ok := pickGPU([]GPU{g}, l.committedVRAM, want, l.reserve); ok {
			n++
		}
	}
	return min(n, slots)
}
