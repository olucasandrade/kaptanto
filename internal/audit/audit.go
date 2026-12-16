// Package audit implements always-on tamper-evident checkpoint signing for the
// event log hash chain (Ed25519 signed checkpoints persisted as JSONL).
package audit

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/olucasandrade/kaptanto/internal/eventlog"
)

// Tip is one partition's chain tip inside a checkpoint.
type Tip struct {
	Partition uint32 `json:"partition"`
	Seq       uint64 `json:"seq"`
	Hash      string `json:"hash"`
}

// Checkpoint is a signed snapshot of all partition chain tips.
type Checkpoint struct {
	Version   int    `json:"version"`
	KeyID     string `json:"key_id"`
	Timestamp string `json:"timestamp"`
	RootHash  string `json:"root_hash"`
	Tips      []Tip  `json:"tips"`
	Signature string `json:"signature,omitempty"`
}

// Signer holds an Ed25519 key pair and key id.
type Signer struct {
	Priv  ed25519.PrivateKey
	Pub   ed25519.PublicKey
	KeyID string
	path  string
}

// KeyIDFromPub derives the short key identifier from a public key.
func KeyIDFromPub(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// EnsureKey loads the Ed25519 private key at path, generating it (0600) and a
// sibling ".pub" PEM file when missing.
func EnsureKey(path string) (*Signer, error) {
	if path == "" {
		return nil, errors.New("audit: key path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("audit: create key dir: %w", err)
	}
	var priv ed25519.PrivateKey
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		priv, err = parsePrivateKey(data)
		if err != nil {
			return nil, fmt.Errorf("audit: parse key %s: %w", path, err)
		}
	case errors.Is(err, os.ErrNotExist):
		_, p, gerr := ed25519.GenerateKey(rand.Reader)
		if gerr != nil {
			return nil, fmt.Errorf("audit: generate key: %w", gerr)
		}
		priv = p
		block := &pem.Block{Type: "PRIVATE KEY", Bytes: mustMarshalPKCS8(p)}
		if werr := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); werr != nil {
			return nil, fmt.Errorf("audit: write key: %w", werr)
		}
	default:
		return nil, fmt.Errorf("audit: read key %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, fmt.Errorf("audit: chmod key: %w", err)
	}
	pub := priv.Public().(ed25519.PublicKey)
	pubPath := path + ".pub"
	if _, err := os.Stat(pubPath); errors.Is(err, os.ErrNotExist) {
		block := &pem.Block{Type: "PUBLIC KEY", Bytes: mustMarshalPKIX(pub)}
		if err := os.WriteFile(pubPath, pem.EncodeToMemory(block), 0o644); err != nil {
			return nil, fmt.Errorf("audit: write public key: %w", err)
		}
	}
	return &Signer{Priv: priv, Pub: pub, KeyID: KeyIDFromPub(pub), path: path}, nil
}

// PublicKeyPath returns the sibling public key path for a signing key.
func PublicKeyPath(keyPath string) string { return keyPath + ".pub" }

// LoadPublicKey reads a PEM-encoded Ed25519 public key.
func LoadPublicKey(path string) (ed25519.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("audit: read public key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("audit: invalid public key PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("audit: parse public key: %w", err)
	}
	ep, ok := pub.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("audit: key is not Ed25519")
	}
	return ep, nil
}

func mustMarshalPKCS8(p ed25519.PrivateKey) []byte {
	b, err := x509.MarshalPKCS8PrivateKey(p)
	if err != nil {
		panic(err)
	}
	return b
}

func mustMarshalPKIX(p ed25519.PublicKey) []byte {
	b, err := x509.MarshalPKIXPublicKey(p)
	if err != nil {
		panic(err)
	}
	return b
}

func parsePrivateKey(data []byte) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("invalid private key PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ep, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("key is not Ed25519")
	}
	return ep, nil
}

func checkpointPayload(cp Checkpoint) ([]byte, error) {
	c := cp
	c.Signature = ""
	return json.Marshal(c)
}

// Sign fills RootHash/KeyID and Signature on cp.
func (s *Signer) Sign(cp *Checkpoint) error {
	cp.Version = 1
	cp.KeyID = s.KeyID
	cp.RootHash = RootHashFromTips(cp.Tips)
	payload, err := checkpointPayload(*cp)
	if err != nil {
		return err
	}
	cp.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(s.Priv, payload))
	return nil
}

// SignTips builds and signs a checkpoint from eventlog tips.
func (s *Signer) SignTips(tips []eventlog.ChainTip, at time.Time) Checkpoint {
	out := make([]Tip, len(tips))
	for i, t := range tips {
		out[i] = Tip{Partition: t.Partition, Seq: t.Seq, Hash: hex.EncodeToString(t.Hash[:])}
	}
	cp := Checkpoint{Version: 1, Timestamp: at.UTC().Format(time.RFC3339Nano), Tips: out}
	_ = s.Sign(&cp)
	return cp
}

// RootHashFromTips computes the root hash over per-partition tip hashes in
// partition order (matching eventlog.VerifyChain root computation).
func RootHashFromTips(tips []Tip) string {
	h := sha256.New()
	maxP := -1
	for _, t := range tips {
		if int(t.Partition) > maxP {
			maxP = int(t.Partition)
		}
	}
	byP := make(map[uint32][32]byte, len(tips))
	for _, t := range tips {
		raw, _ := hex.DecodeString(t.Hash)
		var b [32]byte
		copy(b[:], raw)
		byP[t.Partition] = b
	}
	for p := 0; p <= maxP; p++ {
		b := byP[uint32(p)]
		h.Write(b[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// VerifyCheckpoint checks the signature and key id on cp.
func VerifyCheckpoint(cp Checkpoint, pub ed25519.PublicKey) error {
	if cp.KeyID != KeyIDFromPub(pub) {
		return fmt.Errorf("checkpoint key_id mismatch")
	}
	sig, err := base64.StdEncoding.DecodeString(cp.Signature)
	if err != nil {
		return fmt.Errorf("checkpoint signature decode: %w", err)
	}
	payload, err := checkpointPayload(cp)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, payload, sig) {
		return errors.New("checkpoint signature invalid")
	}
	if cp.RootHash != RootHashFromTips(cp.Tips) {
		return errors.New("checkpoint root_hash mismatch")
	}
	return nil
}

// WriteCheckpoint appends cp as one JSON line to path (0600).
func WriteCheckpoint(path string, cp Checkpoint) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("audit: checkpoint dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("audit: open checkpoint file: %w", err)
	}
	defer func() { _ = f.Close() }()
	line, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("audit: write checkpoint: %w", err)
	}
	return f.Sync()
}

// LoadCheckpoints parses all checkpoint JSON lines from path.
func LoadCheckpoints(path string) ([]Checkpoint, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []Checkpoint
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var cp Checkpoint
		if err := json.Unmarshal(line, &cp); err != nil {
			return nil, fmt.Errorf("audit: parse checkpoint: %w", err)
		}
		out = append(out, cp)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Issue describes a verification failure found when comparing checkpoints
// against the recomputed chain report.
type Issue struct {
	Partition uint32 `json:"partition,omitempty"`
	Seq       uint64 `json:"seq,omitempty"`
	Kind      string `json:"kind"`
	Detail    string `json:"detail,omitempty"`
}

// VerifyCheckpoints verifies signatures and anchors checkpoints against rep.
// It returns signing failures as issues; the caller combines with chain issues.
func VerifyCheckpoints(rep *eventlog.ChainReport, cps []Checkpoint, pub ed25519.PublicKey) []Issue {
	var issues []Issue
	if len(cps) == 0 {
		return issues
	}
	last := make(map[uint32]Checkpoint)
	for i, cp := range cps {
		if err := VerifyCheckpoint(cp, pub); err != nil {
			issues = append(issues, Issue{Kind: "checkpoint_signature", Detail: fmt.Sprintf("checkpoint[%d]: %v", i, err)})
			continue
		}
		for _, t := range cp.Tips {
			prev, ok := last[t.Partition]
			if ok {
				// seq must be monotonically non-decreasing and hash must match at same seq
				var prevSeq uint64
				for _, pt := range prev.Tips {
					if pt.Partition == t.Partition {
						prevSeq = pt.Seq
						if t.Seq == pt.Seq && t.Hash != pt.Hash {
							issues = append(issues, Issue{Partition: t.Partition, Seq: t.Seq, Kind: "checkpoint_conflict", Detail: "same seq with different hash across checkpoints"})
						}
					}
				}
				if t.Seq < prevSeq {
					issues = append(issues, Issue{Partition: t.Partition, Seq: t.Seq, Kind: "checkpoint_regression"})
				}
			}
			last[t.Partition] = cp
		}
	}
	if rep == nil {
		return issues
	}
	parts := make(map[uint32]eventlog.ChainPartitionReport, len(rep.Partitions))
	for _, p := range rep.Partitions {
		parts[p.Partition] = p
	}
	for p, cp := range last {
		var tip Tip
		for _, t := range cp.Tips {
			if t.Partition == p {
				tip = t
				break
			}
		}
		pr := parts[p]
		if pr.LastSeq == 0 && pr.VerifiedEvents == 0 {
			// Entire partition expired: anchored only. If checkpoint tip was
			// beyond what could have expired naturally we cannot tell here.
			continue
		}
		if tip.Seq > pr.LastSeq {
			issues = append(issues, Issue{Partition: p, Seq: tip.Seq, Kind: "truncated_tail", Detail: fmt.Sprintf("checkpoint seq %d > retained last seq %d", tip.Seq, pr.LastSeq)})
			continue
		}
		if tip.Seq == pr.LastSeq && tip.Hash != pr.TipHash {
			issues = append(issues, Issue{Partition: p, Seq: tip.Seq, Kind: "tip_mismatch", Detail: "checkpoint tip hash differs from recomputed tip"})
		}
	}
	return issues
}

// RunWriter periodically signs and appends checkpoints until ctx is done.
// It writes one checkpoint immediately, then every interval, and one final
// checkpoint on shutdown.
type ChainProvider interface {
	ChainTips(ctx context.Context) ([]eventlog.ChainTip, error)
}

func RunWriter(ctx context.Context, provider ChainProvider, path string, interval time.Duration, signer *Signer, log *slog.Logger) error {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	writeOnce := func() error {
		tips, err := provider.ChainTips(ctx)
		if err != nil {
			return err
		}
		cp := signer.SignTips(tips, time.Now())
		return WriteCheckpoint(path, cp)
	}
	if err := writeOnce(); err != nil {
		log.Warn("audit: initial checkpoint failed", "err", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// Final checkpoint uses a fresh short context because ctx is cancelled.
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			tips, err := provider.ChainTips(fctx)
			if err == nil {
				cp := signer.SignTips(tips, time.Now())
				if werr := WriteCheckpoint(path, cp); werr != nil {
					log.Warn("audit: final checkpoint failed", "err", werr)
				}
			}
			return nil
		case <-ticker.C:
			if err := writeOnce(); err != nil {
				log.Warn("audit: checkpoint failed", "err", err)
			}
		}
	}
}

// mu unused guard? keep sync imported if needed later; no-op.
var _ = sync.Mutex{}
