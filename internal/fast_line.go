package internal

import (
	"math"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// ============================================================================
// FAST JSONL LINE PARSER
// Reflection-free decoder for single complete JSON lines,
// producing the exact same `any` shape json.Unmarshal(line, &any) produces (float64 numbers, string/bool/nil/map[string]any/[]any).
//
// ParseLineAnyPreserving runs the same scan in number-preserving mode: number leaves become leaf(literal) —
// the verbatim bytes a UseNumber decoder keeps — with the identical bail-on-any-doubt contract.
//
// PERFORMANCE: replaces the per-line reflective decode on the JSONL streaming path,
// where profiling showed ~24 allocs/line dominated by stdlib decoder machinery (reflect.unsafe_New at 35.6% of allocation objects on BenchmarkStreamJSONL_100k: 2.4M allocs per 100k lines).
// This parser plus a per-stream key cache brings steady-state lines to single-digit allocations.
//
// CORRECTNESS MODEL: ParseLineAny NEVER returns an error. It returns ok=false — "any doubt whatsoever" —
// and the caller re-decodes the line with json.Unmarshal,
// which then produces the exact stdlib error text
// (trailing junk, leading zeros, 1e999 range errors, raw control characters, bad escapes, ...).
// Parity therefore only has to hold in ONE direction:
// every line this parser accepts must decode to the value stdlib would produce.
// Verified against Go 1.26 stdlib behavior (differential fuzz: FuzzFastLineParity in internal/fuzz_test.go):
// - invalid UTF-8 in raw spans: stdlib COERCES to U+FFFD (no error) —
// this parser bails on invalid spans so stdlib does the coercing;
// - lone UTF-16 surrogates in \u escapes: stdlib emits U+FFFD and does not consume the following bytes — replicated here;
// - "-0": stdlib yields negative zero via ParseFloat — replicated here;
// - ParseFloat underflow/overflow (1e-999 / 1e999): this parser bails and stdlib decides (accepted as 0 / rejected with its own error).
// ============================================================================

const (
	// fastLineKeyCacheMax bounds the per-parser key cache so adversarial streams with unbounded distinct keys cannot grow it without limit;
	// past the cap keys are decoded fresh per line.
	fastLineKeyCacheMax = 4096
	// fastLineKeyMaxLen keeps long keys out of the cache (they would pin their full length for the stream's lifetime).
	fastLineKeyMaxLen = 64
	// fastLineMaxDepth is the recursion bail-out. Unreachable through the JSONL pipeline:
	// prepareJSONLLine gates every line to MaxNestingDepthSecurity (<= 200 after Config clamping) before decode,
	// so this can never contradict stdlib on a real stream.
	fastLineMaxDepth = 500
)

// JSONLGateTrip classifies the first JSONL structure-gate violation the parser hit while
// walking a line whose gates were installed via SetJSONLGates: Depth = container nesting
// exceeded the max, ObjectKeys = a object's pair count exceeded the max, ArrayElements =
// an array's element count exceeded the max, UTF8 = a string span failed UTF-8 validation
// (demoted to a generic bail by the caller — see the gate orchestration contract on
// jsonlDecoder), Generic = the parser bailed for a reason no gate covers.
// The zero value is JSONLGateNone; ParseLineAny clears the trip at entry.
type JSONLGateTrip uint8

const (
	// JSONLGateNone: the line parsed, or no gate violation was seen before a generic bail.
	JSONLGateNone JSONLGateTrip = iota
	// JSONLGateDepth: nesting depth exceeded the installed max (checked at container entry,
	// the same post-increment boundary as file.go's checkLineStructureLimits).
	JSONLGateDepth
	// JSONLGateObjectKeys: an object's parsed pair count exceeded the installed max
	// (the comma-time boundary — pairs > max, identical rejection set to the standalone
	// checker's early comma arm).
	JSONLGateObjectKeys
	// JSONLGateArrayElements: an array's parsed element count exceeded the installed max.
	JSONLGateArrayElements
	// JSONLGateUTF8: a string span failed UTF-8 validation. Callers MUST demote this to
	// the standalone gate pipeline: the historical verdict order runs the structure check
	// over the WHOLE line before the UTF-8 check, so a depth violation after an invalid
	// span must still win — the parser aborts at the invalid span and never sees it.
	JSONLGateUTF8
	// JSONLGateGeneric: the parser bailed for a non-gate reason (bad escape, trailing
	// junk, unterminated string, ...). The caller runs the full standalone pipeline:
	// structure check, UTF-8 check, then the stdlib fallback decode — the exact verdict
	// and error text the unfused pipeline produced.
	JSONLGateGeneric
)

// FastLineParser decodes single complete JSON lines without reflection.
// A parser instance is NOT safe for concurrent use: give each stream — and each parallel worker goroutine —
// its own instance so the key cache stays warm without any locking. Strings in results are always freshly allocated,
// and never alias the input line (serial JSONL paths pass scanner.Bytes(), whose backing buffer is reused by the next Scan).
type FastLineParser struct {
	// keyCache maps decoded object keys to themselves so repeated keys across lines cost one map lookup instead of one string allocation.
	keyCache map[string]string
	// scratch is the escape-decode workspace, reused across lines;
	// its bytes are copied out via string(scratch) before any value escapes the parser.
	scratch []byte
	// numberLeaf, when non-nil, replaces the float64 number production:
	// each grammar-valid number literal is handed to it and its result becomes the leaf value (number-preserved decode —
	// the UseNumber contract keeps the literal bytes verbatim, so no float conversion or range check runs).
	// Literal slices alias the input line; the leaf MUST copy anything it retains. Install via ParseLineAnyPreserving,
	// never write directly.
	numberLeaf func(lit []byte) any
	// JSONL structure gates (SetJSONLGates). The disabled value is math.MaxInt — one
	// compare per container/entry against MaxInt never trips, so the whole-document
	// path (gates never installed) pays a single always-false compare and no branch
	// on an enabled flag. Built only via NewFastLineParser, which sets the sentinel.
	gateMaxDepth         int
	gateMaxObjectKeys    int
	gateMaxArrayElements int
	// gateTrip reports the first gate violation seen during the last ParseLineAny
	// (cleared at entry). Read by the JSONL gate orchestration via JSONLGateTrip();
	// never written outside the gate arms.
	gateTrip JSONLGateTrip
	// gateTripDepth carries the container nesting depth at a JSONLGateDepth trip, for
	// the error message (the standalone checker reports the same value).
	gateTripDepth int
}

// NewFastLineParser returns a parser with warmed-up containers.
func NewFastLineParser() *FastLineParser {
	return &FastLineParser{
		keyCache:             make(map[string]string, 64),
		gateMaxDepth:         math.MaxInt,
		gateMaxObjectKeys:    math.MaxInt,
		gateMaxArrayElements: math.MaxInt,
	}
}

// SetJSONLGates installs the JSONL structure limits the parser enforces during its walk
// (the same caps file.go's checkLineStructureLimits applies): maxDepth at container entry,
// maxObjectKeys per object pair count, maxArrayElements per array element count.
// Values <= 0 resolve to math.MaxInt (gate disabled). Set once per stream by the JSONL
// engines; ParseLineAny clears gateTrip at every call.
func (p *FastLineParser) SetJSONLGates(maxDepth, maxObjectKeys, maxArrayElements int) {
	p.gateMaxDepth = jsonlGateLimit(maxDepth)
	p.gateMaxObjectKeys = jsonlGateLimit(maxObjectKeys)
	p.gateMaxArrayElements = jsonlGateLimit(maxArrayElements)
}

// jsonlGateLimit maps an unset (<= 0) limit to the disabled sentinel.
func jsonlGateLimit(v int) int {
	if v <= 0 {
		return math.MaxInt
	}
	return v
}

// JSONLGateTrip reports the first gate violation hit during the last ParseLineAny:
// JSONLGateNone when the line parsed, a structure kind when a gate tripped, or
// JSONLGateGeneric/JSONLGateUTF8 when the parser bailed for a non-structure reason
// (both demote the caller to the standalone gate pipeline).
func (p *FastLineParser) JSONLGateTrip() JSONLGateTrip { return p.gateTrip }

// JSONLGateDepthValue returns the container nesting depth at the JSONLGateDepth trip of
// the last ParseLineAny — the same value checkLineStructureLimits reports in its error.
func (p *FastLineParser) JSONLGateDepthValue() int { return p.gateTripDepth }

// ParseLineAny decodes line as a single JSON value. ok=false means the parser does not guarantee exact json.Unmarshal-into-any parity for this line,
// or stdlib would reject it — the caller must fall back to json.Unmarshal.
func (p *FastLineParser) ParseLineAny(line []byte) (any, bool) {
	p.gateTrip = JSONLGateNone
	i := skipJSONLineWS(line, 0)
	// Empty / whitespace-only: stdlib errors ("unexpected end of JSON input").
	if i >= len(line) {
		return nil, false
	}
	v, ni, ok := parseFastLineValue(p, line, i, 1)
	if !ok {
		return nil, false
	}
	// Trailing non-whitespace: stdlib errors with its own exact text — bail.
	if skipJSONLineWS(line, ni) != len(line) {
		return nil, false
	}
	return v, true
}

// ParseLineAnyPreserving decodes line as a single JSON value with number preservation: every grammar-valid number literal becomes leaf(literal),
// the exact value encoding/json's UseNumber decoder plus the package's stdlib→Number conversion produces for the same line.
// ok=false keeps its meaning unchanged — any doubt falls back to the stdlib path,
// which then produces the verdict (and error text) callers have always seen.
//
// leaf receives each number literal as a slice aliasing the input line and MUST copy anything it retains (JSONL scanner buffers are reused).
// leaf is installed for this call only; the parser remains unsafe for concurrent use.
func (p *FastLineParser) ParseLineAnyPreserving(line []byte, leaf func([]byte) any) (any, bool) {
	if leaf == nil {
		return nil, false
	}
	p.numberLeaf = leaf
	v, ok := p.ParseLineAny(line)
	p.numberLeaf = nil
	return v, ok
}

// skipJSONLineWS advances past JSON whitespace (space, tab, newline, CR).
func skipJSONLineWS(line []byte, i int) int {
	for i < len(line) {
		switch line[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// parseFastLineValue parses one JSON value starting at line[i]. depth is the container nesting depth (1 at top level).
func parseFastLineValue(p *FastLineParser, line []byte, i int, depth int) (any, int, bool) {
	if depth > fastLineMaxDepth {
		return nil, 0, false
	}
	if i >= len(line) {
		return nil, 0, false
	}
	switch c := line[i]; {
	case c == '{':
		// JSONL depth gate: depth is this container's own nesting level (1 at the root),
		// the same post-increment boundary checkLineStructureLimits compares. Disabled
		// gates carry math.MaxInt, so this compare never trips without installed gates.
		if depth > p.gateMaxDepth {
			p.gateTrip = JSONLGateDepth
			p.gateTripDepth = depth
			return nil, 0, false
		}
		return p.parseFastLineObject(line, i, depth)
	case c == '[':
		if depth > p.gateMaxDepth {
			p.gateTrip = JSONLGateDepth
			p.gateTripDepth = depth
			return nil, 0, false
		}
		return p.parseFastLineArray(line, i, depth)
	case c == '"':
		s, ni, ok := p.parseFastLineString(line, i)
		if !ok {
			return nil, 0, false
		}
		return s, ni, true
	case c == 't':
		if i+4 <= len(line) && string(line[i:i+4]) == "true" {
			return true, i + 4, true
		}
	case c == 'f':
		if i+5 <= len(line) && string(line[i:i+5]) == "false" {
			return false, i + 5, true
		}
	case c == 'n':
		if i+4 <= len(line) && string(line[i:i+4]) == "null" {
			return nil, i + 4, true
		}
	case c == '-' || (c >= '0' && c <= '9'):
		return p.parseFastLineNumber(line, i)
	}
	return nil, 0, false
}

func (p *FastLineParser) parseFastLineObject(line []byte, i int, depth int) (any, int, bool) {
	// line[i] == '{'
	i = skipJSONLineWS(line, i+1)
	if i < len(line) && line[i] == '}' {
		return make(map[string]any), i + 1, true
	}
	m := make(map[string]any)
	// JSONL object-keys gate: pair count, NOT map size (duplicate keys overwrite but each
	// pair counts, matching the standalone checker's commas+1 entries). Trips at
	// pairs == max+1 — the same rejection set as the checker's early comma arm
	// (commas+1 > max). The enabled test is a loop-invariant LOCAL (p.keyCache/p.scratch
	// are written inside the loop, so the field itself cannot be cached in a register);
	// a disabled gate (math.MaxInt sentinel) costs one compare per container and zero
	// per pair.
	checkKeys := p.gateMaxObjectKeys != math.MaxInt
	pairs := 0
	for {
		if i >= len(line) || line[i] != '"' {
			return nil, 0, false
		}
		key, ni, ok := p.parseFastLineKey(line, i)
		if !ok {
			return nil, 0, false
		}
		i = skipJSONLineWS(line, ni)
		if i >= len(line) || line[i] != ':' {
			return nil, 0, false
		}
		i = skipJSONLineWS(line, i+1)
		val, ni, ok := parseFastLineValue(p, line, i, depth+1)
		if !ok {
			return nil, 0, false
		}
		// Duplicate keys: map assignment overwrites — stdlib "last wins" parity.
		m[key] = val
		pairs++
		if checkKeys && pairs > p.gateMaxObjectKeys {
			p.gateTrip = JSONLGateObjectKeys
			return nil, 0, false
		}
		i = skipJSONLineWS(line, ni)
		if i >= len(line) {
			return nil, 0, false
		}
		if line[i] == ',' {
			i = skipJSONLineWS(line, i+1)
			continue
		}
		if line[i] == '}' {
			return m, i + 1, true
		}
		return nil, 0, false
	}
}

func (p *FastLineParser) parseFastLineArray(line []byte, i int, depth int) (any, int, bool) {
	// line[i] == '['
	i = skipJSONLineWS(line, i+1)
	if i < len(line) && line[i] == ']' {
		return []any{}, i + 1, true
	}
	arr := make([]any, 0, 4)
	// JSONL array-elements gate — same loop-invariant-local form as the object gate
	// (see parseFastLineObject's note).
	checkElems := p.gateMaxArrayElements != math.MaxInt
	for {
		val, ni, ok := parseFastLineValue(p, line, i, depth+1)
		if !ok {
			return nil, 0, false
		}
		arr = append(arr, val)
		if checkElems && len(arr) > p.gateMaxArrayElements {
			p.gateTrip = JSONLGateArrayElements
			return nil, 0, false
		}
		i = skipJSONLineWS(line, ni)
		if i >= len(line) {
			return nil, 0, false
		}
		if line[i] == ',' {
			i = skipJSONLineWS(line, i+1)
			continue
		}
		if line[i] == ']' {
			return arr, i + 1, true
		}
		return nil, 0, false
	}
}

// parseFastLineKey parses an object key at line[i] == '"' with the cache: repeated keys across lines cost one zero-allocation map lookup instead of a fresh string.
// Misses decode, allocate once, and are cached when small enough (see fastLineKeyCacheMax / fastLineKeyMaxLen).
func (p *FastLineParser) parseFastLineKey(line []byte, i int) (string, int, bool) {
	cs, ce, ni, escaped, ok := locateFastLineString(line, i)
	if !ok {
		return "", 0, false
	}
	span := line[cs:ce]
	if !escaped {
		// Zero-alloc cache probe: Go optimizes map[string(bytes)] indexing.
		if owned, hit := p.keyCache[string(span)]; hit {
			return owned, ni, true
		}
		if !utf8.Valid(span) {
			p.gateTrip = JSONLGateUTF8
			return "", 0, false // stdlib coerces invalid UTF-8; bail so it does
		}
		key := string(span) // fresh copy — never alias the scanner buffer
		p.cacheFastLineKey(key)
		return key, ni, true
	}
	key, ok := p.decodeFastLineEscaped(span)
	if !ok {
		return "", 0, false
	}
	p.cacheFastLineKey(key)
	return key, ni, true
}

// parseFastLineString parses a string VALUE at line[i] == '"';
// the result is always a freshly allocated string (never aliasing line).
func (p *FastLineParser) parseFastLineString(line []byte, i int) (string, int, bool) {
	cs, ce, ni, escaped, ok := locateFastLineString(line, i)
	if !ok {
		return "", 0, false
	}
	span := line[cs:ce]
	if !escaped {
		if !utf8.Valid(span) {
			p.gateTrip = JSONLGateUTF8
			return "", 0, false
		}
		return string(span), ni, true
	}
	s, ok := p.decodeFastLineEscaped(span)
	if !ok {
		return "", 0, false
	}
	return s, ni, true
}

// locateFastLineString locates the closing quote of the string starting at line[i] == '"' and reports the content span (quotes excluded),
// whether the span contains escape sequences, and the index past the closing quote.
// Escape-sequence VALIDITY is checked later, during decoding — locating only needs every `\x` pair to consume two bytes.
func locateFastLineString(line []byte, i int) (cs, ce, ni int, escaped, ok bool) {
	cs = i + 1
	j := cs
	for j < len(line) {
		c := line[j]
		switch {
		case c == '"':
			return cs, j, j + 1, escaped, true
		case c == '\\':
			escaped = true
			j += 2 // skip the escape char blindly; validated during decode
		case c < 0x20:
			return 0, 0, 0, false, false // stdlib rejects raw control chars
		default:
			j++
		}
	}
	return 0, 0, 0, false, false // unterminated
}

// decodeFastLineEscaped decodes a string content span that contains escape sequences into p.scratch and copies it out.
// Every string in a result goes through string(...) here, so scratch bytes never alias into the value.
func (p *FastLineParser) decodeFastLineEscaped(span []byte) (string, bool) {
	scratch := p.scratch[:0]
	j := 0
	for j < len(span) {
		c := span[j]
		switch {
		case c == '\\':
			if j+1 >= len(span) {
				return "", false // trailing lone backslash
			}
			e := span[j+1]
			switch e {
			case '"', '\\', '/':
				scratch = append(scratch, e)
			case 'b':
				scratch = append(scratch, '\b')
			case 'f':
				scratch = append(scratch, '\f')
			case 'n':
				scratch = append(scratch, '\n')
			case 'r':
				scratch = append(scratch, '\r')
			case 't':
				scratch = append(scratch, '\t')
			case 'u':
				if j+6 > len(span) {
					return "", false // truncated \uXXXX
				}
				r, ok := decodeFastLineHex4(span[j+2 : j+6])
				if !ok {
					return "", false // stdlib: invalid escape sequence error
				}
				j += 6 // every \u path below manages its own advance past the 6 bytes
				if utf16.IsSurrogate(r) {
					if r >= 0xDC00 {
						// Lone low surrogate: stdlib emits U+FFFD.
						scratch = utf8.AppendRune(scratch, utf8.RuneError)
						continue
					}
					// High surrogate: combine only when followed by \uXXXX
					// whose rune is a low surrogate; otherwise stdlib emits
					// U+FFFD and re-processes the following bytes untouched.
					if j+1 < len(span) && span[j] == '\\' && j+2 < len(span) && span[j+1] == 'u' && j+6 <= len(span) {
						r2, ok2 := decodeFastLineHex4(span[j+2 : j+6])
						if !ok2 {
							return "", false
						}
						if combined := utf16.DecodeRune(r, r2); combined != utf8.RuneError {
							scratch = utf8.AppendRune(scratch, combined)
							j += 6
							continue
						}
					}
					scratch = utf8.AppendRune(scratch, utf8.RuneError)
					continue
				}
				scratch = utf8.AppendRune(scratch, r)
				continue
			default:
				return "", false // stdlib: invalid escape sequence error
			}
			j += 2
		case c < 0x20:
			return "", false
		case c < utf8.RuneSelf:
			scratch = append(scratch, c)
			j++
		default:
			// High bytes between escapes: stdlib coerces invalid UTF-8 to
			// U+FFFD — bail on invalid spans so stdlib does the coercing.
			rr, size := utf8.DecodeRune(span[j:])
			if rr == utf8.RuneError && size == 1 {
				p.gateTrip = JSONLGateUTF8
				return "", false
			}
			scratch = append(scratch, span[j:j+size]...)
			j += size
		}
	}
	p.scratch = scratch
	return string(scratch), true
}

// decodeFastLineHex4 decodes exactly four hex digits. Non-hex input is a bail (stdlib reports an invalid \u escape error).
func decodeFastLineHex4(b []byte) (rune, bool) {
	var r rune
	for _, c := range b {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			r |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return r, true
}

// parseFastLineNumber parses a JSON number into float64 with exact stdlib (ParseFloat) semantics:
// int64-range integers go through a cutoff-checked digit loop
// (int64→float64 and ParseFloat both round-to-nearest-even, so the results are bit-identical);
// everything else — fractions, exponents, out-of-int64 magnitudes —
// goes through strconv.ParseFloat on a transient zero-copy view (ParseFloat never retains its argument).
// Any ParseFloat error (e.g. 1e999 range overflow) is a bail so stdlib produces its own verdict (accept-as-0 for underflow, exact error text for overflow).
func (p *FastLineParser) parseFastLineNumber(line []byte, i int) (any, int, bool) {
	start := i
	neg := false
	if line[i] == '-' {
		neg = true
		i++
		if i >= len(line) || line[i] < '0' || line[i] > '9' {
			return nil, 0, false // bare "-" or "-" before a non-digit
		}
	}
	isInt := true
	if line[i] == '0' {
		i++
		if i < len(line) && line[i] >= '0' && line[i] <= '9' {
			return nil, 0, false // leading zero — stdlib rejects
		}
	} else {
		for i < len(line) && line[i] >= '0' && line[i] <= '9' {
			i++
		}
	}
	if i < len(line) && line[i] == '.' {
		isInt = false
		i++
		if i >= len(line) || line[i] < '0' || line[i] > '9' {
			return nil, 0, false // "1." without fraction digits
		}
		for i < len(line) && line[i] >= '0' && line[i] <= '9' {
			i++
		}
	}
	if i < len(line) && (line[i] == 'e' || line[i] == 'E') {
		isInt = false
		i++
		if i < len(line) && (line[i] == '+' || line[i] == '-') {
			i++
		}
		if i >= len(line) || line[i] < '0' || line[i] > '9' {
			return nil, 0, false // "1e" / "1e+" without exponent digits
		}
		for i < len(line) && line[i] >= '0' && line[i] <= '9' {
			i++
		}
	}
	num := line[start:i]
	if p.numberLeaf != nil {
		// Number-preserving mode: the literal is grammar-valid, which is ALL
		// stdlib checks under UseNumber — the exact bytes are stored verbatim
		// with no float conversion and no range check (1e999 stays a valid
		// Number where the float64 path above would bail). The leaf copies;
		// num aliases the input line.
		return p.numberLeaf(num), i, true
	}
	if isInt {
		digits := num
		if neg {
			digits = num[1:] // strip the sign; the digit loop is signless
		}
		if n, ok := parseFastLineIntDigits(digits, neg); ok {
			if neg && n == 0 {
				// "-0": stdlib's ParseFloat path yields negative zero.
				return math.Copysign(0, -1), i, true
			}
			return float64(n), i, true
		}
		// Out of int64 range: fall through to ParseFloat, which rounds
		// arbitrarily large decimal integers exactly like stdlib does.
	}
	f, err := strconv.ParseFloat(BytesToString(num), 64)
	if err != nil {
		return nil, 0, false // range errors and the rest: let stdlib decide
	}
	return f, i, true
}

// parseFastLineIntDigits converts a run of ASCII digits (no sign — the caller checked the grammar)
// into int64 via direction-aware cutoff accumulation
// so MinInt64 (-9223372036854775808) parses exactly.
// ok=false signals overflow; the caller routes the token through ParseFloat instead.
func parseFastLineIntDigits(b []byte, neg bool) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var n int64
	if neg {
		const cutoff = math.MinInt64 / 10
		const cutlim = -(math.MinInt64 % 10)
		for _, c := range b {
			d := int64(c - '0')
			if n < cutoff || (n == cutoff && d > cutlim) {
				return 0, false
			}
			n = n*10 - d
		}
	} else {
		const cutoff = math.MaxInt64 / 10
		const cutlim = math.MaxInt64 % 10
		for _, c := range b {
			d := int64(c - '0')
			if n > cutoff || (n == cutoff && d > cutlim) {
				return 0, false
			}
			n = n*10 + d
		}
	}
	return n, true
}

// cacheFastLineKey stores a decoded key for cross-line reuse, subject to the count and length guards.
// Past either guard the key still works — it just decodes fresh on every line.
func (p *FastLineParser) cacheFastLineKey(key string) {
	if len(p.keyCache) < fastLineKeyCacheMax && len(key) <= fastLineKeyMaxLen {
		p.keyCache[key] = key
	}
}
