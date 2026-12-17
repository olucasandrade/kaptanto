package tui

import (
	"context"
	"slices"

	"github.com/olucasandrade/kaptanto/internal/event"
)

// The event loop owns the view. Network calls operate on a snapshot, so
// changing a field or moving the selection cannot retarget an in-flight job.
func (a *App) request(ctx context.Context, run func(*App, context.Context)) {
	if a.busy {
		a.setStatus("Request in progress. Try again shortly.", false)
		return
	}
	a.busy = true
	b := *a
	b.rewindFields = slices.Clone(a.rewindFields)
	b.rewindChecks = slices.Clone(a.rewindChecks)
	b.replayFields = slices.Clone(a.replayFields)
	b.replayChecks = slices.Clone(a.replayChecks)
	b.setStatus("", false)
	go func() { run(&b, ctx); b.result <- &b }()
}

func (a *App) complete(ctx context.Context, b *App) {
	a.busy = false
	if b.tab != a.tab {
		if a.tab == tabVerify {
			a.request(ctx, (*App).runVerify)
		} else {
			a.request(ctx, (*App).refreshCurrent)
		}
		return
	}
	a.setStatus(b.status, b.statusErr)
	switch a.tab {
	case tabOverview:
		a.snap, a.statusInfo, a.healthOK = b.snap, b.statusInfo, b.healthOK
	case tabTape:
		a.tape = b.tape
	case tabVerify:
		a.verifyResp = b.verifyResp
	case tabDoctor:
		a.doc = b.doc
	case tabActions:
		a.actions = b.actions
	case tabRewind:
		a.rewindOut = b.rewindOut
	case tabReplay:
		id := ""
		if a.replaySel < len(a.replayJobs) {
			id = a.replayJobs[a.replaySel].ID
		}
		a.replayJobs = b.replayJobs
		a.replaySel = 0
		for i, j := range a.replayJobs {
			if j.ID == id {
				a.replaySel = i
				break
			}
		}
	case tabDLQ:
		id := a.selectedDLQID()
		a.dlqEntries = b.dlqEntries
		a.dlqSel = 0
		for i, e := range a.dlqEntries {
			if e["id"] == id {
				a.dlqSel = i
				break
			}
		}
		if a.selectedDLQID() != id {
			a.dlqDetail = false
			a.offset = 0
		}
	}
}

func (a *App) ask(prompt string) {
	if !a.busy {
		a.confirm = prompt
	} else {
		a.setStatus("Wait for refresh before confirming.", false)
	}
}
func (a *App) confirmKey(ctx context.Context, k Key) {
	if k.Rune != 'y' {
		a.confirm = ""
		return
	}
	a.confirm = ""
	switch a.tab {
	case tabDLQ:
		a.request(ctx, (*App).deleteSelectedDLQ)
	case tabRewind:
		a.request(ctx, (*App).doRewindApply)
	case tabReplay:
		a.request(ctx, (*App).cancelSelectedReplay)
	}
}

func (a *App) addEvent(ev *event.ChangeEvent) {
	if len(a.streamEvents) > 0 {
		a.streamSel++
	}
	a.streamEvents = append([]*event.ChangeEvent{ev}, a.streamEvents...)
	if len(a.streamEvents) > 100 {
		a.streamEvents = a.streamEvents[:100]
		if a.streamSel >= 100 {
			a.streamSel = 0
			a.streamDetail = false
			a.setStatus("Selection left the buffer. Showing latest event.", false)
		}
	}
}
