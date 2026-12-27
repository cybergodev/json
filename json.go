// The package documentation lives in doc.go. This header is a plain comment (not a doc comment) so godoc does not concatenate two package comments.

package json

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"

	"github.com/cybergodev/json/internal"
)

var (
	defaultProcessor   atomic.Pointer[Processor]
	defaultProcessorMu sync.Mutex
	fallbackProcessor  atomic.Pointer[Processor] // SAFETY: fallback for error recovery
)

// init initializes the fallback processor at package load time.
// SAFETY: Ensures a fallback processor is always available for error recovery.
func init() {
	// Align internal error sentinels with root package so that errors.Is(err,
	// json.ErrPathNotFound) works across package boundaries.
	internal.SetErrorSentinels(ErrPathNotFound, ErrTypeMismatch, ErrInvalidPath)

	fallbackProcessor.Store(newFallbackProcessor())
}

// newFallbackProcessor builds the minimal fallback processor — the panic-safety net used when default processor creation fails.
// Derived from DefaultConfig() with only the heavy features disabled (cache/metrics/health): the former hand-copied literal silently missed FloatPrecision,
// so future default fields are inherited instead of hand-synced. Returns nil (with a stderr warning) on construction failure —
// callers must handle nil gracefully.
func newFallbackProcessor() *Processor {
	fallbackCfg := DefaultConfig()
	fallbackCfg.EnableCache = false
	fallbackCfg.CacheResults = false
	fallbackCfg.EnableMetrics = false
	p, err := New(fallbackCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "json: warning: failed to create fallback processor: %v\n", err)
		return nil
	}
	return p
}

// getDefaultProcessor returns the default processor in a panic-safe manner.
// SAFETY: Never panics - returns fallback processor on error.
// IMPORTANT: Callers MUST check for nil return value and handle appropriately.
func getDefaultProcessor() *Processor {
	// Fast path: check if processor exists and is not closed
	if p := defaultProcessor.Load(); p != nil && !p.IsClosed() {
		return p
	}

	// Slow path: need to create or replace processor
	defaultProcessorMu.Lock()
	defer defaultProcessorMu.Unlock()

	// Double-check after acquiring lock
	if p := defaultProcessor.Load(); p != nil && !p.IsClosed() {
		return p
	}

	// Create new processor
	p, err := New()
	if err != nil {
		// SAFETY: Return fallback processor instead of panicking
		// This ensures the library never terminates the calling program
		if fb := fallbackProcessor.Load(); fb != nil && !fb.IsClosed() {
			return fb
		}
		// Callers must handle nil processor gracefully
		return nil
	}
	defaultProcessor.Store(p)
	return p
}

// SetGlobalProcessor sets a custom global processor for package-level operations.
// The processor is used by all package-level functions (Get, Set, Delete, Marshal, etc.). Passing nil is a no-op.
// The swap happens first. The previous processor is closed afterwards (outside the lock, best-effort): a goroutine that fetched the old processor,
// just before the swap, can observe one transient ErrProcessorClosed on its next call. Thread-safe.
//
// Example:
//
//	cfg := json.DefaultConfig()
//	cfg.EnableCache = true
//	processor, _ := json.New(cfg)
//	json.SetGlobalProcessor(processor)
//
//	// Now all package-level operations use the custom processor
//	data, err := json.Get(`{"name":"Alice"}`, "name")
func SetGlobalProcessor(processor *Processor) {
	if processor == nil {
		return
	}

	defaultProcessorMu.Lock()
	old := defaultProcessor.Swap(processor)
	defaultProcessorMu.Unlock()

	// Same-pointer reinstall: Swap put the very processor that was already global back in —
	// closing it would shut down the processor this call just (re)installed, leaving global
	// operations on a closed processor. Treat it as a no-op.
	if old == processor || old == nil {
		return
	}

	// Close the previous processor OUTSIDE the lock. Close() can block up to ~5s
	// (waitForActiveOps) and would otherwise stall any concurrent getDefaultProcessor slow-path
	// call that needs the mutex.
	_ = old.Close() // best-effort: the old processor is discarded either way
}

// ShutdownGlobalProcessor closes and removes the global processor. After it returns,
// package-level operations create a new default processor on first use. Call this for clean shutdown in long-running services.
// Thread-safe.
//
// Example:
//
//	// At application shutdown
//	json.ShutdownGlobalProcessor()
func ShutdownGlobalProcessor() {
	defaultProcessorMu.Lock()
	old := defaultProcessor.Swap(nil)
	fb := fallbackProcessor.Swap(nil)
	defaultProcessorMu.Unlock()

	// Close detached processors OUTSIDE the lock. defaultProcessorMu only guards
	// the defaultProcessor/fallbackProcessor pointers; the Close() calls (and the global-cache
	// clears below) operate on data with their own synchronization. Closing under the lock would
	// stall concurrent getDefaultProcessor calls for up to ~5s per Close().
	if old != nil {
		_ = old.Close() // best-effort: the detached processor is discarded
	}

	// Close fallback processor created in init() to release its cache goroutines.
	if fb != nil {
		_ = fb.Close() // best-effort cleanup
	}

	// Close all cached processors and clear the config processor cache.
	// Without this, processors in the config cache retain their caches, goroutines,
	// and other resources until process exit.
	//
	// Swept processors are RETIRED, not closed inline (retirement window): a processor
	// with live cache handouts stays operational until the last holder releases, then the
	// release path (or the evictionLeaseFallbackDelay backstop) closes it via
	// asyncCloseProcessor — which carries the same soft asyncCloseSem budget and panic
	// recovery the previous inline goroutine spawn provided. Holders that already
	// registered their operation are additionally drain-protected by Close's activeOps
	// wait. With no holders (the common shutdown case) retirement closes immediately,
	// preserving the prompt-release contract.
	//
	// Bounded re-sweep. getProcessorWithConfig stores through the sync.Map
	// without configProcessorCacheMu, so a processor stored while the Range below is mid-flight
	// survived the sweep and kept its cache goroutines alive past "shutdown". One extra pass
	// collects those stragglers; callers that keep racing Shutdown with new configs indefinitely
	// remain outside the best-effort contract.
	for range 2 {
		swept := 0
		configProcessorCache.Range(func(key, value any) bool {
			configProcessorCache.Delete(key)
			swept++
			if p, ok := value.(*Processor); ok {
				retireOrCloseCacheProcessor(p)
			}
			return true
		})
		if swept == 0 {
			break
		}
	}

	// Rebuild the fallback processor: shutdown closed the init-time one, and without a rebuild
	// the "getDefaultProcessor returns a fallback instead of panicking" safety contract would
	// degrade after the FIRST shutdown — a later New failure would leave every package-level
	// call on errInternalError with no net. Store is unconditional (a discarded duplicate from
	// a concurrent shutdown is inert: no cache goroutines, GC-collected).
	fallbackProcessor.Store(newFallbackProcessor())
}

// Package-level API functions are organized in the following files:
//
// - api.go : Most exported functions (Get*, Set*, Delete, Marshal, etc.)
// - encoding.go : Encoding/decoding implementation details
// - file.go : File I/O operations
// - helpers.go : Type conversion utilities PLUS the Compare/Merge family
//   (CompareJSON/MergeJSON/MergeMany package-level wrappers and their Processor mirrors —
//   declared here so they are findable; a future cleanup may move them to api.go)
// - processor.go : Core Processor implementation
//
// All functions remain in package json and maintain 100% API compatibility.

// ============================================================================
// JSONL (JSON LINES) SUPPORT
// Efficient processing for line-delimited JSON format Commonly used for: logs, data pipelines, streaming data
// ============================================================================

// shouldSkipJSONLLineFromConfig checks if a line should be skipped based on Config.
// Uses the unified Config struct with JSONL* fields. Whitespace-only lines are NOT handled here —
// skipJSONLLine (the production caller) always skips them before this runs,
// because a blank line can never decode as a JSONL record. Only the comment knob below is live.
func shouldSkipJSONLLineFromConfig(line []byte, cfg *Config) bool {
	// Skip comments if configured
	if cfg.JSONLSkipComments && len(line) > 0 {
		if line[0] == '#' || (len(line) > 1 && line[0] == '/' && line[1] == '/') {
			return true
		}
	}

	return false
}

// StreamLinesInto processes JSONL data into a slice of typed values.
// It is the package-level form of StreamLinesIntoWithProcessor: with no cfg it uses the default/global processor (so SetGlobalProcessor applies),
// with a cfg it selects a config-cached processor.
//
// Example:
//
//	// Default settings
//	results, err := json.StreamLinesInto[MyType](reader, func(lineNum int, data MyType) error {
//	 fmt.Printf("Line %d: %+v\n", lineNum, data)
//	 return nil
//	})
//
//	// With custom configuration
//	cfg := json.DefaultConfig()
//	cfg.JSONLSkipComments = true
//	results, err = json.StreamLinesInto[MyType](reader, processFunc, cfg)
//
// Errors: see StreamLinesIntoWithProcessor.
func StreamLinesInto[T any](reader io.Reader, fn func(lineNum int, data T) error, cfg ...Config) (results []T, err error) {
	p, err := processorForCfg(cfg...)
	if err != nil {
		return nil, err
	}
	defer releaseProcessorLease(p) // drop the config-cache handout lease after the stream completes
	return StreamLinesIntoWithProcessor(p, reader, fn, cfg...)
}

// StreamLinesIntoWithProcessor processes JSONL data into a slice of typed values, using the given processor —
// the Processor-layer form of json.StreamLinesInto. Go methods cannot declare type parameters,
// so the receiver is an explicit first parameter. The optional trailing cfg overrides the processor's baked JSONL settings for this call;
// omitted, the baked configuration applies (resolveJSONLOptions, like the StreamJSONL family).
// fn may be nil to collect only; returning an error from fn aborts the stream.
//
// Errors:
//   - ErrProcessorClosed: the processor has been closed
//   - cfg fails Config.Validate
//   - ErrInvalidJSON / UnmarshalTypeError:
//     a line cannot be unmarshaled into T (wrapped with the line number,
//     unless JSONLContinueOnErr is set)
//   - ErrSizeLimit: cumulative lines exceed JSONLMaxMemory (falling back to MaxMemory)
//   - any error returned by fn, or while reading reader (including bufio.ErrTooLong when a line exceeds JSONLMaxLineSize)
func StreamLinesIntoWithProcessor[T any](p *Processor, reader io.Reader, fn func(lineNum int, data T) error, cfg ...Config) (results []T, err error) {
	if p == nil {
		return nil, errInternalError
	}
	if err := p.checkClosed(); err != nil {
		return nil, err
	}
	// Reject a nil reader up front: the scanner panic would otherwise surface as a misleading
	// "stream callback panicked" error instead of naming the degenerate argument.
	if reader == nil {
		return nil, &JsonsError{Op: "stream_lines_into", Message: "reader cannot be nil", Err: errOperationFailed}
	}
	// Pin the processor for the WHOLE stream. This is the JSONL family's only long-running engine
	// without stream-level governance (the per-line Unmarshals hold no in-flight slot),
	// so a concurrent config-cache eviction Close or ShutdownGlobalProcessor could tear
	// the processor down mid-stream and fail the next line with ErrProcessorClosed — the exact
	// scenario StreamJSONL's entry pin documents. The slot is held for the stream's duration:
	// a callback performing nested governed ops on a MaxConcurrency=1 processor now sees the soft
	// concurrency rejection, matching the rest of the family.
	// counted flips once the op is registered (below); the recover pairs its error count
	// with the operation count — the same accounting parity runJSONLOp keeps
	// (GetStats() must not show an operation without its matching error).
	counted := false
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()
	// Count the stream as ONE operation so this family is visible in GetStats()
	// for capacity planning and health checks, like every other direct-stream JSONL engine
	// (this entry predates runJSONLOp's shared preamble and previously contributed no stats).
	p.incrementOperationCount()
	counted = true
	// SAFETY: a panicking user callback must not crash the program.
	defer func() {
		if r := recover(); r != nil {
			if counted {
				p.incrementErrorCount()
			}
			// Every other error path of this method returns
			// (nil, err), so the panic branch nils the partially
			// accumulated results to match the documented contract
			// (Processor.ParseJSONL cites "StreamLinesInto
			// already returned nil here").
			results = nil
			err = callbackPanic("stream callback", r)
		}
	}()
	// Resolve the effective Config like every other JSONL engine (resolveJSONLOptions) — no cfg
	// keeps the processor's baked JSONL settings; a supplied cfg is validated and applies
	// to this call only. opts is held for the whole stream, so it is not drawn
	// from configPool (see resolveJSONLOptions).
	opts, err := p.resolveJSONLOptions(cfg...)
	if err != nil {
		// The operation was counted above, so the failure must be counted too — otherwise
		// GetStats() shows an operation with no matching error (same accounting as runJSONLOp's
		// resolve failure path).
		p.incrementErrorCount()
		return nil, err
	}

	// The run body is a closure so the stream's ONE counted operation gets its matching
	// error on any failure path (runJSONLOp's accounting parity), with context cancellation
	// exempt as a lifecycle rejection, not an operation error.
	runErr := func() error {
		// Shared JSONL scanner limits — same fallbacks and off-by-one-free token
		// cap as the StreamJSONL family.
		bufSize, maxToken := jsonlScanLimits(opts)

		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, bufSize), maxToken)

		// Shared pre-decode pipeline helpers: memory cap and depth gate resolve exactly
		// like the StreamJSONL family. A pathologically nested line fails with the family's depth
		// error rather than a stdlib decode error; JSONLContinueOnErr downgrades it
		// like the other engines.
		memLimit := jsonlMemLimit(opts)
		maxDepth := jsonlMaxDepth(opts)
		lineScan := newJSONLLineValidator(opts)

		lineNum := 0
		var totalBytes int64

		for scanner.Scan() {
			lineNum++
			line := scanner.Bytes()

			// Shared pipeline: skip filter → memory charge → depth gate.
			status, perr := prepareJSONLLine(line, lineNum, &totalBytes, memLimit, maxDepth, "stream_lines_into", lineScan, opts)
			if perr != nil {
				return perr
			}
			if status == jsonlLineSkip {
				continue
			}

			var data T
			// Both per-line decodes are UNGOVERNED, exactly like the StreamJSONL family reference
			// (which never routes lines through p.Unmarshal's governed funnel — its nested
			// beginGovernedOp would need a SECOND MaxConcurrency slot under the one this stream
			// already holds, so a MaxConcurrency=1 processor rejected every PreserveNumbers line,
			// and its checkClosed would reject every line once a concurrent Close (config-cache
			// eviction, ShutdownGlobalProcessor, forced teardown) flipped the state mid-stream).
			// The gates above (line size, memory cap, depth) already bound each line. BEHAVIOR
			// DISCLOSURE: both paths skip the per-line full document validation
			// (dangerous-pattern/UTF-8 scan) the funnel performs — stream lines are stream elements,
			// not documents, and no other JSONL engine pattern-scans them. The per-line size bound
			// is JSONLMaxLineSize (the scanner token cap), NOT MaxJSONSize (visible only
			// when MaxJSONSize < JSONLMaxLineSize). Syntax failures still surface as wrapped stdlib
			// errors; number-preserving typed decode goes through the same ungoverned chain Parse's
			// preserve branch uses (decodePreservingTyped).
			var err error
			if opts.PreserveNumbers {
				err = decodePreservingTypedBytes(line, &data, opts.DisallowUnknown)
			} else if !opts.DisallowUnknown && tryFastLineDecode(line, &data) {
				// PERFORMANCE: the reflection-free fast-line decode for the root shapes it
				// serves with exact stdlib parity — *any, and *map[string]any/*[]any whose
				// nil targets stdlib would "first establish" (a fresh T has both nil). Any
				// other T (structs, named maps, non-nil targets) and every bail falls to
				// the stdlib decode below with the historical verdict and error text —
				// one-directional parity, the same contract Parse/Unmarshal run under.
				// DisallowUnknown keeps the stdlib route (the fast decode cannot enforce it).
			} else {
				err = json.Unmarshal(line, &data)
			}
			if err != nil {
				if opts.JSONLContinueOnErr {
					continue
				}
				return fmt.Errorf("line %d: %w", lineNum, err)
			}

			if fn != nil {
				if err := fn(lineNum, data); err != nil {
					return err
				}
			}

			results = append(results, data)
		}

		if err := scanner.Err(); err != nil {
			return wrapJSONLScannerError("stream_lines_into", err)
		}

		return nil
	}()
	if runErr != nil && !isContextCancellation(runErr) {
		// Same accounting parity as runJSONLOp's run failure: the stream was counted as ONE
		// operation, so a mid-run failure (size limit, callback error, scan error) must count
		// its matching error or GetStats() shows the operation again. Context cancellation is
		// the exemption (a lifecycle rejection, not an operation error — runJSONLOp's policy).
		p.incrementErrorCount()
	}
	return results, runErr
}

// ============================================================================
// JSONL WRITER - For writing JSONL format
// ============================================================================

// JSONLStats holds statistics for JSONL (JSON Lines) processing. Used by JSONLWriter to track lines and bytes written.
type JSONLStats struct {
	// LinesProcessed is the number of JSONL values written so far.
	LinesProcessed int64

	// BytesWritten is the total bytes written so far.
	BytesWritten int64
}

// JSONLWriter writes JSON Lines (NDJSON) format to an io.Writer. Each value is written as a single line of JSON,
// suitable for log files, data pipelines, and streaming applications.
//
// NOTE: JSONLWriter is NOT safe for concurrent use — its error/counter state is unguarded.
// Use one writer per goroutine or serialize Write calls.
//
// Example:
//
//	file, _ := os.Create("output.jsonl")
//	writer := json.NewJSONLWriter(file)
//	defer file.Close()
//
//	writer.Write(map[string]any{"name": "Alice", "id": 1})
//	writer.Write(map[string]any{"name": "Bob", "id": 2})
type JSONLWriter struct {
	writer     io.Writer
	escapeHTML bool
	lineNum    int
	err        error
	bytesOut   int64
	// nilWriter records a nil io.Writer at construction so Write fails with the contract error instead of panicking in writer.Write.
	nilWriter bool
}

// NewJSONLWriter creates a new JSONL writer that writes to the provided io.Writer. HTML escaping is controlled by Config.EscapeHTML (default: true, matching DefaultConfig).
//
// PERFORMANCE: Write emits each line as ONE Write call on the underlying writer; when targeting a bare *os.File,
// wrap it in a bufio.Writer (and flush before closing) to batch the syscalls further.
//
// Example:
//
//	var buf bytes.Buffer
//	writer = json.NewJSONLWriter(&buf)
//	writer.Write(map[string]any{"event": "login", "user": "alice"})
//
// With custom config:
//
//	cfg := json.DefaultConfig()
//	cfg.EscapeHTML = true
//	writer := json.NewJSONLWriter(&buf, cfg)
//
// NOTE: Write honors ONLY Config.EscapeHTML from the supplied cfg — not Pretty/Indent/CustomEscapes/FloatPrecision/MaxJSONSize.
// For full config-driven encoding per line, build lines with Encode and WriteRaw.
func NewJSONLWriter(writer io.Writer, cfg ...Config) *JSONLWriter {
	config := getConfigOrDefault(cfg...)
	return &JSONLWriter{
		writer:     writer,
		escapeHTML: config.EscapeHTML,
		// A nil writer must fail at Write-time with the JSONLWriter contract error (not panic
		// inside writer.Write) — the methods all guard a nil receiver, this closes
		// the nil-writer twin.
		nilWriter: writer == nil,
	}
}

// jsonNewline is the single shared newline byte slice used to terminate every JSONL line.
// io.Writer.Write is documented to not modify its input, so a single read-only slice is shared across all Write calls —
// avoiding a heap allocation of []byte{'\n'} per written line.
var jsonNewline = []byte{'\n'}

// Write writes a single JSON value as a line to the underlying writer. Each value is followed by a newline character.
// Returns any error encountered during writing.
//
// Example:
//
//	writer.Write(map[string]any{"name": "Alice"}) // Writes: {"name":"Alice"}\n
//	writer.Write([]int{1, 2, 3})     // Writes: [1,2,3]\n
//
// Errors:
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: data cannot be encoded
// - any error returned by writing to the underlying writer
//
// Once an error occurs it is cached on the writer and returned by subsequent calls.
func (w *JSONLWriter) Write(data any) (err error) {
	if w == nil {
		return &JsonsError{Op: "jsonl_write", Message: "nil JSONLWriter"}
	}
	if w.err != nil {
		return w.err
	}
	// SAFETY: see Get — an unexpected panic in the encoder internals becomes
	// the writer's sticky error (WriteAll routes through here), never a crash.
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("JSONLWriter.Write", r)
			w.err = err
		}
	}()
	if w.nilWriter {
		w.err = &JsonsError{Op: "jsonl_write", Message: "nil underlying writer"}
		return w.err
	}

	// Encode into the pooled encoder's own buffer and write that slice directly. Both pool
	// returns are DEFERRED (not inline): a panicking user writer must not strand the encoder
	// or the escaped buffer out of their pools (the panic lands in the recover net above,
	// which cannot run inline releases). The wire slice stays encoder-owned until Write
	// returns — the defers fire only after this call is finished with every buffer,
	// honoring the same pool contract the previous inline release order provided.
	e := internal.GetEncoder()
	defer internal.PutEncoder(e)
	// Fused HTML escape — see fastEncodeSimpleToBytes: with escapeHTML on, the encoder emits HTML
	// bytes in their six-character hex escape form in the same pass, and only
	// a RawMessage-carrying session (HTMLFixupNeeded) still needs the post-pass.
	if w.escapeHTML {
		e.SetHTMLEscape(true)
	}
	if err := e.EncodeValue(data); err != nil {
		// Map the fast encoder's NaN/±Inf marker to the documented library type —
		// see unsupportedValueErrorFrom (errors.As parity across encode routes).
		err = unsupportedValueErrorFrom(err)
		w.err = err
		return err
	}
	// Bytes returns the live buffer slice (zero-copy); it stays valid until the deferred
	// PutEncoder runs, and Write completes before that.
	wire := e.Bytes()
	if w.escapeHTML && e.HTMLFixupNeeded() {
		escaped := internal.HTMLEscapeBytes(wire)
		defer internal.PutHTMLEscapeBytes(escaped) // registered only when created
		wire = escaped
	}
	wire = append(wire, '\n')

	// Write encoded JSON + newline as ONE Write call: the two
	// writes doubled the syscalls on unbuffered writers (e.g. a bare os.File).
	n, err := w.writer.Write(wire)
	if err != nil {
		// A Writer may deliver n>0 bytes before failing (a short write mid-line, e.g.
		// ENOSPC). Those bytes DID reach the sink — count them so a caller reconciling
		// writer-side byte totals against Stats().BytesWritten after a failure can
		// reconcile exactly; the sticky error (w.err) already retires this writer.
		w.bytesOut += int64(n)
		w.err = err
		return err
	}
	w.bytesOut += int64(n)

	w.lineNum++
	return nil
}

// WriteAll writes multiple JSON values as separate lines. Stops and returns the first error encountered.
//
// Example:
//
//	writer.WriteAll([]any{
//	 map[string]any{"id": 1},
//	 map[string]any{"id": 2},
//	})
//
// Errors: the first error returned by Write (see Write for conditions).
func (w *JSONLWriter) WriteAll(data []any) error {
	if w == nil {
		return &JsonsError{Op: "jsonl_write_all", Message: "nil JSONLWriter"}
	}
	for _, d := range data {
		if err := w.Write(d); err != nil {
			return err
		}
	}
	return nil
}

// WriteRaw writes a raw JSON line that is already encoded. A newline is appended if the line does not already end with one.
// Use this for pre-encoded JSON to avoid re-encoding overhead.
//
// Example:
//
//	writer.WriteRaw([]byte(`{"pre":"encoded"}`))
//
// Errors: any error returned by writing to the underlying writer.
// Once an error occurs it is cached on the writer and returned by subsequent calls.
func (w *JSONLWriter) WriteRaw(line []byte) (err error) {
	if w == nil {
		return &JsonsError{Op: "jsonl_write_raw", Message: "nil JSONLWriter"}
	}
	if w.err != nil {
		return w.err
	}
	if w.nilWriter {
		w.err = &JsonsError{Op: "jsonl_write_raw", Message: "nil underlying writer"}
		return w.err
	}
	// SAFETY: same contract as Write — a panicking custom io.Writer becomes a sticky error, never
	// a crash through the caller's stack.
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("JSONLWriter.WriteRaw", r)
			w.err = err
		}
	}()

	// NOTE: deliberately NOT combined with the trailing newline into a single Write — WriteRaw's
	// contract is zero-copy passthrough of pre-encoded lines, and combining would force a full
	// copy of every line.
	n, err := w.writer.Write(line)
	// Byte-accounting convention (same as Write): bytes that REACHED the writer count even
	// on failure, so a caller reconciling writer-side totals against Stats().BytesWritten
	// after a failure reconciles exactly (this branch previously dropped n).
	w.bytesOut += int64(n)
	if err != nil {
		w.err = err
		return err
	}

	// Add newline if not present
	if len(line) == 0 || line[len(line)-1] != '\n' {
		if _, err := w.writer.Write(jsonNewline); err != nil {
			// Accounting convention: the LINE bytes already reached the writer, but the sticky
			// error retires this writer — the line stays excluded from Stats().LinesProcessed
			// (and bytesOut excludes the newline).
			w.err = err
			return err
		}
		w.bytesOut++
	}

	w.lineNum++
	return nil
}

// Err returns any error encountered during previous write operations. Returns nil if no errors have occurred.
func (w *JSONLWriter) Err() error {
	if w == nil {
		return nil
	}
	return w.err
}

// Stats returns writing statistics including lines processed and bytes written.
func (w *JSONLWriter) Stats() JSONLStats {
	if w == nil {
		return JSONLStats{}
	}
	return JSONLStats{
		LinesProcessed: int64(w.lineNum),
		BytesWritten:   w.bytesOut,
	}
}

// ============================================================================
// UTILITY FUNCTIONS
// ============================================================================

// ParseJSONL parses JSONL data from a byte slice.
// Uses Config.JSONLSkipComments and Config.JSONLContinueOnErr for processing options.
//
// Example:
//
//	// Basic usage
//	data, err := json.ParseJSONL(jsonlBytes)
//
//	// With custom config
//	cfg := json.DefaultConfig()
//	cfg.JSONLSkipComments = true
//	cfg.JSONLContinueOnErr = true
//	data, err = json.ParseJSONL(jsonlBytes, cfg)
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: a line is not valid JSON
// - any error returned while reading data (including bufio.ErrTooLong when a line exceeds the configured limit)
func ParseJSONL(data []byte, cfg ...Config) ([]any, error) {
	p, err := processorForCfg(cfg...)
	if err != nil {
		return nil, err
	}
	defer releaseProcessorLease(p) // drop the config-cache handout lease after the parse completes
	return p.ParseJSONL(data, cfg...)
}

// ParseJSONL parses JSONL data from a byte slice using this processor.
// Uses Config.JSONLSkipComments and Config.JSONLContinueOnErr for processing options —
// from the optional trailing cfg when supplied, otherwise from the processor's baked configuration.
// This is the Processor mirror of the package-level json.ParseJSONL.
//
// Errors:
// - ErrProcessorClosed: the processor has been closed
// - ErrInvalidJSON: a line is not valid JSON
// - any scanner error (including bufio.ErrTooLong when a line exceeds the configured limit)
func (p *Processor) ParseJSONL(data []byte, cfg ...Config) (results []any, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			results = nil
			err = recoverInternalPanic("ParseJSONL", r)
		}
	}()

	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	err = p.StreamJSONL(bytes.NewReader(data), func(_ int, item *IterableValue) error {
		results = append(results, item.GetData())
		return nil
	}, cfg...)
	if err != nil {
		// No partial results on failure — callers that use results before checking err would
		// otherwise process half a stream as if it were complete (StreamLinesInto already
		// returns nil here).
		return nil, err
	}

	return results, nil
}

// ToJSONL converts a slice of values to JSONL format. Uses Config.EscapeHTML for encoding options.
//
// Example:
//
//	// Basic usage
//	jsonl, err := json.ToJSONL([]any{map[string]any{"id": 1}, map[string]any{"id": 2}})
//
//	// With custom config
//	cfg := json.DefaultConfig()
//	cfg.EscapeHTML = true
//	jsonl, err = json.ToJSONL(data, cfg)
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: an element cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
func ToJSONL(data []any, cfg ...Config) ([]byte, error) {
	// Empty input returns before any processor interaction, so no processor
	// is constructed (a cfg with CustomPathParser would otherwise allocate
	// one) for nothing.
	if len(data) == 0 {
		return []byte{}, nil
	}
	p, err := processorForCfg(cfg...)
	if err != nil {
		return nil, err
	}
	defer releaseProcessorLease(p) // drop the config-cache handout lease after the encode completes
	return p.ToJSONL(data, cfg...)
}

// ToJSONL converts a slice of values to JSONL format using this processor.
// Encoding options (Config.EscapeHTML etc.) come from the optional trailing cfg when supplied,
// otherwise from the processor's baked configuration.
// This is the Processor mirror of the package-level json.ToJSONL.
//
// Errors:
// - ErrProcessorClosed: the processor has been closed
// - UnsupportedTypeError / UnsupportedValueError / MarshalerError: an element cannot be encoded
// - ErrSizeLimit: encoded output exceeds MaxJSONSize
// - ErrDepthLimit: encoding exceeds the maximum nesting depth
func (p *Processor) ToJSONL(data []any, cfg ...Config) (out []byte, err error) {
	// SAFETY: see Get — internal panics surface as an error, not a crash.
	defer func() {
		if r := recover(); r != nil {
			out = nil
			err = recoverInternalPanic("ToJSONL", r)
		}
	}()

	// Empty input first (mirrors the package-level contract: no processor
	// state is consulted for empty data).
	if len(data) == 0 {
		return []byte{}, nil
	}
	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	opts, err := p.resolveJSONLOptions(cfg...)
	if err != nil {
		return nil, err
	}

	// Concurrency governance once for the whole batch: encodeConfiguredToBuffer
	// below preserves every other part of the encodeWithConfigToBytes funnel
	// (fast-path eligibility, depth caps, custom-opts fallback, per-item
	// MaxJSONSize) but must run inside an already-governed op.
	if err := p.beginGovernedOp(); err != nil {
		return nil, err
	}
	defer p.endGovernedOp()

	// No pre-grow: append's exponential growth is the optimal allocation strategy. The pooled
	// buffer grows on demand.
	buf := internal.GetEncoderBuffer()
	defer internal.PutEncoderBuffer(buf)

	cfgVal := *opts
	for _, item := range data {
		// PERFORMANCE: encode straight into the shared output buffer — the per-item []byte
		// that encodeWithConfigToBytes would clone out of the pooled encoder (one allocation +
		// copy per item) is skipped entirely.
		if err := p.encodeConfiguredToBuffer(item, cfgVal, buf); err != nil {
			return nil, err
		}
		buf.WriteByte('\n')
	}

	result := make([]byte, buf.Len())
	copy(result, buf.Bytes())
	return result, nil
}

// ToJSONLString converts a slice of values to JSONL format string.
// Encoding options (Config.EscapeHTML etc.) come from the optional trailing cfg when supplied,
// matching ToJSONL.
//
// Example:
//
//	// Basic usage
//	jsonlStr, err := json.ToJSONLString(data)
//
//	// With custom config
//	cfg := json.DefaultConfig()
//	cfg.EscapeHTML = true
//	jsonlStr, err = json.ToJSONLString(data, cfg)
//
// Errors: see ToJSONL.
func ToJSONLString(data []any, cfg ...Config) (string, error) {
	result, err := ToJSONL(data, cfg...)
	if err != nil {
		return "", err
	}
	// PERFORMANCE: zero-copy BytesToString (not string(result)) — result is a
	// freshly built buffer this function never writes to again, so sharing the
	// backing array is safe (the same funnel guarantee Encode relies on).
	return internal.BytesToString(result), nil
}

// ToJSONLString converts a slice of values to a JSONL format string using this processor.
// This is the Processor mirror of the package-level json.ToJSONLString.
//
// Errors: see ToJSONL.
func (p *Processor) ToJSONLString(data []any, cfg ...Config) (string, error) {
	result, err := p.ToJSONL(data, cfg...)
	if err != nil {
		return "", err
	}
	// PERFORMANCE: zero-copy BytesToString — freshly built, never written again
	// (see the package-level ToJSONLString).
	return internal.BytesToString(result), nil
}
