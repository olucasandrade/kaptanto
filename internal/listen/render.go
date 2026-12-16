package listen

import (
	"fmt"
	"io"
	"strings"
	"sync"
)

// Renderer displays delivery results either as plain lines or a simple
// terminal dashboard (alternate clear-screen updates).
type Renderer struct {
	mu    sync.Mutex
	w     io.Writer
	tui   bool
	items []DeliveryRecord
	max   int
}

// NewRenderer creates a renderer. tui should only be true for interactive TTYs.
func NewRenderer(w io.Writer, tui bool) *Renderer {
	return &Renderer{w: w, tui: tui, max: 18}
}

// Add records a delivery and redraws.
func (r *Renderer) Add(d DeliveryRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append([]DeliveryRecord{d}, r.items...)
	if len(r.items) > r.max {
		r.items = r.items[:r.max]
	}
	if !r.tui {
		status := "FAIL"
		if d.OK {
			status = fmt.Sprintf("%d", d.StatusCode)
		}
		errStr := ""
		if d.Error != "" {
			errStr = " err=" + d.Error
		}
		_, _ = fmt.Fprintf(r.w, "%s %-6s %-10s table=%s op=%s attempts=%d %dms%s\n",
			d.ID[:8], status, truncate(d.EventID, 10), d.Table, d.Operation, d.Attempts, d.DurationMS, errStr)
		return
	}
	r.drawLocked()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (r *Renderer) drawLocked() {
	var b strings.Builder
	b.WriteString("\033[H\033[2J")
	b.WriteString("kaptanto listen — deliveries (newest first)   Ctrl-C to quit\n")
	fmt.Fprintf(&b, "%-9s %-6s %-12s %-22s %-8s %-5s %-7s %s\n", "ID", "STAT", "EVENT", "TABLE", "OP", "TRY", "MS", "ERROR")
	for _, d := range r.items {
		status := "FAIL"
		if d.OK {
			status = fmt.Sprintf("%d", d.StatusCode)
		}
		fmt.Fprintf(&b, "%-9s %-6s %-12s %-22s %-8s %-5d %-7d %s\n",
			truncate(d.ID, 8), status, truncate(d.EventID, 12), truncate(d.Table, 22), d.Operation, d.Attempts, d.DurationMS, d.Error)
	}
	b.WriteString("\nReplay any delivery with: kaptanto deliveries replay <id>\n")
	_, _ = io.WriteString(r.w, b.String())
}
