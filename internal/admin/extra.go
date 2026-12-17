package admin

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/olucasandrade/kaptanto/internal/doctor"
)

// ActionView is the redacted, dashboard-safe view of a configured action.
type ActionView struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Tables   []string `json:"tables,omitempty"`
	Ops      []string `json:"operations,omitempty"`
	Where    string   `json:"where,omitempty"`
	Changed  []string `json:"changed,omitempty"`
	Debounce string   `json:"debounce,omitempty"`
	Coalesce string   `json:"coalesce,omitempty"`
	MaxWait  string   `json:"max_wait,omitempty"`
	Pending  int      `json:"pending"`
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.opts.Metrics == nil {
		writeError(w, http.StatusServiceUnavailable, "metrics unavailable")
		return
	}
	s.opts.Metrics.Handler().ServeHTTP(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.opts.HealthHandler != nil {
		s.opts.HealthHandler.ServeHTTP(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleActions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	out := []ActionView{}
	if s.opts.Config != nil {
		for _, a := range s.opts.Config.Actions {
			v := ActionView{
				Name: a.Name, Type: a.Type,
				Tables:   append([]string(nil), a.Match.Tables...),
				Ops:      append([]string(nil), a.Match.Operations...),
				Where:    a.Match.Where,
				Changed:  append([]string(nil), a.Match.Changed...),
				Debounce: a.Debounce, Coalesce: a.Coalesce, MaxWait: a.MaxWait,
			}
			if s.opts.ActionStore != nil {
				consumerID := "action:" + a.Type + ":" + a.Name
				cctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				if n, err := s.opts.ActionStore.Count(cctx, consumerID); err == nil {
					v.Pending = n
				}
				cancel()
			}
			out = append(out, v)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"actions": out})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.opts.Config == nil || strings.TrimSpace(s.opts.Config.Source) == "" {
		writeError(w, http.StatusBadRequest, "doctor unavailable: source not configured")
		return
	}
	var tables []string
	for t := range s.opts.Config.Tables {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	res := doctor.Run(r.Context(), s.opts.Config.Source, tables)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/dashboard", http.StatusFound)
}
