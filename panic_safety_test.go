package json

// SEC-003 panic-safety regression pins.
//
// Every public entry point that runs library internals carries a recover
// guard converting an unexpected internal panic into an error (or the
// documented default for typed getters). These tests exercise the net with a
// zero-value Processor: its nil internals (securityValidator, metrics, cache)
// make the operation funnels panic on entry — exactly the class of internal
// fault the guards exist for. Before the guards, each call below crashed the
// calling process; now it must return an error (or the default value).
//
// The package-level channel helpers (withProcessor*) are pinned separately by
// injecting a panicking closure, without touching global processor state.

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

const panicNetMarker = "json: internal panic in"

// assertPanicNetError asserts err is non-nil and came from the internal
// panic net (not a graceful validation error): the errInternalPanic sentinel
// must be errors.Is-matchable and the message must name the entry point.
func assertPanicNetError(t *testing.T, op string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected an internal-panic error, got nil", op)
	}
	if !errors.Is(err, errInternalPanic) {
		t.Fatalf("%s: expected errors.Is(err, errInternalPanic), got %q", op, err.Error())
	}
	if !strings.Contains(err.Error(), panicNetMarker) {
		t.Fatalf("%s: expected %q in error, got %q", op, panicNetMarker, err.Error())
	}
}

func TestSEC003_ReadPathPanicNet(t *testing.T) {
	p := &Processor{}

	t.Run("Get", func(t *testing.T) {
		v, err := p.Get(`{"a":1}`, "a")
		if v != nil {
			t.Fatalf("Get: expected nil result on panic, got %v", v)
		}
		assertPanicNetError(t, "Get", err)
	})

	t.Run("GetWithContext", func(t *testing.T) {
		_, err := p.GetWithContext(context.Background(), `{"a":1}`, "a")
		assertPanicNetError(t, "GetWithContext", err)
	})

	t.Run("GetMultiple", func(t *testing.T) {
		results, err := p.GetMultiple(`{"a":1}`, []string{"a"})
		if results != nil {
			t.Fatalf("GetMultiple: expected nil results on panic, got %v", results)
		}
		assertPanicNetError(t, "GetMultiple", err)
	})

	t.Run("GetCompiled", func(t *testing.T) {
		_, err := p.GetCompiled(`{"a":1}`, nil)
		// nil cp is rejected before navigation, but the zero-processor input
		// validation panics first — either way the net must convert it.
		if err == nil {
			t.Fatal("GetCompiled: expected an error on zero processor, got nil")
		}
	})

	t.Run("CompilePath", func(t *testing.T) {
		// CompilePath does not touch processor internals (parsePathGuarded +
		// the shared compile cache), so it succeeds on a zero processor. Pin
		// crash-freedom and a sane outcome only.
		cp, err := p.CompilePath("a")
		if err != nil && cp != nil {
			t.Fatalf("CompilePath: inconsistent result %v / %v", cp, err)
		}
		if cp != nil {
			cp.Release()
		}
	})

	t.Run("SafeGet", func(t *testing.T) {
		res := p.SafeGet(`{"a":1}`, "a")
		if res.Exists {
			t.Fatal("SafeGet: expected Exists=false when the underlying Get panics")
		}
	})

	t.Run("TypedGettersReturnDefaults", func(t *testing.T) {
		if got := p.GetString(`{"a":"x"}`, "a", "fallback"); got != "fallback" {
			t.Fatalf("GetString: expected fallback, got %q", got)
		}
		if got := p.GetInt(`{"a":1}`, "a", 42); got != 42 {
			t.Fatalf("GetInt: expected 42, got %d", got)
		}
		if got := p.GetFloat(`{"a":1}`, "a", 1.5); got != 1.5 {
			t.Fatalf("GetFloat: expected 1.5, got %v", got)
		}
		if got := p.GetBool(`{"a":true}`, "a", true); !got {
			t.Fatal("GetBool: expected default true, got false")
		}
		if got := p.GetArray(`{"a":[1]}`, "a"); got != nil {
			t.Fatalf("GetArray: expected nil default, got %v", got)
		}
		if got := p.GetObject(`{"a":{}}`, "a"); got != nil {
			t.Fatalf("GetObject: expected nil default, got %v", got)
		}
	})

	t.Run("GetTypedWithProcessor", func(t *testing.T) {
		got := GetTypedWithProcessor(p, `{"a":1}`, "a", "dflt")
		if got != "dflt" {
			t.Fatalf("GetTypedWithProcessor: expected default, got %q", got)
		}
	})
}

func TestSEC003_MutationPathPanicNet(t *testing.T) {
	p := &Processor{}
	const in = `{"a":1}`

	t.Run("Set", func(t *testing.T) {
		out, err := p.Set(in, "a", 2)
		if out != in {
			t.Fatalf("Set: expected original input on panic, got %q", out)
		}
		assertPanicNetError(t, "Set", err)
	})

	t.Run("SetMultiple", func(t *testing.T) {
		out, err := p.SetMultiple(in, map[string]any{"a": 2})
		if out != in {
			t.Fatalf("SetMultiple: expected original input on panic, got %q", out)
		}
		assertPanicNetError(t, "SetMultiple", err)
	})

	t.Run("Delete", func(t *testing.T) {
		out, err := p.Delete(in, "a")
		if out != in {
			t.Fatalf("Delete: expected original input on panic, got %q", out)
		}
		assertPanicNetError(t, "Delete", err)
	})

	t.Run("SetCreate", func(t *testing.T) {
		out, err := p.SetCreate(in, "a.b", 2)
		if out != in {
			t.Fatalf("SetCreate: expected original input on panic, got %q", out)
		}
		assertPanicNetError(t, "SetCreate", err)
	})

	t.Run("DeleteClean", func(t *testing.T) {
		out, err := p.DeleteClean(in, "a")
		if out != in {
			t.Fatalf("DeleteClean: expected original input on panic, got %q", out)
		}
		assertPanicNetError(t, "DeleteClean", err)
	})
}

func TestSEC003_ParsePathPanicNet(t *testing.T) {
	p := &Processor{}

	t.Run("Parse", func(t *testing.T) {
		var target any
		err := p.Parse(`{"a":1}`, &target)
		assertPanicNetError(t, "Parse", err)
	})

	t.Run("ParseAny", func(t *testing.T) {
		_, err := p.ParseAny(`{"a":1}`)
		assertPanicNetError(t, "ParseAny", err)
	})

	t.Run("Valid", func(t *testing.T) {
		valid, err := p.Valid(`{"a":1}`)
		if valid {
			t.Fatal("Valid: expected false on panic")
		}
		assertPanicNetError(t, "Valid", err)
	})

	t.Run("ValidBytes", func(t *testing.T) {
		// ValidBytes has no error return: the net under Valid must yield
		// false rather than crash.
		if p.ValidBytes([]byte(`{"a":1}`)) {
			t.Fatal("ValidBytes: expected false on zero processor")
		}
	})

	t.Run("PreParse", func(t *testing.T) {
		parsed, err := p.PreParse(`{"a":1}`)
		if parsed != nil {
			t.Fatal("PreParse: expected nil result on panic")
		}
		assertPanicNetError(t, "PreParse", err)
	})

	t.Run("GetFromParsed", func(t *testing.T) {
		_, err := p.GetFromParsed(&ParsedJSON{data: map[string]any{"a": 1}}, "a")
		assertPanicNetError(t, "GetFromParsed", err)
	})

	t.Run("SetFromParsed", func(t *testing.T) {
		_, err := p.SetFromParsed(&ParsedJSON{data: map[string]any{"a": 1}}, "a", 2)
		assertPanicNetError(t, "SetFromParsed", err)
	})
}

func TestSEC003_EncodePathPanicNet(t *testing.T) {
	p := &Processor{}

	t.Run("Marshal", func(t *testing.T) {
		data, err := p.Marshal(map[string]any{"a": 1})
		if err == nil {
			t.Fatal("Marshal: expected an error on zero processor, got nil")
		}
		if data != nil && !strings.Contains(err.Error(), panicNetMarker) {
			t.Fatalf("Marshal: expected nil data or panic-net error, got %q / %v", data, err)
		}
	})

	t.Run("Unmarshal", func(t *testing.T) {
		var target map[string]any
		err := p.Unmarshal([]byte(`{"a":1}`), &target)
		assertPanicNetError(t, "Unmarshal", err)
	})

	t.Run("ParseJSONL", func(t *testing.T) {
		results, err := p.ParseJSONL([]byte("{\"a\":1}\n{\"a\":2}\n"))
		if results != nil {
			t.Fatal("ParseJSONL: expected nil results on panic")
		}
		// The JSONL engine's per-line callback guard converts the internal
		// panic first ("jsonl callback panicked"); either net satisfies
		// SEC-003: the panic becomes an error, never a crash.
		if err == nil {
			t.Fatal("ParseJSONL: expected an error on zero processor, got nil")
		}
	})

	t.Run("ToJSONLString", func(t *testing.T) {
		_, err := p.ToJSONLString([]any{map[string]any{"a": 1}})
		// Delegates to ToJSONL -> encode funnel; on a zero processor either
		// the panic net or a normal encode error must surface — never a crash.
		if err == nil {
			t.Fatal("ToJSONLString: expected an error on zero processor, got nil")
		}
	})
}

func TestSEC003_BatchAndHelpersPanicNet(t *testing.T) {
	p := &Processor{}

	t.Run("ProcessBatch", func(t *testing.T) {
		results, err := p.ProcessBatch([]BatchOperation{{ID: "x", Type: opNameGet, JSONStr: `{"a":1}`, Path: "a"}})
		if results != nil {
			t.Fatal("ProcessBatch: expected nil results on panic")
		}
		assertPanicNetError(t, "ProcessBatch", err)
	})

	t.Run("ValidateSchema", func(t *testing.T) {
		_, err := p.ValidateSchema(`{"a":1}`, &Schema{})
		assertPanicNetError(t, "ValidateSchema", err)
	})

	t.Run("CompareJSON", func(t *testing.T) {
		_, err := p.CompareJSON(`{"a":1}`, `{"a":1}`)
		assertPanicNetError(t, "CompareJSON", err)
	})

	t.Run("MergeJSON", func(t *testing.T) {
		// Zero processor: MaxJSONSize=0 rejects the re-encode cleanly before
		// any internal fault. Pin only the SEC-003 contract: error, no crash.
		if _, err := p.MergeJSON(`{"a":1}`, `{"b":2}`); err == nil {
			t.Fatal("MergeJSON: expected an error on zero processor, got nil")
		}
	})

	t.Run("MergeMany", func(t *testing.T) {
		if _, err := p.MergeMany([]string{`{"a":1}`, `{"b":2}`}); err == nil {
			t.Fatal("MergeMany: expected an error on zero processor, got nil")
		}
	})
}

func TestSEC003_IterationPanicNet(t *testing.T) {
	p := &Processor{}
	called := 0

	t.Run("ForeachVoidSwallowsViaNet", func(t *testing.T) {
		// Foreach has no error return: the iterRoot net must degrade to the
		// documented silent-skip behavior (zero callback invocations).
		p.Foreach(`{"a":1}`, func(key any, item *IterableValue) { called++ })
		if called != 0 {
			t.Fatalf("Foreach: expected zero callback invocations, got %d", called)
		}
	})

	t.Run("ForeachWithError", func(t *testing.T) {
		err := p.ForeachWithError(`{"a":1}`, ".", func(key any, item *IterableValue) error {
			called++
			return nil
		})
		assertPanicNetError(t, "ForeachWithError", err)
		if called != 0 {
			t.Fatalf("ForeachWithError: expected zero callback invocations, got %d", called)
		}
	})

	t.Run("ForeachReturn", func(t *testing.T) {
		_, err := p.ForeachReturn(`{"a":1}`, func(key any, item *IterableValue) {})
		assertPanicNetError(t, "ForeachReturn", err)
	})
}

// TestSEC003_PackageChannelGuards pins the recover guards on the shared
// package-level helpers by injecting panicking closures. No global processor
// state is touched.
func TestSEC003_PackageChannelGuards(t *testing.T) {
	t.Run("withProcessor", func(t *testing.T) {
		_, err := withProcessor(func(p *Processor) (any, error) { panic("boom") })
		assertPanicNetError(t, "withProcessor", err)
	})

	t.Run("withProcessorStringResult", func(t *testing.T) {
		res, err := withProcessorStringResult(func(p *Processor) (string, error) { panic("boom") }, "original")
		if res != "original" {
			t.Fatalf("withProcessorStringResult: expected original input preserved, got %q", res)
		}
		assertPanicNetError(t, "withProcessorStringResult", err)
	})

	t.Run("withProcessorError", func(t *testing.T) {
		err := withProcessorError(func(p *Processor) error { panic("boom") })
		assertPanicNetError(t, "withProcessorError", err)
	})

	t.Run("withTypedGetter", func(t *testing.T) {
		got := withTypedGetter(func(p *Processor, _, _ string, def ...string) string {
			panic("boom")
		}, "{}", "a", "fallback")
		if got != "fallback" {
			t.Fatalf("withTypedGetter: expected fallback on panic, got %q", got)
		}
	})
}

func TestSEC003_FormatPathPanicNet(t *testing.T) {
	p := &Processor{}

	t.Run("Prettify", func(t *testing.T) {
		out, err := p.Prettify(`{"a":1}`)
		if out != "" {
			t.Fatalf("Prettify: expected empty result on panic, got %q", out)
		}
		assertPanicNetError(t, "Prettify", err)
	})

	t.Run("Compact", func(t *testing.T) {
		out, err := p.Compact("{\n  \"a\": 1\n}")
		if out != "" {
			t.Fatalf("Compact: expected empty result on panic, got %q", out)
		}
		assertPanicNetError(t, "Compact", err)
	})

	t.Run("CompactString", func(t *testing.T) {
		if _, err := p.CompactString("{\n  \"a\": 1\n}"); !errors.Is(err, errInternalPanic) {
			t.Fatalf("CompactString: expected panic-net error via Compact, got %v", err)
		}
	})

	t.Run("CompactBuffer", func(t *testing.T) {
		buf := bytes.NewBuffer(nil)
		if err := p.CompactBuffer(buf, []byte("{\n  \"a\": 1\n}")); !errors.Is(err, errInternalPanic) {
			t.Fatalf("CompactBuffer: expected panic-net error via Compact, got %v", err)
		}
	})

	t.Run("Indent", func(t *testing.T) {
		buf := bytes.NewBuffer(nil)
		// No-cfg path is a stdlib scan + byte pass (deliberately ungoverned):
		// on a zero processor it may succeed. Pin only crash-freedom.
		_ = p.Indent(buf, []byte(`{"a":1}`), "", "  ")
	})

	t.Run("ForeachReturn", func(t *testing.T) {
		_, err := p.ForeachReturn(`{"a":1}`, func(key any, item *IterableValue) {})
		assertPanicNetError(t, "ForeachReturn", err)
	})
}

// TestSEC003_CompiledPathAndToken pins the internal-layer nets reachable
// without a zero-processor fault.
func TestSEC003_CompiledPathAndToken(t *testing.T) {
	t.Run("CompiledPathGetExists", func(t *testing.T) {
		p, err := New(DefaultConfig())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		cp, err := p.CompilePath("a")
		if err != nil {
			t.Fatalf("CompilePath: %v", err)
		}
		defer cp.Release()

		data := map[string]any{"a": []any{float64(1), float64(2)}}
		v, err := cp.Get(data)
		if err != nil || v == nil {
			t.Fatalf("CompiledPath.Get: got %v / %v", v, err)
		}
		if !cp.Exists(data) {
			t.Fatal("CompiledPath.Exists: expected true")
		}
		if cp.Exists(map[string]any{}) {
			t.Fatal("CompiledPath.Exists: expected false on missing path")
		}
	})

	t.Run("DecoderTokenNoCrash", func(t *testing.T) {
		dec := NewDecoder(strings.NewReader(`{"a":1} [2,3] "x"`))
		// Drain every token until the stream errors out (io.EOF).
		tokens := 0
		for {
			_, err := dec.Token()
			if err != nil {
				break
			}
			tokens++
			if tokens > 32 {
				t.Fatal("Decoder.Token: stream never terminated")
			}
		}
		if tokens == 0 {
			t.Fatal("Decoder.Token: expected tokens before EOF, got none")
		}
		// Extra calls past stream end must keep returning an error — never crash.
		for range 3 {
			if _, err := dec.Token(); err == nil {
				t.Fatal("Decoder.Token: expected error past stream end, got nil")
			}
		}
	})
}

// TestSEC003_HappyPathsUnaffected guards the premise that the net changes
// nothing on well-formed calls.
func TestSEC003_HappyPathsUnaffected(t *testing.T) {
	p, err := New(DefaultConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	v, err := p.Get(`{"a":{"b":1}}`, "a.b")
	if err != nil {
		t.Fatalf("Get: unexpected error %v", err)
	}
	if f, _ := v.(float64); f != 1 {
		t.Fatalf("Get: expected 1, got %v", v)
	}

	out, err := p.Set(`{"a":1}`, "a", 2)
	if err != nil || out != `{"a":2}` {
		t.Fatalf("Set: got %q / %v", out, err)
	}

	valid, err := p.Valid(`{"a":1}`)
	if err != nil || !valid {
		t.Fatalf("Valid: got %v / %v", valid, err)
	}

	data, err := p.Marshal(map[string]any{"a": 1})
	if err != nil || string(data) != `{"a":1}` {
		t.Fatalf("Marshal: got %s / %v", data, err)
	}
}
