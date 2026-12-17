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

	healthOK bool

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
	editing    bool
	offset     int
	confirm    string
	busy       bool
	result     chan *App
	viewHeight int

	// actions / doctor
	actions []admin.ActionView
	doc     *doctor.Result
}

// NewApp constructs the TUI app backed by an admin client.
func NewApp(client *adminclient.Client) *App {
	a := &App{
		client: client, result: make(chan *App, 1),
		streamCh:     make(chan streamMsg, 128),
		streamFields: []string{"tui", ""},
		rewindFields: []string{"", "10m", "", ""},
		rewindChecks: []bool{false, false, false},
		replayFields: []string{"", "now", "", "", "primary"},
		replayChecks: []bool{true, false},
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
	a.request(ctx, (*App).refreshCurrent)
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
		case result := <-a.result:
			a.complete(ctx, result)
			a.render(term)
		case msg := <-a.streamCh:
			if msg.gen != a.streamGen || !a.streamActive {
				continue
			}
			if msg.ev != nil {
				a.addEvent(msg.ev)
			}
			if msg.err != nil && !errors.Is(msg.err, context.Canceled) {
				a.setStatus("stream error: "+msg.err.Error(), true)
				a.streamActive = false
			}
			if len(a.streamCh) == 0 {
				a.render(term)
			}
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
	if a.busy || a.confirm != "" {
		return
	}
	switch a.tab {
	case tabOverview, tabReplay:
		a.request(ctx, (*App).refreshCurrent)
	case tabDLQ, tabActions:
		if a.tick%3 == 0 {
			a.request(ctx, (*App).refreshCurrent)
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
	snap := top.Aggregate(samples, time.Now(), a.snap)
	snap.HealthOK = a.client.HealthOK(cctx)
	a.healthOK = snap.HealthOK
	a.statusInfo = st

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
		if err := sc.Err(); ctx.Err() == nil {
			if err == nil {
				err = io.EOF
			}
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

func (a *App) switchView(ctx context.Context, tab int) {
	if a.tab == tab {
		return
	}
	if a.tab == tabStream {
		a.stopStream()
	}
	a.tab = tab
	a.offset = 0
	a.editing = false
	a.confirm = ""
	a.setStatus("", false)
	if tab == tabStream && !a.streamActive {
		a.startStream()
	}
	if tab == tabVerify && a.verifyResp == nil {
		a.request(ctx, (*App).runVerify)
		return
	}
	a.request(ctx, (*App).refreshCurrent)
}

func (a *App) handleKey(ctx context.Context, k Key) bool {
	if k.Kind == "ctrl-c" {
		return true
	}
	if k.Kind == "escape" {
		a.editing = false
		a.confirm = ""
		a.dlqDetail = false
		a.streamDetail = false
		a.offset = 0
		return false
	}
	if a.confirm != "" {
		a.confirmKey(ctx, k)
		return false
	}
	if a.editing {
		a.edit(k)
		return false
	}
	if k.Kind == "pageup" || k.Kind == "pagedown" {
		delta := max(1, a.viewHeight-2)
		if k.Kind == "pageup" {
			delta = -delta
		}
		a.offset = max(0, a.offset+delta)
		return false
	}
	if k.Kind == "left" || k.Kind == "right" {
		delta := 1
		if k.Kind == "left" {
			delta = -1
		}
		a.switchView(ctx, cycleFocus(a.tab, delta, len(tabNames)))
		return false
	}
	if k.Kind == "rune" {
		if k.Rune == 'q' || k.Rune == 'Q' {
			return true
		}
		if k.Rune >= '1' && k.Rune <= '9' {
			a.switchView(ctx, int(k.Rune-'1'))
			return false
		}
		if k.Rune == 'i' && a.field() != nil {
			a.editing = true
			return false
		}
	}
	a.offset = 0
	a.viewKey(ctx, k)
	return false
}

func (a *App) field() *string {
	switch a.tab {
	case tabStream:
		return &a.streamFields[a.streamFocus]
	case tabRewind:
		if a.rewindFocus < 4 {
			return &a.rewindFields[a.rewindFocus]
		}
	case tabReplay:
		if a.replayFocus < 5 {
			return &a.replayFields[a.replayFocus]
		}
	}
	return nil
}
func (a *App) edit(k Key) {
	if k.Kind == "enter" {
		a.editing = false
		return
	}
	if k.Kind == "tab" || k.Kind == "backtab" {
		a.editing = false
		a.viewKey(context.Background(), k)
		a.editing = a.field() != nil
		return
	}
	if f := a.field(); f != nil {
		*f = editField(*f, k)
	}
}

func (a *App) viewKey(ctx context.Context, k Key) {
	form := a.tab == tabRewind || a.tab == tabReplay || a.tab == tabStream
	if !form && (k.Kind == "tab" || k.Kind == "backtab") {
		delta := 1
		if k.Kind == "backtab" {
			delta = -1
		}
		a.switchView(ctx, cycleFocus(a.tab, delta, len(tabNames)))
		return
	}
	if k.Kind == "ctrl-r" || k.Rune == 'r' || (k.Kind == "enter" && (a.tab == tabVerify || a.tab == tabDoctor)) {
		switch a.tab {
		case tabVerify:
			a.request(ctx, (*App).runVerify)
		case tabDoctor:
			a.request(ctx, (*App).runDoctor)
		default:
			a.request(ctx, (*App).refreshCurrent)
		}
		return
	}
	switch a.tab {
	case tabStream:
		a.handleStreamKey(k)
	case tabRewind:
		a.handleRewindKey(ctx, k)
	case tabReplay:
		a.handleReplayKey(ctx, k)
	case tabDLQ:
		a.handleDLQKey(ctx, k)
	}
}

func (a *App) handleStreamKey(k Key) {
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
	}
}

func (a *App) handleRewindKey(ctx context.Context, k Key) {
	total := 4 + 3
	switch k.Kind {
	case "tab":
		a.rewindFocus = cycleFocus(a.rewindFocus, 1, total)
	case "backtab":
		a.rewindFocus = cycleFocus(a.rewindFocus, -1, total)
	case "enter":
		a.request(ctx, func(b *App, c context.Context) { b.doRewindPreview(c, "jsonl") })
	case "ctrl-s":
		a.request(ctx, func(b *App, c context.Context) { b.doRewindPreview(c, "sql") })
	case "ctrl-a":
		action := "Upsert"
		if a.rewindChecks[1] {
			action = "Upsert + delete"
		}
		a.ask(action + " " + a.rewindFields[0] + " at " + a.rewindFields[1] + "?")
	case "down":
		a.rewindFocus = cycleFocus(a.rewindFocus, 1, total)
	case "up":
		a.rewindFocus = cycleFocus(a.rewindFocus, -1, total)
	case "rune":
		if k.Rune == ' ' && a.rewindFocus >= 4 {
			toggleCheck(a.rewindChecks, a.rewindFocus-4)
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
		a.request(ctx, (*App).submitReplay)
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
			if a.replaySel < len(a.replayJobs) {
				a.ask("Cancel replay " + a.replayJobs[a.replaySel].ID + "?")
			}
			return
		}
		if k.Rune == ' ' && a.replayFocus >= 5 {
			toggleCheck(a.replayChecks, a.replayFocus-5)
		}
	case "down":
		a.replayFocus = cycleFocus(a.replayFocus, 1, total)
	case "up":
		a.replayFocus = cycleFocus(a.replayFocus, -1, total)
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
	switch {
	case k.Kind == "up" || k.Rune == 'k':
		a.dlqSel = max(0, a.dlqSel-1)
	case k.Kind == "down" || k.Rune == 'j':
		a.dlqSel = max(0, min(len(a.dlqEntries)-1, a.dlqSel+1))
	case k.Kind == "enter":
		a.dlqDetail = !a.dlqDetail
	case k.Rune == 't':
		if a.dlqTarget == "primary" {
			a.dlqTarget = "actions"
		} else {
			a.dlqTarget = "primary"
		}
	case k.Rune == 'p':
		a.request(ctx, (*App).replaySelectedDLQ)
	case k.Rune == 'd' && a.selectedDLQID() != "":
		a.ask("Delete " + a.selectedDLQID() + "?")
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

	a.refreshDLQ(ctx)
}

func (a *App) deleteSelectedDLQ(ctx context.Context) {
	id := a.selectedDLQID()
	if id == "" {
		a.setStatus("DLQ: no entry selected", true)
		return
	}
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

func (a *App) render(term *Terminal) {
	w, h := term.Size()
	a.viewHeight = max(1, h-4)
	views := []func() ([]string, string){a.renderOverview, a.renderStream, a.renderTape, a.renderRewind, a.renderReplay, a.renderVerify, a.renderDLQ, a.renderActions, a.renderDoctor}
	body, hints := views[a.tab]()
	f := Frame{Title: tabNames[a.tab], Endpoint: a.client.BaseURL(), Navigation: tabNames, Active: a.tab, Status: a.status, Failed: a.statusErr, Body: body, Hints: hints, Offset: a.offset}
	a.overviewContext(&f, w)
	for i, row := range body {
		if row == "Selected event JSON:" || row == "Selected DLQ entry:" || row == "Output:" || row == "Replay jobs:" {
			f.Body = body[:i]
			f.Detail = body[i:]
			f.Inspect = a.streamDetail && a.tab == tabStream || a.dlqDetail && a.tab == tabDLQ
			if w >= 120 && (a.tab == tabRewind || a.tab == tabReplay) {
				f.Inspect = true
			}
			if w < 120 && !f.Inspect && (a.tab == tabRewind || a.tab == tabReplay) {
				f.Body = body
				f.Detail = nil
			}
			break
		}
	}
	if a.busy && f.Status == "" {
		f.Status = "Working…"
	}
	if f.Status == "" {
		f.Status = "← → views   1–9 jump   PgUp/PgDn scroll   q quit"
	}
	if a.editing {
		f.Status = "Editing"
		f.Hints = "Type text   Tab next   Enter / Esc finish"
	}
	if a.confirm != "" {
		f.Status = a.confirm
		f.Failed = true
		f.Hints = "y confirm   Esc cancel"
	}
	a.offset = term.Draw(f)
}

func (a *App) overviewContext(f *Frame, w int) {
	if a.statusInfo != nil && a.tab == tabOverview {
		info := a.statusInfo
		health := "Healthy"
		if !a.healthOK {
			health = "Health probe failed"
			f.Failed = true
		}
		f.Status = fmt.Sprintf("%s   %v → %v   Retention %v", health, info["source_type"], info["output"], info["retention"])
		if a.statusErr {
			f.Status = a.status
		}
		if w >= 120 {
			f.Detail = []string{"▸ Pipeline", fmt.Sprintf("  Source          %v", info["source_type"]), fmt.Sprintf("  Primary output  %v", info["output"]), fmt.Sprintf("  Retention       %v", info["retention"]), fmt.Sprintf("  Hash chain      %v", info["hash_chain"]), fmt.Sprintf("  Active replays  %v", info["active_replays"])}
			if !a.statusErr {
				f.Status = health
			}
		}
	}
}

func (a *App) renderOverview() ([]string, string) {
	return overview(a.snap), "r refresh   2 live events   7 dead letters   9 doctor   q quit"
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
		out = append(out, fmt.Sprintf("  %s %10.0f", Cell(name, 34), m[k]))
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
	out = append(out, fmt.Sprintf("▸ %s   %d events", state, len(a.streamEvents)), fmt.Sprintf("Consumer: %s%s   Tables: %s%s", a.streamFields[0], focusMark(a.streamFocus == 0), a.streamFields[1], focusMark(a.streamFocus == 1)), "  TIME     OP     TABLE                KEY                          ROW")
	if len(a.streamEvents) == 0 {
		out = append(out, "  (no events yet)")
	} else {
		start := 0
		maxRows := max(1, a.viewHeight-3)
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
		if a.streamSel < len(a.streamEvents) {
			out = append(out, "", "Selected event JSON:")
			b, _ := json.MarshalIndent(a.streamEvents[a.streamSel], "", "  ")
			out = append(out, strings.Split(string(b), "\n")...)
		}
	}
	return out, "i edit   Tab field   P start/stop   C clear   ↑↓ select   Enter inspect"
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
	return strings.TrimRight(Cell(s, n), " ")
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
	return out, "i edit   Tab field   Space toggle   Enter preview   Ctrl-S SQL   Ctrl-A apply"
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
	out = append(out, "", "Replay jobs:")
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
	return out, "i edit   Tab field   Space toggle   Enter submit   j/k job   c cancel"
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
	out := []string{fmt.Sprintf("▸ %d parked   Replay target: %s", len(a.dlqEntries), a.dlqTarget)}
	if len(a.dlqEntries) == 0 {
		out = append(out, "  (DLQ is empty or unavailable)")
	} else {
		out = append(out, fmt.Sprintf("%1s %-10s %-26s %-18s %-8s %s", "", "ID", "CONSUMER", "TABLE", "ATTEMPTS", "REASON"))
		start := 0
		maxRows := max(1, a.viewHeight-2)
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
		if a.dlqSel < len(a.dlqEntries) {
			out = append(out, "", "Selected DLQ entry:")
			b, _ := json.MarshalIndent(a.dlqEntries[a.dlqSel], "", "  ")
			out = append(out, strings.Split(string(b), "\n")...)
		}
	}
	hints := "↑↓ select   Enter inspect   p replay   d delete   t target   r refresh"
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
