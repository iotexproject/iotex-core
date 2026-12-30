// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/consensus/scheme/rolldpos/endorsementpb"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

const (
	_walMagic                 uint16 = 0x5741 // "WA"
	_walOpPut                 byte   = 1
	_walOpDelete              byte   = 2
	_walOpBatch               byte   = 3
	_walHeaderSize                   = 10 // magic(2) + op(1) + nsLen(1) + keyLen(2) + valLen(4)
	_walBatchEntryHeaderSize         = 8  // op(1) + nsLen(1) + keyLen(2) + valLen(4)
	_walChecksumSize                 = 4
	_walCompactInterval              = 2000
	_walCompactRetryInterval         = 200
	_walCompactBytesThreshold int64  = 16 * 1024 * 1024
	_walCompactRetryBytes     int64  = 2 * 1024 * 1024
)

var (
	errWALWriteFailed = errors.New("consensus safety WAL is in failed state after unrecovered write error")
)

type statusSkippingStore interface {
	skipStatusPersistence() bool
}

type walBatchOp struct {
	op  byte
	ns  string
	key []byte
	val []byte
}

// consensusSafetyWAL is a crash-safe, append-only WAL-backed KVStore for
// RollDPoS anti-equivocation safety state (_signedVotesKey, _lockStateKey,
// _lockedBlockKey, _runtimeAbstainKey).
//
// Compared to BoltDB (which executes 9-10 multi-page B-tree fsyncs per block
// including repeated full-block _statusKey re-serializations), this store:
//   - skips disk persistence of _statusKey while persisting the locked block
//     atomically alongside _lockStateKey in SetLock,
//   - appends CRC32-framed single-op and atomic batch records sequentially and
//     syncs with a single fdatasync,
//   - holds an exclusive OS file lock (<DbPath>.wal.lock) from Start to Stop,
//   - rolls back partial/failed writes to validOffset before returning error,
//   - on any torn tail, damaged record, or migration conflict, archives the
//     untouched WAL for forensics and atomically replaces it with a fresh WAL
//     seeded with unreadable-lock and unreadable-runtime-abstention sentinels
//     so startup + cross-height abstention engage and recovery proceeds cleanly,
//   - migrates records bidirectionally with legacy BoltDB by comparing safety
//     records directly (never relying on file mtimes).
type consensusSafetyWAL struct {
	mu               sync.RWMutex
	boltCfg          db.Config
	walPath          string
	lockPath         string
	lockFile         *os.File
	file             *os.File
	validOffset      int64
	data             map[string]map[string][]byte
	recordsSince     int
	nextCompactAt    int
	nextCompactBytes int64
	dirSyncPending   bool
	writeFailed      bool
	started          bool
	// writeFn and syncDirFn allow tests to inject write/dir-sync failures deterministically.
	writeFn   func(f *os.File, p []byte) (int, error)
	syncDirFn func(path string) error
}

func newConsensusSafetyWAL(cfg db.Config) *consensusSafetyWAL {
	return &consensusSafetyWAL{
		boltCfg:          cfg,
		walPath:          cfg.DbPath + ".wal",
		lockPath:         cfg.DbPath + ".wal.lock",
		data:             make(map[string]map[string][]byte),
		nextCompactAt:    _walCompactInterval,
		nextCompactBytes: _walCompactBytesThreshold,
	}
}

func (w *consensusSafetyWAL) doSyncDir(dir string) error {
	if w.syncDirFn != nil {
		return w.syncDirFn(dir)
	}
	return syncDir(dir)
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

	// Acquire an exclusive OS file lock before inspecting or migrating any files
	// so two processes can never open or migrate the same consensus WAL concurrently.
	lf, err := lockWALFile(w.lockPath)
	if err != nil {
		return err
	}
	w.lockFile = lf
	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = unlockWALFile(w.lockFile)
			w.lockFile = nil
		}
	}()

	_ = os.Remove(w.walPath + ".tmp")

	if err := w.maybeMigrateLegacyBoltDBLocked(ctx, dir); err != nil {
		return err
	}

	_, statBeforeErr := os.Stat(w.walPath)
	if statBeforeErr != nil && !os.IsNotExist(statBeforeErr) {
		return errors.Wrap(statBeforeErr, "failed to stat consensus safety WAL")
	}
	createdNew := os.IsNotExist(statBeforeErr)

	f, err := os.OpenFile(w.walPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return errors.Wrap(err, "failed to open consensus safety WAL")
	}
	if createdNew {
		if err := w.doSyncDir(dir); err != nil {
			_ = f.Close()
			return errors.Wrap(err, "failed to sync consensus WAL directory after create")
		}
	}

	validEnd, count, corrupt, err := replayWALFile(f, w.data)
	if err != nil {
		_ = f.Close()
		return err
	}
	if corrupt {
		// Any torn tail, bad CRC, zeroed record, or mid-file damage cannot be
		// distinguished safely from a lost acknowledged vote. Archive the exact
		// file untouched while it is still live, then atomically swap in a fresh
		// WAL seeded with unknown-state sentinels so startup + cross-height
		// abstention engage and the node recovers automatically on later heights.
		_ = f.Close()
		archivedPath, aErr := archiveCopyFile(w.walPath, "corrupt", dir, w.doSyncDir)
		if aErr != nil {
			return errors.Wrap(aErr, "failed to archive damaged consensus safety WAL")
		}
		snap := unknownStateSnapshot()
		newFile, newCount, newBytes, _, sErr := writeSnapshotToOpenFile(w.walPath, snap, w.doSyncDir)
		if sErr != nil {
			if newFile != nil {
				_ = newFile.Close()
			}
			return errors.Wrap(sErr, "failed to initialize fresh consensus safety WAL after corruption")
		}
		log.L().Error("damaged or truncated consensus safety WAL detected; archived file intact and initialized fresh WAL with unknown safety state",
			zap.String("path", w.walPath),
			zap.String("archivedPath", archivedPath),
			zap.Int64("validEnd", validEnd))
		w.data = snap
		w.file = newFile
		w.validOffset = newBytes
		w.recordsSince = newCount
		w.nextCompactAt = newCount + _walCompactInterval
		w.nextCompactBytes = max(_walCompactBytesThreshold, newBytes+_walCompactBytesThreshold)
		w.dirSyncPending = false
		w.writeFailed = false
		w.started = true
		cleanupLock = false
		return nil
	}

	if _, err := f.Seek(validEnd, io.SeekStart); err != nil {
		_ = f.Close()
		return errors.Wrap(err, "failed to seek consensus safety WAL")
	}
	w.file = f
	w.validOffset = validEnd
	w.recordsSince = count
	w.nextCompactAt = max(_walCompactInterval, count+_walCompactInterval)
	w.nextCompactBytes = max(_walCompactBytesThreshold, validEnd+_walCompactBytesThreshold)
	w.dirSyncPending = false
	w.writeFailed = false
	w.started = true
	cleanupLock = false
	return nil
}

func (w *consensusSafetyWAL) Stop(_ context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return nil
	}
	w.started = false
	var firstErr error
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			firstErr = err
		}
		w.file = nil
	}
	if w.lockFile != nil {
		if err := unlockWALFile(w.lockFile); err != nil && firstErr == nil {
			firstErr = err
		}
		w.lockFile = nil
	}
	return firstErr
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
		putMem(w.data, ns, key, value)
		return nil
	}
	frame, err := encodeWALFrame(_walOpPut, ns, key, value)
	if err != nil {
		return err
	}
	if err := w.writeAndSyncLocked(frame); err != nil {
		return err
	}
	putMem(w.data, ns, key, value)
	w.recordsSince++
	w.maybeCompactBestEffortLocked()
	return nil
}

func (w *consensusSafetyWAL) Delete(ns string, key []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return db.ErrDBNotStarted
	}
	if ns == _eManagerNS && bytes.Equal(key, _statusKey) {
		deleteMem(w.data, ns, key)
		return nil
	}
	if bucket, ok := w.data[ns]; !ok {
		return nil
	} else if _, exists := bucket[string(key)]; !exists {
		return nil
	}
	frame, err := encodeWALFrame(_walOpDelete, ns, key, nil)
	if err != nil {
		return err
	}
	if err := w.writeAndSyncLocked(frame); err != nil {
		return err
	}
	deleteMem(w.data, ns, key)
	w.recordsSince++
	w.maybeCompactBestEffortLocked()
	return nil
}

func (w *consensusSafetyWAL) WriteBatch(b batch.KVStoreBatch) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		return db.ErrDBNotStarted
	}
	b.Lock()
	defer b.Unlock()

	type memOp struct {
		wt  batch.WriteType
		ns  string
		key []byte
		val []byte
	}
	memOps := make([]memOp, 0, b.Size())
	diskOps := make([]walBatchOp, 0, b.Size())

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
			switch wt {
			case batch.Put:
				diskOps = append(diskOps, walBatchOp{op: _walOpPut, ns: ns, key: key, val: val})
			case batch.Delete:
				diskOps = append(diskOps, walBatchOp{op: _walOpDelete, ns: ns, key: key})
			}
		}
		memOps = append(memOps, memOp{wt: wt, ns: ns, key: key, val: val})
	}

	if len(diskOps) > 0 {
		frame, err := encodeWALBatchFrame(diskOps)
		if err != nil {
			return err
		}
		if err := w.writeAndSyncLocked(frame); err != nil {
			return err
		}
		w.recordsSince++
	}

	for _, op := range memOps {
		switch op.wt {
		case batch.Put:
			putMem(w.data, op.ns, op.key, op.val)
		case batch.Delete:
			deleteMem(w.data, op.ns, op.key)
		}
	}
	if len(diskOps) > 0 {
		w.maybeCompactBestEffortLocked()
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

// writeAndSyncLocked appends frame at w.validOffset and syncs it to disk.
// On any write, short-write, or sync error it truncates and syncs back to
// w.validOffset so subsequent writes never land after a partial frame. If
// rollback itself fails, w.writeFailed is set and all future writes are refused.
func (w *consensusSafetyWAL) writeAndSyncLocked(frame []byte) error {
	if w.writeFailed {
		return errWALWriteFailed
	}
	if w.dirSyncPending {
		if err := w.doSyncDir(filepath.Dir(w.walPath)); err != nil {
			return errors.Wrap(err, "failed to sync consensus WAL directory after compaction")
		}
		w.dirSyncPending = false
	}
	write := w.writeFn
	if write == nil {
		write = func(f *os.File, p []byte) (int, error) { return f.Write(p) }
	}
	n, err := write(w.file, frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = syncFile(w.file)
	}
	if err != nil {
		if tErr := w.file.Truncate(w.validOffset); tErr != nil {
			w.writeFailed = true
			return errors.Wrapf(err, "consensus WAL write failed and rollback truncate failed: %v", tErr)
		}
		if sErr := syncFile(w.file); sErr != nil {
			w.writeFailed = true
			return errors.Wrapf(err, "consensus WAL write failed and rollback sync failed: %v", sErr)
		}
		if _, skErr := w.file.Seek(w.validOffset, io.SeekStart); skErr != nil {
			w.writeFailed = true
			return errors.Wrapf(err, "consensus WAL write failed and rollback seek failed: %v", skErr)
		}
		return errors.Wrap(err, "failed to write and sync consensus safety WAL")
	}
	w.validOffset += int64(len(frame))
	return nil
}

func putMem(data map[string]map[string][]byte, ns string, key, value []byte) {
	bucket, ok := data[ns]
	if !ok {
		bucket = make(map[string][]byte)
		data[ns] = bucket
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	bucket[string(key)] = cp
}

func deleteMem(data map[string]map[string][]byte, ns string, key []byte) {
	if bucket, ok := data[ns]; ok {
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

// encodeWALBatchFrame encodes an atomic multi-op batch into one CRC32-framed
// record: magic(2) + op(_walOpBatch) + reserved(1) + opCount(2) + bodyLen(4) +
// entries... + crc32(4).
func encodeWALBatchFrame(ops []walBatchOp) ([]byte, error) {
	if len(ops) == 0 {
		return nil, nil
	}
	if len(ops) > 65535 {
		return nil, errors.Errorf("consensus WAL batch too large: %d ops", len(ops))
	}
	bodyLen := 0
	for _, op := range ops {
		if len(op.ns) > 255 || len(op.key) > 65535 {
			return nil, errors.Errorf("consensus WAL key too large: ns=%d key=%d", len(op.ns), len(op.key))
		}
		bodyLen += _walBatchEntryHeaderSize + len(op.ns) + len(op.key) + len(op.val)
	}
	buf := make([]byte, _walHeaderSize+bodyLen+_walChecksumSize)
	binary.BigEndian.PutUint16(buf[0:2], _walMagic)
	buf[2] = _walOpBatch
	buf[3] = 0
	binary.BigEndian.PutUint16(buf[4:6], uint16(len(ops)))
	binary.BigEndian.PutUint32(buf[6:10], uint32(bodyLen))
	off := _walHeaderSize
	for _, op := range ops {
		buf[off] = op.op
		buf[off+1] = byte(len(op.ns))
		binary.BigEndian.PutUint16(buf[off+2:off+4], uint16(len(op.key)))
		binary.BigEndian.PutUint32(buf[off+4:off+8], uint32(len(op.val)))
		off += _walBatchEntryHeaderSize
		copy(buf[off:], op.ns)
		off += len(op.ns)
		copy(buf[off:], op.key)
		off += len(op.key)
		copy(buf[off:], op.val)
		off += len(op.val)
	}
	sum := crc32.ChecksumIEEE(buf[:off])
	binary.BigEndian.PutUint32(buf[off:], sum)
	return buf, nil
}

// replayWALFile replays f into data in strict O(N) linear time. Any truncated
// frame, invalid magic/op/length, bad CRC, zeroed tail, or trailing bytes
// returns corrupt=true so the caller archives the untouched file and treats
// persisted safety state as unknown.
func replayWALFile(f *os.File, data map[string]map[string][]byte) (validEnd int64, records int, corrupt bool, err error) {
	info, err := f.Stat()
	if err != nil {
		return 0, 0, false, errors.Wrap(err, "failed to stat consensus safety WAL")
	}
	fileSize := info.Size()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, 0, false, err
	}
	var pos int64
	hdr := make([]byte, _walHeaderSize)
	for pos < fileSize {
		n, rErr := io.ReadFull(f, hdr)
		if rErr == io.EOF {
			return pos, records, false, nil
		}
		if rErr == io.ErrUnexpectedEOF || (rErr == nil && n != _walHeaderSize) {
			return pos, records, true, nil
		}
		if rErr != nil {
			return 0, 0, false, errors.Wrap(rErr, "failed reading consensus WAL header")
		}
		magic := binary.BigEndian.Uint16(hdr[0:2])
		op := hdr[2]
		if magic != _walMagic || (op != _walOpPut && op != _walOpDelete && op != _walOpBatch) {
			return pos, records, true, nil
		}

		var rem int64
		switch op {
		case _walOpPut, _walOpDelete:
			nsLen := int64(hdr[3])
			keyLen := int64(binary.BigEndian.Uint16(hdr[4:6]))
			valLen := int64(binary.BigEndian.Uint32(hdr[6:10]))
			rem = nsLen + keyLen + valLen + _walChecksumSize
		case _walOpBatch:
			bodyLen := int64(binary.BigEndian.Uint32(hdr[6:10]))
			rem = bodyLen + _walChecksumSize
		}

		if rem < _walChecksumSize || _walHeaderSize+rem > fileSize-pos {
			return pos, records, true, nil
		}

		payload := make([]byte, rem)
		if _, rErr := io.ReadFull(f, payload); rErr != nil {
			if rErr == io.EOF || rErr == io.ErrUnexpectedEOF {
				return pos, records, true, nil
			}
			return 0, 0, false, errors.Wrap(rErr, "failed reading consensus WAL payload")
		}
		h := crc32.NewIEEE()
		_, _ = h.Write(hdr)
		_, _ = h.Write(payload[:rem-_walChecksumSize])
		wantSum := binary.BigEndian.Uint32(payload[rem-_walChecksumSize:])
		if h.Sum32() != wantSum {
			return pos, records, true, nil
		}
		if !applyWALPayload(op, hdr, payload[:rem-_walChecksumSize], data) {
			return pos, records, true, nil
		}
		pos += _walHeaderSize + rem
		records++
	}
	return pos, records, false, nil
}

func applyWALPayload(op byte, hdr, body []byte, data map[string]map[string][]byte) bool {
	switch op {
	case _walOpPut, _walOpDelete:
		nsLen := int(hdr[3])
		keyLen := int(binary.BigEndian.Uint16(hdr[4:6]))
		valLen := int(binary.BigEndian.Uint32(hdr[6:10]))
		if nsLen+keyLen+valLen != len(body) {
			return false
		}
		ns := string(body[:nsLen])
		key := body[nsLen : nsLen+keyLen]
		val := body[nsLen+keyLen : nsLen+keyLen+valLen]
		if op == _walOpPut {
			putMem(data, ns, key, val)
		} else {
			deleteMem(data, ns, key)
		}
		return true
	case _walOpBatch:
		count := int(binary.BigEndian.Uint16(hdr[4:6]))
		parsed := make([]walBatchOp, 0, count)
		off := 0
		for i := 0; i < count; i++ {
			if off+_walBatchEntryHeaderSize > len(body) {
				return false
			}
			subOp := body[off]
			nsLen := int(body[off+1])
			keyLen := int(binary.BigEndian.Uint16(body[off+2 : off+4]))
			valLen := int(binary.BigEndian.Uint32(body[off+4 : off+8]))
			off += _walBatchEntryHeaderSize
			if (subOp != _walOpPut && subOp != _walOpDelete) || off+nsLen+keyLen+valLen > len(body) {
				return false
			}
			ns := string(body[off : off+nsLen])
			off += nsLen
			key := body[off : off+keyLen]
			off += keyLen
			val := body[off : off+valLen]
			off += valLen
			parsed = append(parsed, walBatchOp{op: subOp, ns: ns, key: key, val: val})
		}
		if off != len(body) {
			return false
		}
		for _, item := range parsed {
			if item.op == _walOpPut {
				putMem(data, item.ns, item.key, item.val)
			} else {
				deleteMem(data, item.ns, item.key)
			}
		}
		return true
	default:
		return false
	}
}

func unknownStateSnapshot() map[string]map[string][]byte {
	snap := make(map[string]map[string][]byte)
	putMem(snap, _eManagerNS, _runtimeAbstainKey, []byte{0xff})
	putMem(snap, _eManagerNS, _lockStateKey, []byte{0xff})
	return snap
}

func uniqueArchivePath(path, tag string) string {
	base := fmt.Sprintf("%s.%s.%d.bak", path, tag, time.Now().UnixNano())
	if _, err := os.Stat(base); os.IsNotExist(err) {
		return base
	}
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s.%d", base, i)
		if _, err := os.Stat(candidate); os.IsNotExist(err) {
			return candidate
		}
	}
}

// archiveCopyFile preserves src at a unique forensic archive path while leaving
// src in place until the caller atomically replaces or removes src.
func archiveCopyFile(src, tag, dir string, syncDirFunc func(string) error) (string, error) {
	dst := uniqueArchivePath(src, tag)
	if err := os.Link(src, dst); err != nil {
		in, rErr := os.Open(src)
		if rErr != nil {
			return "", rErr
		}
		out, cErr := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if cErr != nil {
			_ = in.Close()
			return "", cErr
		}
		_, cpErr := io.Copy(out, in)
		_ = in.Close()
		if cpErr != nil {
			_ = out.Close()
			_ = os.Remove(dst)
			return "", cpErr
		}
		if sErr := syncFile(out); sErr != nil {
			_ = out.Close()
			_ = os.Remove(dst)
			return "", sErr
		}
		if clErr := out.Close(); clErr != nil {
			_ = os.Remove(dst)
			return "", clErr
		}
	}
	if err := syncDirFunc(dir); err != nil {
		return dst, err
	}
	return dst, nil
}

// writeSnapshotToOpenFile writes snapshot to targetPath+".tmp", syncs it,
// atomically renames it onto targetPath while keeping the new file descriptor
// open at EOF, and then syncs the parent directory.
// When renamed is true, f is an open handle to the live targetPath inode even
// if the trailing directory sync returned an error.
func writeSnapshotToOpenFile(
	targetPath string,
	snapshot map[string]map[string][]byte,
	syncDirFunc func(string) error,
) (f *os.File, count int, totalBytes int64, renamed bool, err error) {
	tmpPath := targetPath + ".tmp"
	tmpFile, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		return nil, 0, 0, false, errors.Wrap(err, "failed to create compacted consensus WAL")
	}
	namespaces := make([]string, 0, len(snapshot))
	for ns := range snapshot {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)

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
				return nil, 0, 0, false, err
			}
			n, err := tmpFile.Write(frame)
			if err == nil && n != len(frame) {
				err = io.ErrShortWrite
			}
			if err != nil {
				_ = tmpFile.Close()
				_ = os.Remove(tmpPath)
				return nil, 0, 0, false, err
			}
			totalBytes += int64(len(frame))
			count++
		}
	}
	if err := syncFile(tmpFile); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return nil, 0, 0, false, err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return nil, 0, 0, false, errors.Wrap(err, "failed to swap compacted consensus WAL")
	}
	if err := syncDirFunc(filepath.Dir(targetPath)); err != nil {
		return tmpFile, count, totalBytes, true, errors.Wrap(err, "failed to sync consensus WAL directory")
	}
	return tmpFile, count, totalBytes, true, nil
}

// writeSnapshotAtomic persists snapshot to targetPath via tmp + sync + rename + dir sync.
func writeSnapshotAtomic(targetPath string, snapshot map[string]map[string][]byte, syncDirFunc func(string) error) (int, int64, error) {
	f, count, totalBytes, _, err := writeSnapshotToOpenFile(targetPath, snapshot, syncDirFunc)
	if f != nil {
		if clErr := f.Close(); clErr != nil && err == nil {
			err = clErr
		}
	}
	return count, totalBytes, err
}

// maybeCompactBestEffortLocked attempts WAL compaction once either recordsSince
// hits nextCompactAt or validOffset hits nextCompactBytes. Pre-rename failures
// keep the existing linked fd and back off; once os.Rename commits, we always
// switch immediately to the already-open tmp fd and never write to the unlinked
// old inode. If the trailing syncDir fails, dirSyncPending is set so the next
// write retries syncDir before allowing any further vote to be signed.
func (w *consensusSafetyWAL) maybeCompactBestEffortLocked() {
	if w.recordsSince < w.nextCompactAt && w.validOffset < w.nextCompactBytes {
		return
	}
	newFile, count, totalBytes, renamed, err := writeSnapshotToOpenFile(w.walPath, w.data, w.doSyncDir)
	if !renamed {
		log.L().Warn("consensus safety WAL compaction failed before rename; continuing on existing WAL and retrying later",
			zap.Error(err),
			zap.Int("recordsSince", w.recordsSince),
			zap.Int64("bytes", w.validOffset))
		w.nextCompactAt = w.recordsSince + _walCompactRetryInterval
		w.nextCompactBytes = w.validOffset + _walCompactRetryBytes
		return
	}
	oldFile := w.file
	w.file = newFile
	w.validOffset = totalBytes
	w.recordsSince = count
	w.nextCompactAt = count + _walCompactInterval
	w.nextCompactBytes = max(_walCompactBytesThreshold, totalBytes+_walCompactBytesThreshold)
	if oldFile != nil {
		_ = oldFile.Close()
	}
	if err != nil {
		w.dirSyncPending = true
		log.L().Warn("consensus safety WAL directory sync failed after compaction rename; switched to new WAL and retrying dir sync before next write",
			zap.Error(err))
	} else {
		w.dirSyncPending = false
	}
}

// safetyRecords holds the parsed anti-equivocation safety records from a store
// so two stores (BoltDB and WAL) can be compared and merged without relying on
// filesystem timestamps.
type safetyRecords struct {
	hasSignedVotes     bool
	signedVotes        map[ConsensusVoteTopic]*signedVote
	hasLock            bool
	lock               *lockState
	lockRaw            []byte
	lockedBlockRaw     []byte
	hasRuntimeAbstain  bool
	runtimeAbstain     time.Time
	unreadableOrCorrup bool
}

func readSafetyRecordsFromBoltDB(ctx context.Context, cfg db.Config) (*safetyRecords, error) {
	roCfg := cfg
	roCfg.ReadOnly = true
	bolt := db.NewBoltDB(roCfg)
	if err := bolt.Start(ctx); err != nil {
		return nil, errors.Wrap(err, "failed to open legacy consensus BoltDB")
	}
	defer func() { _ = bolt.Stop(ctx) }()

	rec := &safetyRecords{}
	if raw, err := bolt.Get(_eManagerNS, _signedVotesKey); err == nil {
		votes, dErr := deserializeSignedVotes(raw)
		if dErr != nil {
			rec.unreadableOrCorrup = true
		} else {
			rec.hasSignedVotes = true
			rec.signedVotes = votes
		}
	} else if errors.Cause(err) != db.ErrNotExist {
		return nil, err
	}

	if raw, err := bolt.Get(_eManagerNS, _lockStateKey); err == nil {
		ls, dErr := deserializeLockState(raw)
		if dErr != nil {
			rec.unreadableOrCorrup = true
		} else {
			rec.hasLock = true
			rec.lock = ls
			rec.lockRaw = append([]byte(nil), raw...)
			if ls.status == _locked && len(ls.blkHash) > 0 {
				if blkRaw, bErr := bolt.Get(_eManagerNS, _lockedBlockKey); bErr == nil {
					rec.lockedBlockRaw = append([]byte(nil), blkRaw...)
				} else if statusRaw, sErr := bolt.Get(_eManagerNS, _statusKey); sErr == nil {
					if extracted, ok := extractLockedBlockFromStatus(statusRaw, ls.blkHash); ok {
						rec.lockedBlockRaw = extracted
					}
				}
			}
		}
	} else if errors.Cause(err) != db.ErrNotExist {
		return nil, err
	}

	if raw, err := bolt.Get(_eManagerNS, _runtimeAbstainKey); err == nil {
		until, dErr := deserializeRuntimeAbstain(raw)
		if dErr != nil {
			rec.unreadableOrCorrup = true
		} else {
			rec.hasRuntimeAbstain = true
			rec.runtimeAbstain = until
		}
	} else if errors.Cause(err) != db.ErrNotExist {
		return nil, err
	}

	return rec, nil
}

func extractLockedBlockFromStatus(statusRaw, blkHash []byte) ([]byte, bool) {
	managerProto := &endorsementpb.EndorsementManager{}
	if err := proto.Unmarshal(statusRaw, managerProto); err != nil {
		return nil, false
	}
	wantKey := encodeToString(blkHash)
	for i, h := range managerProto.BlkHash {
		if h == wantKey && i < len(managerProto.BlockEndorsements) && managerProto.BlockEndorsements[i].GetBlk() != nil {
			blkBytes, err := proto.Marshal(managerProto.BlockEndorsements[i].GetBlk())
			if err != nil {
				return nil, false
			}
			return blkBytes, true
		}
	}
	return nil, false
}

func readSafetyRecordsFromWAL(walPath string) (*safetyRecords, error) {
	f, err := os.Open(walPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data := make(map[string]map[string][]byte)
	_, _, corrupt, err := replayWALFile(f, data)
	if err != nil {
		return nil, err
	}
	rec := &safetyRecords{unreadableOrCorrup: corrupt}
	if corrupt {
		return rec, nil
	}
	bucket := data[_eManagerNS]
	if raw, ok := bucket[string(_signedVotesKey)]; ok {
		votes, dErr := deserializeSignedVotes(raw)
		if dErr != nil {
			rec.unreadableOrCorrup = true
		} else {
			rec.hasSignedVotes = true
			rec.signedVotes = votes
		}
	}
	if raw, ok := bucket[string(_lockStateKey)]; ok {
		ls, dErr := deserializeLockState(raw)
		if dErr != nil {
			rec.unreadableOrCorrup = true
		} else {
			rec.hasLock = true
			rec.lock = ls
			rec.lockRaw = append([]byte(nil), raw...)
			if blkRaw, ok := bucket[string(_lockedBlockKey)]; ok {
				rec.lockedBlockRaw = append([]byte(nil), blkRaw...)
			}
		}
	}
	if raw, ok := bucket[string(_runtimeAbstainKey)]; ok {
		until, dErr := deserializeRuntimeAbstain(raw)
		if dErr != nil {
			rec.unreadableOrCorrup = true
		} else {
			rec.hasRuntimeAbstain = true
			rec.runtimeAbstain = until
		}
	}
	return rec, nil
}

func compareHeightRound(h1 uint64, r1 uint32, h2 uint64, r2 uint32) int {
	if h1 != h2 {
		if h1 > h2 {
			return 1
		}
		return -1
	}
	if r1 != r2 {
		if r1 > r2 {
			return 1
		}
		return -1
	}
	return 0
}

// mergeSafetyRecords conservatively merges safety records from two stores (a, b)
// by comparing record contents rather than file timestamps. Any conflict at the
// same (height, round) with a different block hash or any unreadable record
// returns conflict=true so the caller fails closed (signing state unknown).
func mergeSafetyRecords(a, b *safetyRecords) (merged *safetyRecords, conflict bool) {
	if a.unreadableOrCorrup || b.unreadableOrCorrup {
		return nil, true
	}
	out := &safetyRecords{}

	// Merge signed votes per topic: take the higher (height, round).
	if a.hasSignedVotes || b.hasSignedVotes {
		out.hasSignedVotes = true
		out.signedVotes = make(map[ConsensusVoteTopic]*signedVote)
		for _, topic := range []ConsensusVoteTopic{PROPOSAL, LOCK, COMMIT} {
			va := a.signedVotes[topic]
			vb := b.signedVotes[topic]
			switch {
			case va == nil && vb == nil:
			case va != nil && vb == nil:
				out.signedVotes[topic] = va
			case va == nil && vb != nil:
				out.signedVotes[topic] = vb
			default:
				cmp := compareHeightRound(va.height, va.round, vb.height, vb.round)
				switch {
				case cmp > 0:
					out.signedVotes[topic] = va
				case cmp < 0:
					out.signedVotes[topic] = vb
				default:
					if !bytes.Equal(va.blkHash, vb.blkHash) {
						return nil, true
					}
					out.signedVotes[topic] = va
				}
			}
		}
	}

	// Merge round lock: take the higher (height, round).
	switch {
	case a.hasLock && !b.hasLock:
		out.hasLock = true
		out.lock = a.lock
		out.lockRaw = a.lockRaw
		out.lockedBlockRaw = a.lockedBlockRaw
	case !a.hasLock && b.hasLock:
		out.hasLock = true
		out.lock = b.lock
		out.lockRaw = b.lockRaw
		out.lockedBlockRaw = b.lockedBlockRaw
	case a.hasLock && b.hasLock:
		cmp := compareHeightRound(a.lock.height, a.lock.round, b.lock.height, b.lock.round)
		switch {
		case cmp > 0:
			out.hasLock = true
			out.lock = a.lock
			out.lockRaw = a.lockRaw
			out.lockedBlockRaw = a.lockedBlockRaw
		case cmp < 0:
			out.hasLock = true
			out.lock = b.lock
			out.lockRaw = b.lockRaw
			out.lockedBlockRaw = b.lockedBlockRaw
		default:
			if a.lock.status != b.lock.status || !bytes.Equal(a.lock.blkHash, b.lock.blkHash) {
				return nil, true
			}
			out.hasLock = true
			out.lock = a.lock
			out.lockRaw = a.lockRaw
			if len(a.lockedBlockRaw) > 0 {
				out.lockedBlockRaw = a.lockedBlockRaw
			} else {
				out.lockedBlockRaw = b.lockedBlockRaw
			}
		}
	}

	// Merge runtime abstention: take the stricter (later) cutoff timestamp.
	switch {
	case a.hasRuntimeAbstain && !b.hasRuntimeAbstain:
		out.hasRuntimeAbstain = true
		out.runtimeAbstain = a.runtimeAbstain
	case !a.hasRuntimeAbstain && b.hasRuntimeAbstain:
		out.hasRuntimeAbstain = true
		out.runtimeAbstain = b.runtimeAbstain
	case a.hasRuntimeAbstain && b.hasRuntimeAbstain:
		out.hasRuntimeAbstain = true
		if a.runtimeAbstain.After(b.runtimeAbstain) {
			out.runtimeAbstain = a.runtimeAbstain
		} else {
			out.runtimeAbstain = b.runtimeAbstain
		}
	}
	return out, false
}

func (r *safetyRecords) toSnapshot() (map[string]map[string][]byte, error) {
	snap := make(map[string]map[string][]byte)
	if r.hasSignedVotes {
		buf, err := serializeSignedVotes(r.signedVotes)
		if err != nil {
			return nil, err
		}
		putMem(snap, _eManagerNS, _signedVotesKey, buf)
	}
	if r.hasLock {
		putMem(snap, _eManagerNS, _lockStateKey, r.lockRaw)
		if len(r.lockedBlockRaw) > 0 {
			putMem(snap, _eManagerNS, _lockedBlockKey, r.lockedBlockRaw)
		}
	}
	if r.hasRuntimeAbstain {
		putMem(snap, _eManagerNS, _runtimeAbstainKey, serializeRuntimeAbstain(r.runtimeAbstain))
	}
	return snap, nil
}

// maybeMigrateLegacyBoltDBLocked migrates legacy BoltDB safety records into
// walPath by comparing safety records directly (never file mtimes), then
// archives the legacy BoltDB file to "<DbPath>.migrated.bak".
func (w *consensusSafetyWAL) maybeMigrateLegacyBoltDBLocked(ctx context.Context, dir string) error {
	boltInfo, boltErr := os.Stat(w.boltCfg.DbPath)
	if boltErr != nil {
		if os.IsNotExist(boltErr) {
			return nil
		}
		return errors.Wrap(boltErr, "failed to stat legacy consensus BoltDB")
	}
	if boltInfo.IsDir() || boltInfo.Size() == 0 {
		return nil
	}

	boltRec, err := readSafetyRecordsFromBoltDB(ctx, w.boltCfg)
	if err != nil {
		return err
	}

	_, walErr := os.Stat(w.walPath)
	if walErr != nil && !os.IsNotExist(walErr) {
		return errors.Wrap(walErr, "failed to stat consensus safety WAL")
	}

	var merged *safetyRecords
	var conflict bool
	if walErr == nil {
		walRec, rErr := readSafetyRecordsFromWAL(w.walPath)
		if rErr != nil {
			return rErr
		}
		merged, conflict = mergeSafetyRecords(boltRec, walRec)
	} else {
		merged = boltRec
		conflict = boltRec.unreadableOrCorrup
	}

	if conflict {
		boltArchived, aErr := archiveCopyFile(w.boltCfg.DbPath, "conflict", dir, w.doSyncDir)
		if aErr != nil {
			return errors.Wrap(aErr, "failed to archive conflicting legacy consensus BoltDB")
		}
		var walArchived string
		if walErr == nil {
			walArchived, aErr = archiveCopyFile(w.walPath, "conflict", dir, w.doSyncDir)
			if aErr != nil {
				return errors.Wrap(aErr, "failed to archive conflicting consensus safety WAL")
			}
		}
		if _, _, err := writeSnapshotAtomic(w.walPath, unknownStateSnapshot(), w.doSyncDir); err != nil {
			return errors.Wrap(err, "failed to persist unknown-state consensus safety WAL after migration conflict")
		}
		if err := os.Remove(w.boltCfg.DbPath); err != nil {
			return errors.Wrap(err, "failed to remove archived legacy consensus BoltDB after migration conflict")
		}
		if err := w.doSyncDir(dir); err != nil {
			return errors.Wrap(err, "failed to sync consensus WAL directory after conflict cleanup")
		}
		log.L().Error("conflicting or unreadable safety records during BoltDB-to-WAL migration; archived stores and initialized fresh WAL with unknown safety state",
			zap.String("boltArchived", boltArchived),
			zap.String("walArchived", walArchived),
			zap.String("walPath", w.walPath))
		return nil
	}

	snap, err := merged.toSnapshot()
	if err != nil {
		return err
	}
	if _, _, err := writeSnapshotAtomic(w.walPath, snap, w.doSyncDir); err != nil {
		return errors.Wrap(err, "failed to persist migrated consensus safety WAL")
	}
	if err := os.Rename(w.boltCfg.DbPath, w.boltCfg.DbPath+".migrated.bak"); err != nil {
		return errors.Wrap(err, "failed to archive migrated legacy consensus BoltDB")
	}
	return w.doSyncDir(dir)
}

// migrateWALToBoltDB transfers safety records (signed votes, round lock, locked
// block, and runtime abstention cutoff) back from a consensus safety WAL into
// BoltDB when fastConsensusWAL is disabled, then archives the WAL file.
func migrateWALToBoltDB(ctx context.Context, boltCfg db.Config) error {
	if len(boltCfg.DbPath) == 0 {
		return nil
	}
	walPath := boltCfg.DbPath + ".wal"
	walInfo, walErr := os.Stat(walPath)
	if walErr != nil {
		if os.IsNotExist(walErr) {
			return nil
		}
		return errors.Wrap(walErr, "failed to stat consensus safety WAL for reverse migration")
	}
	if walInfo.IsDir() {
		return nil
	}

	dir := filepath.Dir(walPath)
	lf, err := lockWALFile(boltCfg.DbPath + ".wal.lock")
	if err != nil {
		return err
	}
	defer func() { _ = unlockWALFile(lf) }()

	walRec, err := readSafetyRecordsFromWAL(walPath)
	if err != nil {
		return errors.Wrap(err, "failed to read consensus safety WAL for reverse migration")
	}

	var merged *safetyRecords
	var conflict bool
	boltInfo, boltErr := os.Stat(boltCfg.DbPath)
	if boltErr != nil && !os.IsNotExist(boltErr) {
		return errors.Wrap(boltErr, "failed to stat consensus BoltDB for reverse migration")
	}
	if boltErr == nil && !boltInfo.IsDir() && boltInfo.Size() > 0 {
		boltRec, bErr := readSafetyRecordsFromBoltDB(ctx, boltCfg)
		if bErr != nil {
			return bErr
		}
		merged, conflict = mergeSafetyRecords(walRec, boltRec)
	} else {
		merged = walRec
		conflict = walRec.unreadableOrCorrup
	}

	bolt := db.NewBoltDB(boltCfg)
	if err := bolt.Start(ctx); err != nil {
		return errors.Wrap(err, "failed to open consensus BoltDB for reverse migration")
	}
	if conflict {
		// Fail closed: atomically mark runtime abstention and lock unreadable,
		// clear signed votes and any stale locked block, and archive the WAL so
		// subsequent restarts do not repeat the conflict and wipe newer votes.
		b := batch.NewBatch()
		b.Delete(_eManagerNS, _signedVotesKey, "")
		b.Delete(_eManagerNS, _lockedBlockKey, "")
		b.Put(_eManagerNS, _runtimeAbstainKey, []byte{0xff}, "")
		b.Put(_eManagerNS, _lockStateKey, []byte{0xff}, "")
		if err := bolt.WriteBatch(b); err != nil {
			_ = bolt.Stop(ctx)
			return errors.Wrap(err, "failed writing unknown-state sentinels into BoltDB after WAL migration conflict")
		}
		if err := bolt.Stop(ctx); err != nil {
			return errors.Wrap(err, "failed closing BoltDB after WAL migration conflict")
		}
		archivedPath := uniqueArchivePath(walPath, "conflict")
		if err := os.Rename(walPath, archivedPath); err != nil {
			return errors.Wrap(err, "failed archiving conflicting consensus safety WAL")
		}
		if err := syncDir(dir); err != nil {
			return errors.Wrap(err, "failed syncing consensus WAL directory after archiving conflicting WAL")
		}
		log.L().Error("conflicting or unreadable safety records during WAL-to-BoltDB migration; archived WAL and marked BoltDB safety state unknown",
			zap.String("walArchived", archivedPath),
			zap.String("boltPath", boltCfg.DbPath))
		return nil
	}

	snap, err := merged.toSnapshot()
	if err != nil {
		_ = bolt.Stop(ctx)
		return err
	}
	b := batch.NewBatch()
	if !merged.hasLock || len(merged.lockedBlockRaw) == 0 {
		b.Delete(_eManagerNS, _lockedBlockKey, "")
	}
	for ns, bucket := range snap {
		for k, v := range bucket {
			b.Put(ns, []byte(k), v, "")
		}
	}
	if b.Size() > 0 {
		if err := bolt.WriteBatch(b); err != nil {
			_ = bolt.Stop(ctx)
			return errors.Wrap(err, "failed writing migrated WAL records into BoltDB")
		}
	}
	if err := bolt.Stop(ctx); err != nil {
		return errors.Wrap(err, "failed closing BoltDB after WAL reverse migration")
	}
	if err := os.Rename(walPath, walPath+".migrated.bak"); err != nil {
		return errors.Wrap(err, "failed archiving migrated consensus safety WAL")
	}
	return syncDir(dir)
}
