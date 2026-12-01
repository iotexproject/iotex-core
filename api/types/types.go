package apitypes

import (
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/sync/semaphore"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
)

// MaxResponseSize is the max size of a response, single or batch. Kept at
// 100 MiB so advertised per-method limits (e.g. 64 MiB trace output, 32 MiB
// eth_getLogs) fit while the shared 128 MiB ResponseBudget bounds total
// concurrent memory across HTTP and WebSocket responses.
var MaxResponseSize = 100 * 1024 * 1024 // 100 MiB

var (
	// ErrResponseTooLarge is returned when a response exceeds MaxResponseSize
	ErrResponseTooLarge = errors.New("response size exceeds limit")
	// ErrResponseBudgetExhausted is returned when the shared response buffer
	// budget cannot cover a response
	ErrResponseBudgetExhausted = errors.New("response buffer budget exhausted")
)

type (
	// Web3ResponseWriter is writer for web3 request
	Web3ResponseWriter interface {
		Write(interface{}) (int, error)
	}

	// Responder responds to new block
	Responder interface {
		Respond(string, *block.Block) error
		Exit()
	}

	// Listener pass new block to all responders
	Listener interface {
		Start() error
		Stop() error
		ReceiveBlock(*block.Block) error
		AddResponder(Responder) (string, error)
		RemoveResponder(string) (bool, error)
	}

	// BlockWithReceipts includes block and its receipts
	BlockWithReceipts struct {
		Block    *block.Block
		Receipts []*action.Receipt
	}
	// BlobSidecarResult is the result of get blob sidecar
	BlobSidecarResult struct {
		BlobSidecar *types.BlobTxSidecar `json:"blobSidecar"`
		BlockNumber uint64               `json:"blockHeight"`
		BlockHash   common.Hash          `json:"blockHash"`
		TxIndex     uint64               `json:"txIndex"`
		TxHash      common.Hash          `json:"txHash"`
	}
)

// ResponseBudget bounds the bytes of encoded responses that are buffered at
// the same time, from the moment they are encoded until the transport write
// returns. It never blocks: a response that does not fit is rejected, so slow
// readers cannot make the node accumulate response buffers without limit.
// A nil budget is unlimited.
type ResponseBudget struct {
	totalSem       *semaphore.Weighted
	largeSem       *semaphore.Weighted
	smallThreshold int64
}

// NewResponseBudget returns a budget of the given number of bytes
func NewResponseBudget(bytes int64) *ResponseBudget {
	return NewPartitionedResponseBudget(bytes, 0, 0)
}

// NewPartitionedResponseBudget reserves part of totalLimit for small responses.
// Partitioning is disabled unless 0 < largeLimit < totalLimit and smallThreshold > 0.
func NewPartitionedResponseBudget(totalLimit, largeLimit, smallThreshold int64) *ResponseBudget {
	b := &ResponseBudget{totalSem: semaphore.NewWeighted(totalLimit)}
	if largeLimit > 0 && largeLimit < totalLimit && smallThreshold > 0 {
		b.largeSem = semaphore.NewWeighted(largeLimit)
		b.smallThreshold = smallThreshold
	}
	return b
}

func (b *ResponseBudget) isLarge(n int64) bool {
	return b != nil && b.largeSem != nil && n > b.smallThreshold
}

// tryGrow charges an incremental reservation, including its previous bytes
// when it first crosses the small-response threshold.
func (b *ResponseBudget) tryGrow(prev, grow int64) bool {
	if b == nil || grow <= 0 {
		return true
	}
	largeGrow := int64(0)
	if b.isLarge(prev + grow) {
		largeGrow = grow
		if !b.isLarge(prev) {
			largeGrow += prev
		}
		if !b.largeSem.TryAcquire(largeGrow) {
			return false
		}
	}
	if !b.totalSem.TryAcquire(grow) {
		if largeGrow > 0 {
			b.largeSem.Release(largeGrow)
		}
		return false
	}
	return true
}

// TryAcquire reserves n bytes, and reports whether they were available
func (b *ResponseBudget) TryAcquire(n int64) bool {
	return b.tryGrow(0, n)
}

// Release returns exactly n bytes from a successful TryAcquire(n).
// Each successful acquisition must be paired with one release.
func (b *ResponseBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.totalSem.Release(n)
	if b.isLarge(n) {
		b.largeSem.Release(n)
	}
}

// responseReservation belongs to one response or batch and is not shared
// between goroutines. Release is idempotent, including after a failed grow.
type responseReservation struct {
	budget *ResponseBudget
	bytes  int64
}

func (r *responseReservation) Grow(n int64) bool {
	if n <= 0 {
		return true
	}
	if !r.budget.tryGrow(r.bytes, n) {
		return false
	}
	r.bytes += n
	return true
}

func (r *responseReservation) Release() {
	r.budget.Release(r.bytes)
	r.bytes = 0
}

// responseWriter for server
type responseWriter struct {
	writeHandler func(interface{}) (int, error)
	// budget and writeRaw are set by NewBudgetedResponseWriter
	budget   *ResponseBudget
	writeRaw func([]byte) (int, error)
}

// NewResponseWriter returns a new responseWriter
func NewResponseWriter(handler func(interface{}) (int, error)) Web3ResponseWriter {
	return &responseWriter{writeHandler: handler}
}

// RawResponseWriter is implemented by writers that take encoded responses and
// charge them to a response budget. BatchWriter uses it to charge the batch as
// it grows and to flush it without encoding it again, so a writer wrapping a
// budgeted one must forward it to keep batches budgeted.
type RawResponseWriter interface {
	// RawWriter returns the budget and the transport write of encoded bytes,
	// which is nil when the writer is not budgeted.
	RawWriter() (*ResponseBudget, func([]byte) (int, error))
}

// NewBudgetedResponseWriter returns a writer that encodes each response once,
// charges the encoded bytes to budget for as long as write runs, and fails
// without calling write when they do not fit: with ErrResponseTooLarge when
// the response alone exceeds MaxResponseSize, which no retry can fix, and with
// ErrResponseBudgetExhausted when the budget cannot cover it right now.
func NewBudgetedResponseWriter(budget *ResponseBudget, write func([]byte) (int, error)) Web3ResponseWriter {
	return &responseWriter{budget: budget, writeRaw: write}
}

func (w *responseWriter) Write(in interface{}) (int, error) {
	if w.writeRaw == nil {
		return w.writeHandler(in)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	if len(raw) > MaxResponseSize {
		return 0, ErrResponseTooLarge
	}
	n := int64(len(raw))
	reservation := responseReservation{budget: w.budget}
	if !reservation.Grow(n) {
		return 0, ErrResponseBudgetExhausted
	}
	defer reservation.Release()
	return w.writeRaw(raw)
}

// RawWriter implements RawResponseWriter
func (w *responseWriter) RawWriter() (*ResponseBudget, func([]byte) (int, error)) {
	return w.budget, w.writeRaw
}

// BatchWriter for multiple web3 requests. Responses are appended to a single
// buffer that already is the JSON array, so flushing does not marshal or copy
// them again.
type BatchWriter struct {
	totalSize   int
	writer      Web3ResponseWriter
	buf         []byte
	reservation responseReservation
	writeRaw    func([]byte) (int, error)
}

// NewBatchWriter returns a new BatchWriter. Close must be called once the batch
// is finished or abandoned.
func NewBatchWriter(singleWriter Web3ResponseWriter) *BatchWriter {
	w := &BatchWriter{writer: singleWriter}
	if rw, ok := singleWriter.(RawResponseWriter); ok {
		if budget, writeRaw := rw.RawWriter(); writeRaw != nil {
			w.reservation.budget, w.writeRaw = budget, writeRaw
		}
	}
	return w
}

// Write adds data into batch buffer, and returns the size of the batch so far
func (w *BatchWriter) Write(in interface{}) (int, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return 0, err
	}
	// the separator, or for the first element both brackets
	grow := len(raw) + 1
	if len(w.buf) == 0 {
		grow++
	}
	if w.totalSize+grow > MaxResponseSize {
		return w.totalSize + grow, ErrResponseTooLarge
	}
	if !w.reservation.Grow(int64(grow)) {
		return w.totalSize, ErrResponseBudgetExhausted
	}
	w.totalSize += grow
	if len(w.buf) == 0 {
		w.buf = make([]byte, 0, grow)
		w.buf = append(w.buf, '[')
	} else {
		w.buf = append(w.buf, ',')
	}
	w.buf = append(w.buf, raw...)
	return w.totalSize, nil
}

// Flush writes data in batch buffer as one JSON array
func (w *BatchWriter) Flush() error {
	defer w.Close()
	if len(w.buf) == 0 {
		_, err := w.writer.Write(json.RawMessage("[]"))
		return err
	}
	w.buf = append(w.buf, ']')
	if w.writeRaw != nil {
		// already encoded and charged to the budget by Write
		_, err := w.writeRaw(w.buf)
		return err
	}
	_, err := w.writer.Write(json.RawMessage(w.buf))
	return err
}

// Close drops the batch buffer and returns its bytes to the response budget.
// It is safe to call more than once.
func (w *BatchWriter) Close() {
	w.reservation.Release()
	w.totalSize = 0
	w.buf = nil
}
