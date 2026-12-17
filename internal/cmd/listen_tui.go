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
	offset     int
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
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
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
			ui.addRecord(d)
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
				// Replay also fires OnResult, which inserts the record once.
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
		case <-tick.C:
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
	switch k.Kind {
	case "escape":
		u.detail = false
		u.offset = 0
		return false
	case "pageup":
		u.offset = max(0, u.offset-8)
		return false
	case "pagedown":
		u.offset += 8
		return false
	}
	u.offset = 0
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

func (u *listenTUI) addRecord(d listen.DeliveryRecord) {
	idx := u.filtered()
	if u.sel < len(idx) && (!u.failedOnly || !d.OK) {
		u.sel++
	}
	u.records = append([]listen.DeliveryRecord{d}, u.records...)
	if len(u.records) > 200 {
		u.records = u.records[:200]
	}
	if u.sel >= len(u.filtered()) {
		u.sel = 0
		u.detail = false
		u.offset = 0
	}
}

func (u *listenTUI) render() {
	_, h := u.term.Size()
	idx := u.filtered()
	failed := 0
	for _, r := range u.records {
		if !r.OK {
			failed++
		}
	}
	filter := "All deliveries"
	if u.failedOnly {
		filter = "Failures only"
	}
	f := tui.Frame{Endpoint: u.fwd.URL, Title: "Listen", Inspect: u.detail, Status: u.status, Failed: u.statusErr, Offset: u.offset,
		Hints: "↑↓ select  Enter inspect  r replay  R retry failed  f filter  c clear  q quit"}
	if f.Status == "" {
		f.Status = "Listening   g/G first/last   PgUp/PgDn scroll   Esc close"
	}
	f.Body = []string{fmt.Sprintf("▸ %s    %d succeeded    %d failed", filter, len(u.records)-failed, failed),
		"  TIME      ID        HTTP  TRY  TABLE                 OP       ERROR"}
	if len(idx) == 0 {
		msg := "Waiting for deliveries…"
		if u.failedOnly {
			msg = "No failed deliveries"
		}
		f.Body = append(f.Body, msg)
	}
	rows := max(1, h-5)
	start := max(0, u.sel-rows+1)
	for j := start; j < min(len(idx), start+rows); j++ {
		r := u.records[idx[j]]
		mark := " "
		if j == u.sel {
			mark = ">"
			f.Detail = deliveryDetail(r)
		}
		status := "FAIL"
		if r.OK {
			status = fmt.Sprint(r.StatusCode)
		}
		f.Body = append(f.Body, fmt.Sprintf("%s %s  %s  %-4s  %3d  %s  %-7s  %s", mark, r.CreatedAt.Format("15:04:05"), tui.Cell(r.ID[max(0, len(r.ID)-8):], 8), status, r.Attempts, tui.Cell(r.Table, 20), r.Operation, r.Error))
	}
	u.offset = u.term.Draw(f)
}

func deliveryDetail(r listen.DeliveryRecord) []string {
	var req bytes.Buffer
	if json.Indent(&req, r.RequestBody, "", "  ") != nil {
		req.Write(r.RequestBody)
	}
	out := []string{"▸ Delivery", r.ID, fmt.Sprintf("HTTP %d   Attempts %d", r.StatusCode, r.Attempts)}
	if r.Error != "" {
		out = append(out, "Error: "+r.Error)
	}
	out = append(out, "", "Request:")
	out = append(out, strings.Split(req.String(), "\n")...)
	if r.ResponseBody != "" {
		out = append(out, "", "Response:", r.ResponseBody)
	}
	return out
}
