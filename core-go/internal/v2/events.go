package v2

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

var correlationRequiredPrefixes = []string{
	"run.",
	"stage.",
	"delegation.",
	"tool.",
	"permission.",
}

// SSEEvent is an immutable event with <epoch>-<seq> ID and structured correlation fields.
type SSEEvent struct {
	Epoch        string         `json:"epoch"`
	Seq          int64          `json:"seq"`
	EventType    string         `json:"type"`
	Data         map[string]any `json:"data"`
	TimestampMS  int64          `json:"timestamp_ms"`
	SessionID    *string        `json:"session_id"`
	RunID        *string        `json:"run_id"`
	StageID      *string        `json:"stage_id"`
	DelegationID *string        `json:"delegation_id"`
	CallID       *string        `json:"call_id"`
	PermissionID *string        `json:"permission_id"`
	StateVersion *int           `json:"state_version,omitempty"`
	PayloadBytes int            `json:"-"`
}

func (e SSEEvent) EventID() string {
	return fmt.Sprintf("%s-%d", e.Epoch, e.Seq)
}

func (e SSEEvent) ToPayload() map[string]any {
	out := map[string]any{
		"id":            e.EventID(),
		"epoch":         e.Epoch,
		"seq":           e.Seq,
		"type":          e.EventType,
		"timestamp_ms":  e.TimestampMS,
		"session_id":    e.SessionID,
		"run_id":        e.RunID,
		"stage_id":      e.StageID,
		"delegation_id": e.DelegationID,
		"call_id":       e.CallID,
		"permission_id": e.PermissionID,
		"data":          e.Data,
	}
	if e.StateVersion != nil {
		out["state_version"] = *e.StateVersion
	}
	return out
}

type EventOpts struct {
	SessionID    string
	RunID        string
	StageID      string
	DelegationID string
	CallID       string
	PermissionID string
	StateVersion *int
}

// EventSubscription is a bounded per-subscriber queue emitting resync_required on overflow.
type EventSubscription struct {
	SubID       string
	maxEvents   int
	maxBytes    int
	epoch       string
	mu          sync.Mutex
	cond        *sync.Cond
	queue       []SSEEvent
	queuedBytes int
	closed      bool
	overflowed  bool
}

func newEventSubscription(subID string, maxEvents, maxBytes int, epoch string) *EventSubscription {
	s := &EventSubscription{
		SubID:     subID,
		maxEvents: maxEvents,
		maxBytes:  maxBytes,
		epoch:     epoch,
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *EventSubscription) pushLocked(ev SSEEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.overflowed {
		return
	}
	if len(s.queue)+1 > s.maxEvents || s.queuedBytes+ev.PayloadBytes > s.maxBytes {
		s.overflowed = true
		s.queue = s.queue[:0]
		s.queuedBytes = 0
		resync := SSEEvent{
			Epoch:     s.epoch,
			Seq:       ev.Seq,
			EventType: "resync_required",
			Data: map[string]any{
				"reason":            "subscriber_overflow",
				"current_watermark": fmt.Sprintf("%s-%d", s.epoch, ev.Seq),
			},
			TimestampMS:  ev.TimestampMS,
			PayloadBytes: 128,
		}
		s.queue = append(s.queue, resync)
		s.queuedBytes = resync.PayloadBytes
	} else {
		s.queue = append(s.queue, ev)
		s.queuedBytes += ev.PayloadBytes
	}
	s.cond.Broadcast()
}

func (s *EventSubscription) pushResync(reason, watermark string, seq, tsMS int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	ev := SSEEvent{
		Epoch:     s.epoch,
		Seq:       seq,
		EventType: "resync_required",
		Data: map[string]any{
			"reason":            reason,
			"current_watermark": watermark,
		},
		TimestampMS:  tsMS,
		PayloadBytes: 128,
	}
	s.queue = append(s.queue, ev)
	s.queuedBytes += ev.PayloadBytes
	s.cond.Broadcast()
}

func (s *EventSubscription) Drain() []SSEEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil
	}
	out := make([]SSEEvent, len(s.queue))
	copy(out, s.queue)
	s.queue = s.queue[:0]
	s.queuedBytes = 0
	s.overflowed = false
	return out
}

func (s *EventSubscription) Pop(timeout time.Duration) (SSEEvent, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 && !s.closed && timeout > 0 {
		done := make(chan struct{})
		tmr := time.AfterFunc(timeout, func() {
			s.mu.Lock()
			s.cond.Broadcast()
			s.mu.Unlock()
			close(done)
		})
		s.cond.Wait()
		tmr.Stop()
	}
	if len(s.queue) == 0 {
		return SSEEvent{}, false, s.closed
	}
	ev := s.queue[0]
	s.queue = s.queue[1:]
	s.queuedBytes = max(0, s.queuedBytes-ev.PayloadBytes)
	if ev.EventType == "resync_required" {
		s.overflowed = false
	}
	return ev, true, s.closed
}

func (s *EventSubscription) IsClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *EventSubscription) Close() {
	s.mu.Lock()
	s.closed = true
	s.cond.Broadcast()
	s.mu.Unlock()
}

// EventBus provides thread-safe epoch-sequenced SSE broadcast and replay.
type EventBus struct {
	mu          sync.RWMutex
	budget      MemoryBudgetConfig
	epoch       string
	timeMSFn    func() int64
	seq         int64
	replay      []SSEEvent
	replayBytes int
	subs        map[string]*EventSubscription
}

func NewEventBus(budget MemoryBudgetConfig, epoch string, timeMSFn func() int64) *EventBus {
	if epoch == "" {
		epoch = "ep_" + randHex(6)
	}
	if timeMSFn == nil {
		timeMSFn = func() int64 { return time.Now().UnixMilli() }
	}
	return &EventBus{
		budget:   budget,
		epoch:    epoch,
		timeMSFn: timeMSFn,
		subs:     make(map[string]*EventSubscription),
	}
}

func (b *EventBus) Epoch() string { return b.epoch }

func (b *EventBus) Watermark() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return fmt.Sprintf("%s-%d", b.epoch, b.seq)
}

func strPtrOpt(s string) *string {
	if s == "" {
		return nil
	}
	cp := s
	return &cp
}

func (b *EventBus) Publish(eventType string, data map[string]any, opts EventOpts) (SSEEvent, error) {
	for _, p := range correlationRequiredPrefixes {
		if strings.HasPrefix(eventType, p) {
			if opts.SessionID == "" || opts.RunID == "" {
				return SSEEvent{}, fmt.Errorf("event %s requires explicit session_id and run_id", eventType)
			}
			break
		}
	}

	sanitized, _ := redactPayload(data).(map[string]any)
	if sanitized == nil {
		sanitized = map[string]any{}
	}

	b.mu.Lock()
	b.seq++
	seq := b.seq
	nowMS := b.timeMSFn()
	ev := SSEEvent{
		Epoch:        b.epoch,
		Seq:          seq,
		EventType:    eventType,
		Data:         sanitized,
		TimestampMS:  nowMS,
		SessionID:    strPtrOpt(opts.SessionID),
		RunID:        strPtrOpt(opts.RunID),
		StageID:      strPtrOpt(opts.StageID),
		DelegationID: strPtrOpt(opts.DelegationID),
		CallID:       strPtrOpt(opts.CallID),
		PermissionID: strPtrOpt(opts.PermissionID),
		StateVersion: opts.StateVersion,
	}
	raw, _ := json.Marshal(ev.ToPayload())
	ev.PayloadBytes = len(raw)

	b.replay = append(b.replay, ev)
	b.replayBytes += ev.PayloadBytes
	for len(b.replay) > b.budget.SSEReplayMaxEvents || (len(b.replay) > 1 && b.replayBytes > b.budget.SSEReplayMaxBytes) {
		evicted := b.replay[0]
		b.replay = b.replay[1:]
		b.replayBytes = max(0, b.replayBytes-evicted.PayloadBytes)
	}

	subs := make([]*EventSubscription, 0, len(b.subs))
	for _, s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.Unlock()

	for _, s := range subs {
		s.pushLocked(ev)
	}
	return ev, nil
}

func (b *EventBus) SnapshotWithWatermark(snapshotFn func() map[string]any) (map[string]any, string, *EventSubscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var snap map[string]any
	if snapshotFn != nil {
		snap = snapshotFn()
	} else {
		snap = map[string]any{}
	}
	wm := fmt.Sprintf("%s-%d", b.epoch, b.seq)
	sub := b.newSubLocked()
	return snap, wm, sub
}

func (b *EventBus) Subscribe(lastEventID string) *EventSubscription {
	b.mu.Lock()
	defer b.mu.Unlock()
	sub := b.newSubLocked()
	cursor := strings.TrimSpace(lastEventID)
	if cursor == "" {
		return sub
	}
	wm := fmt.Sprintf("%s-%d", b.epoch, b.seq)
	nowMS := b.timeMSFn()
	idx := strings.LastIndex(cursor, "-")
	if idx <= 0 {
		sub.pushResync("legacy_cursor", wm, b.seq, nowMS)
		return sub
	}
	ep := cursor[:idx]
	seqStr := cursor[idx+1:]
	lastSeq, err := strconv.ParseInt(seqStr, 10, 64)
	if err != nil {
		sub.pushResync("invalid_cursor", wm, b.seq, nowMS)
		return sub
	}
	if ep != b.epoch {
		sub.pushResync("epoch_mismatch", wm, b.seq, nowMS)
		return sub
	}
	if lastSeq > b.seq {
		sub.pushResync("future_cursor", wm, b.seq, nowMS)
		return sub
	}
	if lastSeq == b.seq {
		return sub
	}
	if len(b.replay) == 0 || lastSeq < b.replay[0].Seq-1 {
		sub.pushResync("evicted", wm, b.seq, nowMS)
		return sub
	}
	for _, ev := range b.replay {
		if ev.Seq > lastSeq {
			sub.pushLocked(ev)
		}
	}
	return sub
}

func (b *EventBus) Unsubscribe(sub *EventSubscription) {
	if sub == nil {
		return
	}
	b.mu.Lock()
	removed, ok := b.subs[sub.SubID]
	if ok {
		delete(b.subs, sub.SubID)
	}
	b.mu.Unlock()
	if removed != nil {
		removed.Close()
	}
}

func (b *EventBus) newSubLocked() *EventSubscription {
	id := "sub_" + randHex(6)
	sub := newEventSubscription(id, b.budget.SSESubMaxEvents, b.budget.SSESubMaxBytes, b.epoch)
	b.subs[id] = sub
	return sub
}

func FormatSSE(ev SSEEvent) string {
	b, _ := json.Marshal(ev.ToPayload())
	return fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", ev.EventID(), ev.EventType, string(b))
}
