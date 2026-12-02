package json

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
)

// ============================================================================
// PARALLEL ITERATOR - Concurrent processing for CPU-bound operations
// PERFORMANCE: Parallelizes processing across multiple goroutines
// ============================================================================

// ParallelIterator processes arrays in parallel using worker goroutines
type ParallelIterator struct {
	data []any
	// sem is no longer acquired per item (SP-001 worker-pool rework); its
	// capacity remains the configured maximum worker count and is read via
	// cap() by the dispatch loop.
	sem    chan struct{}
	done   chan struct{}
	closed atomic.Bool
}

// NewParallelIterator creates a new parallel iterator.
// The optional cfg parameter allows customization using the unified Config pattern.
// The worker count is cfg.MaxConcurrency; a non-positive value resolves to
// DefaultMaxConcurrency, matching Config.Validate's library-wide rule for
// MaxConcurrency (AD-002: the previous code split this into two defaults —
// 50 with no config, 4 with an explicit non-positive value).
//
// Example:
//
//	// Default settings (workers = DefaultMaxConcurrency = 50)
//	iter := json.NewParallelIterator(data)
//
//	// With custom worker count
//	cfg := json.DefaultConfig()
//	cfg.MaxConcurrency = 8
//	iter = json.NewParallelIterator(data, cfg)
func NewParallelIterator(data []any, cfg ...Config) *ParallelIterator {
	var config Config
	if len(cfg) > 0 {
		config = cfg[0]
	} else {
		config = DefaultConfig()
	}

	workers := config.MaxConcurrency
	if workers <= 0 {
		// Same fallback rule as Config.Validate: non-positive MaxConcurrency
		// means "use the default", never a hardcoded 4 (AD-002).
		workers = DefaultMaxConcurrency
	}
	if workers > len(data) {
		workers = len(data)
		if workers == 0 {
			workers = 1
		}
	}
	return &ParallelIterator{
		data: data,
		sem:  make(chan struct{}, workers),
		done: make(chan struct{}),
	}
}

// ForEach processes each element in parallel using the provided function
// The function receives the index and value of each element
// Returns the first error encountered, or nil if all operations succeed
func (it *ParallelIterator) ForEach(fn func(int, any) error) error {
	return it.ForEachWithContext(context.Background(), fn)
}

// forEachParallel is the shared dispatch/worker skeleton behind
// ForEachWithContext (items = it.data, T = any) and ForEachBatchWithContext
// (items = batches, T = []any). Both public methods previously carried a
// verbatim copy of this loop — including the panic-recovery block — which
// would silently drift apart on any concurrency fix. panicLabel keeps each
// caller's historical panic message.
//
// Semantics (unchanged across the SP-001 worker-pool rework):
//   - workers stop early once any error is recorded (hasError gate)
//   - ctx cancellation returns ctx.Err(); iterator Close returns nil
//   - a callback panic is converted to an error instead of crashing
//
// DISPATCH (SP-001): the previous design spawned one goroutine per item with
// a semaphore — a no-op callback over 10k items measured 790ns/item and 2
// allocs/item, because every item paid goroutine spawn plus a full
// spawn→schedule→release→wake latency chain pipelined only `workers` wide.
// A fixed worker pool amortizes that: workers drain an index channel, so
// throughput is bounded by callback cost, not dispatch latency. Worker count
// stays exactly the configured maximum (the semaphore's capacity), and every
// semantic above is preserved item-for-item.
func forEachParallel[T any](ctx context.Context, it *ParallelIterator, items []T, fn func(idx int, val T) error, panicLabel string) (retErr error) {
	// SSP-002: a nil ctx panics at every ctx.Done() evaluation below (worker
	// select, feed select, post-join selection). Normalize once at entry so a
	// public ForEachWithContext(nil, …) call degrades to untracked ForEach
	// behavior instead of crashing the caller and stranding the worker pool.
	if ctx == nil {
		ctx = context.Background()
	}

	errCh := make(chan error, 1)
	var hasError int32

	workers := cap(it.sem)
	if workers > len(items) {
		workers = len(items)
	}
	if workers <= 0 {
		return nil
	}

	var wg sync.WaitGroup
	// Buffer the full item count (8B/index): one transient allocation removes
	// feeder backpressure stalls — measured no-op dispatch over 10k items fell
	// from ~790ns/item (goroutine-per-item) to ~230ns/item with this pool
	// (BenchmarkParallelIterator_ForEach_10k).
	jobs := make(chan int, len(items))

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				// Per-item checks, same as the per-goroutine design's
				// post-spawn select + hasError gate.
				select {
				case <-ctx.Done():
					continue
				case <-it.done:
					continue
				default:
				}
				if atomic.LoadInt32(&hasError) == 1 {
					continue
				}

				// SAFETY (SEC-003): a panic inside the user callback fn must
				// not tear down the process; convert it to an error reported
				// to the caller. Recovered INSIDE the loop so the worker
				// survives and keeps draining (the per-goroutine design's
				// recover lived at goroutine scope and ended that goroutine).
				err := func() (err error) {
					defer func() {
						if r := recover(); r != nil {
							if atomic.CompareAndSwapInt32(&hasError, 0, 1) {
								select {
								case errCh <- fmt.Errorf("%s panicked: %v", panicLabel, r):
								default:
								}
							}
						}
					}()
					return fn(idx, items[idx])
				}()
				if err != nil {
					if atomic.CompareAndSwapInt32(&hasError, 0, 1) {
						select {
						case errCh <- err:
						default:
						}
					}
				}
			}
		}()
	}

	// P-002 parity with StreamJSONLParallelWithContext (processor_streamjsonl.go):
	// close(jobs) and wg.Wait() run on EVERY exit path — including a panic in
	// the feed loop below. The previous straight-line close+wait stranded every
	// worker on the never-closed jobs channel when the feed panicked: workers
	// block in `for idx := range jobs` and cannot reach their own recover. The
	// join must also precede the error selection (workers publish errCh
	// entries before wg.Done), so that selection lives in this defer.
	defer func() {
		close(jobs)
		wg.Wait()
		if retErr != nil {
			return
		}
		// Post-join error selection. Priority mirrors the per-goroutine design,
		// whose dispatcher re-checked ctx and Close on EVERY item before the
		// recorded-error path (blocking on the semaphore made mid-run
		// cancellation observable there). The pool's dispatcher cannot observe
		// it — a fully-buffered feed completes instantly — so the same priority
		// is applied after the join: ctx cancellation > Close > recorded
		// error. This preserves the documented contracts (ctx.Err() when
		// cancelled before completion; the first fn error otherwise) and the
		// TestSemaphoreAcquireRespectsContext family.
		select {
		case <-ctx.Done():
			retErr = ctx.Err()
			return
		default:
		}
		select {
		case <-it.done:
			return // Close wins over a recorded error: retErr stays nil
		default:
		}
		select {
		case err := <-errCh:
			retErr = err
		default:
		}
	}()

	// SEC-003 parity with the JSONL engines: the feed loop runs on this
	// goroutine and an unexpected panic must not crash the caller — nor leak
	// the workers (the join defer above still runs during unwind). Registered
	// AFTER the join defer, so on unwind this recover runs FIRST and sets
	// retErr; the join defer then skips its own selection.
	defer func() {
		if r := recover(); r != nil {
			retErr = fmt.Errorf("%s feed panicked: %v", panicLabel, r)
		}
	}()

	// Feed indices until completion, cancellation, close, or first error.
	// The buffered channel means this loop can finish long before the workers
	// drain it — mid-run cancellation is therefore adjudicated AFTER the join,
	// in the join defer above.
feed:
	for i := range items {
		select {
		case <-ctx.Done():
			break feed
		case <-it.done:
			break feed
		default:
		}
		if atomic.LoadInt32(&hasError) == 1 {
			break feed
		}
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed
		case <-it.done:
			break feed
		}
	}
	return
}

// ForEachWithContext processes each element in parallel with context support for cancellation
// The function receives the index and value of each element
// Returns the first error encountered, or ctx.Err() if context is cancelled
// RESOURCE FIX: Added context support for graceful goroutine termination
func (it *ParallelIterator) ForEachWithContext(ctx context.Context, fn func(int, any) error) error {
	return forEachParallel(ctx, it, it.data, fn, "parallel iterator worker")
}

// ForEachBatch processes elements in batches in parallel
// Each batch is processed by a single goroutine
//
// Errors:
//   - the first error returned by fn across all batches
//   - nil if all batches succeed, or if the iterator has been closed
func (it *ParallelIterator) ForEachBatch(batchSize int, fn func(int, []any) error) error {
	return it.ForEachBatchWithContext(context.Background(), batchSize, fn)
}

// ForEachBatchWithContext processes elements in batches with context support for cancellation
// Each batch is processed by a single goroutine
// RESOURCE FIX: Added context support for graceful goroutine termination
//
// Errors:
//   - the first error returned by fn across all batches
//   - ctx.Err() if the context is cancelled before completion
//   - nil if all batches succeed, or if the iterator has been closed
func (it *ParallelIterator) ForEachBatchWithContext(ctx context.Context, batchSize int, fn func(int, []any) error) error {
	if batchSize <= 0 {
		batchSize = 100
	}

	// Create batches
	batches := make([][]any, 0)
	for i := 0; i < len(it.data); i += batchSize {
		end := i + batchSize
		if end > len(it.data) {
			end = len(it.data)
		}
		batches = append(batches, it.data[i:end])
	}

	return forEachParallel(ctx, it, batches, fn, "parallel iterator batch worker")
}

// Map applies a transformation function to each element in parallel
// Returns a new slice with the transformed values
//
// Errors:
//   - the first error returned by transform (returned with a nil slice)
//   - nil if all elements transform successfully
func (it *ParallelIterator) Map(transform func(int, any) (any, error)) ([]any, error) {
	result := make([]any, len(it.data))

	err := it.ForEach(func(idx int, val any) error {
		transformed, err := transform(idx, val)
		if err != nil {
			return err
		}

		// Each worker writes a distinct index; concurrent writes to distinct
		// slice elements do not race (separate memory locations). ForEach
		// joins all workers via wg.Wait before returning, so every write is
		// visible to the caller — no mutex required.
		result[idx] = transformed

		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// Filter filters elements in parallel using a predicate function.
// Returns a new slice with elements that pass the predicate, preserving the
// input order (results land in preallocated slots keyed by index, like Map —
// appending under a mutex would return completion order instead).
func (it *ParallelIterator) Filter(predicate func(int, any) bool) []any {
	slots := make([]any, len(it.data))
	kept := make([]bool, len(it.data))

	if err := it.ForEach(func(idx int, val any) error {
		if predicate(idx, val) {
			slots[idx] = val
			kept[idx] = true
		}
		return nil
	}); err != nil {
		// SEC-003: ForEach returns a non-nil error only when a worker recovered a
		// panic (see the recover in ForEachWithContext). Filter has no error return,
		// so log rather than silently swallow — keeps the panic visible without
		// crashing the program.
		slog.Error("parallel filter recovered a panic", slog.Any("error", err))
	}

	result := make([]any, 0, len(slots))
	for i, k := range kept {
		if k {
			result = append(result, slots[i])
		}
	}
	return result
}

// Close releases resources associated with the ParallelIterator.
// Signals any running goroutines to stop; it does NOT join them — an
// in-flight ForEach call joins its own workers via wg.Wait before returning,
// and a callback already running simply finishes. Safe to call from multiple
// goroutines — uses CAS to prevent double-close panic.
func (it *ParallelIterator) Close() {
	if it.closed.CompareAndSwap(false, true) {
		close(it.done)
	}
}
