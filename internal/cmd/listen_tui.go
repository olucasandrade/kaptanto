package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/olucasandrade/kaptanto/internal/listen"
	"github.com/olucasandrade/kaptanto/internal/tui"
)

type listenTUI struct {
	out        io.Writer
	term       *tui.Terminal
	store      *listen.Store
	fwd        *listen.Forwarder
	records    []listen.DeliveryRecord
	sel        int
	detail     bool
	failedOnly bool
	status     string
	statusErr  bool
}

// runInteractiveListen runs listen with an interactive delivery screen:
// r replays selected, R replays all failed, Enter toggles payload details.
//
//nolint:gocyclo // event loop with streaming results, keys, and replay completions
func runInteractiveListen(ctx context.Context, src listen.Source, store *listen.Store, fwd *listen.Forwarder, out io.Writer) error {
	term, err := tui.Open(out)
	if err != nil {
		return err
	}
	defer term.Close()
	ui := &listenTUI{out: out, term: term, store: store, fwd: fwd}
	if items, err := store.List(ctx, 200); err == nil {
		ui.records = items
	}
	deliverCh := make(chan listen.DeliveryRecord, 128)
	replayCh := make(chan listen.DeliveryRecord, 128)
	fwd.OnResult = func(d listen.DeliveryRecord) {
		select {
		case deliverCh <- d:
		case <-ctx.Done():
		}
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- src.Run(sctx, func(rec listen.Record) error {
			fwd.Deliver(sctx, rec)
			return nil
		})
	}()
	keys := tui.StartKeys(os.Stdin)
	ui.render()
	for {
		select {
		case <-ctx.Done():
			cancel()
			return nil
		case err := <-errCh:
			if err != nil && err != context.Canceled {
				return err
			}
			return nil
		case d := <-deliverCh:
			ui.records = append([]listen.DeliveryRecord{d}, ui.records...)
			if len(ui.records) > 200 {
				ui.records = ui.records[:200]
			}
			ui.render()
		case d := <-replayCh:
			if d.ID == "" {
				if len(d.Error) > 0 {
					ui.status = "replay failed: " + d.Error
					ui.statusErr = true
				} else {
					ui.status = "replay complete"
					ui.statusErr = false
				}
				ui.render()
				continue
			}
			if d.ID != "" {
				ui.records = append([]listen.DeliveryRecord{d}, ui.records...)
				if len(ui.records) > 200 {
					ui.records = ui.records[:200]
				}
				if d.OK {
					ui.status = "replayed " + shortID(d.ID) + " → " + fmt.Sprintf("%d", d.StatusCode)
					ui.statusErr = false
				} else {
					ui.status = "replay failed " + shortID(d.ID) + ": " + d.Error
					ui.statusErr = true
				}
			}
			ui.render()
		case k, ok := <-keys:
			if !ok {
				cancel()
				return nil
			}
			if ui.handleKey(k, replayCh) {
				cancel()
				return nil
			}
			ui.render()
		case <-time.After(30 * time.Second):
			ui.render()
		}
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (u *listenTUI) filtered() []int {
	var idx []int
	for i, r := range u.records {
		if u.failedOnly && r.OK {
			continue
		}
		idx = append(idx, i)
	}
	return idx
}

//nolint:gocyclo // interactive key controller
func (u *listenTUI) handleKey(k tui.Key, replayCh chan<- listen.DeliveryRecord) bool {
	if k.Kind == "ctrl-c" {
		return true
	}
	if k.Kind == "up" {
		if u.sel > 0 {
			u.sel--
			u.detail = false
		}
		return false
	}
	if k.Kind == "down" {
		if n := len(u.filtered()); u.sel < n-1 {
			u.sel++
			u.detail = false
		}
		return false
	}
	if k.Kind == "enter" {
		u.detail = !u.detail
		return false
	}
	if k.Kind != "rune" {
		return false
	}
	switch k.Rune {
	case 'q':
		return true
	case 'f':
		u.failedOnly = !u.failedOnly
		u.sel = 0
		u.detail = false
		if u.failedOnly {
			u.status = "filter: failed deliveries only"
		} else {
			u.status = "filter: all deliveries"
		}
		u.statusErr = false
	case 'c':
		u.records = nil
		u.sel = 0
		u.detail = false
		u.status = "view cleared (stored deliveries remain)"
		u.statusErr = false
	case 'g':
		u.sel = 0
		u.detail = false
	case 'G':
		if n := len(u.filtered()); n > 0 {
			u.sel = n - 1
			u.detail = false
		}
	case 'r':
		idx := u.filtered()
		if len(idx) == 0 || u.sel >= len(idx) {
			u.status = "no delivery selected"
			u.statusErr = true
			return false
		}
		id := u.records[idx[u.sel]].ID
		u.status = "replaying " + shortID(id) + "…"
		u.statusErr = false
		go func() {
			res, err := u.fwd.Replay(context.Background(), u.store, id)
			if err != nil {
				replayCh <- listen.DeliveryRecord{Error: err.Error()}
				return
			}
			replayCh <- res
		}()
	case 'R':
		var failed []string
		for _, r := range u.records {
			if !r.OK {
				failed = append(failed, r.ID)
			}
		}
		if len(failed) == 0 {
			u.status = "no failed deliveries to replay"
			u.statusErr = false
			return false
		}
		u.status = fmt.Sprintf("replaying %d failed deliveries…", len(failed))
		u.statusErr = false
		go func() {
			for i, id := range failed {
				res, err := u.fwd.Replay(context.Background(), u.store, id)
				if err != nil {
					res = listen.DeliveryRecord{ID: id, Error: err.Error()}
				}
				replayCh <- res
				if i == len(failed)-1 {
					replayCh <- listen.DeliveryRecord{} // sentinel to refresh status
				}
			}
		}()
	}
	return false
}

//nolint:gocyclo // full-screen layout
func (u *listenTUI) render() {
	_, h := u.term.Size()
	lines := make([]string, 0, h)
	state := "listening"
	lines = append(lines, fmt.Sprintf("KAPTANTO LISTEN → %s   [%s]   deliveries: %d", u.fwd.URL, state, len(u.records)))
	if u.failedOnly {
		lines = append(lines, "Filter: failed only (f toggles)")
	} else {
		lines = append(lines, "Filter: all (f toggles failed-only)")
	}
	lines = append(lines, fmt.Sprintf("%s %-10s %-5s %-7s %-20s %-8s %-6s %s", " ", "ID", "STAT", "TRY", "TIME", "TABLE", "OP", "ERROR"))
	idx := u.filtered()
	maxRows := h - 7
	if maxRows < 1 {
		maxRows = 1
	}
	start := 0
	if u.sel >= maxRows {
		start = u.sel - maxRows + 1
	}
	for j := start; j < len(idx) && j < start+maxRows; j++ {
		r := u.records[idx[j]]
		mark := " "
		if j == u.sel {
			mark = ">"
		}
		stat := "FAIL"
		if r.OK {
			stat = fmt.Sprintf("%d", r.StatusCode)
		}
		errText := r.Error
		if len(errText) > 32 {
			errText = errText[:32]
		}
		lines = append(lines, fmt.Sprintf("%s %-10s %-5s %-7d %-20s %-8s %-6s %s",
			mark, shortID(r.ID), stat, r.Attempts, r.CreatedAt.Format("15:04:05.000"), truncateStr(r.Table, 20), r.Operation, errText))
	}
	if len(idx) == 0 {
		lines = append(lines, "  (no deliveries yet)")
	}
	for len(lines) < h-2 {
		lines = append(lines, "")
	}
	if u.detail && len(idx) > 0 && u.sel < len(idx) {
		r := u.records[idx[u.sel]]
		var pretty strings.Builder
		fmt.Fprintf(&pretty, "DELIVERY %s  url=%s  status=%d  attempts=%d  error=%s\n", r.ID, r.URL, r.StatusCode, r.Attempts, r.Error)
		var req bytes.Buffer
		if json.Indent(&req, r.RequestBody, "", "  ") == nil {
			pretty.WriteString("REQUEST:\n" + req.String() + "\n")
		} else {
			pretty.WriteString("REQUEST: " + string(r.RequestBody) + "\n")
		}
		if r.ResponseBody != "" {
			pretty.WriteString("RESPONSE: " + r.ResponseBody + "\n")
		}
		// Replace body area with detail overlay (bottom of screen shows detail instead of list).
		detailLines := strings.Split(pretty.String(), "\n")
		if len(detailLines) > h-6 {
			detailLines = detailLines[:h-6]
		}
		for i := range detailLines {
			if i+3 < len(lines) {
				lines[i+3] = detailLines[i]
			}
		}
	}
	status := " " + u.status
	if u.statusErr && u.status != "" {
		status = " ! " + u.status
	}
	if len(lines) >= h {
		lines = lines[:h-2]
	}
	lines = append(lines, " ↑↓ select · Enter detail · r replay selected · R replay all failed · f filter · g/G top/bottom · c clear view · q quit")
	lines = append(lines, status)
	u.term.Render(lines)
}

func truncateStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
