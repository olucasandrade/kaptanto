package admin

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/olucasandrade/kaptanto/internal/dlq"
)

type dlqEntryView struct {
	ID             string          `json:"id"`
	ConsumerID     string          `json:"consumer_id"`
	EventID        string          `json:"event_id"`
	Table          string          `json:"table"`
	PartitionID    uint32          `json:"partition_id"`
	Seq            uint64          `json:"seq"`
	Attempts       int             `json:"attempts"`
	Reason         string          `json:"reason"`
	IdempotencyKey string          `json:"idempotency_key"`
	Payload        json.RawMessage `json:"payload,omitempty"`
	CreatedAt      string          `json:"created_at"`
}

func (s *Server) handleDLQList(w http.ResponseWriter, r *http.Request) {
	if s.opts.DLQ == nil {
		writeError(w, http.StatusNotFound, "DLQ is not enabled")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	limit := 100
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	entries, err := s.opts.DLQ.List(r.Context(), dlqFilter(q.Get("consumer"), q.Get("table"), limit))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]dlqEntryView, 0, len(entries))
	for _, e := range entries {
		v := dlqEntryView{
			ID: e.ID, ConsumerID: e.ConsumerID, EventID: e.EventID, Table: e.Table,
			PartitionID: e.PartitionID, Seq: e.Seq, Attempts: e.Attempts,
			Reason: e.Reason, IdempotencyKey: e.IdempotencyKey,
			CreatedAt: e.CreatedAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
		}
		if len(e.Payload) > 0 && json.Valid(e.Payload) {
			v.Payload = json.RawMessage(e.Payload)
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out})
}

func (s *Server) handleDLQItem(w http.ResponseWriter, r *http.Request) {
	if s.opts.DLQ == nil {
		writeError(w, http.StatusNotFound, "DLQ is not enabled")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/admin/v1/dlq/")
	if rest == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if strings.HasSuffix(rest, "/replay") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		id := strings.TrimSuffix(rest, "/replay")
		e, err := s.opts.DLQ.Get(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req struct {
			Target string `json:"target"`
		}
		_ = jsonDecoder(r.Body).Decode(&req)
		if req.Target == "" {
			req.Target = "primary"
		}
		if err := s.replay.replayDLQ(r.Context(), req.Target, e); err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if err := s.opts.DLQ.Delete(r.Context(), id); err != nil {
			writeError(w, http.StatusInternalServerError, "delivered but delete from DLQ failed: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"replayed": id, "target": req.Target})
		return
	}
	id := rest
	if r.Method == http.MethodDelete {
		if err := s.opts.DLQ.Delete(r.Context(), id); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	e, err := s.opts.DLQ.Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	v := dlqEntryView{
		ID: e.ID, ConsumerID: e.ConsumerID, EventID: e.EventID, Table: e.Table,
		PartitionID: e.PartitionID, Seq: e.Seq, Attempts: e.Attempts,
		Reason: e.Reason, IdempotencyKey: e.IdempotencyKey,
		CreatedAt: e.CreatedAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
	}
	if len(e.Payload) > 0 && json.Valid(e.Payload) {
		v.Payload = json.RawMessage(e.Payload)
	}
	writeJSON(w, http.StatusOK, v)
}

func dlqFilter(consumer, table string, limit int) dlq.Filter {
	return dlq.Filter{ConsumerID: consumer, Table: table, Limit: limit}
}
