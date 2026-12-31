package v2

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

type TaskSlot struct {
	RunID         string
	SessionID     string
	DemandMiB     int
	Status        string
	EnqueuedAt    time.Time
	ExpiresAt     time.Time
	StartedAt     *time.Time
	QueuePosition int
}

type HeavySlotLease struct {
	OwnerID    string
	RunID      string
	StageID    string
	Kind       string
	AcquiredAt time.Time
}

type AdmissionResult struct {
	Admitted      bool
	Status        string
	RunID         string
	StageID       string
	AvailableMiB  *int
	ReservedMiB   int
	DemandMiB     int
	QueuePosition int
	Reason        string
}

type memReservation struct {
	RunID     string
	StageID   string
	DemandMiB int
}

type memSample struct {
	At  time.Time
	MiB int
}

// ReadProcMemAvailableMiB reads MemAvailable from /proc/meminfo and floors to MiB.
func ReadProcMemAvailableMiB(path string) *int {
	if path == "" {
		path = "/proc/meminfo"
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "MemAvailable:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kib, err := strconv.Atoi(fields[1]); err == nil {
					mib := max(0, kib/1024)
					return &mib
				}
			}
			break
		}
	}
	return nil
}

// MemoryScheduler implements A/R/D/F admission control, pressure state machine,
// bounded running/queued slots, and mutually exclusive HeavySlot locking.
type MemoryScheduler struct {
	mu               sync.Mutex
	heavyCond        *sync.Cond
	budget           MemoryBudgetConfig
	memSampler       func() *int
	timeFn           func() time.Time
	sampleWindow     time.Duration
	onDropIdleHeavy  func() bool
	onPromoted       func([]string)

	samples          []memSample
	pressureState    string
	recoverySince    *time.Time
	reservations     map[string]memReservation // key: runID + "::" + stageID
	running          map[string]TaskSlot
	queued           []TaskSlot
	cancelledRuns    map[string]bool
	runStates        map[string]RunState
	suspectRuns      map[string]bool
	heavyLease       *HeavySlotLease
}

func NewMemoryScheduler(budget MemoryBudgetConfig, memSampler func() *int, onDropIdleHeavy func() bool) *MemoryScheduler {
	if memSampler == nil {
		memSampler = func() *int {
			if m := ReadProcMemAvailableMiB("/proc/meminfo"); m != nil {
				return m
			}
			// Non-Linux fallback (e.g., Windows dev tests) assumes sufficient memory unless custom sampler provided.
			def := 256
			return &def
		}
	}
	s := &MemoryScheduler{
		budget:          budget,
		memSampler:      memSampler,
		timeFn:          time.Now,
		sampleWindow:    3 * time.Second,
		onDropIdleHeavy: onDropIdleHeavy,
		pressureState:   "normal",
		reservations:    make(map[string]memReservation),
		running:         make(map[string]TaskSlot),
		cancelledRuns:   make(map[string]bool),
		runStates:       make(map[string]RunState),
		suspectRuns:     make(map[string]bool),
	}
	s.heavyCond = sync.NewCond(&s.mu)
	return s
}

func (s *MemoryScheduler) Budget() MemoryBudgetConfig { return s.budget }

func (s *MemoryScheduler) SetOnPromoted(cb func([]string)) {
	s.mu.Lock()
	s.onPromoted = cb
	s.mu.Unlock()
}

func (s *MemoryScheduler) AvailableMiB(refresh bool) *int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.timeFn()
	s.pruneSamplesLocked(now)
	if len(s.samples) == 0 && refresh {
		if m := s.memSampler(); m != nil {
			s.appendSampleLocked(now, max(0, *m))
		}
	}
	if len(s.samples) == 0 {
		return nil
	}
	minVal := s.samples[0].MiB
	for _, sm := range s.samples[1:] {
		if sm.MiB < minVal {
			minVal = sm.MiB
		}
	}
	return &minVal
}

func (s *MemoryScheduler) ReservedMiB() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reservedMiBLocked()
}

func (s *MemoryScheduler) reservedMiBLocked() int {
	sum := 0
	for _, r := range s.reservations {
		sum += r.DemandMiB
	}
	return sum
}

func (s *MemoryScheduler) PressureState(refresh bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if refresh {
		if m := s.memSampler(); m != nil {
			s.appendSampleLocked(s.timeFn(), max(0, *m))
		}
	}
	s.evaluatePressureLocked()
	return s.pressureState
}

func (s *MemoryScheduler) RegisterRunState(runID, sessionID string, state RunState) {
	s.mu.Lock()
	s.runStates[runID] = state
	s.mu.Unlock()
}

func (s *MemoryScheduler) GetRunState(runID string) (RunState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.runStates[runID]
	return st, ok
}

func (s *MemoryScheduler) MarkRunSuspect(runID string) {
	s.mu.Lock()
	if st, ok := s.runStates[runID]; !ok || !st.IsTerminal() {
		s.suspectRuns[runID] = true
	}
	s.mu.Unlock()
}

func (s *MemoryScheduler) AdmitUserTask(runID, sessionID, stageID string, demandMiB int, profiled bool) (AdmissionResult, error) {
	s.mu.Lock()
	now := s.timeFn()
	s.pruneExpiredQueueLocked(now)

	if s.cancelledRuns[runID] {
		avail := s.availableLocked(false)
		res := AdmissionResult{Admitted: false, Status: "rejected", RunID: runID, StageID: stageID, AvailableMiB: avail, ReservedMiB: s.reservedMiBLocked(), DemandMiB: max(0, demandMiB), Reason: "run_cancelled"}
		s.mu.Unlock()
		return res, nil
	}

	for rid, slot := range s.running {
		if slot.SessionID == sessionID && rid != runID {
			s.mu.Unlock()
			return AdmissionResult{}, NewDomainError(ErrSessionBusy, fmt.Sprintf("session %s already has an active run", sessionID))
		}
	}
	for _, slot := range s.queued {
		if slot.SessionID == sessionID && slot.RunID != runID {
			s.mu.Unlock()
			return AdmissionResult{}, NewDomainError(ErrSessionBusy, fmt.Sprintf("session %s already has a queued run", sessionID))
		}
	}

	if !profiled || demandMiB < 0 {
		avail := s.availableLocked(true)
		res := AdmissionResult{Admitted: false, Status: "defer", RunID: runID, StageID: stageID, AvailableMiB: avail, ReservedMiB: s.reservedMiBLocked(), Reason: "unprofiled"}
		s.mu.Unlock()
		return res, nil
	}

	avail := s.availableLocked(true)
	s.evaluatePressureLocked()
	reserved := s.reservedMiBLocked()

	if avail == nil {
		res := AdmissionResult{Admitted: false, Status: "defer", RunID: runID, StageID: stageID, ReservedMiB: reserved, DemandMiB: demandMiB, Reason: "missing_mem_sample"}
		s.mu.Unlock()
		return res, nil
	}

	if len(s.running) >= s.budget.MaxRunningUserTasks {
		res, err := s.enqueueLocked(runID, sessionID, stageID, demandMiB, avail, reserved, now, "running_slots_full")
		s.mu.Unlock()
		return res, err
	}

	if (s.pressureState != "normal" || !s.budget.CanAdmit(*avail, reserved, demandMiB)) && s.onDropIdleHeavy != nil {
		cb := s.onDropIdleHeavy
		s.mu.Unlock()
		reclaimed := cb()
		s.mu.Lock()
		if reclaimed {
			now = s.timeFn()
			if fresh := s.memSampler(); fresh != nil {
				v := max(0, *fresh)
				s.samples = []memSample{{At: now, MiB: v}}
				s.evaluatePressureLocked()
				avail = &v
				reserved = s.reservedMiBLocked()
			}
		}
	}

	if s.pressureState != "normal" {
		res, err := s.enqueueLocked(runID, sessionID, stageID, demandMiB, avail, reserved, now, "pressure_"+s.pressureState)
		s.mu.Unlock()
		return res, err
	}

	if !s.budget.CanAdmit(*avail, reserved, demandMiB) {
		res := AdmissionResult{Admitted: false, Status: "defer", RunID: runID, StageID: stageID, AvailableMiB: avail, ReservedMiB: reserved, DemandMiB: demandMiB, Reason: "insufficient_headroom"}
		s.mu.Unlock()
		return res, nil
	}

	started := now
	s.running[runID] = TaskSlot{
		RunID:      runID,
		SessionID:  sessionID,
		DemandMiB:  demandMiB,
		Status:     "running",
		EnqueuedAt: now,
		ExpiresAt:  now.Add(time.Duration(s.budget.QueueTTLSec) * time.Second),
		StartedAt:  &started,
	}
	s.runStates[runID] = RunPreparing
	if demandMiB > 0 {
		s.reservations[runID+"::"+stageID] = memReservation{RunID: runID, StageID: stageID, DemandMiB: demandMiB}
	}
	res := AdmissionResult{
		Admitted:     true,
		Status:       "running",
		RunID:        runID,
		StageID:      stageID,
		AvailableMiB: avail,
		ReservedMiB:  s.reservedMiBLocked(),
		DemandMiB:    demandMiB,
	}
	s.mu.Unlock()
	return res, nil
}

func (s *MemoryScheduler) ReserveStage(runID, stageID string, demandMiB int, profiled bool) AdmissionResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancelledRuns[runID] {
		return AdmissionResult{Admitted: false, Status: "rejected", RunID: runID, StageID: stageID, Reason: "run_cancelled"}
	}
	key := runID + "::" + stageID
	if existing, ok := s.reservations[key]; ok {
		return AdmissionResult{Admitted: true, Status: "running", RunID: runID, StageID: stageID, DemandMiB: existing.DemandMiB, ReservedMiB: s.reservedMiBLocked(), Reason: "already_reserved"}
	}
	avail := s.availableLocked(true)
	s.evaluatePressureLocked()
	reserved := s.reservedMiBLocked()
	if !profiled || demandMiB < 0 {
		return AdmissionResult{Admitted: false, Status: "defer", RunID: runID, StageID: stageID, AvailableMiB: avail, ReservedMiB: reserved, Reason: "unprofiled"}
	}
	if avail == nil || s.pressureState != "normal" || !s.budget.CanAdmit(*avail, reserved, demandMiB) {
		return AdmissionResult{Admitted: false, Status: "defer", RunID: runID, StageID: stageID, AvailableMiB: avail, ReservedMiB: reserved, DemandMiB: demandMiB, Reason: "insufficient_headroom"}
	}
	s.reservations[key] = memReservation{RunID: runID, StageID: stageID, DemandMiB: demandMiB}
	return AdmissionResult{Admitted: true, Status: "running", RunID: runID, StageID: stageID, AvailableMiB: avail, ReservedMiB: s.reservedMiBLocked(), DemandMiB: demandMiB}
}

func (s *MemoryScheduler) CompleteUserTask(runID string, terminalState RunState) []string {
	s.mu.Lock()
	delete(s.running, runID)
	s.releaseRunReservationsLocked(runID)
	if _, ok := s.runStates[runID]; ok {
		s.runStates[runID] = terminalState
	}
	delete(s.suspectRuns, runID)
	if s.heavyLease != nil && s.heavyLease.RunID == runID {
		s.heavyLease = nil
		s.heavyCond.Broadcast()
	}
	promoted := s.promoteQueuedLocked()
	cb := s.onPromoted
	s.mu.Unlock()
	if len(promoted) > 0 && cb != nil {
		cb(promoted)
	}
	return promoted
}

func (s *MemoryScheduler) CancelUserTask(runID string) bool {
	s.mu.Lock()
	s.cancelledRuns[runID] = true
	existed := false
	if _, ok := s.running[runID]; ok {
		delete(s.running, runID)
		existed = true
	}
	nextQ := s.queued[:0]
	for _, slot := range s.queued {
		if slot.RunID == runID {
			existed = true
			continue
		}
		nextQ = append(nextQ, slot)
	}
	s.queued = nextQ
	if s.releaseRunReservationsLocked(runID) {
		existed = true
	}
	if _, ok := s.runStates[runID]; ok {
		s.runStates[runID] = RunCancelled
	}
	delete(s.suspectRuns, runID)
	if s.heavyLease != nil && s.heavyLease.RunID == runID {
		s.heavyLease = nil
		s.heavyCond.Broadcast()
	}
	promoted := s.promoteQueuedLocked()
	cb := s.onPromoted
	s.mu.Unlock()
	if len(promoted) > 0 && cb != nil {
		cb(promoted)
	}
	return existed
}

func (s *MemoryScheduler) PruneExpiredQueue() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneExpiredQueueLocked(s.timeFn())
}

func (s *MemoryScheduler) AcquireHeavySlot(ownerID, runID, stageID, kind string, timeout time.Duration) *HeavySlotLease {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heavyLease != nil && s.heavyLease.OwnerID == ownerID {
		return s.heavyLease
	}
	if s.pressureState != "normal" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for s.heavyLease != nil {
		if s.pressureState != "normal" {
			return nil
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil
		}
		tmr := time.AfterFunc(rem, func() {
			s.mu.Lock()
			s.heavyCond.Broadcast()
			s.mu.Unlock()
		})
		s.heavyCond.Wait()
		tmr.Stop()
	}
	if s.pressureState != "normal" {
		return nil
	}
	lease := &HeavySlotLease{
		OwnerID:    ownerID,
		RunID:      runID,
		StageID:    stageID,
		Kind:       kind,
		AcquiredAt: s.timeFn(),
	}
	s.heavyLease = lease
	return lease
}

func (s *MemoryScheduler) ReleaseHeavySlot(ownerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heavyLease == nil || s.heavyLease.OwnerID != ownerID {
		return false
	}
	s.heavyLease = nil
	s.heavyCond.Broadcast()
	return true
}

func (s *MemoryScheduler) HeavySlotOwner() *HeavySlotLease {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heavyLease == nil {
		return nil
	}
	cp := *s.heavyLease
	return &cp
}

func (s *MemoryScheduler) enqueueLocked(runID, sessionID, stageID string, demand int, avail *int, reserved int, now time.Time, reason string) (AdmissionResult, error) {
	if len(s.queued) >= s.budget.MaxQueuedUserTasks {
		return AdmissionResult{}, NewDomainError(ErrQueueFull, "user task queue is full")
	}
	pos := len(s.queued) + 1
	slot := TaskSlot{
		RunID:         runID,
		SessionID:     sessionID,
		DemandMiB:     demand,
		Status:        "queued",
		EnqueuedAt:    now,
		ExpiresAt:     now.Add(time.Duration(s.budget.QueueTTLSec) * time.Second),
		QueuePosition: pos,
	}
	s.queued = append(s.queued, slot)
	s.runStates[runID] = RunQueued
	return AdmissionResult{
		Admitted:      false,
		Status:        "queued",
		RunID:         runID,
		StageID:       stageID,
		AvailableMiB:  avail,
		ReservedMiB:   reserved,
		DemandMiB:     demand,
		QueuePosition: pos,
		Reason:        reason,
	}, nil
}

func (s *MemoryScheduler) promoteQueuedLocked() []string {
	now := s.timeFn()
	s.pruneExpiredQueueLocked(now)
	s.evaluatePressureLocked()
	if s.pressureState != "normal" {
		return nil
	}
	var promoted []string
	for len(s.queued) > 0 && len(s.running) < s.budget.MaxRunningUserTasks {
		avail := s.availableLocked(true)
		if avail == nil {
			break
		}
		reserved := s.reservedMiBLocked()
		next := s.queued[0]
		if !s.budget.CanAdmit(*avail, reserved, next.DemandMiB) {
			break
		}
		s.queued = s.queued[1:]
		started := now
		next.Status = "running"
		next.StartedAt = &started
		next.QueuePosition = 0
		s.running[next.RunID] = next
		s.runStates[next.RunID] = RunPreparing
		if next.DemandMiB > 0 {
			s.reservations[next.RunID+"::coordinator"] = memReservation{RunID: next.RunID, StageID: "coordinator", DemandMiB: next.DemandMiB}
		}
		promoted = append(promoted, next.RunID)
	}
	return promoted
}

func (s *MemoryScheduler) pruneExpiredQueueLocked(now time.Time) []string {
	var expired []string
	kept := s.queued[:0]
	for _, slot := range s.queued {
		if !now.Before(slot.ExpiresAt) {
			expired = append(expired, slot.RunID)
			s.runStates[slot.RunID] = RunCancelled
			continue
		}
		kept = append(kept, slot)
	}
	s.queued = kept
	return expired
}

func (s *MemoryScheduler) releaseRunReservationsLocked(runID string) bool {
	prefix := runID + "::"
	removed := false
	for k := range s.reservations {
		if strings.HasPrefix(k, prefix) {
			delete(s.reservations, k)
			removed = true
		}
	}
	return removed
}

func (s *MemoryScheduler) appendSampleLocked(now time.Time, mib int) {
	s.samples = append(s.samples, memSample{At: now, MiB: mib})
	s.pruneSamplesLocked(now)
}

func (s *MemoryScheduler) pruneSamplesLocked(now time.Time) {
	cutoff := now.Add(-s.sampleWindow)
	idx := 0
	for idx < len(s.samples) && s.samples[idx].At.Before(cutoff) {
		idx++
	}
	if idx > 0 {
		s.samples = s.samples[idx:]
	}
}

func (s *MemoryScheduler) availableLocked(refresh bool) *int {
	now := s.timeFn()
	s.pruneSamplesLocked(now)
	if len(s.samples) == 0 && refresh {
		if m := s.memSampler(); m != nil {
			s.appendSampleLocked(now, max(0, *m))
		}
	}
	if len(s.samples) == 0 {
		return nil
	}
	minVal := s.samples[0].MiB
	for _, sm := range s.samples[1:] {
		if sm.MiB < minVal {
			minVal = sm.MiB
		}
	}
	return &minVal
}

func (s *MemoryScheduler) evaluatePressureLocked() {
	if len(s.samples) == 0 {
		return
	}
	minVal := s.samples[0].MiB
	for _, sm := range s.samples[1:] {
		if sm.MiB < minVal {
			minVal = sm.MiB
		}
	}
	now := s.timeFn()
	if minVal < s.budget.EmergencyMiB {
		s.pressureState = "emergency"
		s.recoverySince = nil
		return
	}
	if minVal < s.budget.ReserveFloorMiB {
		s.pressureState = "tight"
		s.recoverySince = nil
		return
	}
	if s.pressureState == "emergency" || s.pressureState == "tight" || s.pressureState == "recovery" {
		if minVal >= s.budget.RecoveryMiB {
			if s.recoverySince == nil {
				t := now
				s.recoverySince = &t
				s.pressureState = "recovery"
			} else if now.Sub(*s.recoverySince) >= time.Duration(s.budget.RecoveryHoldSec)*time.Second {
				s.pressureState = "normal"
				s.recoverySince = nil
			}
		} else {
			s.pressureState = "recovery"
			s.recoverySince = nil
		}
	}
}

func SpawnManagedCommand(cmdName string, args []string, env []string, cwd string) *exec.Cmd {
	cmd := exec.Command(cmdName, args...)
	cmd.Env = env
	cmd.Dir = cwd
	configureManagedProcess(cmd)
	return cmd
}
