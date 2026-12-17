package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/olucasandrade/kaptanto/internal/action"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/dlq"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/router"
	"github.com/olucasandrade/kaptanto/internal/routing"
	"github.com/olucasandrade/kaptanto/internal/sinkfactory"
)

// ReplayRequest is the body of POST /admin/v1/replay.
type ReplayRequest struct {
	From            string   `json:"from,omitempty"`   // RFC3339 or duration ago; empty = tape start
	To              string   `json:"to,omitempty"`     // RFC3339 or duration ago; empty = submission time
	Tables          []string `json:"tables,omitempty"` // routing globs; empty = all
	Operations      []string `json:"operations,omitempty"`
	Keys            []string `json:"keys,omitempty"`   // canonical JSON keys; empty = all
	Target          string   `json:"target,omitempty"` // "primary" (default) | "actions" | "action:<name>"
	DryRun          bool     `json:"dry_run,omitempty"`
	ContinueOnError bool     `json:"continue_on_error,omitempty"`
}

// ReplayJobStatus is the JSON view of a replay job.
type ReplayJobStatus struct {
	ID         string        `json:"id"`
	Status     string        `json:"status"` // queued | running | succeeded | failed | cancelled
	Request    ReplayRequest `json:"request"`
	Scanned    uint64        `json:"scanned"`
	Matched    uint64        `json:"matched"`
	Delivered  uint64        `json:"delivered"`
	Errors     uint64        `json:"errors"`
	StartedAt  *time.Time    `json:"started_at,omitempty"`
	FinishedAt *time.Time    `json:"finished_at,omitempty"`
	Error      string        `json:"error,omitempty"`
}

type replayJob struct {
	mu     sync.Mutex
	status ReplayJobStatus
	cancel context.CancelFunc
}

func (j *replayJob) snapshot() ReplayJobStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	st := j.status
	st.Request.Tables = append([]string(nil), st.Request.Tables...)
	st.Request.Operations = append([]string(nil), st.Request.Operations...)
	st.Request.Keys = append([]string(nil), st.Request.Keys...)
	return st
}

type replayManager struct {
	cfg        *config.Config
	metrics    *observability.KaptantoMetrics
	maxJobs    int
	partitions uint32
	el         eventlog.EventLog
	log        *slog.Logger
	sem        chan struct{}

	mu     sync.Mutex
	jobs   map[string]*replayJob
	order  []string
	closed bool
	wg     sync.WaitGroup
}

func newReplayManager(cfg *config.Config, m *observability.KaptantoMetrics, maxJobs int, partitions uint32, el eventlog.EventLog, log *slog.Logger) *replayManager {
	if maxJobs <= 0 {
		maxJobs = 1
	}
	return &replayManager{
		cfg:        cfg,
		metrics:    m,
		maxJobs:    maxJobs,
		partitions: partitions,
		el:         el,
		log:        log,
		sem:        make(chan struct{}, maxJobs),
		jobs:       make(map[string]*replayJob),
	}
}

func (rm *replayManager) ActiveCount() int {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	n := 0
	for _, j := range rm.jobs {
		st := j.snapshot().Status
		if st == "queued" || st == "running" {
			n++
		}
	}
	return n
}

func (rm *replayManager) TotalCount() int {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return len(rm.jobs)
}

func (rm *replayManager) Close() {
	rm.mu.Lock()
	if rm.closed {
		rm.mu.Unlock()
		return
	}
	rm.closed = true
	jobs := make([]*replayJob, 0, len(rm.jobs))
	for _, j := range rm.jobs {
		jobs = append(jobs, j)
	}
	rm.mu.Unlock()
	for _, j := range jobs {
		j.mu.Lock()
		if j.cancel != nil {
			j.cancel()
		}
		j.mu.Unlock()
	}
	rm.wg.Wait()
}

func (rm *replayManager) submit(ctx context.Context, req ReplayRequest) (ReplayJobStatus, int, error) {
	if rm.cfg == nil {
		return ReplayJobStatus{}, http.StatusInternalServerError, errors.New("replay unavailable: server config missing")
	}
	now := time.Now().UTC()
	var fromT time.Time
	var err error
	if strings.TrimSpace(req.From) != "" {
		fromT, err = parseAt(req.From, now)
		if err != nil {
			return ReplayJobStatus{}, http.StatusBadRequest, fmt.Errorf("from: %w", err)
		}
	}
	toT := now
	if strings.TrimSpace(req.To) != "" {
		toT, err = parseAt(req.To, now)
		if err != nil {
			return ReplayJobStatus{}, http.StatusBadRequest, fmt.Errorf("to: %w", err)
		}
	}
	if !fromT.IsZero() && toT.Before(fromT) {
		return ReplayJobStatus{}, http.StatusBadRequest, errors.New("to must not be before from")
	}
	if req.Target == "" {
		req.Target = "primary"
	}
	matcher, err := routing.Compile(routing.MatchConfig{Tables: req.Tables, Operations: req.Operations})
	if err != nil {
		return ReplayJobStatus{}, http.StatusBadRequest, err
	}
	canonKeys := make(map[string]struct{}, len(req.Keys))
	for _, k := range req.Keys {
		ck, err := canonicalJSON([]byte(k))
		if err != nil {
			return ReplayJobStatus{}, http.StatusBadRequest, fmt.Errorf("invalid key JSON %q: %w", k, err)
		}
		canonKeys[ck] = struct{}{}
	}

	rm.mu.Lock()
	if rm.closed {
		rm.mu.Unlock()
		return ReplayJobStatus{}, http.StatusServiceUnavailable, errors.New("admin server is shutting down")
	}
	active := 0
	for _, j := range rm.jobs {
		st := j.snapshot().Status
		if st == "queued" || st == "running" {
			active++
		}
	}
	if active >= rm.maxJobs {
		rm.mu.Unlock()
		return ReplayJobStatus{}, http.StatusTooManyRequests, fmt.Errorf("max concurrent replay jobs reached (%d)", rm.maxJobs)
	}
	jobCtx, cancel := context.WithCancel(ctx)
	id := ulid.Make().String()
	job := &replayJob{
		status: ReplayJobStatus{ID: id, Status: "queued", Request: req},
		cancel: cancel,
	}
	rm.jobs[id] = job
	rm.order = append(rm.order, id)
	rm.mu.Unlock()

	rm.wg.Add(1)
	go func() {
		defer rm.wg.Done()
		defer cancel()
		rm.runJob(jobCtx, job, fromT, toT, matcher, canonKeys)
	}()
	return job.snapshot(), http.StatusAccepted, nil
}

func (rm *replayManager) runJob(ctx context.Context, job *replayJob, fromT, toT time.Time, matcher *routing.Matcher, keys map[string]struct{}) {
	start := time.Now().UTC()
	job.mu.Lock()
	job.status.Status = "running"
	job.status.StartedAt = &start
	job.mu.Unlock()

	update := func(fn func(*ReplayJobStatus)) {
		job.mu.Lock()
		fn(&job.status)
		job.mu.Unlock()
	}
	finish := func(status, errMsg string) {
		end := time.Now().UTC()
		update(func(s *ReplayJobStatus) {
			s.Status = status
			s.FinishedAt = &end
			if errMsg != "" {
				s.Error = errMsg
			}
		})
	}

	req := job.snapshot().Request
	var consumers []router.Consumer
	var closers []func()
	if !req.DryRun {
		cs, cls, err := rm.buildConsumers(req.Target)
		if err != nil {
			finish("failed", fmt.Sprintf("build replay target %q: %v", req.Target, err))
			return
		}
		consumers = cs
		closers = cls
		defer func() {
			for _, cl := range closers {
				cl()
			}
		}()
	}

	// Bound the scan at the requested end time; do not filter by timestamp during
	// scanning if To == now? We always apply [from, to] filter.
	err := scanAll(ctx, rm.el, rm.partitions, func(entry eventlog.LogEntry, ev *event.ChangeEvent) error {
		update(func(s *ReplayJobStatus) { s.Scanned++ })
		if isControl(ev) {
			return nil
		}
		if !fromT.IsZero() && ev.Timestamp.Before(fromT) {
			return nil
		}
		if ev.Timestamp.After(toT) {
			return nil
		}
		if len(keys) > 0 {
			ck, err := canonicalJSON(ev.Key)
			if err != nil {
				ck = string(ev.Key)
			}
			if _, ok := keys[ck]; !ok {
				return nil
			}
		}
		ok, err := matcher.Match(ev)
		if err != nil {
			update(func(s *ReplayJobStatus) { s.Errors++ })
			if req.ContinueOnError {
				return nil
			}
			return fmt.Errorf("match event %s: %w", ev.ID, err)
		}
		if !ok {
			return nil
		}
		update(func(s *ReplayJobStatus) { s.Matched++ })
		if req.DryRun {
			return nil
		}
		for _, c := range consumers {
			if err := deliverWithRetry(ctx, c, entry); err != nil {
				update(func(s *ReplayJobStatus) { s.Errors++ })
				if req.ContinueOnError {
					continue
				}
				return fmt.Errorf("deliver event %s: %w", ev.ID, err)
			}
		}
		update(func(s *ReplayJobStatus) { s.Delivered++ })
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			finish("cancelled", "replay cancelled")
			return
		}
		finish("failed", err.Error())
		return
	}
	finish("succeeded", "")
}

func (rm *replayManager) buildConsumers(target string) ([]router.Consumer, []func(), error) {
	if target == "" || target == "primary" {
		t, err := sinkfactory.BuildPrimary(rm.cfg, rm.metrics)
		if err != nil {
			return nil, nil, err
		}
		return []router.Consumer{t.Consumer}, []func(){t.Close}, nil
	}
	cfgCopy := *rm.cfg
	switch {
	case target == "actions":
		// all actions
	case strings.HasPrefix(target, "action:"):
		name := strings.TrimPrefix(target, "action:")
		found := false
		var selected []config.ActionConfig
		for _, a := range rm.cfg.Actions {
			if a.Name == name {
				selected = append(selected, a)
				found = true
			}
		}
		if !found {
			return nil, nil, fmt.Errorf("action %q not configured", name)
		}
		cfgCopy.Actions = selected
	default:
		return nil, nil, fmt.Errorf("unknown replay target %q (use primary, actions, or action:<name>)", target)
	}
	cs, err := action.BuildConsumers(&cfgCopy, rm.metrics)
	if err != nil {
		return nil, nil, err
	}
	if len(cs) == 0 {
		return nil, nil, fmt.Errorf("target %q resolved to zero action consumers", target)
	}
	closers := make([]func(), 0, len(cs))
	for _, c := range cs {
		if cl, ok := c.(interface{ Close() }); ok {
			cc := c
			closers = append(closers, func() { cl.Close(); _ = cc })
		}
	}
	return cs, closers, nil
}

func deliverWithRetry(ctx context.Context, c router.Consumer, entry eventlog.LogEntry) error {
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		lastErr = c.Deliver(ctx, entry)
		if lastErr == nil {
			if bf, ok := c.(router.BatchFlusher); ok {
				lastErr = bf.FlushBatch(ctx, entry.PartitionID)
			}
		}
		if lastErr == nil {
			return nil
		}
		var pe router.PermanentDeliveryError
		var pfe *router.PermanentFlushError
		if errors.As(lastErr, &pe) || errors.As(lastErr, &pfe) {
			return lastErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt < maxAttempts-1 {
			backoff := 100 * time.Millisecond * time.Duration(1<<uint(attempt))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
	}
	return lastErr
}

func (rm *replayManager) list() []ReplayJobStatus {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	out := make([]ReplayJobStatus, 0, len(rm.order))
	for _, id := range rm.order {
		if j := rm.jobs[id]; j != nil {
			out = append(out, j.snapshot())
		}
	}
	return out
}

func (rm *replayManager) get(id string) (ReplayJobStatus, bool) {
	rm.mu.Lock()
	j := rm.jobs[id]
	rm.mu.Unlock()
	if j == nil {
		return ReplayJobStatus{}, false
	}
	return j.snapshot(), true
}

func (rm *replayManager) cancel(id string) (ReplayJobStatus, bool) {
	rm.mu.Lock()
	j := rm.jobs[id]
	rm.mu.Unlock()
	if j == nil {
		return ReplayJobStatus{}, false
	}
	j.mu.Lock()
	if j.cancel != nil {
		j.cancel()
	}
	j.mu.Unlock()
	return j.snapshot(), true
}

func (s *Server) handleReplaySubmit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req ReplayRequest
	dec := jsonDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	base := s.baseContext()
	st, code, err := s.replay.submit(base, req)
	if err != nil {
		writeError(w, code, err.Error())
		return
	}
	writeJSON(w, code, st)
}

func (s *Server) handleReplayList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"replays": s.replay.list()})
}

func (s *Server) handleReplayItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/admin/v1/replays/")
	if rest == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	parts := strings.Split(rest, "/")
	id := parts[0]
	if len(parts) == 2 && parts[1] == "cancel" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		st, ok := s.replay.cancel(id)
		if !ok {
			writeError(w, http.StatusNotFound, "replay job not found")
			return
		}
		writeJSON(w, http.StatusOK, st)
		return
	}
	if len(parts) != 1 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st, ok := s.replay.get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "replay job not found")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// replayDLQ dispatches one dead-lettered event directly to target and returns
// only after delivery succeeds.
func (rm *replayManager) replayDLQ(ctx context.Context, target string, e dlq.Entry) error {
	if rm.cfg == nil {
		return errors.New("replay unavailable: server config missing")
	}
	consumers, closers, err := rm.buildConsumers(target)
	if err != nil {
		return err
	}
	defer func() {
		for _, cl := range closers {
			cl()
		}
	}()
	ev, err := (&actionstatePending{payload: e.Payload}).event()
	if err != nil {
		return fmt.Errorf("decode DLQ payload: %w", err)
	}
	entry := eventlog.LogEntry{Seq: e.Seq, PartitionID: e.PartitionID, Event: ev, Raw: e.Payload}
	for _, c := range consumers {
		if err := deliverWithRetry(ctx, c, entry); err != nil {
			return err
		}
	}
	return nil
}

type actionstatePending struct{ payload []byte }

func (p *actionstatePending) event() (*event.ChangeEvent, error) {
	var ev event.ChangeEvent
	if err := json.Unmarshal(p.payload, &ev); err != nil {
		return nil, err
	}
	return &ev, nil
}
