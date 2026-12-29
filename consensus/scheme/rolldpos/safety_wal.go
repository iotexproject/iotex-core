// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
)

const (
	_walMagic           uint16 = 0x5741 // "WA"
	_walOpPut           byte   = 1
	_walOpDelete        byte   = 2
	_walHeaderSize             = 10 // magic(2) + op(1) + nsLen(1) + keyLen(2) + valLen(4)
	_walChecksumSize           = 4
	_walCompactInterval        = 2000
)

type statusSkippingStore interface {
	skipStatusPersistence() bool
}

// consensusSafetyWAL is a crash-safe, append-only WAL-backed KVStore for
// RollDPoS anti-equivocation safety state (_signedVotesKey, _lockStateKey,
// _runtimeAbstainKey).
//
// Compared to BoltDB (which executes 9-10 multi-page B-tree fsyncs per block
// including repeated full-block _statusKey re-serializations), this store:
//   - skips disk persistence of _statusKey (in-flight endorsement cache is not
//     required for BFT anti-equivocation safety),
//   - appends tiny CRC32-framed safety records sequentially and syncs with a
//     single fdatasync,
//   - auto-compacts via atomic rename + directory sync so the WAL stays tiny,
//   - performs a one-time atomic migration of legacy BoltDB safety records on
//     startup and archives the legacy file so downgrading safely triggers
//     startupAbstention instead of reading stale signing state.
type consensusSafetyWAL struct {
	mu           sync.RWMutex
	boltCfg      db.Config
	walPath      string
	file         *os.File
	data         map[string]map[string][]byte
	recordsSince int
	started      bool
}

func newConsensusSafetyWAL(cfg db.Config) *consensusSafetyWAL {
	return &consensusSafetyWAL{
		boltCfg: cfg,
		walPath: cfg.DbPath + ".wal",
		data:    make(map[string]map[string][]byte),
	}
}

func (w *consensusSafetyWAL) skipStatusPersistence() bool { return true }

func (w *consensusSafetyWAL) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return nil
	}
	dir := filepath.Dir(w.walPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errors.Wrap(err, "failed to create consensus WAL directory")
	}
	_ = os.Remove(w.walPath + ".tmp")

	if err := w.maybeMigrateLegacyBoltDBLocked(ctx, dir); err != nil {
		return err
	}

	f, err := os.OpenFile(w.walPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return errors.Wrap(err, "failed to open consensus safety WAL")
	}
	validEnd, count, err := w.replayFile(f)
	if err != nil {
		_ = f.Close()
		return err
	}
	if info, statErr := f.Stat(); statErr == nil && info.Size() > validEnd {
		// Truncate any torn tail record left by an unclean crash.
		if err := f.Truncate(validEnd); err != nil {
			_ = f.Close()
			return errors.Wrap(err, "failed to truncate torn consensus WAL tail")
		}
		if err := syncFile(f); err != nil {
			_ = f.Close()
			return errors.Wrap(err, "failed to sync truncated consensus WAL")
		}
	}
	if _, err := f.Seek(validEnd, io.SeekStart); err != nil {
		_ = f.Close()
		return errors.Wrap(err, "failed to seek consensus safety WAL")
	}
	w.file = f
	w.recordsSince = count
	w.started = true
	return nil
}

// maybeMigrateLegacyBoltDBLocked performs a one-time atomic migration of safety
// keys from a legacy BoltDB file into walPath, then renames the legacy BoltDB
// file to "<DbPath>.migrated.bak". Archiving the legacy file guarantees both:
//  1. deleted keys are never resurrected from the old BoltDB after compaction,
//  2. downgrading back to legacy BoltDB triggers startupAbstention rather than
//     loading stale pre-WAL signing records.
func (w *consensusSafetyWAL) maybeMigrateLegacyBoltDBLocked(ctx context.Context, dir string) error {
	boltInfo, boltErr := os.Stat(w.boltCfg.DbPath)
	if boltErr != nil || boltInfo.IsDir() || boltInfo.Size() == 0 {
		return nil
	}
	walInfo, walErr := os.Stat(w.walPath)
	if walErr != nil && !os.IsNotExist(walErr) {
		return errors.Wrap(walErr, "failed to stat consensus safety WAL")
	}
	if walErr == nil && !boltInfo.ModTime().After(walInfo.ModTime()) {
		// WAL already exists and is at least as new as the legacy BoltDB
		// (e.g. crash between WAL creation and archiving legacy BoltDB).
		if err := os.Rename(w.boltCfg.DbPath, w.boltCfg.DbPath+".migrated.bak"); err != nil && !os.IsNotExist(err) {
			return errors.Wrap(err, "failed to archive legacy consensus BoltDB")
		}
		return syncDir(dir)
	}

	roCfg := w.boltCfg
	roCfg.ReadOnly = true
	legacy := db.NewBoltDB(roCfg)
	if err := legacy.Start(ctx); err != nil {
		return errors.Wrap(err, "failed to open legacy consensus BoltDB for migration")
	}
	migrated := make(map[string]map[string][]byte)
	for _, key := range [][]byte{_signedVotesKey, _lockStateKey, _runtimeAbstainKey} {
		val, gErr := legacy.Get(_eManagerNS, key)
		if gErr == nil {
			if migrated[_eManagerNS] == nil {
				migrated[_eManagerNS] = make(map[string][]byte)
			}
			migrated[_eManagerNS][string(key)] = append([]byte(nil), val...)
		} else if errors.Cause(gErr) != db.ErrNotExist {
			_ = legacy.Stop(ctx)
			return errors.Wrapf(gErr, "failed to read legacy consensus key %x", key)
		}
	}
	if err := legacy.Stop(ctx); err != nil {
		return errors.Wrap(err, "failed to close legacy consensus BoltDB after migration")
	}

	if _, err := w.writeSnapshotAtomic(migrated); err != nil {
		return errors.Wrap(err, "failed to persist migrated consensus safety WAL")
	}
	if err := os.Rename(w.boltCfg.DbPath, w.boltCfg.DbPath+".migrated.bak"); err != nil {
		return errors.Wrap(err, "failed to archive migrated legacy consensus BoltDB")
	}
	return syncDir(dir)
}

func (w *consensusSafetyWAL) Stop(_ context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return nil
	}
	w.started = false
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		return err
	}
	return nil
}

func (w *consensusSafetyWAL) Get(ns string, key []byte) ([]byte, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.started {
		return nil, db.ErrDBNotStarted
	}
	bucket, ok := w.data[ns]
	if !ok {
		return nil, errors.Wrapf(db.ErrNotExist, "namespace = %s doesn't exist", ns)
	}
	val, ok := bucket[string(key)]
	if !ok {
		return nil, errors.Wrapf(db.ErrNotExist, "key = %x doesn't exist", key)
	}
	cp := make([]byte, len(val))
	copy(cp, val)
	return cp, nil
}

func (w *consensusSafetyWAL) Put(ns string, key, value []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return db.ErrDBNotStarted
	}
	if ns == _eManagerNS && bytes.Equal(key, _statusKey) {
		w.putMem(ns, key, value)
		return nil
	}
	if err := w.appendRecordLocked(_walOpPut, ns, key, value); err != nil {
		return err
	}
	w.putMem(ns, key, value)
	return w.maybeCompactLocked()
}

func (w *consensusSafetyWAL) Delete(ns string, key []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return db.ErrDBNotStarted
	}
	if ns == _eManagerNS && bytes.Equal(key, _statusKey) {
		w.deleteMem(ns, key)
		return nil
	}
	if bucket, ok := w.data[ns]; !ok {
		return nil
	} else if _, exists := bucket[string(key)]; !exists {
		return nil
	}
	if err := w.appendRecordLocked(_walOpDelete, ns, key, nil); err != nil {
		return err
	}
	w.deleteMem(ns, key)
	return w.maybeCompactLocked()
}

func (w *consensusSafetyWAL) WriteBatch(b batch.KVStoreBatch) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return db.ErrDBNotStarted
	}
	b.Lock()
	defer b.Unlock()

	type pendingOp struct {
		wt  batch.WriteType
		ns  string
		key []byte
		val []byte
	}
	ops := make([]pendingOp, 0, b.Size())
	var diskBuf []byte
	diskRecords := 0

	for i := 0; i < b.Size(); i++ {
		entry, err := b.Entry(i)
		if err != nil {
			return err
		}
		ns := entry.Namespace()
		key := entry.Key()
		val := entry.Value()
		wt := entry.WriteType()
		isStatus := ns == _eManagerNS && bytes.Equal(key, _statusKey)
		if !isStatus {
			var frame []byte
			switch wt {
			case batch.Put:
				frame, err = encodeWALFrame(_walOpPut, ns, key, val)
			case batch.Delete:
				frame, err = encodeWALFrame(_walOpDelete, ns, key, nil)
			}
			if err != nil {
				return err
			}
			if len(frame) > 0 {
				diskBuf = append(diskBuf, frame...)
				diskRecords++
			}
		}
		ops = append(ops, pendingOp{wt: wt, ns: ns, key: key, val: val})
	}

	if len(diskBuf) > 0 {
		if _, err := w.file.Write(diskBuf); err != nil {
			return errors.Wrap(err, "failed to write consensus WAL batch")
		}
		if err := syncFile(w.file); err != nil {
			return errors.Wrap(err, "failed to sync consensus WAL batch")
		}
		w.recordsSince += diskRecords
	}

	for _, op := range ops {
		switch op.wt {
		case batch.Put:
			w.putMem(op.ns, op.key, op.val)
		case batch.Delete:
			w.deleteMem(op.ns, op.key)
		}
	}
	if diskRecords > 0 {
		return w.maybeCompactLocked()
	}
	return nil
}

func (w *consensusSafetyWAL) Filter(ns string, cond db.Condition, minKey, maxKey []byte) ([][]byte, [][]byte, error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.started {
		return nil, nil, db.ErrDBNotStarted
	}
	bucket, ok := w.data[ns]
	if !ok {
		return nil, nil, errors.Wrapf(db.ErrNotExist, "namespace = %s doesn't exist", ns)
	}
	var ks, vs [][]byte
	for k, v := range bucket {
		kb := []byte(k)
		if len(minKey) > 0 && bytes.Compare(kb, minKey) < 0 {
			continue
		}
		if len(maxKey) > 0 && bytes.Compare(kb, maxKey) > 0 {
			continue
		}
		if cond(kb, v) {
			kc := append([]byte(nil), kb...)
			vc := append([]byte(nil), v...)
			ks = append(ks, kc)
			vs = append(vs, vc)
		}
	}
	return ks, vs, nil
}

func (w *consensusSafetyWAL) putMem(ns string, key, value []byte) {
	bucket, ok := w.data[ns]
	if !ok {
		bucket = make(map[string][]byte)
		w.data[ns] = bucket
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	bucket[string(key)] = cp
}

func (w *consensusSafetyWAL) deleteMem(ns string, key []byte) {
	if bucket, ok := w.data[ns]; ok {
		delete(bucket, string(key))
	}
}

func encodeWALFrame(op byte, ns string, key, value []byte) ([]byte, error) {
	if len(ns) > 255 || len(key) > 65535 {
		return nil, errors.Errorf("consensus WAL key too large: ns=%d key=%d", len(ns), len(key))
	}
	bodyLen := len(ns) + len(key) + len(value)
	buf := make([]byte, _walHeaderSize+bodyLen+_walChecksumSize)
	binary.BigEndian.PutUint16(buf[0:2], _walMagic)
	buf[2] = op
	buf[3] = byte(len(ns))
	binary.BigEndian.PutUint16(buf[4:6], uint16(len(key)))
	binary.BigEndian.PutUint32(buf[6:10], uint32(len(value)))
	off := _walHeaderSize
	copy(buf[off:], ns)
	off += len(ns)
	copy(buf[off:], key)
	off += len(key)
	copy(buf[off:], value)
	off += len(value)
	sum := crc32.ChecksumIEEE(buf[:off])
	binary.BigEndian.PutUint32(buf[off:], sum)
	return buf, nil
}

func (w *consensusSafetyWAL) appendRecordLocked(op byte, ns string, key, value []byte) error {
	frame, err := encodeWALFrame(op, ns, key, value)
	if err != nil {
		return err
	}
	if _, err := w.file.Write(frame); err != nil {
		return errors.Wrap(err, "failed to write consensus safety WAL")
	}
	if err := syncFile(w.file); err != nil {
		return errors.Wrap(err, "failed to sync consensus safety WAL")
	}
	w.recordsSince++
	return nil
}

func (w *consensusSafetyWAL) replayFile(f *os.File) (int64, int, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, 0, errors.Wrap(err, "failed to stat consensus safety WAL")
	}
	fileSize := info.Size()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, 0, err
	}
	var pos int64
	records := 0
	hdr := make([]byte, _walHeaderSize)
	for {
		n, err := io.ReadFull(f, hdr)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return pos, records, nil
		}
		if err != nil {
			return 0, 0, errors.Wrap(err, "failed reading consensus WAL header")
		}
		if n != _walHeaderSize || binary.BigEndian.Uint16(hdr[0:2]) != _walMagic {
			return pos, records, nil
		}
		op := hdr[2]
		nsLen := int64(hdr[3])
		keyLen := int64(binary.BigEndian.Uint16(hdr[4:6]))
		valLen := int64(binary.BigEndian.Uint32(hdr[6:10]))
		if op != _walOpPut && op != _walOpDelete {
			return pos, records, nil
		}
		rem := nsLen + keyLen + valLen + _walChecksumSize
		// Bound allocation against remaining file bytes to prevent OOM on corrupt headers.
		if rem < _walChecksumSize || _walHeaderSize+rem > fileSize-pos {
			return pos, records, nil
		}
		payload := make([]byte, rem)
		if _, err := io.ReadFull(f, payload); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return pos, records, nil
			}
			return 0, 0, errors.Wrap(err, "failed reading consensus WAL payload")
		}
		h := crc32.NewIEEE()
		_, _ = h.Write(hdr)
		_, _ = h.Write(payload[:rem-_walChecksumSize])
		wantSum := binary.BigEndian.Uint32(payload[rem-_walChecksumSize:])
		if h.Sum32() != wantSum {
			return pos, records, nil
		}
		ns := string(payload[:nsLen])
		key := payload[nsLen : nsLen+keyLen]
		val := payload[nsLen+keyLen : nsLen+keyLen+valLen]
		switch op {
		case _walOpPut:
			w.putMem(ns, key, val)
		case _walOpDelete:
			w.deleteMem(ns, key)
		}
		pos += _walHeaderSize + rem
		records++
	}
}

func (w *consensusSafetyWAL) writeSnapshotAtomic(snapshot map[string]map[string][]byte) (int, error) {
	tmpPath := w.walPath + ".tmp"
	tmpFile, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		return 0, errors.Wrap(err, "failed to create compacted consensus WAL")
	}
	namespaces := make([]string, 0, len(snapshot))
	for ns := range snapshot {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)

	count := 0
	for _, ns := range namespaces {
		bucket := snapshot[ns]
		keys := make([]string, 0, len(bucket))
		for k := range bucket {
			if ns == _eManagerNS && k == string(_statusKey) {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			frame, err := encodeWALFrame(_walOpPut, ns, []byte(k), bucket[k])
			if err != nil {
				_ = tmpFile.Close()
				_ = os.Remove(tmpPath)
				return 0, err
			}
			if _, err := tmpFile.Write(frame); err != nil {
				_ = tmpFile.Close()
				_ = os.Remove(tmpPath)
				return 0, err
			}
			count++
		}
	}
	if err := syncFile(tmpFile); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return 0, err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return 0, err
	}
	if err := os.Rename(tmpPath, w.walPath); err != nil {
		_ = os.Remove(tmpPath)
		return 0, errors.Wrap(err, "failed to swap compacted consensus WAL")
	}
	if err := syncDir(filepath.Dir(w.walPath)); err != nil {
		return 0, errors.Wrap(err, "failed to sync consensus WAL directory")
	}
	return count, nil
}

func (w *consensusSafetyWAL) maybeCompactLocked() error {
	if w.recordsSince < _walCompactInterval {
		return nil
	}
	count, err := w.writeSnapshotAtomic(w.data)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(w.walPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return errors.Wrap(err, "failed to reopen compacted consensus WAL")
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		return errors.Wrap(err, "failed to seek compacted consensus WAL")
	}
	oldFile := w.file
	w.file = f
	w.recordsSince = count
	if oldFile != nil {
		_ = oldFile.Close()
	}
	return nil
}
