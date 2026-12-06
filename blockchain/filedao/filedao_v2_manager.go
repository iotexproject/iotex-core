package filedao

import (
	"context"
	"sort"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
)

type (
	fileV2Index struct {
		start, end uint64
		fd         *fileDAOv2
	}

	// FileV2Manager manages collection of v2 files
	FileV2Manager struct {
		Indices []*fileV2Index
	}
)

// newFileV2Manager creates an instance of FileV2Manager
func newFileV2Manager(fds []*fileDAOv2) (*FileV2Manager, error) {
	if len(fds) == 0 {
		return nil, ErrNotSupported
	}

	fm := FileV2Manager{
		Indices: make([]*fileV2Index, len(fds)),
	}
	for i := range fds {
		fm.Indices[i] = &fileV2Index{fd: fds[i]}
	}
	return &fm, nil
}

// Start starts the FileV2Manager
func (fm *FileV2Manager) Start(ctx context.Context) error {
	for i := range fm.Indices {
		fd := fm.Indices[i].fd
		if err := fd.Start(ctx); err != nil {
			return err
		}

		// check start/end height
		start, err := fd.Bottom()
		if err != nil {
			return err
		}

		end, err := fd.Height()
		if err != nil {
			return err
		}
		fm.Indices[i].start = start
		fm.Indices[i].end = end
	}
	sort.Slice(fm.Indices, func(i, j int) bool { return fm.Indices[i].start < fm.Indices[j].start })
	return nil
}

// Stop stops the FileV2Manager
func (fm *FileV2Manager) Stop(ctx context.Context) error {
	for i := range fm.Indices {
		if err := fm.Indices[i].fd.Stop(ctx); err != nil {
			return err
		}
	}
	return nil
}

// FileDAOByHeight returns FileDAO for the given height
func (fm *FileV2Manager) FileDAOByHeight(height uint64) BaseFileDAO {
	if height == 0 {
		return fm.Indices[0].fd
	}
	right := len(fm.Indices) - 1
	if height >= fm.Indices[right].start {
		return fm.Indices[right].fd
	}

	left := 0
	for left <= right {
		mid := (left + right) / 2
		v := fm.Indices[mid]
		if v.start <= height && height <= v.end {
			return v.fd
		}
		if height < v.start {
			right = mid - 1
		} else {
			left = mid + 1
		}
	}
	return nil
}

// GetBlockHeight returns height by hash
func (fm *FileV2Manager) GetBlockHeight(hash hash.Hash256) (uint64, error) {
	for _, file := range fm.Indices {
		if height, err := file.fd.GetBlockHeight(hash); err == nil {
			return height, nil
		}
	}
	return 0, db.ErrNotExist
}

// GetBlock returns block by hash
func (fm *FileV2Manager) GetBlock(hash hash.Hash256) (*block.Block, error) {
	for _, file := range fm.Indices {
		if blk, err := file.fd.GetBlock(hash); err == nil {
			return blk, nil
		}
	}
	return nil, db.ErrNotExist
}

// AddFileDAO add a new v2 file
func (fm *FileV2Manager) AddFileDAO(fd *fileDAOv2, start uint64) error {
	// update current top's end
	top := fm.Indices[len(fm.Indices)-1]
	end, err := top.fd.Height()
	if err != nil {
		return err
	}
	if start != end+1 {
		// new file's first block != current tip height
		return ErrInvalidTipHeight
	}

	top.end = end
	fm.Indices = append(fm.Indices, &fileV2Index{fd: fd, start: start, end: end})
	return nil
}

// TopFd returns the top (with maximum height) v2 file
func (fm *FileV2Manager) TopFd() (BaseFileDAO, uint64) {
	top := fm.Indices[len(fm.Indices)-1]
	return top.fd, top.start
}

// PutQConEpochSnapshot persists an authenticated epoch-boundary committee snapshot.
func (fm *FileV2Manager) PutQConEpochSnapshot(epoch uint64, data []byte) error {
	if len(fm.Indices) == 0 {
		return ErrNotSupported
	}
	return fm.Indices[len(fm.Indices)-1].fd.PutQConEpochSnapshot(epoch, data)
}

// QConEpochSnapshot loads a persisted epoch-boundary committee snapshot.
func (fm *FileV2Manager) QConEpochSnapshot(epoch uint64) ([]byte, error) {
	for i := len(fm.Indices) - 1; i >= 0; i-- {
		data, err := fm.Indices[i].fd.QConEpochSnapshot(epoch)
		if err == nil {
			return data, nil
		}
		if errors.Cause(err) != db.ErrNotExist && errors.Cause(err) != db.ErrBucketNotExist {
			return nil, err
		}
	}
	return nil, db.ErrNotExist
}

// PutQConConsensusCursor persists a finalized IIP-66 consensus cursor.
func (fm *FileV2Manager) PutQConConsensusCursor(candID [20]byte, data []byte) error {
	if len(fm.Indices) == 0 {
		return ErrNotSupported
	}
	return fm.Indices[len(fm.Indices)-1].fd.PutQConConsensusCursor(candID, data)
}

// QConConsensusCursor loads a persisted finalized IIP-66 consensus cursor.
func (fm *FileV2Manager) QConConsensusCursor(candID [20]byte) ([]byte, error) {
	for i := len(fm.Indices) - 1; i >= 0; i-- {
		data, err := fm.Indices[i].fd.QConConsensusCursor(candID)
		if err == nil {
			return data, nil
		}
		if errors.Cause(err) != db.ErrNotExist && errors.Cause(err) != db.ErrBucketNotExist {
			return nil, err
		}
	}
	return nil, db.ErrNotExist
}

// PutQConCanonicalState persists the atomic agreed canonical header IIP-66 cursor state.
func (fm *FileV2Manager) PutQConCanonicalState(data []byte) error {
	if len(fm.Indices) == 0 {
		return ErrNotSupported
	}
	return fm.Indices[len(fm.Indices)-1].fd.PutQConCanonicalState(data)
}

// QConCanonicalState loads the atomic agreed canonical header IIP-66 cursor state.
func (fm *FileV2Manager) QConCanonicalState() ([]byte, error) {
	for i := len(fm.Indices) - 1; i >= 0; i-- {
		data, err := fm.Indices[i].fd.QConCanonicalState()
		if err == nil {
			return data, nil
		}
		if errors.Cause(err) != db.ErrNotExist && errors.Cause(err) != db.ErrBucketNotExist {
			return nil, err
		}
	}
	return nil, db.ErrNotExist
}

// PutQConCursorHeight persists the highest block height reflected in persisted QCon cursors.
func (fm *FileV2Manager) PutQConCursorHeight(canonical bool, height uint64) error {
	if len(fm.Indices) == 0 {
		return ErrNotSupported
	}
	return fm.Indices[len(fm.Indices)-1].fd.PutQConCursorHeight(canonical, height)
}

// QConCursorHeight loads the highest block height reflected in persisted QCon cursors.
func (fm *FileV2Manager) QConCursorHeight(canonical bool) (uint64, error) {
	for i := len(fm.Indices) - 1; i >= 0; i-- {
		h, err := fm.Indices[i].fd.QConCursorHeight(canonical)
		if err == nil {
			return h, nil
		}
		if errors.Cause(err) != db.ErrNotExist && errors.Cause(err) != db.ErrBucketNotExist {
			return 0, err
		}
	}
	return 0, db.ErrNotExist
}
