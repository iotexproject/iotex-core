package apitypes

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type batchItem struct {
	ID     int    `json:"id"`
	Result string `json:"result"`
}

// batchItems includes characters json.Marshal escapes, so a writer that
// re-encoded or skipped encoding an element would not match byte-for-byte.
func batchItems(n int) []interface{} {
	items := make([]interface{}, 0, n)
	for i := 0; i < n; i++ {
		items = append(items, &batchItem{ID: i, Result: `<a&b> "quoted" ` + strings.Repeat("x", i)})
	}
	return items
}

func setMaxResponseSize(t *testing.T, size int) {
	old := MaxResponseSize
	MaxResponseSize = size
	t.Cleanup(func() { MaxResponseSize = old })
}

func TestMaxResponseSize(t *testing.T) {
	require.Equal(t, 100*1024*1024, MaxResponseSize)
}

func TestBatchWriterOutput(t *testing.T) {
	for _, n := range []int{0, 1, 2, 17} {
		items := batchItems(n)
		// what the previous implementation sent: the marshaled slice of elements
		elems := make([]json.RawMessage, 0, n)
		for _, item := range items {
			raw, err := json.Marshal(item)
			require.NoError(t, err)
			elems = append(elems, raw)
		}
		expected, err := json.Marshal(elems)
		require.NoError(t, err)

		t.Run("budgeted", func(t *testing.T) {
			budget := NewResponseBudget(int64(len(expected)))
			var got []byte
			calls := 0
			bw := NewBatchWriter(NewBudgetedResponseWriter(budget, func(raw []byte) (int, error) {
				calls++
				got = append([]byte(nil), raw...)
				// the batch is still charged while the transport writes it
				require.False(t, budget.TryAcquire(1))
				return len(raw), nil
			}))
			size := 0
			for _, item := range items {
				size, err = bw.Write(item)
				require.NoError(t, err)
			}
			if n > 0 {
				require.Equal(t, len(expected), size)
			}
			require.NoError(t, bw.Flush())
			require.Equal(t, 1, calls)
			require.Equal(t, string(expected), string(got))
			require.True(t, json.Valid(got))
			var decoded []batchItem
			require.NoError(t, json.Unmarshal(got, &decoded))
			require.Len(t, decoded, n)
			// everything is returned once flushed
			require.True(t, budget.TryAcquire(int64(len(expected))))
		})

		t.Run("legacy", func(t *testing.T) {
			var got []byte
			bw := NewBatchWriter(NewResponseWriter(func(in interface{}) (int, error) {
				raw, err := json.Marshal(in)
				got = raw
				return len(raw), err
			}))
			for _, item := range items {
				_, err := bw.Write(item)
				require.NoError(t, err)
			}
			require.NoError(t, bw.Flush())
			require.Equal(t, string(expected), string(got))
		})
	}
}

func TestBatchWriterMaxResponseSize(t *testing.T) {
	item := &batchItem{ID: 1, Result: strings.Repeat("x", 64)}
	raw, err := json.Marshal(item)
	require.NoError(t, err)
	// room for exactly three elements: brackets, two separators
	limit := 3*len(raw) + 4
	setMaxResponseSize(t, limit)

	budget := NewResponseBudget(1 << 20)
	var got []byte
	bw := NewBatchWriter(NewBudgetedResponseWriter(budget, func(raw []byte) (int, error) {
		got = append([]byte(nil), raw...)
		return len(raw), nil
	}))
	for i := 0; i < 3; i++ {
		size, err := bw.Write(item)
		require.NoError(t, err)
		require.LessOrEqual(t, size, limit)
	}
	_, err = bw.Write(item)
	require.ErrorIs(t, err, ErrResponseTooLarge)
	// the rejected element is neither buffered nor charged
	require.NoError(t, bw.Flush())
	require.Len(t, got, limit)
	require.True(t, json.Valid(got))
	require.True(t, budget.TryAcquire(1<<20))
	budget.Release(1 << 20)

	// a single element over the limit is rejected as well
	setMaxResponseSize(t, len(raw)+1)
	bw = NewBatchWriter(NewBudgetedResponseWriter(budget, func([]byte) (int, error) {
		t.Fatal("must not write")
		return 0, nil
	}))
	_, err = bw.Write(item)
	require.ErrorIs(t, err, ErrResponseTooLarge)
	bw.Close()
	require.True(t, budget.TryAcquire(1<<20))
}

func TestBatchWriterBudget(t *testing.T) {
	item := &batchItem{ID: 1, Result: strings.Repeat("x", 64)}
	raw, err := json.Marshal(item)
	require.NoError(t, err)
	// two batches of one element each fit, nothing more
	one := int64(len(raw) + 2)
	budget := NewResponseBudget(2 * one)
	writer := NewBudgetedResponseWriter(budget, func(raw []byte) (int, error) {
		return len(raw), nil
	})

	first, second := NewBatchWriter(writer), NewBatchWriter(writer)
	_, err = first.Write(item)
	require.NoError(t, err)
	_, err = second.Write(item)
	require.NoError(t, err)
	// bytes are charged as they are buffered, before anything is flushed
	require.False(t, budget.TryAcquire(1))
	_, err = second.Write(item)
	require.ErrorIs(t, err, ErrResponseBudgetExhausted)
	third := NewBatchWriter(writer)
	_, err = third.Write(item)
	require.ErrorIs(t, err, ErrResponseBudgetExhausted)
	third.Close()

	// an abandoned batch gives its bytes back, and Close is idempotent
	second.Close()
	second.Close()
	require.True(t, budget.TryAcquire(one))
	require.False(t, budget.TryAcquire(1))
	budget.Release(one)

	// so does a batch whose transport write fails
	failing := NewBatchWriter(NewBudgetedResponseWriter(budget, func([]byte) (int, error) {
		return 0, errors.New("broken pipe")
	}))
	_, err = failing.Write(item)
	require.NoError(t, err)
	require.Error(t, failing.Flush())
	require.NoError(t, first.Flush())
	first.Close()
	require.True(t, budget.TryAcquire(2*one))
	require.False(t, budget.TryAcquire(1))
}

func TestBudgetedResponseWriter(t *testing.T) {
	item := &batchItem{ID: 7, Result: "ok"}
	raw, err := json.Marshal(item)
	require.NoError(t, err)
	size := int64(len(raw))
	budget := NewResponseBudget(size)

	calls := 0
	writeErr := error(nil)
	writer := NewBudgetedResponseWriter(budget, func(got []byte) (int, error) {
		calls++
		require.Equal(t, string(raw), string(got))
		// the response is charged for as long as the transport write runs
		require.False(t, budget.TryAcquire(1))
		return len(got), writeErr
	})
	n, err := writer.Write(item)
	require.NoError(t, err)
	require.Equal(t, len(raw), n)

	// released on a failed write too
	writeErr = errors.New("broken pipe")
	_, err = writer.Write(item)
	require.ErrorIs(t, err, writeErr)
	require.Equal(t, 2, calls)

	// rejected without reaching the transport when the budget is held
	require.True(t, budget.TryAcquire(1))
	_, err = writer.Write(item)
	require.ErrorIs(t, err, ErrResponseBudgetExhausted)
	require.Equal(t, 2, calls)
	budget.Release(1)

	// a response larger than the whole budget can never be buffered
	_, err = writer.Write(&batchItem{Result: strings.Repeat("x", int(size))})
	require.ErrorIs(t, err, ErrResponseBudgetExhausted)
	require.True(t, budget.TryAcquire(size))
	budget.Release(size)

	// marshal errors are returned and charge nothing
	_, err = writer.Write(make(chan int))
	require.Error(t, err)
	require.True(t, budget.TryAcquire(size))

	// a nil budget is unlimited
	var unlimited *ResponseBudget
	require.True(t, unlimited.TryAcquire(1<<40))
	unlimited.Release(1 << 40)
	_, err = NewBudgetedResponseWriter(nil, func(raw []byte) (int, error) { return len(raw), nil }).Write(item)
	require.NoError(t, err)
}

func TestBudgetedResponseWriterMaxResponseSize(t *testing.T) {
	item := &batchItem{ID: 1, Result: strings.Repeat("x", 64)}
	raw, err := json.Marshal(item)
	require.NoError(t, err)
	budget := NewResponseBudget(1 << 20)
	calls := 0
	writer := NewBudgetedResponseWriter(budget, func(raw []byte) (int, error) {
		calls++
		return len(raw), nil
	})

	// a single response of exactly the limit is written
	setMaxResponseSize(t, len(raw))
	_, err = writer.Write(item)
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	// one byte over is rejected before it is charged or written. It is not a
	// budget rejection: retrying cannot make the response smaller.
	setMaxResponseSize(t, len(raw)-1)
	require.True(t, budget.TryAcquire(1<<20))
	_, err = writer.Write(item)
	require.ErrorIs(t, err, ErrResponseTooLarge)
	require.NotErrorIs(t, err, ErrResponseBudgetExhausted)
	budget.Release(1 << 20)
	_, err = writer.Write(item)
	require.ErrorIs(t, err, ErrResponseTooLarge)
	require.Equal(t, 1, calls)
	require.True(t, budget.TryAcquire(1<<20))
}

// forwardingWriter wraps a budgeted writer the way a transport does.
type forwardingWriter struct {
	Web3ResponseWriter
}

func (w *forwardingWriter) RawWriter() (*ResponseBudget, func([]byte) (int, error)) {
	return w.Web3ResponseWriter.(RawResponseWriter).RawWriter()
}

func TestBatchWriterWrappedWriter(t *testing.T) {
	item := &batchItem{ID: 1, Result: strings.Repeat("x", 64)}
	raw, err := json.Marshal(item)
	require.NoError(t, err)
	one := int64(len(raw) + 2)
	budget := NewResponseBudget(one)
	var got []byte
	bw := NewBatchWriter(&forwardingWriter{NewBudgetedResponseWriter(budget, func(raw []byte) (int, error) {
		got = append([]byte(nil), raw...)
		return len(raw), nil
	})})
	_, err = bw.Write(item)
	require.NoError(t, err)
	// the batch is charged through the wrapper
	require.False(t, budget.TryAcquire(1))
	_, err = bw.Write(item)
	require.ErrorIs(t, err, ErrResponseBudgetExhausted)
	require.NoError(t, bw.Flush())
	require.Equal(t, "["+string(raw)+"]", string(got))
	require.True(t, budget.TryAcquire(one))
}

// TestResponseBudgetConcurrent mixes delivered responses, failed transport
// writes, rejected responses and abandoned batches from many goroutines, and
// checks that every charged byte comes back: nothing leaks, and nothing is
// released twice, which the semaphore would panic on.
func TestResponseBudgetConcurrent(t *testing.T) {
	item := &batchItem{ID: 1, Result: strings.Repeat("x", 64)}
	raw, err := json.Marshal(item)
	require.NoError(t, err)
	const (
		workers    = 32
		iterations = 200
	)
	// far less than the workers can ask for at once
	total := int64(4 * len(raw))
	budget := NewPartitionedResponseBudget(total, total*3/4, int64(len(raw)+2))
	errWrite := errors.New("broken pipe")
	var delivered, failed, rejected, unexpected atomic.Int64
	good := NewBudgetedResponseWriter(budget, func(raw []byte) (int, error) {
		// a reader slow enough for the responses to overlap
		time.Sleep(20 * time.Microsecond)
		return len(raw), nil
	})
	bad := NewBudgetedResponseWriter(budget, func([]byte) (int, error) {
		time.Sleep(20 * time.Microsecond)
		return 0, errWrite
	})
	count := func(err error) {
		switch {
		case err == nil:
			delivered.Add(1)
		case errors.Is(err, errWrite):
			failed.Add(1)
		case errors.Is(err, ErrResponseBudgetExhausted):
			rejected.Add(1)
		default:
			unexpected.Add(1)
		}
	}
	// batch buffers up to n elements, then flushes, or gives up without
	// flushing when asked to or when an element is rejected
	batch := func(writer Web3ResponseWriter, n int, abandon bool) error {
		bw := NewBatchWriter(writer)
		defer bw.Close()
		for i := 0; i < n; i++ {
			if _, err := bw.Write(item); err != nil {
				return err
			}
		}
		if abandon {
			return nil
		}
		return bw.Flush()
	}

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				switch (w + i) % 6 {
				case 0:
					_, err := good.Write(item)
					count(err)
				case 1:
					_, err := bad.Write(item)
					count(err)
				case 2:
					count(batch(good, 1+i%3, false))
				case 3:
					count(batch(bad, 1+i%3, false))
				case 4:
					// abandoned half way, as on a canceled request or a panic
					_ = batch(good, 1+i%3, true)
				case 5:
					// can never fit: always rejected, after charging some
					count(batch(good, 8, false))
				}
			}
		}(w)
	}
	wg.Wait()

	require.Zero(t, unexpected.Load())
	require.Positive(t, delivered.Load())
	require.Positive(t, failed.Load())
	require.Positive(t, rejected.Load())
	// exactly nothing is left charged
	assertBudgetEmpty(t, budget, total, total*3/4)
}

// Probe the semaphores independently so a leak in either pool is detected.
func assertBudgetEmpty(t *testing.T, b *ResponseBudget, total, large int64) {
	t.Helper()
	require.True(t, b.totalSem.TryAcquire(total))
	require.False(t, b.totalSem.TryAcquire(1))
	b.totalSem.Release(total)
	require.True(t, b.largeSem.TryAcquire(large))
	require.False(t, b.largeSem.TryAcquire(1))
	b.largeSem.Release(large)
}

func TestResponseBudgetPartition(t *testing.T) {
	b := NewPartitionedResponseBudget(128, 100, 1)
	large := responseReservation{budget: b}
	require.True(t, large.Grow(100))
	require.False(t, b.TryAcquire(2))
	for i := 0; i < 28; i++ {
		require.True(t, b.TryAcquire(1))
	}
	require.False(t, b.TryAcquire(1))
	for i := 0; i < 28; i++ {
		b.Release(1)
	}
	large.Release()
	large.Release()
	assertBudgetEmpty(t, b, 128, 100)
	// Total exhaustion must roll back a successful large-pool acquisition.
	require.True(t, b.totalSem.TryAcquire(128))
	require.False(t, large.Grow(100))
	large.Release()
	b.totalSem.Release(128)
	assertBudgetEmpty(t, b, 128, 100)
}

func TestBatchWriterPartitionTransition(t *testing.T) {
	for _, blocked := range []string{"none", "large", "total"} {
		t.Run(blocked, func(t *testing.T) {
			b := NewPartitionedResponseBudget(128, 100, 10)
			bw := NewBatchWriter(NewBudgetedResponseWriter(b, func(raw []byte) (int, error) { return len(raw), nil }))
			defer bw.Close()
			n, err := bw.Write("123456") // exactly 10 bytes, including brackets
			require.NoError(t, err)
			require.Equal(t, 10, n)
			require.True(t, b.largeSem.TryAcquire(100))
			b.largeSem.Release(100)
			switch blocked {
			case "large":
				require.True(t, b.TryAcquire(100))
			case "total":
				require.True(t, b.totalSem.TryAcquire(118))
			}
			n, err = bw.Write("x") // grows to 14 bytes
			if blocked != "none" {
				require.ErrorIs(t, err, ErrResponseBudgetExhausted)
				require.Equal(t, 10, n)
				require.Equal(t, int64(10), bw.reservation.bytes)
				switch blocked {
				case "large":
					b.Release(100)
				case "total":
					b.totalSem.Release(118)
				}
				n, err = bw.Write("x")
			}
			require.NoError(t, err)
			require.Equal(t, 14, n)
			require.True(t, b.largeSem.TryAcquire(86))
			require.False(t, b.largeSem.TryAcquire(1))
			b.largeSem.Release(86)
			n, err = bw.Write("x")
			require.NoError(t, err)
			require.Equal(t, 18, n)
			require.True(t, b.largeSem.TryAcquire(82))
			require.False(t, b.largeSem.TryAcquire(1))
			b.largeSem.Release(82)
			bw.Close()
			bw.Close()
			assertBudgetEmpty(t, b, 128, 100)
		})
	}
}

func TestResponseBudgetPartitionDisabled(t *testing.T) {
	for _, limits := range [][3]int64{{128, 0, 1}, {128, 128, 1}, {128, 100, 0}, {128, 129, 1}, {128, -1, 1}} {
		b := NewPartitionedResponseBudget(limits[0], limits[1], limits[2])
		require.Nil(t, b.largeSem)
		require.True(t, b.TryAcquire(128))
		require.False(t, b.TryAcquire(1))
		b.Release(128)
	}
}
