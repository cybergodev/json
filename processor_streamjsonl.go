package json

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/cybergodev/json/internal"
)

// Scanner configuration constants for JSONL processing
const (
	// defaultScannerBufSize is the initial buffer size for JSONL scanners (64KB)
	defaultScannerBufSize = 64 * 1024
	// defaultMaxLineSize is the maximum line size for JSONL scanners (1MB)
	defaultMaxLineSize = 1024 * 1024
)

// jsonlScanLimits resolves the effective scanner buffer capacity and maximum line size for a JSONL engine from its Config.
// All four scanner sites (StreamJSONL / Parallel / Chunked, StreamLinesInto) share this helper so the same input meets the same limits regardless of entry point.
//
// The token cap is maxLine+1 so a line of EXACTLY JSONLMaxLineSize bytes is accepted,
// matching MaxJSONSize's "exceeds" semantics elsewhere.
func jsonlScanLimits(cfg *Config) (bufCap, maxToken int) {
	bufCap = cfg.JSONLBufferSize
	if bufCap <= 0 {
		bufCap = defaultScannerBufSize
	}
	maxLine := cfg.JSONLMaxLineSize
	if maxLine <= 0 {
		maxLine = defaultMaxLineSize
	}
	// bufio.Scanner's effective token cap is max(cap(buf), max): clamp the initial capacity
	// so a JSONLMaxLineSize smaller than the buffer size is actually enforced.
	if bufCap > maxLine+1 {
		bufCap = maxLine + 1
	}
	return bufCap, maxLine + 1
}

// skipJSONLLine reports whether a JSONL line must be skipped before parsing. Whitespace-only lines are ALWAYS skipped —
// such a line can never be a valid JSONL record. Comment lines are skipped when JSONLSkipComments is configured.
func skipJSONLLine(line []byte, cfg *Config) bool {
	if len(bytes.TrimSpace(line)) == 0 {
		return true
	}
	return shouldSkipJSONLLineFromConfig(line, cfg)
}

// jsonlMemLimit resolves the effective total-bytes cap for a JSONL engine: JSONLMaxMemory,
// falling back to MaxMemory. The zero branch is defensive only — a validated Config always carries a limit ≥ the 10MB minimum.
func jsonlMemLimit(opts *Config) int64 {
	if opts.JSONLMaxMemory > 0 {
		return opts.JSONLMaxMemory
	}
	if opts.MaxMemory > 0 {
		return opts.MaxMemory
	}
	return 0
}

// jsonlMaxDepth resolves the effective per-line nesting cap for a JSONL engine (SECURITY: prevents stack overflow from deeply nested payloads).
func jsonlMaxDepth(opts *Config) int {
	if opts.MaxNestingDepthSecurity > 0 {
		return opts.MaxNestingDepthSecurity
	}
	return DefaultMaxNestingDepth
}

// newJSONLLineValidator returns the per-line security validator when opts.JSONLLineSecurityScan is enabled,
// nil otherwise. Built from the RESOLVED opts — never p.securityValidator, whose baked config can differ from a per-call cfg —
// with the cache disabled: caching would pin every line's string until GC
// (transient-validator precedent: validateInputForOptions, processor_stats.go).
// The container-count caps are enforced OUTSIDE the validator, by checkLineStructureLimits
// in prepareJSONLLine (the same MaxObjectKeys/MaxArrayElements the document funnel applies
// to parsed containers); per-line size is already bounded by the scanner token cap.
// KNOWN GAP (disclosed): DetectDuplicateKeys is inert on the JSONL path — duplicate-key
// detection runs in the document funnel's structure walk, which streaming lines bypass.
// Use the document family (Get/Parse) when duplicate-key rejection is a hard requirement.
func newJSONLLineValidator(opts *Config) *securityValidator {
	if !opts.JSONLLineSecurityScan || opts.SkipValidation {
		return nil
	}
	// Depth goes through jsonlMaxDepth so the scan's cap matches the pipeline's gate —
	// an unset MaxNestingDepthSecurity would otherwise leave the validator's own cap at 0.
	sv := newSecurityValidator(0, maxPathLength, jsonlMaxDepth(opts),
		opts.FullSecurityScan, opts.DisableDefaultPatterns, false,
		toInternalPatterns(opts.AdditionalDangerousPatterns), 0, 0)
	sv.disableValidationCache()
	return sv
}

// jsonlLineStatus reports what a JSONL engine must do with the just-scanned line after the shared pre-decode pipeline ran.
type jsonlLineStatus int

const (
	// jsonlLineProcess: the line passed filter/charge/depth — run the engine's decode and callback path.
	jsonlLineProcess jsonlLineStatus = iota
	// jsonlLineSkip: blank or comment line, or a depth failure downgraded by JSONLContinueOnErr.
	jsonlLineSkip
)

// prepareJSONLLine runs the shared pre-decode pipeline for every JSONL engine: the skip filter (whitespace-only always, comments when JSONLSkipComments — see skipJSONLLine),
// the cumulative byte charge against memLimit (ErrSizeLimit sentinel carrying the engine's Op),
// the per-line nesting-depth gate, the UNCONDITIONAL strict UTF-8 check (opts out under SkipValidation — family-consistent with the document entry points' default),
// and — when lineScan is non-nil (Config JSONLLineSecurityScan, see newJSONLLineValidator) — the dangerous-pattern scan.
// UTF-8, depth, and scan failures downgrade to skips under JSONLContinueOnErr.
// totalBytes is the engine's running charge; op is the error Op for the memory-limit JsonsError.
//
// Engines that decode through jsonlDecoder use prepareAndDecodeJSONLLine instead — it fuses
// the structure/UTF-8 gates into the parser's walk; this function remains the gate pipeline
// for StreamLinesIntoWithProcessor, whose typed decode has no fast-line walk to fuse into.
func prepareJSONLLine(line []byte, lineNum int, totalBytes *int64, memLimit int64, maxDepth int, op string, lineScan *securityValidator, opts *Config) (jsonlLineStatus, error) {
	status, err := prepareJSONLLineCheap(line, lineNum, totalBytes, memLimit, op, opts)
	if err != nil || status == jsonlLineSkip {
		return status, err
	}
	status, err = gateLineStructureAndUTF8(line, lineNum, maxDepth, op, opts)
	if err != nil || status == jsonlLineSkip {
		return status, err
	}
	return gateLineScan(line, lineNum, lineScan, op, opts)
}

// prepareJSONLLineCheap is prepareJSONLLine's cheap prefix: the skip filter (whitespace-only
// always, comments when JSONLSkipComments) and the cumulative byte charge against memLimit.
func prepareJSONLLineCheap(line []byte, lineNum int, totalBytes *int64, memLimit int64, op string, opts *Config) (jsonlLineStatus, error) {
	if skipJSONLLine(line, opts) {
		return jsonlLineSkip, nil
	}

	// A UTF-8 BOM on a line is rejected with ErrInvalidJSON ("JSON contains
	// BOM which is not allowed") like every non-streaming entry point —
	// family-consistent rejection; the JSONLContinueOnErr downgrade
	// matches the depth gate below.
	if bytes.HasPrefix(line, []byte{0xEF, 0xBB, 0xBF}) {
		if opts.JSONLContinueOnErr {
			return jsonlLineSkip, nil
		}
		return 0, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("line %d: JSON contains BOM which is not allowed", lineNum),
			Err:     ErrInvalidJSON,
		}
	}

	if memLimit > 0 {
		*totalBytes += int64(len(line))
		if *totalBytes > memLimit {
			return 0, &JsonsError{
				Op:      op,
				Message: fmt.Sprintf("jsonl memory limit exceeded: processed %d bytes (limit %d bytes at line %d)", *totalBytes, memLimit, lineNum),
				Err:     ErrSizeLimit,
			}
		}
	}
	return jsonlLineProcess, nil
}

// gateLineStructureAndUTF8 is the legacy whole-line structure + UTF-8 gate pair, in the
// historical order (structure first, so a nesting violation always outranks an earlier
// invalid-UTF-8 span). Shared by prepareJSONLLine's unfused pipeline and the
// fused orchestration's generic-bail fallback, so both routes produce byte-identical
// verdicts for the same line.
func gateLineStructureAndUTF8(line []byte, lineNum int, maxDepth int, op string, opts *Config) (jsonlLineStatus, error) {
	if err := checkLineStructureLimits(line, maxDepth, opts.MaxObjectKeys, opts.MaxArrayElements); err != nil {
		// Two failure classes with different sentinels (family parity with the document
		// funnel): depth → ErrDepthLimit, container count → ErrSizeLimit. Both downgrade
		// to skips under JSONLContinueOnErr like the sibling gates.
		sentinel := error(ErrDepthLimit)
		if errors.Is(err, ErrSizeLimit) {
			sentinel = ErrSizeLimit
		}
		if opts.JSONLContinueOnErr {
			return jsonlLineSkip, nil
		}
		// Message text is preserved (callers matching on substrings keep working;
		// errors.Is works for either sentinel).
		return 0, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("line %d: %v", lineNum, err),
			Err:     sentinel,
		}
	}

	// SECURITY (family consistency): the document family rejects invalid UTF-8 by default
	// (validateJSONInputWithKey), but the DEFAULT JSONL path previously did not — the fast
	// parser bails on the invalid span and the stdlib fallback decodes it with U+FFFD
	// substitution, silently mutating the callback's data and bypassing the byte-level gate
	// a Parse-validated pipeline relies on. Gate the raw line bytes directly (utf8.Valid —
	// no copy needed on this default path); the opt-in scan path needs no re-check (its
	// lineScan is non-nil only when !SkipValidation, so this gate already covered it).
	// SkipValidation opts out, matching the document
	// family's stdlib-exact opt-out; JSONLContinueOnErr downgrades like the sibling gates.
	if !opts.SkipValidation && !utf8.Valid(line) {
		if opts.JSONLContinueOnErr {
			return jsonlLineSkip, nil
		}
		return 0, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("line %d: JSON contains invalid UTF-8 sequences", lineNum),
			Err:     ErrInvalidJSON,
		}
	}
	return jsonlLineProcess, nil
}

// gateLineScan is the opt-in per-line dangerous-pattern scan (Config JSONLLineSecurityScan).
func gateLineScan(line []byte, lineNum int, lineScan *securityValidator, op string, opts *Config) (jsonlLineStatus, error) {
	if lineScan != nil {
		// Plain copy, no unsafe view of the scanner buffer (TOCTOU) — the copy is accepted
		// on this explicitly opt-in, per-line-cost path. No UTF-8 re-check here: lineScan is
		// non-nil only when !SkipValidation (newJSONLLineValidator), so the unconditional
		// gate above already rejected invalid UTF-8 on these same bytes.
		lineStr := string(line)
		if serr := lineScan.validateJSONSecurity(lineStr); serr != nil {
			if opts.JSONLContinueOnErr {
				return jsonlLineSkip, nil
			}
			return 0, &JsonsError{
				Op:      op,
				Message: fmt.Sprintf("line %d: %v", lineNum, serr),
				Err:     ErrSecurityViolation,
			}
		}
	}
	return jsonlLineProcess, nil
}

// prepareAndDecodeJSONLLine runs the per-line pipeline for the jsonlDecoder engines with the
// structure/UTF-8 gates FUSED into the fast-line parser's walk: one scan over the line instead
// of the legacy three (checkLineStructureLimits, utf8.Valid, parser). The parser enforces the
// SAME caps at the SAME boundaries as checkLineStructureLimits (installed per stream via
// SetJSONLGates), so a parser-OK line is exactly a line the legacy gates would pass.
//
// Verdict-order contract (must match prepareJSONLLine byte-for-byte):
//   - cheap prefix (skip filter, BOM, memory charge) first, unchanged;
//   - a parser gate trip returns the structure error immediately — the legacy pipeline also
//     reports structure violations before anything else;
//   - a generic bail or a UTF-8 trip DEMOTES to the legacy pipeline (gateLineStructureAndUTF8
//     in full, then the stdlib fallback decode): the UTF-8 demotion preserves the legacy
//     verdict order, where the whole-line structure check runs before the UTF-8 check and a
//     later depth violation outranks an earlier invalid span the parser stopped at;
//   - the opt-in lineScan runs after the gates in every path, as it did in the legacy pipeline.
//
// status/err mirror prepareJSONLLine: JSONLContinueOnErr downgrades gate/scan/decode failures
// to jsonlLineSkip; decode failures wrap with the line number.
func prepareAndDecodeJSONLLine(line []byte, lineNum int, totalBytes *int64, memLimit int64, maxDepth int, op string, lineScan *securityValidator, opts *Config, dec *jsonlDecoder) (data any, status jsonlLineStatus, err error) {
	status, perr := prepareJSONLLineCheap(line, lineNum, totalBytes, memLimit, op, opts)
	if perr != nil || status == jsonlLineSkip {
		return nil, status, perr
	}

	// Resolve the depth cap once — the gate error message reports the same resolved value
	// the standalone checker's message reports (decodeLineGated re-resolves defensively).
	if maxDepth <= 0 {
		maxDepth = DefaultMaxNestingDepth
	}

	data, trip := dec.decodeLineGated(line, maxDepth, opts.MaxObjectKeys, opts.MaxArrayElements)
	scanned := false
	switch trip {
	case internal.JSONLGateNone:
		// Structure and UTF-8 were enforced by the parser's walk — nothing more to gate.
	case internal.JSONLGateDepth, internal.JSONLGateObjectKeys, internal.JSONLGateArrayElements:
		// Same failure classes and sentinels as checkLineStructureLimits, same
		// JSONLContinueOnErr downgrade. The message forms are the checker's early-arm
		// texts (the parser trips at the comma/entry boundary, the same rejection set).
		var serr error
		if trip == internal.JSONLGateDepth {
			serr = lineDepthLimitError(dec.fast.JSONLGateDepthValue(), maxDepth)
		} else {
			serr = lineContainerCountError(trip == internal.JSONLGateObjectKeys, gateCap(trip, opts))
		}
		if opts.JSONLContinueOnErr {
			return nil, jsonlLineSkip, nil
		}
		return nil, 0, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("line %d: %v", lineNum, serr),
			Err:     sentinelOfGateTrip(trip),
		}
	default: // JSONLGateGeneric (and the demoted JSONLGateUTF8): legacy pipeline.
		status, gerr := gateLineStructureAndUTF8(line, lineNum, maxDepth, op, opts)
		if gerr != nil || status == jsonlLineSkip {
			return nil, status, gerr
		}
		// Legacy order inside this branch: structure → UTF-8 → lineScan → DECODE.
		// The scan must precede the stdlib fallback decode or a line that both bails
		// the parser and violates a pattern reports the decode's syntax error where the
		// unfused pipeline reported the security violation.
		status, serr := gateLineScan(line, lineNum, lineScan, op, opts)
		if serr != nil || status == jsonlLineSkip {
			return nil, status, serr
		}
		var derr error
		data, derr = dec.decodeLine(line)
		if derr != nil {
			if opts.JSONLContinueOnErr {
				return nil, jsonlLineSkip, nil
			}
			return nil, 0, fmt.Errorf("line %d: %w", lineNum, derr)
		}
		scanned = true
	}

	if !scanned {
		// Fused path (trip == None): the gates rode the parse, which necessarily ran
		// before the scan — the legacy pipeline scanned before decoding, so a line that
		// both parses and violates a pattern gets the same security verdict here; the
		// decode work done first is discarded with the error (opt-in per-line-cost path).
		status, serr := gateLineScan(line, lineNum, lineScan, op, opts)
		if serr != nil || status == jsonlLineSkip {
			return nil, status, serr
		}
	}
	return data, jsonlLineProcess, nil
}

// gateCap resolves the container cap a gate trip was measured against, applying the same
// <= 0 → default fallback checkLineStructureLimits applies.
func gateCap(trip internal.JSONLGateTrip, opts *Config) int {
	if trip == internal.JSONLGateObjectKeys {
		if opts.MaxObjectKeys <= 0 {
			return DefaultMaxObjectKeys
		}
		return opts.MaxObjectKeys
	}
	if opts.MaxArrayElements <= 0 {
		return DefaultMaxArrayElements
	}
	return opts.MaxArrayElements
}

// sentinelOfGateTrip maps a structure trip to its failure-class sentinel: depth →
// ErrDepthLimit, container counts → ErrSizeLimit (the checkLineStructureLimits mapping).
func sentinelOfGateTrip(trip internal.JSONLGateTrip) error {
	if trip == internal.JSONLGateDepth {
		return ErrDepthLimit
	}
	return ErrSizeLimit
}

// wrapJSONLScannerError classifies a bufio.Scanner failure into the family's error contract: ErrTooLong is a size-limit condition and surfaces as ErrSizeLimit under the engine's Op.
// All other scanner failures (reader I/O) pass through unchanged.
func wrapJSONLScannerError(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, bufio.ErrTooLong) {
		return &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("line exceeds maximum length: %v", err),
			Err:     ErrSizeLimit,
		}
	}
	return err
}

// preserveNumberLeaf converts one grammar-valid number literal into the package Number type —
// the exact value the stdlib UseNumber decode plus the stdlib→Number conversion walk produces for the same literal.
// string(lit) copies: literal slices alias the line,
// whose scanner buffer the next Scan reuses
// (fast-line: this leaf replaces the per-line stdlib decoder + full-tree conversion walk
// on the PreserveNumbers JSONL path —
// pprof showed decodeToAnyBytes at ~31% of all allocation objects on the 100k-line benchmarks,
// 39 allocs/line vs the fast path's single digits).
func preserveNumberLeaf(lit []byte) any { return Number(string(lit)) }

// jsonlDecoder owns the per-stream line decoding strategy. PERFORMANCE: it drives a reflection-free FastLineParser in both modes —
// the default mode produces float64 numbers,
// PreserveNumbers mode produces Number(literal) leaves via preserveNumberLeaf
// (fast-line; previously the preserve path paid the per-line stdlib decoder +
// full-tree conversion walk at ~39 allocs/line, 4.2x the default mode's end-to-end cost).
// Lines the parser cannot guarantee exact stdlib parity for fall back to the mode's stdlib decode,
// which then produces the error text callers have always seen. A decoder instance is NOT safe for concurrent use: give each stream —
// and each parallel worker goroutine — its own.
type jsonlDecoder struct {
	preserve bool
	fast     *internal.FastLineParser
}

// newJSONLDecoder builds the decoder for one stream's effective PreserveNumbers setting.
func newJSONLDecoder(preserve bool) *jsonlDecoder {
	return &jsonlDecoder{preserve: preserve, fast: internal.NewFastLineParser()}
}

// decodeLine parses one already-depth-checked JSONL line into a fresh any.
func (d *jsonlDecoder) decodeLine(line []byte) (any, error) {
	var v any
	var ok bool
	if d.preserve {
		v, ok = d.fast.ParseLineAnyPreserving(line, preserveNumberLeaf)
	} else {
		v, ok = d.fast.ParseLineAny(line)
	}
	if ok {
		return v, nil
	}
	// Bail: let stdlib produce the exact verdict — and error text — each mode
	// has always produced.
	if d.preserve {
		return newNumberPreservingDecoder(true).decodeToAnyBytes(line)
	}
	var data any
	if err := json.Unmarshal(line, &data); err != nil {
		return nil, err
	}
	return data, nil
}

// decodeLineGated parses one JSONL line with the structure gates fused into the parser's
// walk (SetJSONLGates — the same caps and boundaries checkLineStructureLimits enforces).
// Returns (data, JSONLGateNone) on success; (nil, trip) when a structure gate tripped
// (Depth/ObjectKeys/ArrayElements — the caller reports the same error classes the
// standalone checker would); (nil, JSONLGateGeneric) when the parser bailed for any other
// reason — including UTF8, which is DEMOTED here: the legacy verdict order runs the
// whole-line structure check before the UTF-8 check, and the parser aborts at the invalid
// span without seeing a possibly later depth violation.
// maxDepth/maxObjectKeys/maxArrayElements <= 0 resolve to the same defaults the standalone
// checker applies, so both routes measure against identical caps.
func (d *jsonlDecoder) decodeLineGated(line []byte, maxDepth, maxObjectKeys, maxArrayElements int) (any, internal.JSONLGateTrip) {
	if maxDepth <= 0 {
		maxDepth = DefaultMaxNestingDepth
	}
	if maxObjectKeys <= 0 {
		maxObjectKeys = DefaultMaxObjectKeys
	}
	if maxArrayElements <= 0 {
		maxArrayElements = DefaultMaxArrayElements
	}
	d.fast.SetJSONLGates(maxDepth, maxObjectKeys, maxArrayElements)
	// The gated attempt uses the MODE's parse variant: a preserve-mode line served by the
	// plain ParseLineAny would return float64 leaves where Number(literal) is contracted.
	var v any
	var ok bool
	if d.preserve {
		v, ok = d.fast.ParseLineAnyPreserving(line, preserveNumberLeaf)
	} else {
		v, ok = d.fast.ParseLineAny(line)
	}
	if ok {
		return v, internal.JSONLGateNone
	}
	// A bail without a gate violation (trailing junk, bad escape, unterminated string —
	// anything the trip arms did not classify) is a generic bail, NOT a success: JSONLGateNone
	// means "parsed" and nothing else. UTF8 demotes to generic (verdict-order parity).
	trip := d.fast.JSONLGateTrip()
	if trip == internal.JSONLGateNone || trip == internal.JSONLGateUTF8 {
		return nil, internal.JSONLGateGeneric
	}
	return nil, trip
}

// resolveJSONLOptions returns the Config governing a JSONL/stream operation.
//
// With no cfg it returns &p.config — the processor's baked configuration.
// A supplied cfg is deep-copied and validated (clamped) the same way New(cfg) bakes it,
// then used for this call only — the replace semantics every other cfg-accepting Processor method follows.
//
// Not drawn from configPool: the pointer is held for the whole stream,
// so pool discipline would have to span every return path of the StreamJSONL engines
// and StreamLinesIntoWithProcessor (plus panic recovery)
// and a future refactor could return &p.config itself to the pool.
// One Clone per explicit-cfg call is negligible next to stream I/O.
func (p *Processor) resolveJSONLOptions(cfg ...Config) (*Config, error) {
	if len(cfg) == 0 {
		return &p.config, nil
	}
	c := cfg[0].Clone()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// StreamJSONL streams JSONL (NDJSON) data from a reader line by line, with IterableValue callback support.
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	err = processor.StreamJSONL(reader, func(lineNum int, item *json.IterableValue) error {
//		name := item.GetString("name")
//		age := item.GetInt("age")
//		fmt.Printf("Line %d: name=%s, age=%d\n", lineNum, name, age)
//		return nil // continue processing
//		// return item.Break() // to stop iteration
//	})
//
// MEMORY LIMIT: the total-bytes cap falls back JSONLMaxMemory → MaxMemory,
// and is always active on a validated Config (DefaultConfig sets JSONLMaxMemory to 100MB; Validate clamps zero to the 10MB minimum),
// so set JSONLMaxMemory to bound untrusted streams — StreamIterator, by contrast,
// applies cfg.MaxJSONSize when positive and DefaultMaxJSONSize otherwise.
// TRANSIENT BOUND NOTE: lines are buffered whole before the cap charges them, so a single
// line can pin up to JSONLMaxLineSize bytes even on a tighter JSONLMaxMemory budget — the
// effective short-term peak is roughly max(JSONLMaxMemory, JSONLMaxLineSize). Keep
// JSONLMaxLineSize no larger than the peak memory you can afford.
// For a FILE larger than the effective limit use StreamJSONLFileSegmented, which processes it in line-aligned,
// per-segment-budgeted segments.
//
// CONCURRENCY GOVERNANCE: the whole stream holds ONE governed slot for its entire run,
// so a callback invoking Get/Set/Delete (any governed operation)
// on the SAME processor acquires a second slot and fails with ErrConcurrencyLimit once MaxConcurrency slots are exhausted by the stream itself —
// relevant only on processors with a small explicit MaxConcurrency (the default is 50;
// WarmupCache releases its slot for this same reason).
//
// The optional trailing Config overrides the processor's JSONL settings (buffer/line sizes, memory limit, nesting cap, JSONLSkipComments, JSONLContinueOnErr) for this call only;
// omitted, the baked configuration applies.
func (p *Processor) StreamJSONL(reader io.Reader, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return p.runJSONLOp("stream_jsonl", "jsonl callback", reader, cfg, func(opts *Config) error {
		_, err := streamJSONLCore(reader, 0, fn, opts)
		return err
	})
}

// runJSONLOp is the shared entry preamble for the direct-stream JSONL entry points (StreamJSONL / StreamJSONLParallelWithContext / StreamJSONLChunked): nil-reader rejection,
// panic recovery, whole-stream governance, ONE operation count for the whole stream,
// and per-call JSONL options resolution. The recover is registered BEFORE beginGovernedOp so the governance release unwinds first on panic (defers run LIFO),
// and it wraps the whole run — entry-window panics (governance, options resolution) surface as errors,
// never crashes. run receives the resolved opts and its error is returned as-is;
// panicLabel names the dominant panic source for the window —
// for the serial/chunked engines the recover spans the whole scan loop (callback, caller reader, scanner),
// so a reader/scanner panic also surfaces under the callback label.
// The nil-reader guard above catches the most misleading case up front, and the parallel entry registers separate feed/worker nets.
// The segmented file entries own a two-phase variant (guards once, cores per segment) and do not route through here.
func (p *Processor) runJSONLOp(op, panicLabel string, reader io.Reader, cfg []Config, run func(opts *Config) error) (err error) {
	// Reject a nil reader up front — the scanner panic would otherwise be caught by the
	// recover below, but the surfaced error would blame the CALLBACK ("jsonl callback
	// panicked: nil pointer dereference") instead of the actual degenerate argument.
	if reader == nil {
		return &JsonsError{Op: op, Message: "reader cannot be nil", Err: errOperationFailed}
	}
	// counted flips once the op is registered (below); the recover pairs its error count
	// with the operation count — the same accounting parity the resolve/run failure paths
	// below keep (GetStats() must not show an operation without its matching error).
	counted := false
	defer func() {
		if r := recover(); r != nil {
			if counted {
				p.incrementErrorCount()
			}
			err = callbackPanic(panicLabel, r)
		}
	}()
	// Concurrency governance for the full stream duration: a stream can run for many seconds,
	// so per-op governance (as Get/Set provide) would not protect it — between lines activeOps
	// drops to zero and a concurrent eviction Close() could tear the processor down mid-stream.
	// Registering once at entry pins the processor until the stream completes. The engines
	// unmarshal each line directly, so the acquisition is never nested under another governed op.
	if err := p.beginGovernedOp(); err != nil {
		return err
	}
	defer p.endGovernedOp()

	// Count the stream as ONE operation so a 10M-line stream is visible in
	// GetStats().OperationCount for capacity planning and health checks. (Rate limiting stays
	// scoped to Get/Set/Delete per the MaxOperationsPerSecond field contract.)
	p.incrementOperationCount()
	counted = true

	// Per-call Config: a supplied cfg's JSONL settings replace the baked ones for this call
	// only; resolveJSONLOptions keeps the no-cfg path on &p.config.
	opts, err := p.resolveJSONLOptions(cfg...)
	if err != nil {
		// The operation was counted above, so the failure must be counted too — otherwise
		// GetStats() shows an operation with no matching error (same accounting as Get's
		// prepareOptions failure path).
		p.incrementErrorCount()
		return err
	}
	runErr := run(opts)
	if runErr != nil && !isContextCancellation(runErr) {
		// Same accounting parity as the resolve failure above: the stream was counted as
		// ONE operation, so a mid-run failure (size limit, callback error, scan error)
		// must count its matching error or GetStats() shows the operation again.
		// Context cancellation is the exception: it is a lifecycle rejection, not an
		// operation error — the same policy as Get's pre-op cancellation branch. Without
		// the exemption a timeout-driven workload inflates ErrorCount with phantom
		// failures for streams that merely ran out of time. DECISION (2026-12-25 retro):
		// the exemption is errors.Is-based, so a callback returning (or wrapping) a
		// cancellation-class error is ALSO exempt — a real failure that wraps ctx.Err()
		// wins the error selection (firstErr over ctx.Err() in the parallel core) and
		// surfaces, but does not count; deliberate, uniform across all four engines.
		// The operation itself IS counted (registration precedes the run — there is no
		// pre-op ctx check here, unlike GetWithContext) — a cancelled stream shows as
		// one operation without an error.
		p.incrementErrorCount()
	}
	return runErr
}

// isContextCancellation reports whether err is (or wraps) context.Canceled or context.DeadlineExceeded —
// the library-wide "cancellation is a lifecycle rejection" class that Get's pre-op branch already exempts from the operation error count.
func isContextCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// jsonlScanLoop bundles the scanner wiring and per-line gate the SERIAL and CHUNKED loops share: identical buffer/token limits,
// memory budget, depth gate, line validator, and per-call decoder, plus the identical prepare→decode→ContinueOnErr tail.
// The parallel feed interleaves its ctx/abort/channel protocol between those stages and deliberately keeps its own inline form.
type jsonlScanLoop struct {
	opts     *Config
	op       string
	memLimit int64
	maxDepth int
	lineScan *securityValidator
	dec      *jsonlDecoder
}

// newJSONLScanLoop resolves the effective limits once per stream call. PERF: one decoder per stream call —
// the fast line parser's key cache amortizes across lines (rebuilt per segment by the segmented engine).
func newJSONLScanLoop(op string, opts *Config) *jsonlScanLoop {
	return &jsonlScanLoop{
		opts:     opts,
		op:       op,
		memLimit: jsonlMemLimit(opts),
		maxDepth: jsonlMaxDepth(opts),
		lineScan: newJSONLLineValidator(opts),
		dec:      newJSONLDecoder(opts.PreserveNumbers),
	}
}

// newScanner wires a Scanner with the family's shared buffer/token limits (jsonlScanLimits).
func (g *jsonlScanLoop) newScanner(reader io.Reader) *bufio.Scanner {
	bufSize, maxToken := jsonlScanLimits(g.opts)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, bufSize), maxToken)
	return scanner
}

// next gates one scanned line through the shared pipeline and decodes it in one pass
// (prepareAndDecodeJSONLLine — the structure/UTF-8 gates ride the parser's walk).
// skip=true reports a line the callback must not see (blank, comment, or a downgraded
// gate/scan/decode failure); a non-nil err aborts the stream.
func (g *jsonlScanLoop) next(line []byte, lineNum int, totalBytes *int64) (data any, skip bool, err error) {
	data, status, perr := prepareAndDecodeJSONLLine(line, lineNum, totalBytes, g.memLimit, g.maxDepth, g.op, g.lineScan, g.opts, g.dec)
	if perr != nil {
		return nil, false, perr
	}
	if status == jsonlLineSkip {
		return nil, true, nil
	}
	return data, false, nil
}

// streamJSONLCore is StreamJSONL's scan loop without the entry guards
// (nil-reader check, panic net, governance, operation count):
// the segmented file engine runs the core once per segment
// while those guards must run ONCE for the whole call.
// baseLine is the count of lines already scanned by earlier segments — callback line numbers stay continuous across segments,
// counting blank/comment lines the callbacks never see.
// Returns the ABSOLUTE final line number (baseLine + lines scanned here, including the line that errored) so the caller can chain the next segment's baseLine.
// opts must be resolved and validated; reader must be non-nil; the caller owns governance.
func streamJSONLCore(reader io.Reader, baseLine int, fn func(lineNum int, item *IterableValue) error, opts *Config) (int, error) {
	gate := newJSONLScanLoop("stream_jsonl", opts)
	scanner := gate.newScanner(reader)

	lineNum := baseLine
	var totalBytes int64

	for scanner.Scan() {
		lineNum++

		data, skip, lerr := gate.next(scanner.Bytes(), lineNum, &totalBytes)
		if lerr != nil {
			return lineNum, lerr
		}
		if skip {
			continue
		}

		// Create IterableValue and call user callback. Plain construction, NOT the pool:
		// this engine never returns the value (StreamJSONL items may be retained past the
		// callback — CollectJSONL/FilterJSONL do exactly that), so a pool draw here would be
		// a one-way drain that only starves the Foreach walkers' pool hit rate.
		item := &IterableValue{data: data}
		if ferr := fn(lineNum, item); ferr != nil {
			if errors.Is(ferr, errBreak) {
				return lineNum, nil // Clean stop
			}
			return lineNum, ferr
		}
	}

	if serr := scanner.Err(); serr != nil {
		return lineNum, wrapJSONLScannerError("stream_jsonl", serr)
	}

	return lineNum, nil
}

// StreamJSONLParallel processes JSONL data in parallel with multiple workers.
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	err = processor.StreamJSONLParallel(reader, 4, func(lineNum int, item *json.IterableValue) error {
//		// Process each item in parallel
//		return nil
//	})
func (p *Processor) StreamJSONLParallel(reader io.Reader, workers int, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return p.StreamJSONLParallelWithContext(context.Background(), reader, workers, fn, cfg...)
}

// StreamJSONLParallelWithContext processes JSONL data in parallel, with context support for cancellation.
// Workers and the scanner goroutine respect context cancellation: cancellation unblocks the feed's channel sends and the workers' between-item checks,
// but cannot preempt a callback (or the scanner) blocked mid-read — such a call still holds open until that call returns.
//
// The feed goroutine scans, gates (size/memory/depth), and clones each line; the per-line DECODE runs in the workers,
// so decode-dominated workloads scale with the worker count. fn MUST be safe for concurrent use —
// it runs on the worker goroutines. Callback invocation order across lines is unspecified; line numbers stay monotonic per line.
//
// ERROR WINDOW (parallel-engine disclosure): when the feed loop decides on an error (memory limit, depth gate, parse error) or the context cancels,
// up to workers*2 buffered jobs plus the jobs in worker hands (≤ 3×workers lines total) may STILL be decoded and passed to fn —
// "no callbacks after the error decision" holds for the serial engine, not this one. The returned error is unaffected;
// only side effects inside fn must tolerate those in-flight lines.
//
// CONCURRENCY GOVERNANCE:
// the scanner goroutine holds ONE governed slot for the whole run (workers register nothing),
// so a callback invoking Get/Set/Delete (any governed operation)
// on the SAME processor acquires a second slot and fails with ErrConcurrencyLimit once MaxConcurrency slots are exhausted by the stream itself —
// relevant only on processors with a small explicit MaxConcurrency (the default is 50).
//
// Example:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
//	defer cancel()
//	err := processor.StreamJSONLParallelWithContext(ctx, reader, 4, func(lineNum int, item *json.IterableValue) error {
//	 return nil
//	})
//
// The optional trailing Config overrides the processor's JSONL settings for this call only; omitted,
// the baked configuration applies.
func (p *Processor) StreamJSONLParallelWithContext(ctx context.Context, reader io.Reader, workers int, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	// The in-flight slot is held by this (scanner) goroutine for the whole run; worker
	// goroutines do not register separately (see runJSONLOp).
	return p.runJSONLOp("stream_jsonl_parallel", "jsonl parallel coordination", reader, cfg, func(opts *Config) error {
		_, err := streamJSONLParallelCore(ctx, reader, workers, 0, fn, opts)
		return err
	})
}

// streamJSONLParallelCore is StreamJSONLParallelWithContext's engine without the entry guards
// (nil-reader check, governance, operation count, opts resolution):
// the segmented parallel file engine runs the core once per segment
// while those guards must run ONCE for the whole call.
// baseLine and the return mirror streamJSONLCore — the ABSOLUTE final line number,
// counting blank/comment lines the callbacks never see. opts must be resolved and validated; reader non-nil;
// the caller owns governance.
func streamJSONLParallelCore(ctx context.Context, reader io.Reader, workers int, baseLine int, fn func(lineNum int, item *IterableValue) error, opts *Config) (linesScanned int, retErr error) {
	// A nil ctx panics at every ctx.Done() evaluation below (feed select, worker select,
	// post-join selection). Normalize once at entry so a public StreamJSONLParallelWithContext(nil, …)
	// call degrades to untracked parallel behavior instead of surfacing as a misleading
	// "jsonl parallel stream panicked" error (mirrors forEachParallel's entry normalization).
	if ctx == nil {
		ctx = context.Background()
	}
	if workers <= 0 {
		// Honor Config.JSONLWorkers. resolveJSONLOptions has validated it into [1,64] already; 4
		// remains the fallback for a zero-value options struct.
		workers = opts.JSONLWorkers
		if workers <= 0 {
			workers = 4
		}
	}
	// Clamp the explicit argument — workers sizes make(chan job, workers*2) and spawns one
	// goroutine each, so an unbounded value allocates O(workers) memory up front (1e8 → ~4.8GB
	// before the first line). Same bound as Config.Validate's JSONLWorkers clamp.
	const jsonlWorkersCap = 64
	if workers > jsonlWorkersCap {
		workers = jsonlWorkersCap
	}

	// Job structure for parallel processing: raw line bytes — the decode runs
	// in the worker so N workers parallelize the parse, not just the callback.
	// DISPATCH GRANULARITY IS A PINNED SEMANTIC, not a tunable (fast-line
	// finding): lines within one handoff unit run on ONE worker sequentially,
	// and contract tests require genuinely concurrent per-line callbacks
	// (TestAD002_P1_O2_ParallelBreakDoesNotSwallowErrors blocks line 1 until
	// line 2 is in-flight on another worker). Batching the handoff — however
	// attractive the per-line channel/select cost looks in profiles —
	// serializes intra-batch lines and deadlocks such tests; reverted after
	// exactly that failure.
	type job struct {
		lineNum int
		line    []byte
	}

	jobs := make(chan job, workers*2)

	// PERFORMANCE: snapshot Done() once. The untracked API (StreamJSONLParallel
	// without a ctx) runs on context.Background, whose Done() returns nil — a
	// nil channel is never ready, so the per-line non-blocking probes below can
	// skip the select entirely instead of paying a selectgo call per line in
	// both the feed and every worker. A live ctx keeps the identical probes.
	done := ctx.Done()

	// aborted is closed when a worker dies (panic recovery — the recover defer returns
	// the goroutine without consuming another job, unlike the error path which loops back
	// and unblocks the feed). Without it, feed could sit blocked on a full buffer with no
	// receivers while ctx is Background and never return — a permanent deadlock that also leaks
	// the governed slot.
	aborted := make(chan struct{})
	var abortOnce sync.Once

	// Error handling
	var firstErr atomic.Pointer[error]
	var errCount atomic.Int32
	// stopRequested carries the consumer's item.Break() signal separately from errCount: Break
	// only sets this flag; errCount is reserved for real errors, so firstErr survives.
	var stopRequested atomic.Bool
	// droppedLines counts buffered jobs a worker discarded on its ctx.Done check — the deferred
	// error selection distinguishes "cancellation dropped work" (report ctx.Err) from "the
	// cancellation fired after every job was consumed and all workers had exited" (report nil).
	var droppedLines atomic.Int64
	var wg sync.WaitGroup

	// Feed jobs — respect context cancellation during scan.
	// SAFETY (ordering): all fallible setup precedes the worker spawn below. The only statement
	// between the spawn loop and the join defer further down is `cancelled := false`, which
	// cannot panic — a panic in that window would unwind into runJSONLOp's recover (governance
	// slot released) while every worker stays blocked on `range jobs` forever: a per-call
	// goroutine leak with no recovery path.
	lineNum := baseLine
	parBufSize, parMaxToken := jsonlScanLimits(opts)
	// Total-bytes cap and depth cap via the shared helpers. The feed loop parses each line
	// before dispatching to workers, so the depth check belongs here (the overflow would happen
	// in this goroutine).
	memLimit := jsonlMemLimit(opts)
	var totalBytes int64
	maxDepth := jsonlMaxDepth(opts)
	lineScan := newJSONLLineValidator(opts)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, parBufSize), parMaxToken)

	// Start workers
	for range workers {
		wg.Go(func() {
			// PERF: one decoder per worker — FastLineParser is not safe for
			// concurrent use, and worker-local key caches need no locking.
			dec := newJSONLDecoder(opts.PreserveNumbers)
			// SAFETY: a panic inside the user callback (or any unexpected panic) must
			// not tear down the process; convert it to an error reported to the caller.
			defer func() {
				if r := recover(); r != nil {
					// Unblock the feed before anything else: this goroutine is
					// about to exit without re-entering `for job := range jobs`.
					// If every worker dies this way with a full
					// buffer, only this close can release the feed's send.
					abortOnce.Do(func() { close(aborted) })
					if errCount.CompareAndSwap(0, 1) {
						e := callbackPanic("jsonl worker", r)
						firstErr.Store(&e)
					} else {
						// This panic lost the first-error race to a concurrent worker error and is
						// deliberately NOT overwritten (first-error-wins). A callback panic is
						// typically the more interesting signal (a bug in fn), so it is logged
						// redacted rather than dropped silently — the same discipline the join
						// defer below applies to a worker error superseded by the feed's choice.
						slog.Error("jsonl worker panic superseded by a concurrent worker error",
							slog.String("error", sanitizeError(callbackPanic("jsonl worker", r))))
					}
				}
			}()
			for job := range jobs {
				// Check context cancellation in workers
				if done != nil {
					select {
					case <-done:
						// The buffered job is dropped unprocessed — count it (see droppedLines).
						droppedLines.Add(1)
						return
					default:
					}
				}
				if errCount.Load() > 0 || stopRequested.Load() {
					// Another worker hit an error or the consumer requested a break. Exit
					// immediately instead of `continue` -ing to drain the rest of the (bounded)
					// jobs channel performing no useful work. The feed loop breaks
					// on errCount/stopRequested and closes(jobs), so other workers still
					// range-out cleanly; the worker's wg.Done runs on this return.
					return
				}
				// Decode moved from the feed so N workers parallelize the parse; opts
				// is read-only after goroutine spawn.
				data, derr := dec.decodeLine(job.line)
				if derr != nil {
					if opts.JSONLContinueOnErr {
						continue
					}
					if errCount.CompareAndSwap(0, 1) {
						e := fmt.Errorf("line %d: %w", job.lineNum, derr)
						firstErr.Store(&e)
					}
					// Exit via the next loop-top flag check — receive-preceded
					// like every non-panic exit, so a feed blocked on a full
					// jobs channel always gets one more receive to unblock.
					continue
				}
				// Plain construction, NOT the pool — same one-way-retention contract as the
				// serial engine above (and workers can never satisfy the single-putter
				// invariant anyway).
				item := &IterableValue{data: data}
				if jobErr := fn(job.lineNum, item); jobErr != nil {
					if errors.Is(jobErr, errBreak) {
						// Clean stop: signal the feed loop and other workers, mirroring serial
						// StreamJSONL where errBreak maps to a nil return. Set ONLY
						// the stop flag.
						stopRequested.Store(true)
					} else if errCount.CompareAndSwap(0, 1) {
						firstErr.Store(&jobErr)
					}
				}
			}
		})
	}

	// cancelled records that THIS call's feed exited via ctx.Done (top-of-loop or send-select) —
	// one input to the deferred "did the cancellation actually drop work" decision below.
	cancelled := false

	// close(jobs) and wg.Wait() run on EVERY exit path — including a panic in the feed loop
	// below (it has no recover, unlike the workers). The wait must also happen BEFORE firstErr
	// is read (workers publish their error before wg.Done), so the post-loop error selection
	// lives in this defer with the priority — worker error > scanner error > ctx cancellation —
	// never overriding a more specific error the body already chose to return.
	defer func() {
		linesScanned = lineNum
		close(jobs)
		wg.Wait()
		if retErr != nil {
			// A body-chosen error (scanner/ctx/validation) wins the priority contest over a
			// worker-recorded firstErr, but the recorded error must never be SILENTLY dropped:
			// it can be a callbackPanic("jsonl worker", …) raised during the drain window while
			// workers were still invoking fn (panic values can embed document fragments). Log
			// it redacted — the same discipline the parallel iterator's post-join selection
			// applies to its superseded recorded error.
			if storedErr := firstErr.Load(); storedErr != nil {
				slog.Error("jsonl worker error superseded by the feed-selected error", slog.String("error", sanitizeError(*storedErr)))
			}
			return
		}
		if storedErr := firstErr.Load(); storedErr != nil {
			retErr = *storedErr
			return
		}
		if serr := scanner.Err(); serr != nil {
			retErr = wrapJSONLScannerError("stream_jsonl_parallel", serr)
			return
		}
		// A clean Break (stopRequested) must win over a concurrent ctx cancellation here: Break's
		// documented contract is "stop with nil error", and a caller that cancels
		// from inside its callback before returning Break would otherwise see context.Canceled
		// replace the clean stop (and abort a segmented walk as an error).
		if stopRequested.Load() {
			return
		}
		// Report the cancellation only when it actually affected work: the feed loop exited via
		// ctx.Done (cancelled), or a worker discarded a buffered job (dropped > 0). A
		// cancellation firing after every job was consumed and all workers had exited drops
		// nothing — the former unconditional ctx.Err() replaced a fully successful stream with
		// context.Canceled. Post-EOF cancellation while buffered jobs drain still
		// reports: the workers' ctx.Done check drops those lines and increments the counter.
		if cancelled || droppedLines.Load() > 0 {
			retErr = ctx.Err()
		}
	}()

	// SAFETY (parity with StreamJSONL / StreamJSONLChunked): the feed loop runs library code
	// (depth checks, line cloning) on this goroutine — an unexpected panic there must not crash
	// the caller. Registered after the defer above, so during unwinding this recover runs FIRST
	// and sets retErr; that defer then still runs (close(jobs), wg.Wait) and skips its own error
	// selection because retErr is already set.
	defer func() {
		if r := recover(); r != nil {
			retErr = callbackPanic("jsonl parallel stream", r)
		}
	}()

feedLoop:
	for scanner.Scan() {
		// Check context on each iteration
		if done != nil {
			select {
			case <-done:
				cancelled = true
				break feedLoop
			default:
			}
		}

		lineNum++

		line := scanner.Bytes()

		// Shared pre-decode pipeline: skip filter → memory charge → depth gate
		// (close(jobs)+wg.Wait() run via the defers on return).
		status, perr := prepareJSONLLine(line, lineNum, &totalBytes, memLimit, maxDepth, "stream_jsonl_parallel", lineScan, opts)
		if perr != nil {
			return 0, perr
		}
		if status == jsonlLineSkip {
			continue
		}

		// Check if error occurred before sending — BEFORE the line clone: an aborted/errored
		// feed previously paid the (up to 1MB) clone only to drop it.
		if errCount.Load() > 0 || stopRequested.Load() {
			break
		}

		// bytes.Clone: scanner.Bytes() is invalidated by the next Scan while workers consume
		// asynchronously. Deliberately not sync.Pool — clones dropped on abort/ctx paths would
		// never return to the pool.
		lineCopy := bytes.Clone(line)

		// Select on ctx.Done() when sending to jobs channel
		// to prevent blocking if all workers are busy and context is cancelled.
		// The aborted case releases the feed when a worker panic took the last
		// receiver away — with ctx == Background the other two
		// cases could otherwise block forever.
		select {
		case jobs <- job{lineNum: lineNum, line: lineCopy}:
		case <-aborted:
			break feedLoop
		case <-ctx.Done():
			cancelled = true
			break feedLoop
		}
	}

	// Feed loop complete (normal end, ctx cancellation, or worker error).
	// close(jobs), wg.Wait(), and the error selection (firstErr > scanner
	// error > ctx.Err) run in the defer registered above — the wait must
	// precede reading firstErr, and the deferred form also covers a panic
	// in this feed loop. linesScanned is likewise set by that defer (the
	// zero below is always overwritten).
	return 0, nil
}

// StreamJSONLChunked processes JSONL data in memory-efficient chunks of a configurable size.
//
// ITEM LIFETIME: every *IterableValue handed to fn is returned to an internal pool, as soon as the callback returns —
// item.GetData() and field accessors are invalid AFTER fn returns, and a chunk must not be retained past the callback.
// This is the OPPOSITE of StreamJSONL / StreamJSONLParallel / CollectJSONL, which never recycle items (retaining those is safe).
// Copy out any data you need inside the callback:
//
//	err := processor.StreamJSONLChunked(reader, 1000, func(chunk []*IterableValue) error {
//	 for _, item := range chunk {
//	  rows = append(rows, item.GetString("id", "")) // copy BEFORE returning
//	 }
//	 return nil
//	})
//
// Returning item.Break() from fn stops iteration cleanly (nil error), at the end of the current chunk —
// same contract as the serial and parallel engines.
//
// CONCURRENCY GOVERNANCE: the whole stream holds ONE governed slot for its entire run,
// so a callback invoking Get/Set/Delete (any governed operation)
// on the SAME processor acquires a second slot and fails with ErrConcurrencyLimit once MaxConcurrency slots are exhausted by the stream itself —
// relevant only on processors with a small explicit MaxConcurrency (the default is 50).
//
// The optional trailing Config overrides the processor's JSONL settings for this call only; omitted,
// the baked configuration applies.
func (p *Processor) StreamJSONLChunked(reader io.Reader, chunkSize int, fn func(chunk []*IterableValue) error, cfg ...Config) (err error) {
	// Shared preamble (runJSONLOp): nil-reader rejection, panic net (registered before the
	// governance acquire so endGovernedOp unwinds first — defers run LIFO), whole-stream
	// governance, one operation count, per-call JSONL options.
	return p.runJSONLOp("stream_jsonl_chunked", "jsonl chunk callback", reader, cfg, func(opts *Config) error {

		if chunkSize <= 0 {
			// JSONLChunkSize is the documented knob: only an explicitly set, positive per-call value
			// overrides the 1000-line default. The raw cfg guard matters — Validate clamps an unset
			// (0) field up to the [100,10000] floor, so reading opts alone would silently shrink
			// the chunk to 100 for hand-rolled zero-valued Configs.
			if len(cfg) > 0 && cfg[0].JSONLChunkSize > 0 {
				chunkSize = opts.JSONLChunkSize
			}
			if chunkSize <= 0 {
				chunkSize = 1000
			}
		}
		// Clamp an EXPLICIT chunkSize to the JSONLChunkSize ceiling: a huge explicit value was the
		// memory-amplification bypass (decoded maps inflate ~3-5x the raw bytes and stay resident
		// until the chunk fills, so the JSONLMaxMemory gate on RAW bytes fires far too late).
		// The FLOOR stays open — small explicit chunks (1-2 lines) are legitimate low-latency
		// flush patterns and are pinned by tests.
		if chunkSize > 10000 {
			chunkSize = 10000
		}

		var chunk []*IterableValue
		// Return any accumulated pool objects on every return path, including the early-return error
		// paths below (memory limit, nesting, parse, scanner). The flush points reset chunk
		// after returning their objects, so this defer only fires when we bail out
		// with a partially filled chunk.
		defer func() {
			releaseIterableValues(chunk)
		}()

		// Shared scan-loop wiring (jsonlScanLoop) — same limits/validator/decoder/gate as the
		// serial core.
		gate := newJSONLScanLoop("stream_jsonl_chunked", opts)
		scanner := gate.newScanner(reader)

		lineNum := 0
		var totalBytes int64

		for scanner.Scan() {
			lineNum++

			data, skip, lerr := gate.next(scanner.Bytes(), lineNum, &totalBytes)
			if lerr != nil {
				return lerr
			}
			if skip {
				continue
			}

			item := newIterableValue(data)
			chunk = append(chunk, item)

			if len(chunk) >= chunkSize {
				if err := fn(chunk); err != nil {
					releaseIterableValues(chunk)
					chunk = chunk[:0]
					// Map errBreak to a clean stop like the serial and parallel engines.
					if errors.Is(err, errBreak) {
						return nil
					}
					return err
				}
				releaseIterableValues(chunk)
				chunk = chunk[:0]
			}
		}

		if err := scanner.Err(); err != nil {
			return wrapJSONLScannerError("stream_jsonl_chunked", err)
		}

		// Process remaining chunk
		if len(chunk) > 0 {
			if err := fn(chunk); err != nil {
				releaseIterableValues(chunk)
				chunk = chunk[:0]
				// Map errBreak to a clean stop exactly like the full-chunk flush above:
				// Break from the trailing partial chunk must honor the same contract
				// documented at StreamJSONLChunked (and the serial/parallel engines).
				if errors.Is(err, errBreak) {
					return nil
				}
				return err
			}
			releaseIterableValues(chunk)
			chunk = chunk[:0]
		}

		return nil
	})
}

// ForeachJSONL iterates over JSONL data with IterableValue callback (similar to Foreach)
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	err = processor.ForeachJSONL(reader, func(lineNum int, item *json.IterableValue) error {
//		fmt.Printf("Line: %d, Value: %v\n", lineNum, item.GetData())
//		return nil
//	})
//
// The optional trailing Config is forwarded to StreamJSONL (per-call override of the processor's JSONL settings).
func (p *Processor) ForeachJSONL(reader io.Reader, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	if err := p.checkClosed(); err != nil {
		return err
	}

	return p.StreamJSONL(reader, fn, cfg...)
}

// MapJSONL maps JSONL data into a new format using a mapping function
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	result, err := processor.MapJSONL(reader, func(lineNum int, item *json.IterableValue) (any, error) {
//		// Transform each item
//		return map[string]any{
//			"name": item.GetString("name"),
//			"age": item.GetInt("age"),
//		}, nil
//	})
//
// The optional trailing Config is forwarded to StreamJSONL (per-call override of the processor's JSONL settings).
func (p *Processor) MapJSONL(reader io.Reader, fn func(lineNum int, item *IterableValue) (any, error), cfg ...Config) ([]any, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	var results []any

	err := p.StreamJSONL(reader, func(lineNum int, item *IterableValue) error {
		value, err := fn(lineNum, item)
		if err != nil {
			return err
		}
		results = append(results, value)
		return nil
	}, cfg...)

	if err != nil {
		return nil, err
	}

	return results, nil
}

// ReduceJSONL reduces JSONL data to a single aggregated result using a reducer function.
// The accumulator starts with the initial value and is updated by the reducer function.
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	totalAge, err := processor.ReduceJSONL(reader, 0, func(acc any, item *json.IterableValue) any {
//		return acc.(int64) + int64(item.GetInt("age"))
//	})
//
// The optional trailing Config is forwarded to StreamJSONL (per-call override of the processor's JSONL settings).
func (p *Processor) ReduceJSONL(reader io.Reader, initial any, fn func(acc any, item *IterableValue) any, cfg ...Config) (any, error) {
	if err := p.checkClosed(); err != nil {
		return initial, err
	}

	acc := initial

	err := p.StreamJSONL(reader, func(_ int, item *IterableValue) error {
		acc = fn(acc, item)
		return nil
	}, cfg...)

	if err != nil {
		return initial, err
	}

	return acc, nil
}

// FilterJSONL filters JSONL data based on a predicate function
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	adults, err := processor.FilterJSONL(reader, func(item *json.IterableValue) bool {
//		return item.GetInt("age") >= 18
//	})
//
// The optional trailing Config is forwarded to StreamJSONL (per-call override of the processor's JSONL settings).
func (p *Processor) FilterJSONL(reader io.Reader, predicate func(item *IterableValue) bool, cfg ...Config) ([]*IterableValue, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	var results []*IterableValue

	err := p.StreamJSONL(reader, func(_ int, item *IterableValue) error {
		if predicate(item) {
			results = append(results, item)
		}
		return nil
	}, cfg...)

	if err != nil {
		return nil, err
	}

	return results, nil
}

// StreamJSONLFile streams JSONL data from a file with IterableValue callback.
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	err = processor.StreamJSONLFile("data.jsonl", func(lineNum int, item *json.IterableValue) error {
//		fmt.Printf("Line %d: %v\n", lineNum, item.GetData())
//		return nil
//	})
//
// The optional trailing Config is forwarded to StreamJSONL (per-call override of the processor's JSONL settings).
//
// Unlike the document file APIs, the whole-file MaxJSONSize gate does NOT apply here: the input bound is the streaming JSONLMaxMemory budget,
// so a file larger than MaxJSONSize needs no MaxJSONSize raise.
//
// ERROR SHAPE: file OPEN failures are wrapped as plain errors (jsonlFileError — static, path-free
// text; NOT *JsonsError, so errors.As(*JsonsError) and Op-based matching do not work on them, unlike
// LoadFromFile and the document-path family). The raw *fs.PathError stays reachable via errors.As.
// Path VALIDATION failures are *JsonsError ("validate_file_path"/allowlist, ErrSecurityViolation),
// and pass through untouched, so errors.As works on them. Same split for the segmented file engines.
func (p *Processor) StreamJSONLFile(filename string, fn func(lineNum int, item *IterableValue) error, cfg ...Config) (err error) {
	// SAFETY: recover from the very first statement — a panic in path validation, symlink
	// resolution or the open itself must surface as an error, never crash the caller
	// (family contract; StreamJSONL registers the same guard at its entry).
	defer func() {
		if r := recover(); r != nil {
			// The net covers the WHOLE file window (path validation, symlink resolution,
			// open, Stat, callback) — the label names the window, not just the callback.
			err = callbackPanic("jsonl file stream", r)
		}
	}()
	if err := p.checkClosed(); err != nil {
		return err
	}

	// SECURITY: Validate file path to prevent path traversal attacks; cfg is forwarded
	// so a per-call AllowedFileDirs override applies here too. validateJSONLStreamPath keeps
	// every step of validateFilePath EXCEPT the whole-file size gate (see its comment).
	// Validate → resolve symlinks → revalidate → open the resolved string — shared
	// implementation (see openJSONLFileStream), so a leaf swapped between symlink resolution
	// and the open cannot redirect it past every check.
	file, err := p.openJSONLFileStream(filename, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }() // best-effort cleanup

	return p.StreamJSONL(file, fn, cfg...)
}

// CollectJSONL collects all JSONL items into a slice
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	items, err := processor.CollectJSONL(reader)
//	for _, item := range items {
//		fmt.Println(item.GetString("name"))
//	}
//
// The optional trailing Config is forwarded to StreamJSONL (per-call override of the processor's JSONL settings).
func (p *Processor) CollectJSONL(reader io.Reader, cfg ...Config) ([]*IterableValue, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}

	var items []*IterableValue

	err := p.StreamJSONL(reader, func(_ int, item *IterableValue) error {
		items = append(items, item)
		return nil
	}, cfg...)

	if err != nil {
		return nil, err
	}

	return items, nil
}

// FirstJSONL returns the first JSONL item that matches a predicate
//
// Example:
//
//	processor, err := json.New()
//	if err != nil {
//		return err
//	}
//	defer processor.Close()
//
//	user, found, err := processor.FirstJSONL(reader, func(item *json.IterableValue) bool {
//		return item.GetString("name") == "Alice"
//	})
//
// The optional trailing Config is forwarded to StreamJSONL (per-call override of the processor's JSONL settings).
func (p *Processor) FirstJSONL(reader io.Reader, predicate func(item *IterableValue) bool, cfg ...Config) (*IterableValue, bool, error) {
	if err := p.checkClosed(); err != nil {
		return nil, false, err
	}

	var result *IterableValue
	found := false

	err := p.StreamJSONL(reader, func(_ int, item *IterableValue) error {
		if predicate(item) {
			result = item
			found = true
			return errBreak
		}
		return nil
	}, cfg...)

	if err != nil {
		return nil, false, err
	}

	return result, found, nil
}

// ============================================================================ Package-level JSONL wrappers (dual-layer design) Delegate to a processor for convenience.
// Each accepts an optional trailing Config: when omitted it uses the default processor (behavior unchanged);
// when supplied it selects a config-cached processor whose baked-in JSONL settings (workers, buffer/line sizes, memory limits) reflect cfg.
// Explicit parameters (e.g. StreamJSONLParallel's workers) still take precedence over cfg fields.
// The Processor methods these wrap also accept their own trailing Config;
// the package level keeps the baked-processor route because it reuses the config-keyed processor cache across repeated calls.
// Contrast ParseJSONL/ToJSONL/StreamLinesInto, which ALSO forward cfg to the Processor method —
// those functions apply cfg on both layers.
// ============================================================================

// StreamJSONL streams JSONL data from a reader with IterableValue callback support.
//
// Example:
//
//	err := json.StreamJSONL(reader, func(lineNum int, item *json.IterableValue) error {
//		name := item.GetString("name")
//		fmt.Printf("Line %d: name=%s\n", lineNum, name)
//		return nil // continue processing
//	})
func StreamJSONL(reader io.Reader, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		return p.StreamJSONL(reader, fn, cfg...)
	})
}

// StreamJSONLParallel processes JSONL data in parallel with multiple workers.
//
// Example:
//
//	err := json.StreamJSONLParallel(reader, 4, func(lineNum int, item *json.IterableValue) error {
//		// Process each item in parallel
//		return nil
//	})
func StreamJSONLParallel(reader io.Reader, workers int, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		return p.StreamJSONLParallel(reader, workers, fn, cfg...)
	})
}

// StreamJSONLParallelWithContext processes JSONL data in parallel, with context support for cancellation.
// See Processor.StreamJSONLParallelWithContext for details.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: a line is not valid JSON
// - ErrSizeLimit: a line exceeds JSONLMaxLineSize, a container exceeds MaxObjectKeys/MaxArrayElements, or total input exceeds the size cap
// - ErrDepthLimit: a line exceeds the nesting cap
// - ErrSecurityViolation: JSONLLineSecurityScan is enabled and a line fails the pattern scan
// - ctx.Err() (e.g. context.Canceled): the context is cancelled
// - any error returned by fn
func StreamJSONLParallelWithContext(ctx context.Context, reader io.Reader, workers int, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		return p.StreamJSONLParallelWithContext(ctx, reader, workers, fn, cfg...)
	})
}

// StreamJSONLChunked processes JSONL data in chunks for memory-efficient processing.
//
// Example:
//
//	err := json.StreamJSONLChunked(reader, 1000, func(chunk []*json.IterableValue) error {
//		// Process chunk of 1000 items
//		return nil
//	})
func StreamJSONLChunked(reader io.Reader, chunkSize int, fn func(chunk []*IterableValue) error, cfg ...Config) error {
	return withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		return p.StreamJSONLChunked(reader, chunkSize, fn, cfg...)
	})
}

// ForeachJSONL iterates over JSONL data with IterableValue callback.
//
// Example:
//
//	err := json.ForeachJSONL(reader, func(lineNum int, item *json.IterableValue) error {
//		fmt.Printf("Line: %d, Value: %v\n", lineNum, item.GetData())
//		return nil
//	})
func ForeachJSONL(reader io.Reader, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		return p.ForeachJSONL(reader, fn, cfg...)
	})
}

// MapJSONL maps JSONL data into a new format using a mapping function.
//
// Example:
//
//	result, err := json.MapJSONL(reader, func(lineNum int, item *json.IterableValue) (any, error) {
//		return map[string]any{
//			"name": item.GetString("name"),
//			"age": item.GetInt("age"),
//		}, nil
//	})
func MapJSONL(reader io.Reader, fn func(lineNum int, item *IterableValue) (any, error), cfg ...Config) ([]any, error) {
	return withLeasedProcessorForCfgValue(cfg, func(p *Processor) ([]any, error) {
		return p.MapJSONL(reader, fn, cfg...)
	})
}

// ReduceJSONL reduces JSONL data to a single aggregated result using a reducer function.
// On error the initial accumulator is returned unchanged.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: a line is not valid JSON
// - ErrSizeLimit: a line exceeds JSONLMaxLineSize, a container exceeds MaxObjectKeys/MaxArrayElements, or total input exceeds the size cap
// - ErrDepthLimit: a line exceeds the nesting cap
//
// Example:
//
//	totalAge, err := json.ReduceJSONL(reader, 0, func(acc any, item *json.IterableValue) any {
//		return acc.(int64) + int64(item.GetInt("age"))
//	})
func ReduceJSONL(reader io.Reader, initial any, fn func(acc any, item *IterableValue) any, cfg ...Config) (any, error) {
	// Note: ReduceJSONL must return the initial accumulator on error (not the zero value),
	// so the error mapping happens inside fn.
	return withLeasedProcessorForCfgValue(cfg, func(p *Processor) (any, error) {
		res, err := p.ReduceJSONL(reader, initial, fn, cfg...)
		if err != nil {
			return initial, err
		}
		return res, nil
	})
}

// FilterJSONL filters JSONL data based on a predicate function.
//
// Example:
//
//	adults, err := json.FilterJSONL(reader, func(item *json.IterableValue) bool {
//		return item.GetInt("age") >= 18
//	})
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: a line is not valid JSON
// - ErrSizeLimit: a line exceeds JSONLMaxLineSize, a container exceeds MaxObjectKeys/MaxArrayElements, or total input exceeds the size cap
// - ErrDepthLimit: a line exceeds the nesting cap
func FilterJSONL(reader io.Reader, predicate func(item *IterableValue) bool, cfg ...Config) ([]*IterableValue, error) {
	return withLeasedProcessorForCfgValue(cfg, func(p *Processor) ([]*IterableValue, error) {
		return p.FilterJSONL(reader, predicate, cfg...)
	})
}

// StreamJSONLFile streams JSONL data from a file with IterableValue callback.
//
// Example:
//
//	err := json.StreamJSONLFile("data.jsonl", func(lineNum int, item *json.IterableValue) error {
//		fmt.Printf("Line %d: %v\n", lineNum, item.GetData())
//		return nil
//	})
func StreamJSONLFile(filename string, fn func(lineNum int, item *IterableValue) error, cfg ...Config) error {
	return withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		return p.StreamJSONLFile(filename, fn, cfg...)
	})
}

// openJSONLFileStream is the shared validated-open of the two direct file-stream entries
// (the method above and runJSONLFileSegmented via openJSONLSegmentTarget): the validator and
// wrap closures were byte-identical hand copies, so a future security-sequence fix (e.g. a
// new re-verification step) landing in only one copy would fork the two file windows
// silently. The recover nets and checkClosed stay at the entries (labels differ).
func (p *Processor) openJSONLFileStream(filename string, cfg []Config) (*os.File, error) {
	return openValidatedFile(filename,
		func(s string) error { return p.validateJSONLStreamPath(s, cfg...) },
		func(e error) error { return &jsonlFileError{msg: "failed to open file", cause: e} })
}

// jsonlFileError carries a JSONL file open/stat failure. SECURITY (CWE-209): the cause is
// either a raw *fs.PathError whose text embeds the symlink-resolved absolute path, or a
// fmt.Errorf chain around ErrSecurityViolation — Error() therefore renders the caller's
// static, path-free msg — the document family parks the cause in JsonsError.Err for the same
// reason, while the JSONL family keeps its plain-error contract (see the ERROR SHAPE notes on
// the file-stream entries). errors.Is/As still reach the cause, so an operator who
// deliberately needs the raw *fs.PathError can errors.As it.
type jsonlFileError struct {
	msg   string
	cause error
}

func (e *jsonlFileError) Error() string { return e.msg }

func (e *jsonlFileError) Unwrap() error { return e.cause }

// CollectJSONL collects all JSONL items into a slice.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: a line is not valid JSON
// - ErrSizeLimit: a line exceeds JSONLMaxLineSize, a container exceeds MaxObjectKeys/MaxArrayElements, or total input exceeds the size cap
// - ErrDepthLimit: a line exceeds the nesting cap
//
// Example:
//
//	items, err := json.CollectJSONL(reader)
//	for _, item := range items {
//		fmt.Println(item.GetString("name"))
//	}
func CollectJSONL(reader io.Reader, cfg ...Config) ([]*IterableValue, error) {
	return withLeasedProcessorForCfgValue(cfg, func(p *Processor) ([]*IterableValue, error) {
		return p.CollectJSONL(reader, cfg...)
	})
}

// FirstJSONL returns the first JSONL item that matches a predicate. found is false when no item matches; that is not an error.
//
// Errors:
// - ErrProcessorClosed: the default processor has been closed
// - ErrInvalidJSON: a line is not valid JSON
// - ErrSizeLimit: a line exceeds JSONLMaxLineSize, a container exceeds MaxObjectKeys/MaxArrayElements, or total input exceeds the size cap
// - ErrDepthLimit: a line exceeds the nesting cap
//
// Example:
//
//	user, found, err := json.FirstJSONL(reader, func(item *json.IterableValue) bool {
//		return item.GetString("name") == "Alice"
//	})
func FirstJSONL(reader io.Reader, predicate func(item *IterableValue) bool, cfg ...Config) (item *IterableValue, found bool, err error) {
	// Note: (v, bool, error) has no (T, error) shape, so the lease helper carries the two
	// extra values through this closure instead.
	err = withLeasedProcessorForCfg(cfg, func(p *Processor) error {
		var ferr error
		item, found, ferr = p.FirstJSONL(reader, predicate, cfg...)
		return ferr
	})
	return item, found, err
}

// withLeasedProcessorForCfg is the shared body of the package-level JSONL wrappers: resolve
// the cfg-keyed cached processor, hold its handout lease for fn's duration, release after.
// Thirteen wrappers (eleven here plus the two segmented file entries) previously hand-copied
// the preamble — a future wrapper missing the release defer would pin the retired processor
// until the eviction fallback timer. Error-shaping wrappers (ReduceJSONL's
// initial-accumulator, FirstJSONL's (v, bool, error)) convert inside their fn; the helpers
// own resolve/lease/release only.
func withLeasedProcessorForCfg(cfg []Config, fn func(p *Processor) error) error {
	p, err := processorForCfg(cfg...)
	if err != nil {
		return err
	}
	defer releaseProcessorLease(p) // drop the config-cache handout lease after the op completes
	return fn(p)
}

// withLeasedProcessorForCfgValue is withLeasedProcessorForCfg's (T, error) variant.
func withLeasedProcessorForCfgValue[T any](cfg []Config, fn func(p *Processor) (T, error)) (T, error) {
	p, err := processorForCfg(cfg...)
	if err != nil {
		var zero T
		return zero, err
	}
	defer releaseProcessorLease(p) // drop the config-cache handout lease after the op completes
	return fn(p)
}
