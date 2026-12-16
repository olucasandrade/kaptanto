package admin

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/olucasandrade/kaptanto/internal/audit"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
)

// VerifyResponse is the result of GET /admin/v1/verify.
type VerifyResponse struct {
	OK                 bool                  `json:"ok"`
	HashChain          bool                  `json:"hash_chain"`
	VerifiedAt         string                `json:"verified_at"`
	Chain              *eventlog.ChainReport `json:"chain,omitempty"`
	CheckpointsChecked int                   `json:"checkpoints_checked"`
	Issues             []audit.Issue         `json:"issues,omitempty"`
	Error              string                `json:"error,omitempty"`
}

type chainVerifier interface {
	VerifyChain(ctx context.Context) (*eventlog.ChainReport, error)
}

func (s *Server) runVerify(ctx context.Context) VerifyResponse {
	resp := VerifyResponse{
		VerifiedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Issues:     []audit.Issue{},
	}
	cv, ok := s.opts.EventLog.(chainVerifier)
	if !ok {
		resp.Error = "hash-chain verification is not supported for this event log backend (cluster NATS log)"
		return resp
	}
	resp.HashChain = true
	rep, err := cv.VerifyChain(ctx)
	if err != nil {
		resp.Error = err.Error()
		return resp
	}
	resp.Chain = rep
	resp.OK = rep.OK

	if s.opts.CheckpointFile != "" {
		if _, statErr := os.Stat(s.opts.CheckpointFile); statErr == nil {
			cps, err := audit.LoadCheckpoints(s.opts.CheckpointFile)
			if err != nil {
				resp.Issues = append(resp.Issues, audit.Issue{Kind: "checkpoint_read", Detail: err.Error()})
			} else {
				resp.CheckpointsChecked = len(cps)
				var pubPath string
				if s.opts.PublicKeyFile != "" {
					pubPath = s.opts.PublicKeyFile
				} else if s.opts.Config != nil && s.opts.Config.Audit.SignKey != "" {
					pubPath = audit.PublicKeyPath(s.opts.Config.Audit.SignKey)
				}
				if len(cps) > 0 {
					if pubPath == "" {
						resp.Issues = append(resp.Issues, audit.Issue{Kind: "checkpoint_pubkey", Detail: "checkpoint public key path not configured"})
					} else if pub, err := audit.LoadPublicKey(pubPath); err != nil {
						resp.Issues = append(resp.Issues, audit.Issue{Kind: "checkpoint_pubkey", Detail: err.Error()})
					} else {
						resp.Issues = append(resp.Issues, audit.VerifyCheckpoints(rep, cps, pub)...)
					}
				}
			}
		}
	}
	if len(resp.Issues) > 0 || !rep.OK {
		resp.OK = false
	}
	return resp
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	resp := s.runVerify(r.Context())
	if resp.Error != "" && !resp.HashChain {
		writeJSON(w, http.StatusNotImplemented, resp)
		return
	}
	if resp.Error != "" {
		writeJSON(w, http.StatusInternalServerError, resp)
		return
	}
	if !resp.OK {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

var _ = fmt.Sprintf
