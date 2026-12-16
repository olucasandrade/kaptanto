package audit

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/olucasandrade/kaptanto/internal/eventlog"
)

func TestEnsureKey_SignVerifyTamper(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "audit.key")
	s, err := EnsureKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(keyPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 key, got %v %v", info, err)
	}
	if _, err := os.Stat(keyPath + ".pub"); err != nil {
		t.Fatalf("expected public key file: %v", err)
	}
	// Reload deterministically.
	s2, err := EnsureKey(keyPath)
	if err != nil || s2.KeyID != s.KeyID {
		t.Fatalf("reload mismatch: %v %v", s2, err)
	}
	tips := []eventlog.ChainTip{{Partition: 0, Seq: 3, Hash: [32]byte{1, 2, 3}}, {Partition: 1, Seq: 2, Hash: [32]byte{4}}}
	cp := s.SignTips(tips, time.Now())
	cpFile := filepath.Join(dir, "checkpoints.ndjson")
	if err := WriteCheckpoint(cpFile, cp); err != nil {
		t.Fatal(err)
	}
	cps, err := LoadCheckpoints(cpFile)
	if err != nil || len(cps) != 1 {
		t.Fatalf("load: %v %d", err, len(cps))
	}
	pub, err := LoadPublicKey(PublicKeyPath(keyPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyCheckpoint(cps[0], pub); err != nil {
		t.Fatalf("verify checkpoint: %v", err)
	}
	// Tamper signature.
	bad := cps[0]
	bad.Timestamp = "2020-01-01T00:00:00Z"
	if err := VerifyCheckpoint(bad, pub); err == nil {
		t.Fatal("expected tampered checkpoint to fail")
	}
	// Truncated tail detection: report last seq < checkpoint seq.
	rep := &eventlog.ChainReport{
		OK: true,
		Partitions: []eventlog.ChainPartitionReport{
			{Partition: 0, VerifiedEvents: 2, FirstSeq: 1, LastSeq: 2, TipHash: "00"},
			{Partition: 1, VerifiedEvents: 2, FirstSeq: 1, LastSeq: 2, TipHash: "04" + zeros()},
		},
	}
	issues := VerifyCheckpoints(rep, cps, pub)
	foundTrunc := false
	for _, is := range issues {
		if is.Kind == "truncated_tail" {
			foundTrunc = true
		}
	}
	if !foundTrunc {
		t.Fatalf("expected truncated_tail issue, got %+v", issues)
	}
}

func zeros() string {
	return "00000000000000000000000000000000000000000000000000000000000000"[:62]
}

func TestRunWriter_WritesOnShutdown(t *testing.T) {
	dir := t.TempDir()
	s, err := EnsureKey(filepath.Join(dir, "k"))
	if err != nil {
		t.Fatal(err)
	}
	prov := fakeProvider{}
	cpFile := filepath.Join(dir, "cp.ndjson")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunWriter(ctx, prov, cpFile, time.Hour, s, nil) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cps, err := LoadCheckpoints(cpFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(cps) < 2 {
		t.Fatalf("expected initial + final checkpoint, got %d", len(cps))
	}
}

type fakeProvider struct{}

func (fakeProvider) ChainTips(context.Context) ([]eventlog.ChainTip, error) {
	return []eventlog.ChainTip{{Partition: 0, Seq: 1, Hash: [32]byte{9}}}, nil
}
