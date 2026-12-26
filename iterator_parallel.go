package json

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
)

// ============================================================================
// PARALLEL ITERATOR - Concurrent processing for CPU-bound operations PERFORMANCE: Parallelizes processing across multiple goroutines
// ============================================================================

// ParallelIterator processes arrays in parallel using worker goroutines
type ParallelIterator struct {
	data []any
	// workers is the configured maximum worker count, read by the dispatch loop.
	workers int
	done    chan struct{}
	closed  atomic.Bool
}

// NewParallelIterator creates a new parallel iterator. The optional cfg parameter allows customization using the unified Config pattern.
// The worker count is cfg.MaxConcurrency; a non-positive value resolves to DefaultMaxConcurrency and values above 200 clamp to 200,
// matching Config.Validate's library-wide rules for MaxConcurrency.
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
		// means "use the default", never a hardcoded 4.
		workers = DefaultMaxConcurrency
	} else if workers > maxConcurrencyCeiling {
		// Same ceiling rule as Config.Validate. This constructor takes cfg raw (no
		// Validate), so without the clamp a caller-supplied MaxConcurrency of, say,
		// 1_000_000 on a large array would spawn that many goroutines.
		workers = maxConcurrencyCeiling
	}
	if workers > len(data) {
		workers = len(data)
		if workers == 0 {
			workers = 1
		}
	}
	return &ParallelIterator{
		data:    data,
		workers: workers,
		done:    make(chan struct{}),
	}
}

// ForEach processes each element in parallel using the provided function.
// The function receives the index and value of each element. Returns the first error encountered, or nil if all operations succeed.
func (it *ParallelIterator) ForEach(fn func(int, any) error) error {
	return it.ForEachWithContext(context.Background(), fn)
}

// indexRange is one dispatch unit of forEachParallel: a half-open run of item indexes
// processed by a single worker (per-item checks and callbacks stay per-item inside the run).
type indexRange struct {
	start, end int
}

// chunkSpread keeps ~4 dispatch chunks per worker in flight so chunked handoff still spreads
// work across the pool; below 4×workers items the chunk size collapses to 1 (per-item dispatch).
const chunkSpread = 4

// forEachParallel is the shared dispatch/worker skeleton behind ForEachWithContext (items = it.data, T = any) and ForEachBatchWithContext (items = batches, T = []any).
// panicLabel keeps each caller's panic message unchanged.
//
// Semantics:
//   - workers stop early once any error is recorded (hasError gate)
//   - a ctx cancellation that DROPS work returns ctx.Err() (the feed exited via ctx with unfed items,
//     or workers skipped fed items on their ctx check);
//     a cancellation observed after every item was processed returns nil; iterator Close returns nil
//   - a callback panic is converted to an error instead of crashing
//
// DISPATCH: workers drain an index channel from a fixed worker pool, so throughput is bounded by callback cost,
// not dispatch latency. Worker count stays exactly the configured maximum (the semaphore's capacity),
// and every semantic above is preserved item-for-item.
func forEachParallel[T any](ctx context.Context, it *ParallelIterator, items []T, fn func(idx int, val T) error, panicLabel string) (retErr error) {
	// NIL SAFETY (house convention, see Processor): a nil iterator has no elements.
	if it == nil {
		return nil
	}
	// A nil ctx panics at every ctx.Done() evaluation below (worker select, feed select,
	// post-join selection). Normalize once at entry so a public ForEachWithContext(nil, …) call
	// degrades to untracked ForEach behavior instead of crashing the caller and stranding
	// the worker pool.
	if ctx == nil {
		ctx = context.Background()
	}

	errCh := make(chan error, 1)
	var hasError atomic.Int32
	// skippedByCtx counts fed items a worker skipped on its ctx.Done check. Together with the
	// feed's cancelled flag it discriminates "cancellation dropped work" (report ctx.Err) from
	// "the cancellation fired after every item was processed" (report nil) — the former
	// unconditional post-join ctx.Err() replaced a fully-successful run with context.Canceled,
	// the same defect the JSONL parallel engine had.
	var skippedByCtx atomic.Int64

	workers := it.workers
	workers = min(workers, len(items))
	if workers <= 0 {
		return nil
	}

	var wg sync.WaitGroup
	// DISPATCH GRANULARITY (profiled): the feed hands off RUNS of indexes, not single indexes.
	// The channel still drains a fixed worker pool and every per-item check inside the worker
	// stays per-item, so the semantics bullets above are preserved item-for-item; only the
	// channel round-trips collapse. chunkSize targets ~chunkSpread chunks per worker; small
	// inputs collapse to 1-item chunks, so tiny-slice parallelism is unchanged. The buffer still
	// holds every chunk, so — as with the former per-index full buffering — the feed never
	// blocks on a stalled worker and completes immediately on the happy path.
	chunkSize := (len(items) + workers*chunkSpread - 1) / (workers * chunkSpread)
	numChunks := (len(items) + chunkSize - 1) / chunkSize
	jobs := make(chan indexRange, numChunks)

	for range workers {
		wg.Go(func() {
			for chunk := range jobs {
				for idx := chunk.start; idx < chunk.end; idx++ {
					// Per-item checks: the ctx/Close select plus the hasError gate.
					select {
					case <-ctx.Done():
						// The fed item is skipped unprocessed — count it for the post-join
						// "did the cancellation drop work" decision (see skippedByCtx).
						skippedByCtx.Add(1)
						continue
					case <-it.done:
						continue
					default:
					}
					if hasError.Load() == 1 {
						continue
					}

					// SAFETY: a panic inside the user callback fn must
					// not tear down the process; convert it to an error reported
					// to the caller. Recovered INSIDE the loop so the worker
					// survives and keeps draining.
					err := func() (err error) {
						defer func() {
							if r := recover(); r != nil {
								if hasError.CompareAndSwap(0, 1) {
									select {
									case errCh <- callbackPanic(panicLabel, r):
									default:
									}
								}
							}
						}()
						return fn(idx, items[idx])
					}()
					if err != nil {
						if hasError.CompareAndSwap(0, 1) {
							select {
							case errCh <- err:
							default:
							}
						}
					}
				}
			}
		})
	}

	// cancelled records that THIS call's feed exited via ctx.Done (top-of-loop or send-select) —
	// one input to the post-join "did the cancellation drop work" decision below. Feed-loop-local
	// (written and read on this goroutine; the join defer runs here too).
	cancelled := false

	// Parity with StreamJSONLParallelWithContext (processor_streamjsonl.go): close(jobs)
	// and wg.Wait() run on EVERY exit path — including a panic in the feed loop below. The join
	// must also precede the error selection (workers publish errCh entries before wg.Done),
	// so that selection lives in this defer.
	defer func() {
		close(jobs)
		wg.Wait()
		if retErr != nil {
			return
		}
		// Drain the recorded error once (a callback transform error or a recovered callback
		// panic). The branches below can win the priority contest over it
		// (ctx > Close > recorded — pinned by TestParallelIteratorContextContract and
		// TestParallelIteratorClose/MidFlightClose, and Map's incomplete-result detection
		// relies on Close-as-success), but it must never be SILENTLY dropped: a ForEach that
		// reports nil while a callback panicked hides a real failure. When a higher-priority
		// branch wins, the recorded error is logged (redacted — panic values can embed
		// document fragments) so operators still see it.
		var recordedErr error
		select {
		case recordedErr = <-errCh:
		default:
		}
		if cancelled || skippedByCtx.Load() > 0 {
			select {
			case <-ctx.Done():
				if recordedErr != nil {
					slog.Error("parallel iterator callback error superseded by context cancellation", slog.String("error", sanitizeError(recordedErr)))
				}
				retErr = ctx.Err()
				return
			default:
			}
		}
		select {
		case <-it.done:
			if recordedErr != nil {
				slog.Error("parallel iterator callback error superseded by Close", slog.String("error", sanitizeError(recordedErr)))
			}
			return // Close wins over a recorded error: retErr stays nil
		default:
		}
		retErr = recordedErr
	}()

	// Parity with the JSONL engines: the feed loop runs on this goroutine and an unexpected panic
	// must not crash the caller — nor leak the workers (the join defer above still runs
	// during unwind). Registered AFTER the join defer, so on unwind this recover runs FIRST
	// and sets retErr; the join defer then skips its own selection.
	defer func() {
		if r := recover(); r != nil {
			retErr = callbackPanic(panicLabel+" feed", r)
		}
	}()

	// Feed indices until completion, cancellation, close, or first error.
	// The buffered channel means this loop can finish long before the workers
	// drain it — mid-run cancellation is therefore adjudicated AFTER the join,
	// in the join defer above.
feed:
	for start := 0; start < len(items); start += chunkSize {
		select {
		case <-ctx.Done():
			cancelled = true
			break feed
		case <-it.done:
			break feed
		default:
		}
		if hasError.Load() == 1 {
			break feed
		}
		end := min(start+chunkSize, len(items))
		select {
		case jobs <- indexRange{start: start, end: end}:
		case <-ctx.Done():
			cancelled = true
			break feed
		case <-it.done:
			break feed
		}
	}
	return
}

// ForEachWithContext processes each element in parallel with context support for cancellation.
// The function receives the index and value of each element. Returns the first error encountered,
// or ctx.Err() when the cancellation dropped work (cancelled before completion — unfed or worker-skipped items);
// a cancellation observed after every element was processed returns nil.
func (it *ParallelIterator) ForEachWithContext(ctx context.Context, fn func(int, any) error) error {
	// NIL SAFETY: the argument expression below derefs it.data, ahead of
	// forEachParallel's own guard — check here first.
	if it == nil {
		return nil
	}
	return forEachParallel(ctx, it, it.data, fn, "parallel iterator worker")
}

// ForEachBatch processes elements in batches in parallel. Each batch is processed by a single goroutine.
//
// Errors:
// - the first error returned by fn across all batches
// - nil if all batches succeed, or if the iterator has been closed
func (it *ParallelIterator) ForEachBatch(batchSize int, fn func(int, []any) error) error {
	return it.ForEachBatchWithContext(context.Background(), batchSize, fn)
}

// ForEachBatchWithContext processes elements in batches with context support for cancellation.
// Each batch is processed by a single goroutine.
//
// MEMORY: batch headers are materialized up front (one slice header per batch),
// and the job channel is sized to the element count — together about 72 bytes of transient allocation per element at batchSize=1.
// Prefer a realistic batchSize (or the lazy serial BatchIterator) for very large arrays.
//
// Errors:
// - the first error returned by fn across all batches
// - ctx.Err() if the context is cancelled before completion
// - nil if all batches succeed, or if the iterator has been closed
func (it *ParallelIterator) ForEachBatchWithContext(ctx context.Context, batchSize int, fn func(int, []any) error) error {
	// NIL SAFETY: the batch building below derefs it.data, ahead of
	// forEachParallel's own guard — check here first.
	if it == nil {
		return nil
	}
	if batchSize <= 0 {
		batchSize = 100
	}

	// Create batches
	batches := make([][]any, 0)
	for i := 0; i < len(it.data); i += batchSize {
		end := min(i+batchSize, len(it.data))
		batches = append(batches, it.data[i:end])
	}

	return forEachParallel(ctx, it, batches, fn, "parallel iterator batch worker")
}

// Map applies a transformation function to each element in parallel. Returns a new slice with the transformed values.
//
// Errors:
//   - the first error returned by transform (returned with a nil slice)
//   - an error when the iterator is closed before every element is transformed:
//     ForEach reports Close as success (Close wins over recorded errors),
//     so Map counts completed transformations itself and refuses to return a partially-filled slice as success
//   - nil if all elements transform successfully
func (it *ParallelIterator) Map(transform func(int, any) (any, error)) ([]any, error) {
	// NIL SAFETY: a nil iterator transforms nothing — (nil, nil) mirrors the empty-input result.
	if it == nil {
		return nil, nil
	}
	result := make([]any, len(it.data))
	var transformed atomic.Int64

	err := it.ForEach(func(idx int, val any) error {
		v, err := transform(idx, val)
		if err != nil {
			return err
		}

		// Each worker writes a distinct index; concurrent writes to distinct slice elements do
		// not race (separate memory locations). ForEach joins all workers via wg.Wait
		// before returning, so every write is visible to the caller — no mutex required.
		result[idx] = v
		transformed.Add(1)

		return nil
	})

	if err != nil {
		return nil, err
	}
	if n := transformed.Load(); n != int64(len(it.data)) {
		return nil, fmt.Errorf(
			"parallel iterator Map incomplete: iterator closed before completion (%d/%d elements transformed)",
			n, len(it.data))
	}

	return result, nil
}

// Filter filters elements in parallel using a predicate function. Returns a new slice with elements that pass the predicate,
// preserving the input order (results land in preallocated slots keyed by index, like Map — appending under a mutex would return completion order instead).
//
// Filter has no error return: if the iterator is closed concurrently, the result covers only the elements evaluated before the close,
// and a warning is logged; use ForEachWithContext when completeness must be observable as an error.
func (it *ParallelIterator) Filter(predicate func(int, any) bool) []any {
	// NIL SAFETY: a nil iterator keeps nothing — mirrors the empty-input result.
	if it == nil {
		return nil
	}
	slots := make([]any, len(it.data))
	kept := make([]bool, len(it.data))
	var evaluated atomic.Int64

	if err := it.ForEach(func(idx int, val any) error {
		if predicate(idx, val) {
			slots[idx] = val
			kept[idx] = true
		}
		evaluated.Add(1)
		return nil
	}); err != nil {
		// ForEach returns a non-nil error only when a worker recovered a panic (see the recover
		// in ForEachWithContext). Filter has no error return, so log rather than silently swallow
		// — keeps the panic visible without crashing the program.
		slog.Error("parallel filter recovered a panic", slog.Any("error", err))
	} else if n := evaluated.Load(); n != int64(len(it.data)) {
		// ForEach reports Close as success (Close wins over recorded
		// errors); the count is the only way Filter can see the abort.
		slog.Warn("parallel filter incomplete: iterator closed before completion",
			slog.Int64("evaluated", n), slog.Int64("total", int64(len(it.data))))
	}

	result := make([]any, 0, len(slots))
	for i, k := range kept {
		if k {
			result = append(result, slots[i])
		}
	}
	return result
}

// Close releases resources associated with the ParallelIterator. Signals any running goroutines to stop;
// it does NOT join them — an in-flight ForEach call joins its own workers via wg.Wait before returning,
// and a callback already running simply finishes. Safe to call from multiple goroutines — uses CAS to prevent double-close panic.
func (it *ParallelIterator) Close() {
	if it == nil {
		return
	}
	if it.closed.CompareAndSwap(false, true) {
		close(it.done)
	}
}
