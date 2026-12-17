package eventlog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	badger "github.com/dgraph-io/badger/v4"
)

// Always-on tamper-evident hash chain sidecar.
//
// Key layout: [0x48 'H'][partition:4B BE][seq:8B BE] -> prevHash(32B) || hash(32B)
// hash_n = SHA-256(prevHash || partition_be || seq_be || raw_event_json)
// Chain entries share the event TTL (Badger expiry); signed checkpoints in the
// audit package pin tips beyond the retention window.
const prefixChain = 0x48
const chainEntryLen = 64

func encodeChainKey(partition uint32, seq uint64) []byte {
	key := make([]byte, 14)
	key[0] = prefixChain
	binary.BigEndian.PutUint32(key[1:5], partition)
	binary.BigEndian.PutUint64(key[6:14], seq)
	return key
}

func encodeChainPrefix(partition uint32) []byte {
	key := make([]byte, 5)
	key[0] = prefixChain
	binary.BigEndian.PutUint32(key[1:5], partition)
	return key
}

func decodeChainKey(key []byte) (uint32, uint64, error) {
	if len(key) != 14 || key[0] != prefixChain {
		return 0, 0, fmt.Errorf("eventlog: invalid chain key")
	}
	return binary.BigEndian.Uint32(key[1:5]), binary.BigEndian.Uint64(key[6:14]), nil
}

func computeChainHash(prev [32]byte, partition uint32, seq uint64, raw []byte) [32]byte {
	h := sha256.New()
	h.Write(prev[:])
	var buf [12]byte
	binary.BigEndian.PutUint32(buf[0:4], partition)
	binary.BigEndian.PutUint64(buf[4:12], seq)
	h.Write(buf[:])
	h.Write(raw)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

type chainTip struct {
	seq  uint64
	hash [32]byte
}

// lastChainTip finds the highest-seq chain entry for partition inside txn.
func lastChainTip(txn *badger.Txn, partition uint32) (chainTip, bool, error) {
	prefix := encodeChainPrefix(partition)
	maxKey := encodeChainKey(partition, ^uint64(0))
	opts := badger.DefaultIteratorOptions
	opts.Prefix = prefix
	opts.Reverse = true
	it := txn.NewIterator(opts)
	defer it.Close()
	it.Seek(maxKey)
	if !it.ValidForPrefix(prefix) {
		return chainTip{}, false, nil
	}
	item := it.Item()
	seq, err := decodeChainSeq(item.Key())
	if err != nil {
		return chainTip{}, false, err
	}
	val, err := item.ValueCopy(nil)
	if err != nil {
		return chainTip{}, false, err
	}
	if len(val) != chainEntryLen {
		return chainTip{}, false, fmt.Errorf("eventlog: corrupt chain value len=%d", len(val))
	}
	var tip chainTip
	tip.seq = seq
	copy(tip.hash[:], val[32:64])
	return tip, true, nil
}

func decodeChainSeq(key []byte) (uint64, error) {
	_, seq, err := decodeChainKey(key)
	return seq, err
}

// appendChainEntry writes the chain entry for (partition, seq, raw) inside txn,
// given the current tip for that partition (or zero prev if none). Returns the
// new tip.
func writeChainEntry(txn *badger.Txn, partition uint32, seq uint64, raw []byte, prev [32]byte, ttl time.Duration) ([32]byte, error) {
	sum := computeChainHash(prev, partition, seq, raw)
	val := make([]byte, chainEntryLen)
	copy(val[0:32], prev[:])
	copy(val[32:64], sum[:])
	entry := badger.NewEntry(encodeChainKey(partition, seq), val).WithTTL(ttl)
	if err := txn.SetEntry(entry); err != nil {
		return [32]byte{}, fmt.Errorf("eventlog: set chain entry: %w", err)
	}
	return sum, nil
}

// ChainTip describes the current tip of one partition's hash chain.
type ChainTip struct {
	Partition uint32
	Seq       uint64
	Hash      [32]byte
}

// ChainTips returns the highest chain entry per partition (zero Seq when none).
func (b *BadgerEventLog) ChainTips(ctx context.Context) ([]ChainTip, error) {
	tips := make([]ChainTip, b.numPartitions)
	for p := uint32(0); p < b.numPartitions; p++ {
		tips[p] = ChainTip{Partition: p}
	}
	err := b.db.View(func(txn *badger.Txn) error {
		for p := uint32(0); p < b.numPartitions; p++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			tip, ok, err := lastChainTip(txn, p)
			if err != nil {
				return err
			}
			if ok {
				tips[p].Seq = tip.seq
				tips[p].Hash = tip.hash
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tips, nil
}

// ChainMismatch describes one verification failure.
type ChainMismatch struct {
	Partition uint32 `json:"partition"`
	Seq       uint64 `json:"seq,omitempty"`
	Kind      string `json:"kind"` // missing_event | missing_chain | bad_length | hash_mismatch | prev_mismatch
	Detail    string `json:"detail,omitempty"`
}

// ChainPartitionReport summarizes verification for one partition.
type ChainPartitionReport struct {
	Partition      uint32 `json:"partition"`
	VerifiedEvents uint64 `json:"verified_events"`
	FirstSeq       uint64 `json:"first_seq,omitempty"`
	LastSeq        uint64 `json:"last_seq,omitempty"`
	LegacyUnhashed uint64 `json:"legacy_unhashed,omitempty"`
	TipHash        string `json:"tip_hash,omitempty"`
	Mismatches     int    `json:"mismatches"`
}

// ChainReport is the full verification result.
type ChainReport struct {
	OK         bool                   `json:"ok"`
	Checked    uint64                 `json:"checked"`
	RootHash   string                 `json:"root_hash"`
	Partitions []ChainPartitionReport `json:"partitions"`
	Mismatches []ChainMismatch        `json:"mismatches,omitempty"`
}

// VerifyChain recomputes the hash chain over all retained entries and detects
// modified, deleted, or missing event/chain pairs. It is safe to call while the
// pipeline is appending (Badger snapshot isolation per invocation).
//nolint:gocyclo // side-by-side event/chain iterator tamper checks
func (b *BadgerEventLog) VerifyChain(ctx context.Context) (*ChainReport, error) {
	rep := &ChainReport{OK: true, Partitions: make([]ChainPartitionReport, b.numPartitions)}
	root := sha256.New()
	for p := uint32(0); p < b.numPartitions; p++ {
		rep.Partitions[p] = ChainPartitionReport{Partition: p}
	}

	for p := uint32(0); p < b.numPartitions; p++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		pr := &rep.Partitions[p]
		err := b.db.View(func(txn *badger.Txn) error {
			// Iterate events and chain entries side by side.
			evOpts := badger.DefaultIteratorOptions
			evOpts.Prefix = encodePartPrefix(p)
			evIt := txn.NewIterator(evOpts)
			defer evIt.Close()
			chOpts := badger.DefaultIteratorOptions
			chOpts.Prefix = encodeChainPrefix(p)
			chIt := txn.NewIterator(chOpts)
			defer chIt.Close()

			evIt.Rewind()
			chIt.Rewind()
			var prevSeq uint64
			var prevHash [32]byte
			havePrev := false
			firstChainSeq := uint64(0)

			for evIt.Valid() || chIt.Valid() {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				var evSeq, chSeq uint64
				var evRaw, chVal []byte
				if evIt.Valid() {
					var err error
					evSeq, err = decodePartKeySeq(evIt.Item().Key())
					if err != nil {
						return err
					}
				}
				if chIt.Valid() {
					var err error
					chSeq, err = decodeChainSeq(chIt.Item().Key())
					if err != nil {
						return err
					}
				}
				switch {
				case evIt.Valid() && (!chIt.Valid() || evSeq < chSeq):
					// Every event must have a matching chain entry; missing chain
					// entries (deleted sidecar) are tampering, not legacy data.
					pr.Mismatches++
					rep.Mismatches = append(rep.Mismatches, ChainMismatch{Partition: p, Seq: evSeq, Kind: "missing_chain"})
					evIt.Next()
				case chIt.Valid() && (!evIt.Valid() || chSeq < evSeq):
					if firstChainSeq == 0 {
						firstChainSeq = chSeq
					}
					pr.Mismatches++
					rep.Mismatches = append(rep.Mismatches, ChainMismatch{Partition: p, Seq: chSeq, Kind: "missing_event"})
					chIt.Next()
				default:
					if firstChainSeq == 0 {
						firstChainSeq = chSeq
					}
					var err error
					evRaw, err = evIt.Item().ValueCopy(nil)
					if err != nil {
						return err
					}
					chVal, err = chIt.Item().ValueCopy(nil)
					if err != nil {
						return err
					}
					if len(chVal) != chainEntryLen {
						pr.Mismatches++
						rep.Mismatches = append(rep.Mismatches, ChainMismatch{Partition: p, Seq: evSeq, Kind: "bad_length", Detail: fmt.Sprintf("len=%d", len(chVal))})
					} else {
						var storedPrev, storedHash [32]byte
						copy(storedPrev[:], chVal[:32])
						copy(storedHash[:], chVal[32:])
						if havePrev && storedPrev != prevHash {
							pr.Mismatches++
							rep.Mismatches = append(rep.Mismatches, ChainMismatch{Partition: p, Seq: evSeq, Kind: "prev_mismatch"})
						}
						if havePrev && evSeq <= prevSeq {
							pr.Mismatches++
							rep.Mismatches = append(rep.Mismatches, ChainMismatch{Partition: p, Seq: evSeq, Kind: "seq_order"})
						}
						want := computeChainHash(storedPrev, p, evSeq, evRaw)
						if want != storedHash {
							pr.Mismatches++
							rep.Mismatches = append(rep.Mismatches, ChainMismatch{Partition: p, Seq: evSeq, Kind: "hash_mismatch"})
						} else {
							pr.VerifiedEvents++
							rep.Checked++
						}
						prevSeq = evSeq
						prevHash = storedHash
						havePrev = true
					}
					if pr.FirstSeq == 0 {
						pr.FirstSeq = evSeq
					}
					pr.LastSeq = evSeq
					pr.TipHash = hex.EncodeToString(chVal[32:])
					evIt.Next()
					chIt.Next()
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		var tip [32]byte
		if pr.TipHash != "" {
			raw, _ := hex.DecodeString(pr.TipHash)
			copy(tip[:], raw)
		}
		root.Write(tip[:])
	}
	rep.RootHash = hex.EncodeToString(root.Sum(nil))
	rep.OK = len(rep.Mismatches) == 0
	return rep, nil
}

func decodePartKeySeq(key []byte) (uint64, error) {
	if len(key) != 14 || key[0] != prefixPart {
		return 0, errors.New("eventlog: invalid partition key")
	}
	_, seq := decodePartKey(key)
	return seq, nil
}
