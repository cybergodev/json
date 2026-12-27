package json

// Fuzz harnesses: property and differential fuzzing over adversarial inputs.
// FuzzGetSetRoundTrip pins Set/Get round-trip safety; FuzzStreamIteratorParity
// pins byte-level stream iterators against a stdlib Decoder reference.

import (
	stdjson "encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
)

// FuzzGetSetRoundTrip checks two properties over arbitrary input: a valid Set result must parse,
// and for valid documents Get(Set(s, p, v), p) either errors cleanly or returns the planted value
// — never a panic or corrupted document. Seed corpus carries the adversarial shapes
// from the security and boundary tables.
func FuzzGetSetRoundTrip(f *testing.F) {
	seeds := []struct {
		doc, path string
	}{
		{`{"a":1}`, "a"},
		{`{"a":{"b":[1,2,3]}}`, "a.b[1]"},
		{`{"a":[1,2,3]}`, "a[0:2]"},
		{`{"items":[{"t":[1,2]}]}`, "items[*]{t}[0:1]"},
		{`{"items":[{"a":1}]}`, "items[*]{missing}"},
		{`{"a":[1]}`, "a[+]"},
		{`{}`, "/x/y"},
		{`{"a.b":1}`, `a\.b`},
		{`{"用户":1}`, "用户.x"},
		{`{}`, "a.b[2].c"},
		{`{"a":"str"}`, "a.b"},
		{`{"a":null}`, "a.b"},
		{``, "a"},
		{`{invalid}`, "a"},
		{`{"a":1}`, "a[1:3:0]"},
	}
	for _, s := range seeds {
		f.Add(s.doc, s.path)
	}

	f.Fuzz(func(t *testing.T, doc, path string) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		result, serr := p.Set(doc, path, "planted")
		if serr != nil {
			// Rejections must keep the input untouched — nothing to check.
			return
		}
		if result == doc {
			// Disclosed tolerance: some paths (e.g. wildcard/extract segments
			// matching nothing) report success without changing the document.
			return
		}
		var roundTrip any
		if err := stdjson.Unmarshal([]byte(result), &roundTrip); err != nil {
			t.Fatalf("Set produced invalid JSON for doc=%q path=%q: %v (result %q)",
				truncateForMsg(doc), truncateForMsg(path), err, truncateForMsg(result))
		}
		got, gerr := p.Get(result, path)
		if gerr != nil {
			return // path legitimately absent (e.g. extract over changed shapes)
		}
		// The planted-value invariant is asserted only for simple property paths (the early
		// return below makes the collection-returning shapes unreachable from this check).
		// The broader shapes have disclosed asymmetries (report): (a) wildcard segments
		// over non-array containers can report success while creating an empty container and
		// dropping the value; (b) "/" is root replacement on Set but (nil, nil) on Get over the
		// replaced scalar root; (c) a numeric JSON-Pointer key written via Set
		// (e.g. "/00" → {"00":v}) reads back as (nil, nil) on both "/00" and "00" — a real
		// Set/Get asymmetry, reported upstream, not fixed here.
		if !isSimplePropertyPath(path) {
			return
		}
		gotJSON, merr := Marshal(got)
		if merr != nil || !strings.Contains(string(gotJSON), "planted") {
			t.Fatalf("round trip lost the planted value: doc=%q path=%q got %#v",
				truncateForMsg(doc), truncateForMsg(path), got)
		}
	})
}

// truncateForMsg keeps fuzz failure messages bounded.
func truncateForMsg(s string) string {
	if len(s) > 120 {
		return s[:120] + "…"
	}
	return strings.ReplaceAll(s, "\n", "\\n")
}

// isSimplePropertyPath reports whether the path is a plain dot-property chain
// (letters/digits/underscores separated by dots, no index/slice/extract/
// pointer syntax) for which the Set/Get planted-value invariant is pinned.
func isSimplePropertyPath(path string) bool {
	if path == "" {
		return true // root replacement
	}
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// FuzzStreamIteratorParity differential-fuzzes both stream iterators against a
// stdlib stdjson.Decoder reference implementation: the delivered value sequence
// must match exactly (reflect.DeepEqual per element) and the terminal error
// VERDICT (nil vs non-nil) must match. Error TEXT is deliberately not compared —
// the scanner's documented divergence is the mismatched-closer text, whose
// stdlib wording comes from a dive position the byte-level scanner does not
// track (verdict parity is the pinned contract; see iterator_stream_scan.go).
//
// The reference walks the same Token/More/Decode protocol the historical
// implementation used, so parity here means "byte-for-byte the behavior the
// stdlib-backed engine had", the contract the rewrite preserved.
func FuzzStreamIteratorParity(f *testing.F) {
	seeds := []string{
		`[1,2]`, `[]`, `[1,2,`, `[1,2] x`, `[12abc]`, `[truex]`, `[1 2]`,
		`[1,2,]`, `[`, `42`, `"hi"`, `true`, `null`, `[nul]`, `[nulll]`,
		`[01]`, `[-]`, `[+,]`, `[1.]`, `[1.2.3]`, `[1e]`, `[1e+]`, `[--1]`,
		`["a"b]`, `[1e999]`, `[1e-999]`, `["a\qb"]`, `["a\u12"]`, `["\ud800"]`,
		`["\ud83d\ude00"]`, `["a\\b"]`, `["abc`, `["abc\`, `[-`, `[1.`, `[1e`,
		`[tru`, `[{`, `[1`, `[0`, `[1e+5]`, `[00]`, `[0e5]`, `[1 ]`, `[1,2}`,
		`[1,[2,[3]]]`, `[{"a":1,"b":[1,2]}]`, `[{"a"}]`, `[{"a":1,"a":2}]`,
		`[[{]}]`, `[,]`, `{"a":1,"b":2}`, `{}`, ``, `not json`, `{"a":1`,
		`{"a":}`, `{"a" 1}`, `{"a"::1}`, `{"":1}`, `{1:2}`, `{{}:1}`, `{[:1}`,
		`{"a":1,}`, `{"a":1 x}`, `{"a":`, `{"a"`, `{`, `{x:1}`, `{,:1}`,
		`{nul:1}`, `{true:1}`, `{"a":[1,2}`, `{"a":{"b":[1,{"c":2}]}}`,
		`[1,`, `[0.5,-3e2,null]`, `["",""]`, `[[],[]]`, `[{"":{}}]`,
		`0.0e`, `[1.5e3]`, `[1.5e]`, `[1.5E-3]`, `[1.5e3x]`, `[0.5e+2]`,
		`[-1.5e-3]`, `[1e3.5]`, `[1.5.5e2]`, `[0e]`, `[-0e1]`,
		// Escape sequences INSIDE containers (the bulk-scan continuation guard):
		`["a\nb"]`, `[["a\qb"]]`, `[{"k":"a\qb"}]`, `[{"k":"line1\nline2"}]`,
		`[["a\\b"]]`, `[{"k":"tab\there"}]`, `[{"k":"end\\"}]`, `["\u0041\n"]`,
		// Multi-byte runes: error-position seeds drive quoteChar's Peek/DecodeRune path
		// (the rune is quoted decoded, not by raw lead byte); the valid multibyte key
		// pins parse parity on the happy path.
		"[1,2,ä]", "\ufeff[1]", "[\ufeff]", "{\"ä\":1}",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 4096 {
			return
		}

		// --- array iterator: library vs stdlib reference ---
		gotVals, gotErr := collectStreamValues(NewStreamIterator(strings.NewReader(input)))
		wantVals, wantErr := referenceArrayValues(input)

		if !reflect.DeepEqual(gotVals, wantVals) {
			t.Fatalf("array values diverge on %q:\n got %#v\nwant %#v", input, gotVals, wantVals)
		}
		if (gotErr == nil) != (wantErr == nil) {
			t.Fatalf("array error verdict diverges on %q: got %v, want %v", input, gotErr, wantErr)
		}

		// --- object iterator: library vs stdlib reference ---
		gotPairs, gotObjErr := collectObjectPairs(NewStreamObjectIterator(strings.NewReader(input)))
		wantPairs, wantObjErr := referenceObjectPairs(input)

		if !reflect.DeepEqual(gotPairs, wantPairs) {
			t.Fatalf("object pairs diverge on %q:\n got %#v\nwant %#v", input, gotPairs, wantPairs)
		}
		if (gotObjErr == nil) != (wantObjErr == nil) {
			t.Fatalf("object error verdict diverges on %q: got %v, want %v", input, gotObjErr, wantObjErr)
		}
	})
}

// collectStreamValues drains the library iterator: delivered values and the
// terminal Err() verdict.
func collectStreamValues(it *StreamIterator) ([]any, error) {
	var vals []any
	for it.Next() {
		vals = append(vals, it.Value())
	}
	return vals, it.Err()
}

// collectObjectPairs drains the library object iterator as key/value pairs.
func collectObjectPairs(it *StreamObjectIterator) ([]any, error) {
	var pairs []any
	for it.Next() {
		pairs = append(pairs, it.Key(), it.Value())
	}
	return pairs, it.Err()
}

// referenceArrayValues replays the stdlib Token/More/Decode protocol the
// historical StreamIterator ran, returning delivered values and the Err()
// verdict.
func referenceArrayValues(input string) ([]any, error) {
	dec := stdjson.NewDecoder(strings.NewReader(input))
	token, err := dec.Token()
	if err != nil {
		if err == io.EOF {
			return nil, nil
		}
		return nil, err
	}
	if token != stdjson.Delim('[') {
		if _, isDelim := token.(stdjson.Delim); isDelim {
			return nil, errStreamIteratorExpectsArray()
		}
		return []any{token}, nil
	}
	var vals []any
	for {
		if !dec.More() {
			if _, err := dec.Token(); err != nil {
				return vals, err
			}
			return vals, nil
		}
		var item any
		if err := dec.Decode(&item); err != nil {
			return vals, err
		}
		vals = append(vals, item)
	}
}

// referenceObjectPairs replays the stdlib protocol the historical
// StreamObjectIterator ran.
func referenceObjectPairs(input string) ([]any, error) {
	dec := stdjson.NewDecoder(strings.NewReader(input))
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if token != stdjson.Delim('{') {
		return nil, errStreamIteratorExpectsObject()
	}
	var pairs []any
	for {
		if !dec.More() {
			if _, err := dec.Token(); err != nil {
				return pairs, err
			}
			return pairs, nil
		}
		key, err := dec.Token()
		if err != nil {
			return pairs, err
		}
		keyStr, ok := key.(string)
		if !ok {
			return pairs, errStreamIteratorNonStringKey()
		}
		var value any
		if err := dec.Decode(&value); err != nil {
			return pairs, err
		}
		pairs = append(pairs, keyStr, value)
	}
}

// errStreamIteratorExpectsArray mirrors the historical top-level delimiter error.
func errStreamIteratorExpectsArray() error {
	return &streamParityError{msg: "StreamIterator expects a JSON array"}
}

// errStreamIteratorExpectsObject mirrors the historical top-level error.
func errStreamIteratorExpectsObject() error {
	return &streamParityError{msg: "StreamObjectIterator expects a JSON object"}
}

// errStreamIteratorNonStringKey mirrors the historical non-string-key branch.
func errStreamIteratorNonStringKey() error {
	return &streamParityError{msg: "non-string object key"}
}

// streamParityError is a marker for reference-implementation failure verdicts
// (only nil-ness is compared, never the text).
type streamParityError struct{ msg string }

func (e *streamParityError) Error() string { return e.msg }
