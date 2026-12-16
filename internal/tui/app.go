package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/olucasandrade/kaptanto/internal/admin"
	"github.com/olucasandrade/kaptanto/internal/adminclient"
	"github.com/olucasandrade/kaptanto/internal/doctor"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/top"
)

const (
	tabOverview = iota
	tabStream
	tabTape
	tabRewind
	tabReplay
	tabVerify
	tabDLQ
	tabActions
	tabDoctor
)

var tabNames = []string{"Overview", "Stream", "Tape", "Rewind", "Replay", "Verify", "DLQ", "Actions", "Doctor"}

type streamMsg struct {
	gen int
	ev  *event.ChangeEvent
	err error
}

// App is the interactive terminal control-plane state machine.
type App struct {
	client *adminclient.Client
	keys   <-chan Key

	tab       int
	status    string
	statusErr bool
	tick      int

	// overview
	statusInfo map[string]any
	snap       *top.Snapshot
	prevSnap   *top.Snapshot
	healthOK   bool

	// stream
	streamActive bool
	streamGen    int
	streamCancel context.CancelFunc
	streamCh     chan streamMsg
	streamEvents []*event.ChangeEvent
	streamSel    int
	streamDetail bool
	streamFocus  int
	streamFields []string // consumer, tables

	// tape
	tape *admin.TapeSummary

	// rewind
	rewindFields []string // table, at, key, target_dsn
	rewindChecks []bool   // allow_partial, sync_deletes, yes
	rewindFocus  int
	rewindOut    string

	// replay
	replayFields []string // from, to, tables, operations, target
	replayChecks []bool   // dry_run, continue_on_error
	replayFocus  int
	replayJobs   []admin.ReplayJobStatus
	replaySel    int

	// verify
	verifyResp *admin.VerifyResponse

	// dlq
	dlqEntries []map[string]any
	dlqSel     int
	dlqDetail  bool
	dlqTarget  string
	dlqConfirm bool

	// actions / doctor
	actions []admin.ActionView
	doc     *doctor.Result
}

// NewApp constructs the TUI app backed by an admin client.
func NewApp(client *adminclient.Client) *App {
	a := &App{
		client:       client,
		streamCh:     make(chan streamMsg, 128),
		streamFields: []string{"tui", ""},
		rewindFields: []string{"", "10m", "", ""},
		rewindChecks: []bool{false, false, false},
		replayFields: []string{"", "now", "", "", "primary"},
		replayChecks: []bool{false, false},
		dlqTarget:    "primary",
	}
	return a
}

// Run runs the interactive TUI until q/Ctrl-C or ctx cancellation.
func (a *App) Run(ctx context.Context, out io.Writer) error {
	term, err := Open(out)
	if err != nil {
		return err
	}
	defer term.Close()
	a.keys = StartKeys(os.Stdin)
	a.refreshCurrent(ctx)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	a.render(term)
	for {
		select {
		case <-ctx.Done():
			a.stopStream()
			return nil
		case k, ok := <-a.keys:
			if !ok {
				a.stopStream()
				return nil
			}
			if a.handleKey(ctx, k) {
				a.stopStream()
				return nil
			}
			a.render(term)
		case msg := <-a.streamCh:
			if msg.gen != a.streamGen || !a.streamActive {
				continue
			}
			if msg.ev != nil {
				a.streamEvents = append([]*event.ChangeEvent{msg.ev}, a.streamEvents...)
				if len(a.streamEvents) > 100 {
					a.streamEvents = a.streamEvents[:100]
				}
				if len(a.streamEvents) == 1 {
					a.streamSel = 0
				}
			}
			if msg.err != nil && !errors.Is(msg.err, context.Canceled) {
				a.setStatus("stream error: "+msg.err.Error(), true)
				a.streamActive = false
			}
			a.render(term)
		case <-ticker.C:
			a.tick++
			a.onTick(ctx)
			a.render(term)
		}
	}
}

func (a *App) setStatus(s string, isErr bool) {
	a.status = s
	a.statusErr = isErr
}

func (a *App) onTick(ctx context.Context) {
	switch a.tab {
	case tabOverview:
		a.refreshOverview(ctx)
	case tabReplay:
		a.refreshReplayJobs(ctx)
	case tabDLQ:
		if a.tick%2 == 0 {
			a.refreshDLQ(ctx)
		}
	case tabActions:
		if a.tick%3 == 0 {
			a.refreshActions(ctx)
		}
	}
}

func (a *App) refreshCurrent(ctx context.Context) {
	switch a.tab {
	case tabOverview:
		a.refreshOverview(ctx)
	case tabTape:
		a.refreshTape(ctx)
	case tabRewind:
		// no auto network call
	case tabReplay:
		a.refreshReplayJobs(ctx)
	case tabDLQ:
		a.refreshDLQ(ctx)
	case tabActions:
		a.refreshActions(ctx)
	}
}

func timeoutCtx(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, 5*time.Second)
}

func (a *App) refreshOverview(ctx context.Context) {
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	st, err := a.client.Status(cctx)
	if err != nil {
		a.setStatus("overview: "+err.Error(), true)
		return
	}
	text, err := a.client.MetricsText(cctx)
	if err != nil {
		a.setStatus("metrics: "+err.Error(), true)
		return
	}
	samples, err := top.ParseMetrics(strings.NewReader(text))
	if err != nil {
		a.setStatus("metrics parse: "+err.Error(), true)
		return
	}
	snap := top.Aggregate(samples, time.Now(), a.prevSnap)
	snap.HealthOK = a.client.HealthOK(cctx)
	a.healthOK = snap.HealthOK
	a.statusInfo = st
	a.prevSnap = a.snap
	a.snap = &snap
}

func (a *App) refreshTape(ctx context.Context) {
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	t, err := a.client.Tape(cctx)
	if err != nil {
		a.setStatus("tape: "+err.Error(), true)
		return
	}
	a.tape = t
}

func (a *App) refreshReplayJobs(ctx context.Context) {
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	jobs, err := a.client.ListReplays(cctx)
	if err != nil {
		a.setStatus("replays: "+err.Error(), true)
		return
	}
	a.replayJobs = jobs
	if a.replaySel >= len(jobs) {
		a.replaySel = max(0, len(jobs)-1)
	}
}

func (a *App) refreshDLQ(ctx context.Context) {
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	entries, err := a.client.DLQList(cctx, "", "", 200)
	if err != nil {
		// DLQ may simply be disabled; show message without alarming.
		a.dlqEntries = nil
		a.setStatus("dlq: "+err.Error(), false)
		return
	}
	a.dlqEntries = entries
	if a.dlqSel >= len(entries) {
		a.dlqSel = max(0, len(entries)-1)
	}
}

func (a *App) refreshActions(ctx context.Context) {
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	acts, err := a.client.Actions(cctx)
	if err != nil {
		a.setStatus("actions: "+err.Error(), true)
		return
	}
	a.actions = acts
}

func (a *App) runVerify(ctx context.Context) {
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	v, err := a.client.Verify(cctx)
	if err != nil {
		a.setStatus("verify: "+err.Error(), true)
		return
	}
	a.verifyResp = v
	if v.OK {
		a.setStatus("verification OK", false)
	} else {
		a.setStatus("verification FAILED", true)
	}
}

func (a *App) runDoctor(ctx context.Context) {
	a.setStatus("running doctor…", false)
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	res, err := a.client.Doctor(cctx)
	if err != nil {
		a.setStatus("doctor: "+err.Error(), true)
		return
	}
	a.doc = res
	if res.OK {
		a.setStatus("doctor: ready", false)
	} else {
		a.setStatus("doctor: blocking issues found", true)
	}
}

func (a *App) startStream() {
	ctx, cancel := context.WithCancel(context.Background())
	a.streamCancel = cancel
	a.streamGen++
	gen := a.streamGen
	a.streamActive = true
	params := url.Values{}
	consumer := strings.TrimSpace(a.streamFields[0])
	if consumer == "" {
		consumer = "tui"
	}
	params.Set("consumer", consumer)
	if t := strings.TrimSpace(a.streamFields[1]); t != "" {
		params.Set("tables", t)
	}
	client := a.client
	ch := a.streamCh
	go func() {
		resp, err := client.Stream(ctx, params)
		if err != nil {
			if ctx.Err() == nil {
				select {
				case ch <- streamMsg{gen: gen, err: err}:
				default:
				}
			}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
		var data []string
		flush := func() {
			if len(data) == 0 {
				return
			}
			raw := strings.Join(data, "\n")
			data = data[:0]
			var ev event.ChangeEvent
			if err := json.Unmarshal([]byte(raw), &ev); err == nil {
				select {
				case ch <- streamMsg{gen: gen, ev: &ev}:
				case <-ctx.Done():
				}
			}
		}
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				flush()
				continue
			}
			if strings.HasPrefix(line, "data:") {
				data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		flush()
		if err := sc.Err(); err != nil && ctx.Err() == nil {
			select {
			case ch <- streamMsg{gen: gen, err: err}:
			default:
			}
		}
	}()
}

func (a *App) stopStream() {
	if a.streamCancel != nil {
		a.streamCancel()
		a.streamCancel = nil
	}
	if a.streamActive {
		a.streamActive = false
		a.streamGen++
	}
}

func editField(s string, k Key) string {
	switch k.Kind {
	case "rune":
		return s + string(k.Rune)
	case "backspace":
		r := []rune(s)
		if len(r) > 0 {
			return string(r[:len(r)-1])
		}
	case "space":
		return s + " "
	}
	return s
}

func cycleFocus(focus, delta, n int) int {
	focus += delta
	for focus < 0 {
		focus += n
	}
	return focus % n
}

func toggleCheck(b []bool, i int) {
	if i >= 0 && i < len(b) {
		b[i] = !b[i]
	}
}

//nolint:gocyclo // single key dispatch across nine interactive tabs
func (a *App) handleKey(ctx context.Context, k Key) bool {
	if k.Kind == "ctrl-c" {
		return true
	}
	if k.Kind == "rune" && k.Rune == 'Q' {
		return true
	}
	// Global tab switching with digits 1..9 when not editing a focused text field,
	// except on form tabs where digits are allowed as input. Use Ctrl-R / 'q' always.
	if k.Kind == "tab" && a.tab != tabRewind && a.tab != tabReplay && a.tab != tabStream {
		a.tab = (a.tab + 1) % len(tabNames)
		a.enterTab(ctx)
		return false
	}
	if k.Kind == "backtab" && a.tab != tabRewind && a.tab != tabReplay && a.tab != tabStream {
		a.tab = (a.tab - 1 + len(tabNames)) % len(tabNames)
		a.enterTab(ctx)
		return false
	}
	switch a.tab {
	case tabOverview:
		if k.Kind == "rune" {
			switch k.Rune {
			case 'q':
				return true
			case '1':
				a.tab = tabOverview
			case '2':
				a.tab = tabStream
				a.enterTab(ctx)
			case '3':
				a.tab = tabTape
				a.enterTab(ctx)
			case '4':
				a.tab = tabRewind
				a.enterTab(ctx)
			case '5':
				a.tab = tabReplay
				a.enterTab(ctx)
			case '6':
				a.tab = tabVerify
				a.enterTab(ctx)
			case '7':
				a.tab = tabDLQ
				a.enterTab(ctx)
			case '8':
				a.tab = tabActions
				a.enterTab(ctx)
			case '9':
				a.tab = tabDoctor
				a.enterTab(ctx)
			}
		}
	case tabStream:
		if a.handleStreamKey(k) {
			return true
		}
	case tabTape:
		if k.Kind == "rune" {
			switch k.Rune {
			case 'q':
				return true
			case 'r':
				a.refreshTape(ctx)
			case '2', '1', '4', '5', '6', '7', '8', '9':
				a.tab = int(k.Rune - '1')
				a.enterTab(ctx)
			}
		}
	case tabRewind:
		a.handleRewindKey(ctx, k)
	case tabReplay:
		a.handleReplayKey(ctx, k)
	case tabVerify:
		if k.Kind == "rune" {
			switch k.Rune {
			case 'q':
				return true
			case 'r', '\r':
				a.runVerify(ctx)
			case '2', '1', '3', '4', '5', '7', '8', '9':
				if k.Rune >= '1' && k.Rune <= '9' {
					a.tab = int(k.Rune - '1')
					a.enterTab(ctx)
				}
			}
		}
		if k.Kind == "enter" {
			a.runVerify(ctx)
		}
	case tabDLQ:
		a.handleDLQKey(ctx, k)
	case tabActions:
		if k.Kind == "rune" {
			switch k.Rune {
			case 'q':
				return true
			case 'r':
				a.refreshActions(ctx)
			default:
				if k.Rune >= '1' && k.Rune <= '9' {
					a.tab = int(k.Rune - '1')
					a.enterTab(ctx)
				}
			}
		}
	case tabDoctor:
		if k.Kind == "rune" {
			switch k.Rune {
			case 'q':
				return true
			case 'r':
				a.runDoctor(ctx)
			default:
				if k.Rune >= '1' && k.Rune <= '9' {
					a.tab = int(k.Rune - '1')
					a.enterTab(ctx)
				}
			}
		}
		if k.Kind == "enter" {
			a.runDoctor(ctx)
		}
	}
	return false
}

func (a *App) enterTab(ctx context.Context) {
	switch a.tab {
	case tabStream:
		if !a.streamActive {
			a.startStream()
		}
	case tabTape:
		a.refreshTape(ctx)
	case tabReplay:
		a.refreshReplayJobs(ctx)
	case tabVerify:
		if a.verifyResp == nil {
			a.runVerify(ctx)
		}
	case tabDLQ:
		a.refreshDLQ(ctx)
	case tabActions:
		a.refreshActions(ctx)
	}
	a.refreshCurrent(ctx)
}

func (a *App) handleStreamKey(k Key) bool {
	switch {
	case k.Kind == "tab":
		a.streamFocus = cycleFocus(a.streamFocus, 1, 2)
	case k.Kind == "backtab":
		a.streamFocus = cycleFocus(a.streamFocus, -1, 2)
	case k.Kind == "rune" && k.Rune == 'P':
		if a.streamActive {
			a.stopStream()
			a.setStatus("stream stopped", false)
		} else {
			a.startStream()
			a.setStatus("stream started (consumer "+a.streamFields[0]+")", false)
		}
	case k.Kind == "rune" && k.Rune == 'C':
		a.streamEvents = nil
		a.streamSel = 0
		a.streamDetail = false
	case k.Kind == "down":
		if a.streamSel < len(a.streamEvents)-1 {
			a.streamSel++
		}
	case k.Kind == "up":
		if a.streamSel > 0 {
			a.streamSel--
		}
	case k.Kind == "enter":
		a.streamDetail = !a.streamDetail
	case k.Kind == "backspace":
		a.streamFields[a.streamFocus] = editField(a.streamFields[a.streamFocus], k)
	case k.Kind == "rune" && k.Rune == 'q':
		a.stopStream()
		return true
	default:
		if k.Kind == "rune" {
			a.streamFields[a.streamFocus] = editField(a.streamFields[a.streamFocus], k)
		}
	}
	return false
}

func (a *App) handleRewindKey(ctx context.Context, k Key) {
	total := 4 + 3
	switch k.Kind {
	case "tab":
		a.rewindFocus = cycleFocus(a.rewindFocus, 1, total)
	case "backtab":
		a.rewindFocus = cycleFocus(a.rewindFocus, -1, total)
	case "enter":
		a.doRewindPreview(ctx, "jsonl")
	case "ctrl-s":
		a.doRewindPreview(ctx, "sql")
	case "ctrl-a":
		a.doRewindApply(ctx)
	case "down":
		a.rewindFocus = cycleFocus(a.rewindFocus, 1, total)
	case "up":
		a.rewindFocus = cycleFocus(a.rewindFocus, -1, total)
	case "rune":
		if k.Rune == 'q' {
			a.setStatus("press Ctrl-C to quit (or Esc not implemented in form)", false)
			return
		}
		if a.rewindFocus < 4 {
			a.rewindFields[a.rewindFocus] = editField(a.rewindFields[a.rewindFocus], k)
		} else if k.Rune == ' ' {
			toggleCheck(a.rewindChecks, a.rewindFocus-4)
		}
	case "space":
		if a.rewindFocus >= 4 {
			toggleCheck(a.rewindChecks, a.rewindFocus-4)
		}
	case "backspace":
		if a.rewindFocus < 4 {
			a.rewindFields[a.rewindFocus] = editField(a.rewindFields[a.rewindFocus], k)
		}
	}
}

func (a *App) doRewindPreview(ctx context.Context, format string) {
	if strings.TrimSpace(a.rewindFields[0]) == "" {
		a.setStatus("rewind: table is required", true)
		return
	}
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	q := url.Values{}
	q.Set("table", strings.TrimSpace(a.rewindFields[0]))
	q.Set("at", strings.TrimSpace(a.rewindFields[1]))
	if strings.TrimSpace(a.rewindFields[2]) != "" {
		q.Set("key", strings.TrimSpace(a.rewindFields[2]))
	}
	q.Set("format", format)
	if a.rewindChecks[0] {
		q.Set("allow_partial", "1")
	}
	resp, err := a.client.Rewind(cctx, q)
	if err != nil {
		a.setStatus("rewind: "+err.Error(), true)
		a.rewindOut = "error: " + err.Error()
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	meta := fmt.Sprintf("tape: %s .. %s\nsnapshot_complete=%s\n\n", resp.Header.Get("X-Kaptanto-Tape-Earliest"), resp.Header.Get("X-Kaptanto-Tape-Latest"), resp.Header.Get("X-Kaptanto-Table-Snapshot-Complete"))
	a.rewindOut = meta + string(body)
	a.setStatus("rewind preview ready ("+format+")", false)
}

func (a *App) doRewindApply(ctx context.Context) {
	req := admin.RewindApplyRequest{
		Table:        strings.TrimSpace(a.rewindFields[0]),
		At:           strings.TrimSpace(a.rewindFields[1]),
		Key:          strings.TrimSpace(a.rewindFields[2]),
		AllowPartial: a.rewindChecks[0],
		SyncDeletes:  a.rewindChecks[1],
		Yes:          a.rewindChecks[2],
		TargetDSN:    strings.TrimSpace(a.rewindFields[3]),
	}
	if req.Table == "" || req.TargetDSN == "" {
		a.setStatus("rewind apply: table and target DSN are required", true)
		return
	}
	if req.SyncDeletes && !req.Yes {
		a.setStatus("rewind apply: sync deletes requires the yes checkbox", true)
		return
	}
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	resp, err := a.client.RewindApply(cctx, req)
	if err != nil {
		a.setStatus("rewind apply: "+err.Error(), true)
		a.rewindOut = "apply error: " + err.Error()
		return
	}
	b, _ := json.MarshalIndent(resp, "", "  ")
	a.rewindOut = string(b)
	a.setStatus(fmt.Sprintf("rewind applied: %d upserts, %d deletes", resp.Summary.Upserts, resp.Summary.Deletes), false)
}

func (a *App) handleReplayKey(ctx context.Context, k Key) {
	total := 5 + 2
	switch k.Kind {
	case "tab":
		a.replayFocus = cycleFocus(a.replayFocus, 1, total)
	case "backtab":
		a.replayFocus = cycleFocus(a.replayFocus, -1, total)
	case "enter":
		a.submitReplay(ctx)
	case "rune":
		if k.Rune == 'j' {
			if a.replaySel < len(a.replayJobs)-1 {
				a.replaySel++
			}
			return
		}
		if k.Rune == 'k' {
			if a.replaySel > 0 {
				a.replaySel--
			}
			return
		}
		if k.Rune == 'c' {
			a.cancelSelectedReplay(ctx)
			return
		}
		if a.replayFocus < 5 {
			a.replayFields[a.replayFocus] = editField(a.replayFields[a.replayFocus], k)
		} else if k.Rune == ' ' {
			toggleCheck(a.replayChecks, a.replayFocus-5)
		}
	case "space":
		if a.replayFocus >= 5 {
			toggleCheck(a.replayChecks, a.replayFocus-5)
		}
	case "down":
		a.replayFocus = cycleFocus(a.replayFocus, 1, total)
	case "up":
		a.replayFocus = cycleFocus(a.replayFocus, -1, total)
	case "backspace":
		if a.replayFocus < 5 {
			a.replayFields[a.replayFocus] = editField(a.replayFields[a.replayFocus], k)
		}
	}
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (a *App) submitReplay(ctx context.Context) {
	target := strings.TrimSpace(a.replayFields[4])
	if target == "" {
		target = "primary"
	}
	req := admin.ReplayRequest{
		From: strings.TrimSpace(a.replayFields[0]), To: strings.TrimSpace(a.replayFields[1]),
		Tables: splitCSV(a.replayFields[2]), Operations: splitCSV(a.replayFields[3]),
		Target: target, DryRun: a.replayChecks[0], ContinueOnError: a.replayChecks[1],
	}
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	st, err := a.client.SubmitReplay(cctx, req)
	if err != nil {
		a.setStatus("replay: "+err.Error(), true)
		return
	}
	a.setStatus("replay job queued: "+st.ID[:min(8, len(st.ID))], false)
	a.refreshReplayJobs(ctx)
}

func (a *App) cancelSelectedReplay(ctx context.Context) {
	if len(a.replayJobs) == 0 || a.replaySel >= len(a.replayJobs) {
		a.setStatus("replay: no job selected", true)
		return
	}
	j := a.replayJobs[a.replaySel]
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	if _, err := a.client.CancelReplay(cctx, j.ID); err != nil {
		a.setStatus("cancel replay: "+err.Error(), true)
		return
	}
	a.setStatus("cancel requested: "+j.ID[:min(8, len(j.ID))], false)
	a.refreshReplayJobs(ctx)
}

func (a *App) handleDLQKey(ctx context.Context, k Key) {
	if k.Kind == "rune" {
		switch k.Rune {
		case 'j':
			if a.dlqSel < len(a.dlqEntries)-1 {
				a.dlqSel++
				a.dlqConfirm = false
				a.dlqDetail = false
			}
			return
		case 'k':
			if a.dlqSel > 0 {
				a.dlqSel--
				a.dlqConfirm = false
				a.dlqDetail = false
			}
			return
		case 'r':
			a.refreshDLQ(ctx)
			return
		case 't':
			if a.dlqTarget == "primary" {
				a.dlqTarget = "actions"
			} else {
				a.dlqTarget = "primary"
			}
			a.setStatus("DLQ replay target: "+a.dlqTarget, false)
			return
		case 'p':
			a.replaySelectedDLQ(ctx)
			return
		case 'd':
			a.deleteSelectedDLQ(ctx)
			return
		case 'q':
			return
		default:
			if k.Rune >= '1' && k.Rune <= '9' {
				a.tab = int(k.Rune - '1')
				a.enterTab(ctx)
				return
			}
		}
	}
	if k.Kind == "enter" {
		a.dlqDetail = !a.dlqDetail
	}
}

func (a *App) selectedDLQID() string {
	if len(a.dlqEntries) == 0 || a.dlqSel >= len(a.dlqEntries) {
		return ""
	}
	id, _ := a.dlqEntries[a.dlqSel]["id"].(string)
	return id
}

func (a *App) replaySelectedDLQ(ctx context.Context) {
	id := a.selectedDLQID()
	if id == "" {
		a.setStatus("DLQ: no entry selected", true)
		return
	}
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	if _, err := a.client.DLQReplay(cctx, id, a.dlqTarget); err != nil {
		a.setStatus("DLQ replay: "+err.Error(), true)
		return
	}
	a.setStatus("DLQ entry replayed to "+a.dlqTarget, false)
	a.dlqConfirm = false
	a.refreshDLQ(ctx)
}

func (a *App) deleteSelectedDLQ(ctx context.Context) {
	id := a.selectedDLQID()
	if id == "" {
		a.setStatus("DLQ: no entry selected", true)
		return
	}
	if !a.dlqConfirm {
		a.dlqConfirm = true
		a.setStatus("press d again to delete DLQ entry "+id[:min(8, len(id))], true)
		return
	}
	a.dlqConfirm = false
	cctx, cancel := timeoutCtx(ctx)
	defer cancel()
	if err := a.client.DLQDelete(cctx, id); err != nil {
		a.setStatus("DLQ delete: "+err.Error(), true)
		return
	}
	a.setStatus("DLQ entry deleted", false)
	a.dlqDetail = false
	a.refreshDLQ(ctx)
}

//nolint:gocyclo // tab renderers for nine views
func (a *App) render(term *Terminal) {
	_, h := term.Size()
	lines := make([]string, 0, h)
	health := "DOWN"
	if a.healthOK {
		health = "OK"
	}
	lines = append(lines, fmt.Sprintf("KAPTANTO TUI  %s  health=%s  [%d/%d %s]", a.client.BaseURL(), health, a.tab+1, len(tabNames), tabNames[a.tab]))
	var tabs strings.Builder
	for i, n := range tabNames {
		if i == a.tab {
			fmt.Fprintf(&tabs, "[%d %s] ", i+1, n)
		} else {
			fmt.Fprintf(&tabs, " %d %s  ", i+1, n)
		}
	}
	lines = append(lines, strings.TrimRight(tabs.String(), " "))
	var body []string
	var hints string
	switch a.tab {
	case tabOverview:
		body, hints = a.renderOverview()
	case tabStream:
		body, hints = a.renderStream()
	case tabTape:
		body, hints = a.renderTape()
	case tabRewind:
		body, hints = a.renderRewind()
	case tabReplay:
		body, hints = a.renderReplay()
	case tabVerify:
		body, hints = a.renderVerify()
	case tabDLQ:
		body, hints = a.renderDLQ()
	case tabActions:
		body, _ = a.renderActions()
		hints = "r refresh · 1-9 tabs · q/Ctrl-C quit"
	case tabDoctor:
		body, hints = a.renderDoctor()
	}
	maxBody := h - 4
	if maxBody < 1 {
		maxBody = 1
	}
	for i := 0; i < maxBody && i < len(body); i++ {
		lines = append(lines, body[i])
	}
	for len(lines) < h-1 {
		lines = append(lines, "")
	}
	statusLine := " " + a.status
	if a.statusErr && a.status != "" {
		statusLine = " ! " + a.status
	}
	lines = append(lines[:min(len(lines), h-1)], hints, suffixStatus(statusLine))
	term.Render(lines)
}

func suffixStatus(s string) string { return s }

func (a *App) renderOverview() ([]string, string) {
	out := []string{}
	if a.snap == nil {
		return []string{"loading overview…"}, "r refresh · 1-9 tabs · q/Ctrl-C quit"
	}
	s := a.snap
	out = append(out, fmt.Sprintf("events delivered: %.0f (%.1f/s)   captured: %.0f   errors: %.0f   dlq depth: %.0f",
		s.EventsTotal, s.EventsPerSec, s.CapturedTotal, sumMap(s.Errors), s.DLQDepth))
	out = append(out, fmt.Sprintf("action pending: %.0f   emitted: %.0f   mcp waits active: %.0f   total calls: %.0f",
		s.ActionPending, s.ActionEmitted, s.MCPWaitActive, s.MCPWaitCalls))
	if a.statusInfo != nil {
		out = append(out, fmt.Sprintf("output=%v source=%v retention=%v hash_chain=%v active_replays=%v",
			a.statusInfo["output"], a.statusInfo["source_type"], a.statusInfo["retention"], a.statusInfo["hash_chain"], a.statusInfo["active_replays"]))
	}
	out = append(out, "", "Tables (delivered):")
	out = append(out, mapLines(s.Tables, 8)...)
	out = append(out, "", "Consumer lag:")
	out = append(out, mapLines(s.ConsumerLag, 6)...)
	out = append(out, "", "Source lag bytes:")
	out = append(out, mapLines(s.SourceLag, 4)...)
	if len(s.Errors) > 0 {
		out = append(out, "", "Errors:")
		out = append(out, mapLines(s.Errors, 4)...)
	}
	return out, "r refresh · 1-9 tabs · q/Ctrl-C quit"
}

func sumMap(m map[string]float64) float64 {
	var n float64
	for _, v := range m {
		n += v
	}
	return n
}

func mapLines(m map[string]float64, limit int) []string {
	if len(m) == 0 {
		return []string{"  —"}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	var out []string
	for i, k := range keys {
		if i >= limit {
			out = append(out, fmt.Sprintf("  … +%d more", len(keys)-i))
			break
		}
		name := k
		if name == "" {
			name = "(unlabeled)"
		}
		out = append(out, fmt.Sprintf("  %-34s %.0f", name, m[k]))
	}
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func (a *App) renderStream() ([]string, string) {
	out := []string{}
	state := "stopped"
	if a.streamActive {
		state = "LIVE"
	}
	f0, f1 := "", ""
	if a.streamActive || true {
		f0, f1 = a.streamFields[0], a.streamFields[1]
	}
	out = append(out, fmt.Sprintf("Stream: %s  (P start/stop  C clear  up/down select  Enter detail)", state))
	out = append(out, fmt.Sprintf("Consumer: %s%s   Tables: %s%s", f0, focusMark(a.streamFocus == 0), f1, focusMark(a.streamFocus == 1)))
	out = append(out, fmt.Sprintf("Events received: %d (last 100 kept)", len(a.streamEvents)))
	out = append(out, "")
	if len(a.streamEvents) == 0 {
		out = append(out, "  (no events yet)")
	} else {
		start := 0
		maxRows := 12
		if a.streamSel >= maxRows {
			start = a.streamSel - maxRows + 1
		}
		for i := start; i < len(a.streamEvents) && i < start+maxRows; i++ {
			ev := a.streamEvents[i]
			sel := " "
			if i == a.streamSel {
				sel = ">"
			}
			key := truncate(string(ev.Key), 28)
			var row string
			if ev.Operation == event.OpDelete {
				row = string(ev.Before)
			} else {
				row = string(ev.After)
			}
			out = append(out, fmt.Sprintf("%s %s %-6s %-20s %-28s %s", sel,
				ev.Timestamp.Local().Format("15:04:05"), ev.Operation, tuiQualifiedTable(ev), key, truncate(row, 50)))
		}
		if a.streamDetail && a.streamSel < len(a.streamEvents) {
			out = append(out, "", "Selected event JSON:")
			b, _ := json.MarshalIndent(a.streamEvents[a.streamSel], "", "  ")
			out = append(out, strings.Split(string(b), "\n")...)
		}
	}
	return out, "Tab field · P start/stop · C clear · ↑↓ select · Enter detail · Ctrl-C quit"
}

func tuiQualifiedTable(ev *event.ChangeEvent) string {
	if ev.Schema == "" {
		return ev.Table
	}
	return ev.Schema + "." + ev.Table
}

func focusMark(f bool) string {
	if f {
		return "_"
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (a *App) renderTape() ([]string, string) {
	out := []string{}
	if a.tape == nil {
		return []string{"loading tape coverage… (r refresh)"}, "r refresh · 1-9 tabs · q/Ctrl-C quit"
	}
	t := a.tape
	out = append(out, fmt.Sprintf("Events: %d   earliest: %s   latest: %s", t.Events, t.Earliest.Format(time.RFC3339), t.Latest.Format(time.RFC3339)))
	out = append(out, fmt.Sprintf("Retention: %s   Hash chain: %v   Root: %s", t.Retention, t.HashChain, t.ChainRootHash))
	out = append(out, "", fmt.Sprintf("%-30s %8s %8s %-10s", "TABLE", "EVENTS", "SNAPSHOT", "COMPLETE"))
	names := make([]string, 0, len(t.Tables))
	for n := range t.Tables {
		names = append(names, n)
	}
	sortStrings(names)
	for _, n := range names {
		c := t.Tables[n]
		out = append(out, fmt.Sprintf("%-30s %8d %8d %-10v", truncate(n, 30), c.Events, c.SnapshotRows, c.SnapshotComplete))
	}
	if len(names) == 0 {
		out = append(out, "  (no tables yet)")
	}
	return out, "r refresh · 1-9 tabs · q/Ctrl-C quit"
}

func (a *App) renderRewind() ([]string, string) {
	labels := []string{"Table", "At", "Key JSON", "Target DSN"}
	checks := []string{"allow partial", "sync deletes", "yes (confirm destructive)"}
	out := []string{"Rewind — reconstruct state at a point in time and optionally apply to a target Postgres"}
	for i, l := range labels {
		val := a.rewindFields[i]
		if i == len(labels)-1 && val != "" {
			val = strings.Repeat("*", min(12, len(val))) + " (set)"
		}
		mark := " "
		if a.rewindFocus == i {
			mark = ">"
		}
		out = append(out, fmt.Sprintf("%s %-12s %s%s", mark, l+":", val, focusMark(a.rewindFocus == i)))
	}
	for i, c := range checks {
		mark := " "
		if a.rewindFocus == 4+i {
			mark = ">"
		}
		box := "[ ]"
		if a.rewindChecks[i] {
			box = "[x]"
		}
		out = append(out, fmt.Sprintf("%s %s %s", mark, box, c))
	}
	out = append(out, "", "Output:")
	out = append(out, strings.Split(a.rewindOut, "\n")...)
	return out, "Tab/↑↓ field · Enter preview JSONL · Ctrl-S SQL · Ctrl-A apply · space toggle · Ctrl-C quit"
}

func (a *App) renderReplay() ([]string, string) {
	labels := []string{"From", "To", "Tables", "Operations", "Target"}
	checks := []string{"dry run", "continue on error"}
	out := []string{"Replay — deliver retained tape events into the pipeline sink or actions"}
	for i, l := range labels {
		mark := " "
		if a.replayFocus == i {
			mark = ">"
		}
		out = append(out, fmt.Sprintf("%s %-12s %s%s", mark, l+":", a.replayFields[i], focusMark(a.replayFocus == i)))
	}
	for i, c := range checks {
		mark := " "
		if a.replayFocus == 5+i {
			mark = ">"
		}
		box := "[ ]"
		if a.replayChecks[i] {
			box = "[x]"
		}
		out = append(out, fmt.Sprintf("%s %s %s", mark, box, c))
	}
	out = append(out, "", "Replay jobs (j/k select, c cancel selected):")
	if len(a.replayJobs) == 0 {
		out = append(out, "  (no replay jobs)")
	}
	for i, j := range a.replayJobs {
		mark := " "
		if i == a.replaySel {
			mark = ">"
		}
		out = append(out, fmt.Sprintf("%s %s %-9s target=%-16s scanned=%d matched=%d delivered=%d err=%d %s",
			mark, j.ID[:min(8, len(j.ID))], j.Status, j.Request.Target, j.Scanned, j.Matched, j.Delivered, j.Errors, truncate(j.Error, 40)))
	}
	return out, "Tab field · Enter submit · space toggle · j/k select job · c cancel · Ctrl-C quit"
}

func (a *App) renderVerify() ([]string, string) {
	out := []string{"Verify — always-on hash chain + signed checkpoints"}
	if a.verifyResp == nil {
		out = append(out, "  not run yet — press Enter to run verification")
		return out, "Enter/r run verify · 1-9 tabs · q/Ctrl-C quit"
	}
	v := a.verifyResp
	status := "OK"
	if !v.OK {
		status = "FAILED"
	}
	out = append(out, fmt.Sprintf("Status: %s   checkpoints checked: %d   issues: %d", status, v.CheckpointsChecked, len(v.Issues)))
	if v.Error != "" {
		out = append(out, "Error: "+v.Error)
	}
	if v.Chain != nil {
		out = append(out, fmt.Sprintf("Hash chain: ok=%v checked=%d root=%s mismatches=%d", v.Chain.OK, v.Chain.Checked, v.Chain.RootHash, len(v.Chain.Mismatches)))
		for _, m := range v.Chain.Mismatches {
			out = append(out, fmt.Sprintf("  mismatch partition=%d seq=%d kind=%s %s", m.Partition, m.Seq, m.Kind, m.Detail))
		}
	}
	for _, is := range v.Issues {
		out = append(out, fmt.Sprintf("  issue partition=%d seq=%d kind=%s %s", is.Partition, is.Seq, is.Kind, is.Detail))
	}
	return out, "Enter/r run verify · 1-9 tabs · q/Ctrl-C quit"
}

func (a *App) renderDLQ() ([]string, string) {
	out := []string{fmt.Sprintf("Dead-letter queue — entries: %d   target: %s (t toggles primary/actions)", len(a.dlqEntries), a.dlqTarget)}
	if len(a.dlqEntries) == 0 {
		out = append(out, "  (DLQ is empty or unavailable)")
	} else {
		out = append(out, fmt.Sprintf("%1s %-10s %-26s %-18s %-8s %s", "", "ID", "CONSUMER", "TABLE", "ATTEMPTS", "REASON"))
		start := 0
		maxRows := 10
		if a.dlqSel >= maxRows {
			start = a.dlqSel - maxRows + 1
		}
		for i := start; i < len(a.dlqEntries) && i < start+maxRows; i++ {
			e := a.dlqEntries[i]
			mark := " "
			if i == a.dlqSel {
				mark = ">"
			}
			id, _ := e["id"].(string)
			consumer, _ := e["consumer_id"].(string)
			table, _ := e["table"].(string)
			reason, _ := e["reason"].(string)
			attempts := fmt.Sprintf("%v", e["attempts"])
			out = append(out, fmt.Sprintf("%s %-10s %-26s %-18s %-8s %s", mark, truncate(id, 10), truncate(consumer, 26), truncate(table, 18), attempts, truncate(reason, 40)))
		}
		if a.dlqDetail && a.dlqSel < len(a.dlqEntries) {
			out = append(out, "", "Selected DLQ entry:")
			b, _ := json.MarshalIndent(a.dlqEntries[a.dlqSel], "", "  ")
			out = append(out, strings.Split(string(b), "\n")...)
		}
	}
	hints := "j/k select · Enter detail · p replay · d delete (twice) · t target · r refresh · 1-9 tabs · q/Ctrl-C quit"
	return out, hints
}

func (a *App) renderActions() ([]string, string) {
	out := []string{"Configured action rules (secrets/params omitted)"}
	if len(a.actions) == 0 {
		out = append(out, "  (no actions configured)")
	} else {
		out = append(out, fmt.Sprintf("%-18s %-10s %-22s %-16s %-8s %-22s %s", "NAME", "TYPE", "TABLES", "OPS", "PENDING", "WINDOW", "WHERE/CHANGED"))
		for _, ac := range a.actions {
			win := "—"
			if ac.Debounce != "" {
				win = "debounce " + ac.Debounce
				if ac.MaxWait != "" {
					win += "/" + ac.MaxWait
				}
			} else if ac.Coalesce != "" {
				win = "coalesce " + ac.Coalesce
			}
			cond := ac.Where
			if len(ac.Changed) > 0 {
				if cond != "" {
					cond += " "
				}
				cond += "changed:" + strings.Join(ac.Changed, ",")
			}
			out = append(out, fmt.Sprintf("%-18s %-10s %-22s %-16s %-8d %-22s %s",
				truncate(ac.Name, 18), truncate(ac.Type, 10), truncate(strings.Join(ac.Tables, ","), 22),
				truncate(strings.Join(ac.Ops, ","), 16), ac.Pending, truncate(win, 22), truncate(cond, 40)))
		}
	}
	return out, "r refresh · 1-9 tabs · q/Ctrl-C quit"
}

func (a *App) renderDoctor() ([]string, string) {
	out := []string{"Doctor — database and pipeline readiness"}
	if a.doc == nil {
		out = append(out, "  not run yet — press Enter to run doctor checks")
		return out, "Enter/r run doctor · 1-9 tabs · q/Ctrl-C quit"
	}
	status := "NOT READY"
	if a.doc.OK {
		status = "READY"
	}
	out = append(out, "Result: "+status+"   source: "+a.doc.SourceType)
	for _, it := range a.doc.Items {
		out = append(out, fmt.Sprintf("[%s] %-22s %s", strings.ToUpper(string(it.Status)), it.Name, it.Message))
		if it.FixSQL != "" {
			for _, line := range strings.Split(it.FixSQL, "\n") {
				out = append(out, "       fix: "+line)
			}
		}
	}
	return out, "Enter/r run doctor · 1-9 tabs · q/Ctrl-C quit"
}

var _ = errors.New
