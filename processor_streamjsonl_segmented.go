package json

// Segment-scoped JSONL streaming. This file holds the segmented file engines — serial and parallel —
// with their package-level mirrors and the shared segment walker;
// they live apart from processor_streamjsonl.go to keep that file's size bounded.
// The mirrors therefore also deviate from the "package wrappers sit beside the family" convention —
// noted here so a future refactor does not fork them accidentally.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"
)

// StreamJSONLFileSegmented streams a JSONL file that may exceed JSONLMaxMemory.
// It processes the input in line-aligned segments. A regular file no larger than the effective memory limit is processed by one StreamJSONL pass,
// identical to StreamJSONLFile; larger regular files are split into segments sized to stay within the memory budget,
// and the budget applies PER SEGMENT, not to the whole file.
// Non-regular files (pipes, devices) have no meaningful size and always take the single-pass path.
//
// Callback line numbers are continuous physical file line numbers, counting blank and comment lines that the callbacks never see,
// matching StreamJSONLFile. item.Break() stops the whole stream with a nil error; any other callback error aborts it.
//
// GetStats().OperationCount increments ONCE for the whole call (the governance slot is likewise held once, not per segment).
// All JSONL knobs — including JSONLLineSecurityScan — apply per cfg as on the other engines.
//
// Unlike the document file APIs, the whole-file MaxJSONSize gate does NOT apply here —
// the input bound is the per-segment JSONLMaxMemory budget (plus the per-line cap),
// so files larger than MaxJSONSize are processable without raising it. The file size is snapshotted at open;
// appended bytes are not read, except that an append completing a line the snapshot cut mid-line is absorbed.
//
// ERROR SHAPE: file OPEN failures are wrapped as plain errors (jsonlFileError — static, path-free
// text; NOT *JsonsError — errors.As(*JsonsError) and Op-based matching do not work on them).
// The raw *fs.PathError stays reachable via errors.As.
// Path VALIDATION failures are *JsonsError (Op "validate_file_path"/"validate_file_dir_allowlist", ErrSecurityViolation),
// and pass through untouched, so errors.As works on them (see StreamJSONLFile).
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//	err = processor.StreamJSONLFileSegmented("huge.jsonl", func(lineNum int, item *json.IterableValue) error {
//		fmt.Printf("Line %d: %v\n", lineNum, item.Get("id"))
//		return nil
//	})
//
// Errors:
//   - ErrProcessorClosed: the processor has been closed
//   - ErrSecurityViolation: filename rejected by path validation or the AllowedFileDirs allowlist
//   - wrapped os.Open / file.Stat errors (jsonlFileError; e.g. file not found)
//   - any StreamJSONL per-line error (ErrInvalidJSON, ErrSizeLimit, ErrDepthLimit, ErrSecurityViolation),
//     with physical line numbers
//
// runJSONLFileSegmented is the shared entry protocol of the two segmented file engines
// (an earlier consolidation — the wrappers were byte-equivalent copies
// that already needed one manual correction each, e.g. the parallel stopped bool — atomic.Bool):
// recover net with counted-parity,
// checkClosed, the shared open/Stat/opts prelude (openJSONLSegmentTarget) with small-file delegation,
// ONE governed op for the whole call, and the walkErr error count (cancellation exempt).
// The engines differ only in their small-file delegate,
// their Break capture (plain bool serial / atomic.Bool parallel — wrapped runs on worker goroutines there) and their per-segment core;
// those arrive as closures that capture the method's fn/ctx/workers, with the runner handing back the resolved opts.
//
// SAFETY: recover from the very first statement so panics in validation/open/Stat (not just the callback window) surface as errors —
// mirrors StreamJSONL. The net covers the WHOLE file window; the label names the window, not just the callback.
func (p *Processor) runJSONLFileSegmented(
	filename string,
	cfg []Config,
	fn func(lineNum int, item *IterableValue) error,
	smallDelegate func(file *os.File) error,
	newBreakCapture func(fn func(lineNum int, item *IterableValue) error) (wrapped func(lineNum int, item *IterableValue) error, stopped func() bool),
	core func(opts *Config, r io.Reader, baseLine int, wrapped func(lineNum int, item *IterableValue) error) (int, error),
) (err error) {
	// counted flips once the segmented path registers the op (below); the entry recover pairs
	// its error count with it — the same parity the walkErr path keeps. The small-file
	// delegate counts its own op inside its single-pass engine, so this flag stays false there.
	counted := false
	defer func() {
		if r := recover(); r != nil {
			if counted {
				p.incrementErrorCount()
			}
			err = callbackPanic("jsonl file stream", r)
		}
	}()
	if err := p.checkClosed(); err != nil {
		return err
	}
	// Shared prelude: validated open + race-free Stat + JSONL options + small-file gate
	// (see openJSONLSegmentTarget).
	file, st, opts, small, err := p.openJSONLSegmentTarget(filename, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }() // best-effort cleanup

	// Small (or unsizeable) input: one governed single-pass engine owns the guards — no double
	// governance, no double op count on this path.
	if small {
		return smallDelegate(file)
	}

	// Segmented path — guards ONCE for the whole call, then N core passes. The entry-level
	// recover registered above already wraps this window with the same message; no second
	// recover is needed (endGovernedOp still unwinds before it — defers run LIFO).
	if err := p.beginGovernedOp(); err != nil {
		return err
	}
	defer p.endGovernedOp()
	p.incrementOperationCount()
	counted = true

	// Break capture: the cores map errBreak to a nil return, so the wrapper must flag it
	// itself to distinguish "segment done" from "consumer stopped" and terminate the stream.
	wrapped, stopped := newBreakCapture(fn)

	// Segment target leaves headroom for the line-boundary extension (which
	// is bounded by one line); floored at 1 so a degenerate config
	// (JSONLMaxLineSize >= JSONLMaxMemory) still makes progress.
	walkErr := forEachJSONLSegments(file, st.Size(), opts, func(r io.Reader, base int) (int, error) {
		n, cerr := core(opts, r, base, wrapped)
		if cerr != nil {
			return 0, cerr
		}
		if stopped() {
			return n, errSegmentStopped
		}
		return n, nil
	})
	if walkErr != nil && !isContextCancellation(walkErr) {
		// The stream was counted as ONE operation at entry; a segment failure must count
		// its matching error (same accounting parity as runJSONLOp's run(opts) path).
		// Cancellation is exempt — a lifecycle rejection, not an operation error
		// (see runJSONLOp's epilogue).
		p.incrementErrorCount()
	}
	return walkErr
}

// StreamJSONLFileSegmented streams a JSONL file in memory-bounded segments.
// A regular file no larger than the effective memory limit runs as one StreamJSONL pass (identical to StreamJSONLFile);
// larger files are split into line-aligned segments sized to the budget, with the budget applied PER SEGMENT,
// not to the whole file. Non-regular files (pipes, devices) always take the single-pass path.
//
// Callback line numbers are continuous physical file line numbers,
// counting blank and comment lines the callbacks never see. item.Break() stops the whole stream with a nil error;
// any other callback error aborts it. GetStats().OperationCount increments ONCE for the whole call,
// and the governance slot is likewise held once, not per segment. All JSONL knobs — including JSONLLineSecurityScan —
// apply per cfg as on the other engines.
//
// Unlike the document file APIs, the whole-file MaxJSONSize gate does NOT apply here: the input bound is the per-segment JSONLMaxMemory budget (plus the per-line cap),
// so files larger than MaxJSONSize are processable without raising it.
//
// ERROR SHAPE: file OPEN failures are wrapped as plain errors (jsonlFileError — static, path-free
// text; NOT *JsonsError — errors.As(*JsonsError) and Op-based matching do not work on them).
// The raw *fs.PathError stays reachable via errors.As.
// Path VALIDATION failures are *JsonsError (Op "validate_file_path"/"validate_file_dir_allowlist", ErrSecurityViolation) and pass through untouched,
// so errors.As works on them.
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	err = processor.StreamJSONLFileSegmented("huge.jsonl", func(lineNum int, item *IterableValue) error {
//		fmt.Printf("Line %d: %v\n", lineNum, item.Get("id"))
//		return nil
//	})
func (p *Processor) StreamJSONLFileSegmented(filename string, fn func(lineNum int, item *IterableValue) error, cfg ...Config) (err error) {
	return p.runJSONLFileSegmented(filename, cfg, fn,
		// Small input: one governed StreamJSONL pass owns the guards.
		func(file *os.File) error { return p.StreamJSONL(file, fn, cfg...) },
		// Break capture runs on the caller's goroutine only — a plain bool suffices.
		func(fn func(lineNum int, item *IterableValue) error) (func(lineNum int, item *IterableValue) error, func() bool) {
			stopped := false
			wrapped := func(lineNum int, item *IterableValue) error {
				if ferr := fn(lineNum, item); ferr != nil {
					if errors.Is(ferr, errBreak) {
						stopped = true
					}
					return ferr
				}
				return nil
			}
			return wrapped, func() bool { return stopped }
		},
		func(opts *Config, r io.Reader, base int, wrapped func(lineNum int, item *IterableValue) error) (int, error) {
			return streamJSONLCore(r, base, wrapped, opts)
		})
}

// errSegmentStopped is forEachJSONLSegments' internal clean-stop signal: the engine wrapper returns it after the consumer's item.Break(),
// and the walker maps it to a nil error (the family contract: Break stops with nil).
var errSegmentStopped = errors.New("jsonl segment walk stopped")

// forEachJSONLSegments splits file into line-aligned segments
// and runs engine once per segment with the chained baseLine
// (the engine's returned ABSOLUTE final line number, counting lines the callbacks never see).
// Segment bytes stay within the JSONLMaxMemory budget (target leaves one-line headroom for the boundary extension).
// errSegmentStopped from engine ends the walk with nil; any other error aborts it verbatim.
func forEachJSONLSegments(file *os.File, stSize int64, opts *Config, engine func(reader io.Reader, baseLine int) (int, error)) error {
	_, maxToken := jsonlScanLimits(opts)
	maxLine := int64(maxToken - 1) // effective JSONLMaxLineSize
	memLimit := jsonlMemLimit(opts)
	target := max(memLimit-maxLine, 1)

	scratch := make([]byte, 64*1024)
	var offset int64
	base := 0
	for offset < stSize {
		// min(target, remaining): the last segment caps at what is left of the file.
		want := min(target, stSize-offset)
		alignedEnd, aerr := alignSegmentEnd(file, offset+want, stSize, scratch)
		if aerr != nil {
			return aerr
		}
		// alignSegmentEnd returns the ABSOLUTE segment end; the length is relative to offset
		// (alignedEnd >= offset+want >= offset+1).
		segLen := alignedEnd - offset
		n, cerr := engine(io.NewSectionReader(file, offset, segLen), base)
		if cerr != nil {
			if errors.Is(cerr, errSegmentStopped) {
				return nil
			}
			return cerr
		}
		base = n
		offset = alignedEnd
	}
	return nil
}

// validateJSONLStreamPath applies every validateFilePath step EXCEPT the whole-file size gate: the JSONL file-stream entries bound input by the JSONLMaxMemory budget,
// not the document MaxJSONSize cap.
func (p *Processor) validateJSONLStreamPath(filePath string, cfg ...Config) error {
	absPath, _, err := validatePathCommon(filePath)
	if err != nil {
		return err
	}
	return p.validateFileDirAllowlist(absPath, cfg...)
}

// alignSegmentEnd extends end to the byte just past the next '\n' at or after end-1,
// so segments split only between lines. Searching from end-1 keeps an already-aligned cut unchanged.
// The extension is bounded by one line length; a line longer than the memory budget fails inside the core with the family ErrSizeLimit,
// matching the serial engine. A tail without a final newline extends to EOF.
func alignSegmentEnd(f *os.File, end, size int64, scratch []byte) (int64, error) {
	pos := end - 1 // end >= 1: the caller always requests at least one byte
	for {
		n, rerr := f.ReadAt(scratch, pos)
		if n > 0 {
			if i := bytes.IndexByte(scratch[:n], '\n'); i >= 0 {
				return pos + int64(i) + 1, nil
			}
			pos += int64(n)
		}
		if rerr != nil {
			if rerr == io.EOF {
				return size, nil
			}
			return 0, rerr
		}
	}
}

// openJSONLSegmentTarget is the shared segmented-engine prelude:
// validated open via the common security sequence
// (see openValidatedFile — validate → resolve symlinks → revalidate → open the resolved string,
// minus the whole-file size gate),
// a race-free Stat of the open handle, JSONL options resolution, and the small-file delegation gate.
//
// When small is true the caller must hand the file to its single-pass engine and return that result directly (no double governance, no double op count on that path).
// The caller owns file (defer Close) and holds opts for the stream's duration (resolveJSONLOptions results are not drawn from the config pool).
func (p *Processor) openJSONLSegmentTarget(filename string, cfg []Config) (file *os.File, st os.FileInfo, opts *Config, small bool, err error) {
	// Shared validated open (see openJSONLFileStream — the closure pair was a hand copy
	// of the StreamJSONLFile site).
	file, err = p.openJSONLFileStream(filename, cfg)
	if err != nil {
		return nil, nil, nil, false, err
	}

	// Stat the open handle (race-free vs. stat-then-open). The fstat error carries the
	// resolved absolute path in its *fs.PathError text (CWE-209) — same static-text wrapper
	// as the open failure above.
	st, err = file.Stat()
	if err != nil {
		_ = file.Close() // best-effort: no deferred close on this error path yet
		return nil, nil, nil, false, &jsonlFileError{msg: "failed to stat file", cause: err}
	}

	opts, err = p.resolveJSONLOptions(cfg...)
	if err != nil {
		_ = file.Close()
		return nil, nil, nil, false, err
	}

	// Small (or unsizeable) input: one governed single-pass engine owns the guards.
	small = !st.Mode().IsRegular() || st.Size() <= jsonlMemLimit(opts)
	return file, st, opts, small, nil
}

// StreamJSONLFileSegmented streams a JSONL file in memory-bounded segments.
// See Processor.StreamJSONLFileSegmented for semantics and errors.
//
// Example:
//
//	err := json.StreamJSONLFileSegmented("huge.jsonl", func(lineNum int, item *json.IterableValue) error {
//		fmt.Printf("Line %d: %v\n", lineNum, item.Get("id"))
//		return nil
//	})
func StreamJSONLFileSegmented(filename string, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		return p.StreamJSONLFileSegmented(filename, fn, cfg...)
	})
}

// StreamJSONLParallelFileSegmented is the parallel-decode variant of StreamJSONLFileSegmented: a JSONL file of any size,
// processed in line-aligned memory-bounded segments,
// with each segment's per-line DECODE and the callback running on `workers` goroutines (see StreamJSONLParallelWithContext).
// All StreamJSONLFileSegmented semantics carry over — small files delegate to a single parallel pass,
// per-segment JSONLMaxMemory budget, continuous physical line numbers, item.Break() stops the whole stream with nil,
// path validation without the whole-file MaxJSONSize gate, one OperationCount increment for the whole call.
//
// ctx is honored within every segment and between segments (cancellation surfaces as ctx.Err() when no earlier error exists).
// Workers are re-spawned per segment (~JSONLMaxMemory-sized, so the spawn cost is amortized).
// fn MUST be safe for concurrent use — it runs on the workers; callback order across lines is unspecified,
// line numbers stay correct.
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
//	defer cancel()
//	err := processor.StreamJSONLParallelFileSegmented(ctx, "huge.jsonl", 4, func(lineNum int, item *json.IterableValue) error {
//		return nil // parallel per-line processing
//	})
//
// Errors: as StreamJSONLFileSegmented, plus ctx.Err() on cancellation.
func (p *Processor) StreamJSONLParallelFileSegmented(ctx context.Context, filename string, workers int, fn func(lineNum int, item *IterableValue) error, cfg ...Config) (err error) {
	return p.runJSONLFileSegmented(filename, cfg, fn,
		// Small input: one governed parallel pass owns the guards.
		func(file *os.File) error { return p.StreamJSONLParallelWithContext(ctx, file, workers, fn, cfg...) },
		// ATOMIC: wrapped runs on the worker goroutines — two concurrent Breaks
		// would be an unsynchronized write/write race on a plain bool.
		func(fn func(lineNum int, item *IterableValue) error) (func(lineNum int, item *IterableValue) error, func() bool) {
			var stopped atomic.Bool
			wrapped := func(lineNum int, item *IterableValue) error {
				if ferr := fn(lineNum, item); ferr != nil {
					if errors.Is(ferr, errBreak) {
						stopped.Store(true)
					}
					return ferr
				}
				return nil
			}
			return wrapped, stopped.Load
		},
		func(opts *Config, r io.Reader, base int, wrapped func(lineNum int, item *IterableValue) error) (int, error) {
			return streamJSONLParallelCore(ctx, r, workers, base, wrapped, opts)
		})
}

// StreamJSONLParallelFileSegmented streams a JSONL file of any size in memory-bounded segments,
// with parallel per-line decoding. See Processor.StreamJSONLParallelFileSegmented for semantics and errors.
//
// Example:
//
//	err := json.StreamJSONLParallelFileSegmented(ctx, "huge.jsonl", 4, func(lineNum int, item *json.IterableValue) error {
//		return nil
//	})
func StreamJSONLParallelFileSegmented(ctx context.Context, filename string, workers int, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		return p.StreamJSONLParallelFileSegmented(ctx, filename, workers, fn, cfg...)
	})
}
