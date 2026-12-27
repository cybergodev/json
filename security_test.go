package json

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/cybergodev/json/internal"
)

// ============================================================================
// General Security Tests (from security_test.go)
// ============================================================================

// TestSecurityValidation covers security-related tests including:
// - Path traversal attacks
// - Input validation
// - Resource limits
// - Security configuration validation
func TestSecurityValidation(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("PathTraversal", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		testData := `{"user": {"name": "Alice", "email": "alice@example.com"}}`

		// Every traversal-shaped path must be rejected outright by the path validator - none may
		// resolve to document data. (The former version of this subtest scanned
		// for "passwd"/"secret" in a fixture that contains neither, so it could not fail.)
		traversalPaths := []string{
			"../../../etc/passwd",
			"../secret",
			"user/../../admin",
			"users[0]/../admin",
			"..\\..\\windows",
			"users/../../../system",
			"../hidden",
			"user/../admin/data",
		}

		for _, path := range traversalPaths {
			t.Run("Path_"+strings.ReplaceAll(path, "/", "_"), func(t *testing.T) {
				result, err := processor.Get(testData, path)
				if err == nil {
					t.Fatalf("traversal path %q resolved to %v; must be rejected", path, result)
				}
				if result != nil {
					t.Errorf("traversal path %q returned data %v alongside the error", path, result)
				}
			})
		}
	})

	// AD-002 R8: a literal key containing dots is reachable again. The former
	// position-independent ".." substring check rejected the RFC 6901 pointer /a..b even
	// though the parser accepts it (internal/path_test.go pins "a..b") — the key was
	// unreachable in ANY syntax on a default processor. Traversal rejection is now
	// segment-exact (see containsDotDotSegment): every ".."-segment spelling stays rejected,
	// dotted keys resolve.
	t.Run("DottedLiteralKeyReachable", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		for _, tc := range []struct {
			doc  string
			path string
			want any
		}{
			{`{"a..b":1}`, "/a..b", float64(1)},
			{`{"..x":1}`, "/..x", float64(1)},
			{`{"x..":1}`, "/x..", float64(1)},
		} {
			got, err := processor.Get(tc.doc, tc.path)
			if err != nil {
				t.Errorf("Get(%s, %q) = _, %v; dotted literal key must resolve", tc.doc, tc.path, err)
				continue
			}
			if got != tc.want {
				t.Errorf("Get(%s, %q) = %v, want %v", tc.doc, tc.path, got, tc.want)
			}
		}
		// Traversal-shaped spellings stay rejected (segment-exact).
		for _, path := range []string{"..", "../x", "x/..", "/..", "..\\..\\windows"} {
			if _, err := processor.Get(`{"a..b":1}`, path); err == nil {
				t.Errorf("Get path %q must stay rejected", path)
			}
		}
	})
	t.Run("ResourceLimits", func(t *testing.T) {
		t.Run("LargeJSON", func(t *testing.T) {
			if testing.Short() {
				t.Skip("Skipping large JSON test in short mode")
			}

			// Test 1: Quick size limit validation with small data
			// The former QuickSizeLimit subtest was deleted:
			// TestMaxJSONSizeExactBoundary pins the same MaxJSONSize comparison with the
			// exact ErrSizeLimit sentinel and an at-limit accept control.

			// Test 2: Real large data test (optimized with strings.Builder)
			// SecurityConfig has conservative limits for untrusted input
			// This validates actual handling of large JSON without taking 199 seconds
			t.Run("RealLargeData", func(t *testing.T) {
				processor, _ := New(SecurityConfig())
				defer processor.Close()

				// Generate 2MB of JSON (large enough to test, small enough to be fast)
				// With optimized generateLargeJSON, this only takes ~0.5-1 second
				largeJSON := genLargeJSONBytes(2 * 1024 * 1024) // 2MB (within 10MB limit)

				// Should succeed since 2MB < 10MB limit
				result, err := processor.Get(largeJSON, "data")
				helper.AssertNoError(err)
				helper.AssertNotNil(result)

				// Also test slightly above limit (12MB exceeds 10MB limit)
				overLimitJSON := genLargeJSONBytes(12 * 1024 * 1024) // 12MB (exceeds 10MB limit)
				_, err = processor.Get(overLimitJSON, "data")
				helper.AssertError(err)
			})
		})

		// The former DeepNesting subtest was deleted:
		// TestSecurityConfigNestingBoundary pins the exact 30/31 nesting boundary with the
		// same ErrDepthLimit sentinel — if 31-deep is rejected, 50-deep is necessarily.
	})

	t.Run("SecurityConfigValidation", func(t *testing.T) {
		t.Run("SecurityConfig", func(t *testing.T) {
			config := SecurityConfig()
			helper.AssertTrue(config.FullSecurityScan)
		})

		t.Run("DefaultConfig", func(t *testing.T) {
			config := DefaultConfig()
			helper.AssertEqual(DefaultMaxNestingDepth, config.MaxNestingDepthSecurity)
		})
	})

	t.Run("InputValidation", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		t.Run("InvalidCharacters", func(t *testing.T) {
			invalidInputs := []struct {
				name  string
				input string
			}{
				{"NULL_BYTE", "\x00NULL_BYTE"},
				{"ESC", "\x1BESC"},
				{"MULTI_LINE", "MULTI\u0000LINE"},
			}

			for _, tt := range invalidInputs {
				t.Run("Input_"+tt.name, func(t *testing.T) {
					// Should handle without panicking
					helper.AssertNoPanic(func() {
						processor.Get(tt.input, "data")
					})
				})
			}
		})

		t.Run("SpecialCharacters", func(t *testing.T) {
			testJSON := `{"special": "value\n\t\r"}`

			// Should preserve special characters safely
			result, err := processor.Get(testJSON, "special")
			helper.AssertNoError(err)
			if str, ok := result.(string); ok {
				helper.AssertTrue(strings.Contains(str, "\n"))
				helper.AssertTrue(strings.Contains(str, "\t"))
			}
		})
	})

	t.Run("UnicodeHandling", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		// Test various Unicode edge cases
		unicodeTests := []struct {
			name string
			json string
			path string
		}{
			{
				name: "ValidUnicode",
				json: `{"emoji": "🎉🚀"}`,
				path: "emoji",
			},
			{
				name: "MixedScripts",
				json: `{"mixed": "Hello你好مرحبا"}`,
				path: "mixed",
			},
			{
				name: "ZeroWidth",
				json: `{"zero": "test\u200B\u200C"}`,
				path: "zero",
			},
			{
				name: "InvalidSequence",
				// Interpreted literal: real invalid UTF-8 bytes, not the four
				// ASCII characters \xFF\xFE.
				json: "{\"invalid\": \"test\xFF\xFE\"}",
				path: "invalid",
			},
		}

		for _, tt := range unicodeTests {
			t.Run(tt.name, func(t *testing.T) {
				// Valid Unicode round-trips without error; invalid UTF-8
				// sequences are rejected by input validation.
				_, err := processor.Get(tt.json, tt.path)
				if tt.name == "InvalidSequence" {
					helper.AssertError(err)
				} else {
					helper.AssertNoError(err)
				}
			})
		}
	})

	t.Run("BOMHandling", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		// Test JSON with BOM (Byte Order Mark)
		jsonWithBOM := "\xEF\xBB\xBF" + `{"data": "value"}`

		// A leading BOM is rejected, not silently stripped.
		_, err := processor.Get(jsonWithBOM, "data")
		helper.AssertError(err)
	})
}

// TestSecurityEdgeCases covers security-related edge cases
func TestSecurityEdgeCases(t *testing.T) {
	helper := newTestHelper(t)

	t.Run("NullBytesInStrings", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		// Interpreted literal: a real NUL byte inside a string value.
		jsonWithNull := "{\"data\": \"test\x00middle\"}"
		_, err := processor.Get(jsonWithNull, "data")
		if err == nil {
			t.Error("NUL byte inside a string value: expected rejection, got nil error")
		}
	})

	t.Run("OverlongPath", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		// Generate extremely long path
		longPath := "a"
		for i := 0; i < 1000; i++ {
			longPath += ".b"
		}

		testData := `{"a": {"b": "value"}}`
		// The over-long path must be rejected, not silently navigated.
		if _, err := processor.Get(testData, longPath); err == nil {
			t.Error("1001-segment path: expected rejection, got nil error")
		}
	})

	t.Run("MassiveArrayIndex", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		testData := `{"arr": [1, 2, 3]}`
		// The index is beyond the reasonable-range guard and is rejected as an invalid path
		// rather than silently resolving to nil.
		v, err := processor.Get(testData, "arr[999999999]")
		if err == nil {
			t.Error("massive array index: expected rejection, got nil error")
		}
		if v != nil {
			t.Errorf("massive array index: got %v, want nil", v)
		}
	})

	t.Run("NegativeIndexEdgeCases", func(t *testing.T) {
		processor, _ := New(SecurityConfig())
		defer processor.Close()

		testData := `{"arr": [1, 2, 3]}`

		tests := []struct {
			path     string
			wantErr  bool
			expected interface{}
		}{
			{"arr[-1]", false, float64(3)},
			{"arr[-3]", false, float64(1)},
			// pin (probe-verified): a negative index beyond the array
			// start resolves like any missing path — (nil, ErrPathNotFound) —
			// the same contract as the positive out-of-range index.
			{"arr[-4]", true, nil},
			{"arr[-999]", true, nil},
		}

		for _, tt := range tests {
			t.Run(tt.path, func(t *testing.T) {
				result, err := processor.Get(testData, tt.path)
				if tt.wantErr {
					helper.AssertError(err)
					if !errors.Is(err, ErrPathNotFound) {
						t.Errorf("%s: err = %v, want ErrPathNotFound", tt.path, err)
					}
				} else {
					helper.AssertNoError(err)
					helper.AssertEqual(tt.expected, result)
				}
			})
		}
	})
}

// ============================================================================
// PIPELINE-LEVEL SECURITY BOUNDARIES
// Boundary values pinned through the public pipeline, probe-verified.
// ============================================================================

// TestPathLengthBoundary_Get pins the maxPathLength (internal.MaxPathLength, 5000) boundary
// through the public Get: a single-property path of exactly 5000 characters is accepted
// and resolves; 5001 characters is rejected as an invalid path before any navigation.
func TestPathLengthBoundary_Get(t *testing.T) {
	atLimit := strings.Repeat("a", maxPathLength)
	doc := `{"` + atLimit + `":1}`

	v, err := Get(doc, atLimit)
	if err != nil {
		t.Fatalf("%d-char path (at limit) should resolve, got: %v", maxPathLength, err)
	}
	if v != float64(1) {
		t.Errorf("%d-char path value = %v, want 1", maxPathLength, v)
	}

	_, err = Get(`{"a":1}`, strings.Repeat("a", maxPathLength+1))
	if !errors.Is(err, ErrInvalidPath) {
		t.Errorf("%d-char path: err = %v, want ErrInvalidPath", maxPathLength+1, err)
	}
}

// TestPathSecurityWiring_Get pins the sv.validatePathSecurity checks through the public Get
// pipeline under SecurityConfig: each malicious path must be rejected
// with ErrSecurityViolation before navigation.
func TestPathSecurityWiring_Get(t *testing.T) {
	p, err := New(SecurityConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	tests := []struct {
		name string
		path string
	}{
		{"null byte in path", "data\x00key"},
		{"zero-width char in path", "data\u200Bkey"},
		{"excessive specials", "a:::b"},
		{"overlong encoding", "a%c0%afb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := p.Get(`{"data":{"key":1}}`, tt.path)
			if !errors.Is(err, ErrSecurityViolation) {
				t.Errorf("Get(path %q) err = %v, want ErrSecurityViolation", tt.path, err)
			}
		})
	}
}

// TestMaxJSONSizeExactBoundary pins the input-size comparison through the public pipeline
// (mirroring the 100/101 container-count boundary style): an input of length exactly MaxJSONSize
// is accepted (the comparison is strictly greater-than); one byte over
// is rejected with ErrSizeLimit.
func TestMaxJSONSizeExactBoundary(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxJSONSize = 16
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	// Exactly at the limit: accepted. `{"a":"aaaaaaaa"}` is 16 bytes.
	if v, err := p.Get(`{"a":"aaaaaaaa"}`, "a"); err != nil || v != "aaaaaaaa" {
		t.Errorf("input of length exactly MaxJSONSize should be accepted, got (%v, %v)", v, err)
	}
	// One byte over: rejected before parsing.
	_, err = p.Get(`{"a":"aaaaaaaaa"}`, "a") // 17 bytes
	if !errors.Is(err, ErrSizeLimit) {
		t.Errorf("input one byte over MaxJSONSize: err = %v, want ErrSizeLimit", err)
	}
}

// TestSecurityConfigNestingBoundary pins the SecurityConfig nesting limit
// (MaxNestingDepthSecurity = 30): a document nested exactly 30 levels is accepted; 31 levels
// is rejected with ErrDepthLimit.
func TestSecurityConfigNestingBoundary(t *testing.T) {
	limit := SecurityConfig().MaxNestingDepthSecurity
	if limit != 30 {
		t.Fatalf("SecurityConfig().MaxNestingDepthSecurity = %d, want 30 (update this test with the value)", limit)
	}

	p, err := New(SecurityConfig())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	// At the limit: 30-deep accepted.
	if _, err := p.Get(genNestedJSON(limit, "deep"), "a"); err != nil {
		t.Errorf("%d-deep document under SecurityConfig should be accepted, got: %v", limit, err)
	}
	// One level over: rejected.
	_, err = p.Get(genNestedJSON(limit+1, "deep"), "a")
	if !errors.Is(err, ErrDepthLimit) {
		t.Errorf("%d-deep document: err = %v, want ErrDepthLimit", limit+1, err)
	}
}

// Helper functions for test data generation
// (the former generateLargeJSON one-line alias of test_helpers genLargeJSONBytes was
// inlined)

// TestHasPrefixIgnoreCase tests the hasPrefixIgnoreCase helper backing the path-traversal checks
// (file.go). Moved here from coverage_test.go.
func TestHasPrefixIgnoreCase(t *testing.T) {
	tests := []struct {
		s, prefix string
		expected  bool
	}{
		{"Hello", "He", true},
		{"Hello", "he", true},
		{"HELLO", "he", true},
		{"hello", "HE", true},
		{"Hello", "World", false},
		{"Hi", "Hello", false},
		{"", "", true},
		{"a", "", true},
		{"", "a", false},
		{"ABC", "abc", true},
		{"abc", "ABC", true},
		{"AbCdEf", "aBc", true},
		{"Test123", "TEST", true},
		{"Test123", "test", true},
		{"123Test", "123", true},
	}

	for _, tt := range tests {
		t.Run(tt.s+"_"+tt.prefix, func(t *testing.T) {
			result := hasPrefixIgnoreCase(tt.s, tt.prefix)
			if result != tt.expected {
				t.Errorf("hasPrefixIgnoreCase(%q, %q) = %v, want %v", tt.s, tt.prefix, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// File Security Tests (from file_security_test.go)
// ============================================================================

// ============================================================================
// Sampling Bypass Security Tests
// Tests for CVE-like vulnerability where attacks could be hidden between sample points
// ============================================================================

// TestSamplingBypassFixed keeps the sampling-bypass subtests that are not
// single-position cases; the single-position rows (former AttackHiddenInMiddle,
// AttackAtBoundary, TestRollingWindowCoverage) live in TestAttackPositionSampling.
func TestSamplingBypassFixed(t *testing.T) {
	// Create a processor with FullSecurityScan=false (default)
	// This tests that even in optimized mode, the rolling window approach
	// catches attacks hidden in the middle of large JSON
	cfg := DefaultConfig()
	cfg.FullSecurityScan = false // Test optimized mode
	processor, _ := New(cfg)
	defer processor.Close()

	t.Run("AttackDistributedAcrossWindows", func(t *testing.T) {
		// the original payload interpolated unclosed string fragments ( `"f1":"eval`,
		// ...), so its rejection only proved that malformed JSON fails to parse — it said nothing
		// about sampling. The payload is now VALID JSON carrying the full attack pattern at four
		// sites ~24KB apart, so no single 32KB rolling window covers all of them;
		// the optimized-mode scan must still reject it.
		const siteStride = 24 * 1024
		var sb strings.Builder
		sb.WriteString(`{"data":[`)
		for i := 0; i < 4; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			pad := strings.Repeat("P", siteStride)
			// Embed the full pattern inside the string value, away from its edges.
			pad = pad[:1024] + `<script>alert(1)</script>` + pad[1024:]
			fmt.Fprintf(&sb, `{"site":%d,"p":"%s"}`, i, pad)
		}
		sb.WriteString(`]}`)

		var result any
		if err := processor.Parse(sb.String(), &result); err == nil {
			t.Error("valid JSON with the attack distributed across windows: expected rejection, got nil error")
		}
	})

	t.Run("LegitimateLargeJSON", func(t *testing.T) {
		// Ensure legitimate large JSON still passes
		legitimateJSON := genLargeJSONBytes(100 * 1024) // 100KB

		var result any
		err := processor.Parse(legitimateJSON, &result)
		if err != nil {
			t.Errorf("Legitimate large JSON should pass validation: %v", err)
		}
	})

	t.Run("FullSecurityScanStillWorks", func(t *testing.T) {
		// Verify that FullSecurityScan=true still works as expected
		secureConfig := SecurityConfig()
		secureConfig.FullSecurityScan = true
		secureProcessor, _ := New(secureConfig)
		defer secureProcessor.Close()

		attackPattern := `<script>alert(1)</script>`
		maliciousJSON := `{"data":"` + strings.Repeat("X", 5000) + attackPattern + strings.Repeat("Y", 5000) + `"}`

		var result any
		err := secureProcessor.Parse(maliciousJSON, &result)
		if err == nil {
			t.Error("FullSecurityScan should catch all attacks")
		}
	})
}

// TestAttackPositionSampling merges the former AttackHiddenInMiddle, AttackAtBoundary,
// and TestRollingWindowCoverage subtests: the rolling-window scan must catch a full attack
// pattern wherever it sits in a large document — at the start, at 32KB window boundaries,
// between windows, mid-document — in optimized (FullSecurityScan=false) mode. Payloads are VALID
// JSON with the pattern inside one string value, so a rejection reflects the scan, not
// a parse failure.
func TestAttackPositionSampling(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FullSecurityScan = false // Test optimized mode
	processor, _ := New(cfg)
	defer processor.Close()

	tests := []struct {
		name    string
		pos     int    // nominal byte offset of the attack inside the document
		pattern string // full dangerous pattern planted at pos
	}{
		{"position_0KB_xss", 0, `<script>alert(1)</script>`},
		{"position_16KB_xss", 16 * 1024, `<script>alert(1)</script>`},
		{"position_32KB_proto", 32 * 1024, `__proto__`},
		{"position_32KB_xss", 32 * 1024, `<script>alert(1)</script>`},
		{"position_48KB_xss", 48 * 1024, `<script>alert(1)</script>`},
		{"position_50KB_xss", 50 * 1024, `<script>alert('xss')</script>`},
		{"position_64KB_xss", 64 * 1024, `<script>alert(1)</script>`},
		{"position_80KB_xss", 80 * 1024, `<script>alert(1)</script>`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sb strings.Builder
			sb.WriteString(`{"data":"`)

			// Padding before the attack.
			for sb.Len() < tt.pos {
				sb.WriteByte('X')
			}
			sb.WriteString(tt.pattern)
			// Padding after the attack.
			for sb.Len() < tt.pos+len(tt.pattern)+1024 {
				sb.WriteByte('Y')
			}
			sb.WriteString(`"}`)

			var result any
			if err := processor.Parse(sb.String(), &result); err == nil {
				t.Errorf("attack %q at position %d should be caught", tt.pattern, tt.pos)
			}
		})
	}
}

// ============================================================================
// Pattern Registry API Tests (M2 fix)
// ============================================================================

func TestPatternRegistryAPI(t *testing.T) {
	t.Run("RegisterAndList", func(t *testing.T) {
		defer clearDangerousPatterns()

		RegisterDangerousPattern(DangerousPattern{
			Pattern: "custom_test_pattern",
			Name:    "Test Pattern",
			Level:   PatternLevelCritical,
		})
		patterns := ListDangerousPatterns()
		found := false
		for _, p := range patterns {
			if p.Pattern == "custom_test_pattern" {
				found = true
				if p.Name != "Test Pattern" {
					t.Errorf("pattern name = %q, want %q", p.Name, "Test Pattern")
				}
			}
		}
		if !found {
			t.Error("registered pattern not found in list")
		}
	})

	t.Run("Unregister", func(t *testing.T) {
		defer clearDangerousPatterns()

		RegisterDangerousPattern(DangerousPattern{
			Pattern: "temp_pattern",
			Name:    "Temporary",
			Level:   PatternLevelWarning,
		})
		UnregisterDangerousPattern("temp_pattern")

		for _, p := range ListDangerousPatterns() {
			if p.Pattern == "temp_pattern" {
				t.Error("pattern should have been unregistered")
			}
		}
	})

	t.Run("Clear", func(t *testing.T) {
		RegisterDangerousPattern(DangerousPattern{
			Pattern: "clearable_pattern",
			Name:    "Clearable",
			Level:   PatternLevelInfo,
		})
		clearDangerousPatterns()
		if len(ListDangerousPatterns()) != 0 {
			t.Error("patterns should be empty after clear")
		}
	})

	t.Run("GetDefaultPatterns", func(t *testing.T) {
		defaults := getDefaultPatterns()
		if len(defaults) == 0 {
			t.Error("expected non-empty default patterns")
		}
		for _, p := range defaults {
			if p.Pattern == "" || p.Name == "" {
				t.Errorf("default pattern has empty field: %+v", p)
			}
			if p.Level != PatternLevelCritical {
				t.Errorf("default pattern level = %v, want Critical", p.Level)
			}
		}
	})

	t.Run("GetCriticalPatterns", func(t *testing.T) {
		critical := getCriticalPatterns()
		if len(critical) == 0 {
			t.Error("expected non-empty critical patterns")
		}
		for _, p := range critical {
			if p.Level != PatternLevelCritical {
				t.Errorf("critical pattern level = %v, want Critical", p.Level)
			}
		}
	})

	t.Run("MaxPatternLenDynamic", func(t *testing.T) {
		defer clearDangerousPatterns()

		baseLen := maxDangerousPatternLen()
		longPattern := "this_is_a_very_long_custom_pattern_for_testing"
		RegisterDangerousPattern(DangerousPattern{
			Pattern: longPattern,
			Name:    "Long Pattern",
			Level:   PatternLevelCritical,
		})
		newLen := maxDangerousPatternLen()
		if newLen < len(longPattern) {
			t.Errorf("maxDangerousPatternLen() = %d, want >= %d after registering long pattern", newLen, len(longPattern))
		}
		if newLen <= baseLen {
			t.Errorf("maxDangerousPatternLen() should increase after registering a longer pattern: before=%d after=%d", baseLen, newLen)
		}
	})

	// boundary rows.
	t.Run("UnregisterNonexistentNoOp", func(t *testing.T) {
		clearDangerousPatterns()
		defer clearDangerousPatterns()
		RegisterDangerousPattern(DangerousPattern{Pattern: "noop_probe", Name: "P", Level: PatternLevelCritical})

		before := globalPatternRegistry.size()
		// Unregistering a pattern that was never registered must be a no-op:
		// no panic, and the registered entries stay untouched.
		UnregisterDangerousPattern("nonexistent-xyz")
		if got := globalPatternRegistry.size(); got != before {
			t.Errorf("unregistering a nonexistent pattern changed registry size %d -> %d", before, got)
		}
	})

	t.Run("ListReturnsIndependentSlice", func(t *testing.T) {
		clearDangerousPatterns()
		defer clearDangerousPatterns()
		RegisterDangerousPattern(DangerousPattern{Pattern: "immu_probe", Name: "P", Level: PatternLevelCritical})

		listed := ListDangerousPatterns()
		if len(listed) != 1 {
			t.Fatalf("after one registration: len = %d, want 1", len(listed))
		}
		// Mutating the returned slice — both its length and its elements — must not leak
		// into the registry: list() copies the slice and the pattern values.
		listed[0].Pattern = "MUTATED"
		// Append on the returned slice: the registry must stay untouched.
		_ = append(listed, DangerousPattern{Pattern: "smuggled"})

		again := ListDangerousPatterns()
		if len(again) != 1 {
			t.Errorf("append to the returned slice leaked into the registry: len = %d, want 1", len(again))
		}
		if again[0].Pattern != "immu_probe" {
			t.Errorf("element mutation leaked into the registry: got %q, want immu_probe", again[0].Pattern)
		}
	})
}

// ============================================================================
// Panic Protection Tests
// ============================================================================

// TestPanicProtectionSafeErrorNilErr verifies SafeError does not panic when called
// with a JsonsError that has a nil Err field. TestPanicProtectionNilProcessor pins the panic-net audit
// across the full public Processor API: every method on a nil *Processor MUST either return
// an error (mutating / query ops) or a safe zero value (typed getters, stats, config) — never
// a nil-pointer panic. Guards are centralized in checkClosed(); this table-driven test covers
// the whole surface so a future refactor cannot silently regress. (Go fails the subtest on panic,
// so a direct call is a valid "must not panic" assertion.)
func TestPanicProtectionNilProcessor(t *testing.T) {
	var p *Processor // intentionally nil

	tests := []struct {
		name string
		call func(t *testing.T)
	}{
		{name: "Parse", call: func(t *testing.T) {
			var target any
			if err := p.Parse(`{"a":1}`, &target); err == nil {
				t.Error("expected error when calling Parse on nil Processor")
			}
		}},
		{name: "Get", call: func(t *testing.T) {
			if _, err := p.Get("{}", "a"); err == nil {
				t.Error("expected error when calling Get on nil Processor")
			}
		}},
		{name: "Set", call: func(t *testing.T) {
			if _, err := p.Set(`{}`, "a", 1); err == nil {
				t.Error("expected error when calling Set on nil Processor")
			}
		}},
		{name: "Delete", call: func(t *testing.T) {
			if _, err := p.Delete(`{"a":1}`, "a"); err == nil {
				t.Error("expected error when calling Delete on nil Processor")
			}
		}},
		{name: "Marshal", call: func(t *testing.T) {
			if _, err := p.Marshal(map[string]any{"a": 1}); err == nil {
				t.Error("expected error when calling Marshal on nil Processor")
			}
		}},
		{name: "MarshalIndent", call: func(t *testing.T) {
			if _, err := p.MarshalIndent(map[string]any{"a": 1}, "", "  "); err == nil {
				t.Error("expected error when calling MarshalIndent on nil Processor")
			}
		}},
		{name: "Unmarshal", call: func(t *testing.T) {
			var v any
			if err := p.Unmarshal([]byte(`{"a":1}`), &v); err == nil {
				t.Error("expected error when calling Unmarshal on nil Processor")
			}
		}},
		{name: "StreamJSONL", call: func(t *testing.T) {
			if err := p.StreamJSONL(strings.NewReader(`{"a":1}`), func(int, *IterableValue) error { return nil }); err == nil {
				t.Error("expected error when calling StreamJSONL on nil Processor")
			}
		}},
		// Typed getters: return the provided default (or zero value), no panic.
		{name: "GetString", call: func(t *testing.T) {
			if got := p.GetString(`{"a":1}`, "a", "fallback"); got != "fallback" {
				t.Errorf("GetString on nil Processor = %q, want default %q", got, "fallback")
			}
		}},
		// Information accessors: return a safe zero-value state, no panic.
		{name: "GetStats", call: func(t *testing.T) {
			if stats := p.GetStats(); stats.IsClosed {
				t.Errorf("GetStats on nil Processor reports IsClosed=true; want zero-value Stats")
			}
		}},
		{name: "GetHealthStatus", call: func(t *testing.T) {
			if hs := p.GetHealthStatus(); hs.Healthy {
				t.Error("GetHealthStatus on nil Processor reports Healthy=true; want unhealthy")
			}
		}},
		{name: "GetConfig", call: func(t *testing.T) {
			_ = p.GetConfig() // must not panic; zero-value Config is acceptable
		}},
		{name: "SetLogger", call: func(t *testing.T) {
			p.SetLogger(nil) // no-op on nil receiver; must not panic
		}},
		// ClearCache bypasses the checkClosed funnel and previously
		// dereferenced p.cache directly — nil receiver panicked.
		{name: "ClearCache", call: func(t *testing.T) {
			p.ClearCache() // no-op on nil receiver; must not panic
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.call(t)
		})
	}
}

// sec003AssertPanicked verifies that err is non-nil and describes a recovered panic. Every test
// below pins a recover() guard: if the guard is removed the panicking callback aborts the test
// binary instead of reaching these assertions (see TestParallelIteratorPanicRecovery
// for the established pattern).
func sec003AssertPanicked(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error from panicking callback, got nil")
	}
	if !strings.Contains(err.Error(), "panicked") {
		t.Errorf("expected error to mention panic, got: %v", err)
	}
}

// TestPanicProtectionCallbacks pins the panic-net audit across every callback-bearing path:
// a panicking callback is recovered and surfaced as an error (or, for the void
// variants, logged with iteration stopped). Removing any recover() guard makes
// the panicking callback abort the test binary instead of reaching the assertion.
func TestPanicProtectionCallbacks(t *testing.T) {
	tests := []struct {
		name string
		run  func() error
	}{
		{name: "ForeachWithError", run: func() error {
			p, _ := New()
			defer p.Close()
			return p.ForeachWithError(`[1,2,3,4,5]`, ".", func(key any, item *IterableValue) error {
				if key.(int) == 2 {
					panic("boom from ForeachWithError callback")
				}
				return nil
			})
		}},
		{name: "ForeachNestedWithError", run: func() error {
			p, _ := New()
			defer p.Close()
			return p.ForeachNestedWithError(`{"a":{"b":[1,2]},"c":3}`, func(key any, item *IterableValue) error {
				panic("boom from nested callback")
			})
		}},
		{name: "StreamJSONL", run: func() error {
			p, _ := New()
			defer p.Close()
			data := "{\"id\":1}\n{\"id\":2}\n{\"id\":3}"
			return p.StreamJSONL(strings.NewReader(data), func(lineNum int, item *IterableValue) error {
				if lineNum == 2 {
					panic("boom from StreamJSONL callback")
				}
				return nil
			})
		}},
		{name: "MapJSONL", run: func() error {
			p, _ := New()
			defer p.Close()
			data := "{\"id\":1}\n{\"id\":2}"
			_, err := p.MapJSONL(strings.NewReader(data), func(lineNum int, item *IterableValue) (any, error) {
				if lineNum == 2 {
					panic("boom from MapJSONL fn")
				}
				return item.GetData(), nil
			})
			return err
		}},
		{name: "StreamLinesInto", run: func() error {
			data := "{\"id\":1}\n{\"id\":2}"
			_, err := StreamLinesInto(strings.NewReader(data), func(lineNum int, _ map[string]any) error {
				if lineNum == 2 {
					panic("boom from StreamLinesInto fn")
				}
				return nil
			})
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sec003AssertPanicked(t, tt.run())
		})
	}
}

// TestPanicProtectionForeachVoid verifies the panic-net audit for the void Foreach variants,
// whose signature has no error return: a panicking callback is recovered, logged,
// and iteration stops — it must not crash the program.
func TestPanicProtectionForeachVoid(t *testing.T) {
	p, _ := New()
	defer p.Close()

	visited := 0
	// If the recover guard is removed this call aborts the test binary.
	p.Foreach(`[1,2,3,4,5]`, func(key any, item *IterableValue) {
		visited++
		if visited == 2 {
			panic("boom from void Foreach callback")
		}
	})

	if visited == 0 {
		t.Fatal("expected at least one callback invocation before the panic")
	}
	if visited > 2 {
		t.Errorf("expected iteration to stop on panic; visited=%d", visited)
	}
}

// TestPanicProtectionForeachFileChunked verifies the panic-net audit for chunked file iteration.
func TestPanicProtectionForeachFileChunked(t *testing.T) {
	p, _ := New()
	defer p.Close()

	tmp := filepath.Join(t.TempDir(), "chunked.json")
	if err := os.WriteFile(tmp, []byte(`["a","b","c","d","e"]`), 0o644); err != nil {
		t.Fatal(err)
	}

	err := p.ForeachFileChunked(tmp, 2, func(chunk []*IterableValue) error {
		panic("boom from ForeachFileChunked fn")
	})
	sec003AssertPanicked(t, err)
}

// panickingPathParser implements PathParser by panicking, pinning the parsePathGuarded recover
// in path.go / processor_cache.go.
type panickingPathParser struct{}

func (panickingPathParser) ParsePath(path string) ([]PathSegment, error) {
	panic("boom from CustomPathParser")
}

// panickingHook implements Hook with a panicking Before, pinning the hookChain.executeBefore
// recover in interfaces.go.
type panickingHook struct{}

func (panickingHook) Before(HookContext) error { panic("boom from Hook.Before") }

func (panickingHook) After(_ HookContext, result any, err error) (any, error) {
	return result, err
}

// TestPanicProtectionExtensionPoints pins the panic-net audit across the user-implemented extension
// interfaces: a panicking CustomPathParser, Validator, or Hook is recovered and surfaced
// as an error (or, for the chain, stops execution) rather than crashing the program.
func TestPanicProtectionExtensionPoints(t *testing.T) {
	t.Run("CustomPathParser via Get", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CustomPathParser = panickingPathParser{}
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		_, err = p.Get(`{"a":1}`, "a")
		sec003AssertPanicked(t, err)
	})

	t.Run("CustomPathParser via Set", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CustomPathParser = panickingPathParser{}
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		_, err = p.Set(`{"a":1}`, "a", 2)
		sec003AssertPanicked(t, err)
	})

	t.Run("Hook Before via Get", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.AddHook(panickingHook{})
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()

		_, err = p.Get(`{"a":1}`, "a")
		sec003AssertPanicked(t, err)
	})
}

// ============================================================================
// CONTAINER-LIMIT TESTS (merged from container_limits_test.go)
// ============================================================================

// makeObject builds a flat JSON object with n keys: {"k0":0,...,"k{n-1}":n-1}.
func makeObject(n int) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"k%d":%d`, i, i)
	}
	b.WriteByte('}')
	return b.String()
}

// makeArray builds a flat JSON array with n elements: [0,1,...,n-1].
func makeArray(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d", i)
	}
	b.WriteByte(']')
	return b.String()
}

// TestValidateContainerCounts_Algorithm exercises the structural scanner directly with small
// limits, covering the tricky cases: per-container (not total) counting, nesting, empty
// containers, and structural characters that appear inside string values (which must be ignored).
func TestValidateContainerCounts_Algorithm(t *testing.T) {
	sv := func(maxKeys, maxElems int) *securityValidator {
		return &securityValidator{maxObjectKeys: maxKeys, maxArrayElements: maxElems}
	}

	tests := []struct {
		name      string
		json      string
		maxKeys   int
		maxElems  int
		wantError bool
	}{
		// Object key counting — strict greater-than at the limit.
		{"object at limit", `{"a":1,"b":2}`, 2, 0, false},
		{"object over limit", `{"a":1,"b":2,"c":3}`, 2, 0, true},
		{"object under limit", `{"a":1}`, 2, 0, false},

		// Array element counting.
		{"array at limit", `[1,2]`, 0, 2, false},
		{"array over limit", `[1,2,3]`, 0, 2, true},

		// Empty containers.
		{"empty object", `{}`, 1, 1, false},
		{"empty array", `[]`, 1, 1, false},

		// Structural characters inside string values must NOT be counted.
		{"braces in string value", `{"a":"{}","b":2}`, 2, 0, false},
		{"commas/colons in string value", `{"a":",:","b":2}`, 2, 0, false},
		{"brackets in string value", `["[]","{}"]`, 0, 2, false},
		{"escaped quote in string value", `{"a":"he said \"hi\"","b":2}`, 2, 0, false},

		// Counting is per-container, not total: each nested container is judged
		// independently against the same limit.
		{"nested object over limit", `{"outer":{"x":1,"y":2,"z":3}}`, 2, 0, true},
		{"nested object within limit", `{"outer":{"x":1,"y":2},"z":3}`, 2, 0, false},
		{"nested array over limit", `[[1,2,3]]`, 0, 2, true},
		{"array of small objects", `[{"a":1},{"b":2},{"c":3}]`, 0, 2, true},

		// Mixed structures.
		{"mixed object over array limit", `{"a":[1,2,3]}`, 0, 2, true},
		{"mixed within limits", `{"a":[1,2],"b":{"x":1}}`, 2, 2, false},

		// Whitespace is structural, not a value.
		{"whitespace handled", `{ "a" : 1 , "b" : 2 }`, 2, 0, false},

		// Bare (non-container) values: nothing to count.
		{"bare number", `42`, 1, 1, false},
		{"bare string", `"hello"`, 1, 1, false},
		{"bare null", `null`, 1, 1, false},
		{"bare bool", `true`, 1, 1, false},
		{"negative numbers", `[-1,-2,-3]`, 0, 2, true},

		// Unlimited (<=0) disables enforcement entirely.
		{"unlimited skips check", makeObject(50), 0, 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := sv(tt.maxKeys, tt.maxElems).validateContainerCounts(tt.json)
			if tt.wantError {
				if !errors.Is(err, ErrSizeLimit) {
					t.Fatalf("expected ErrSizeLimit, got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
		})
	}
}

// TestValidateContainerCounts_PublicAPI verifies the limits are honored through the public
// Processor API. Config validation clamps MaxObjectKeys / MaxArrayElements to a minimum of 100,
// so the boundary is tested at 100/101.
func TestValidateContainerCounts_PublicAPI(t *testing.T) {
	t.Run("object keys", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxObjectKeys = 100 // survives clamping (min 100)
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		defer p.Close()

		// At the limit: allowed.
		if _, err := p.Get(makeObject(100), "k0"); err != nil {
			t.Fatalf("object with 100 keys (at limit) should pass, got: %v", err)
		}
		// Over the limit: rejected before any path processing.
		_, err = p.Get(makeObject(101), "k0")
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("object with 101 keys should be rejected with ErrSizeLimit, got: %v", err)
		}
	})

	t.Run("array elements", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxArrayElements = 100
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		defer p.Close()

		// At the limit: allowed.
		var out []any
		if err := p.Parse(makeArray(100), &out); err != nil {
			t.Fatalf("array with 100 elements (at limit) should pass, got: %v", err)
		}
		// Over the limit: rejected.
		err = p.Parse(makeArray(101), &out)
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("array with 101 elements should be rejected with ErrSizeLimit, got: %v", err)
		}
	})

	t.Run("nested object still caught", func(t *testing.T) {
		// A wide nested object at depth 1 must be rejected even though the root
		// has few keys — this is the exact attack the limit exists to stop.
		cfg := DefaultConfig()
		cfg.MaxObjectKeys = 100
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		defer p.Close()

		nested := `{"wrapper":` + makeObject(101) + `}`
		_, err = p.Get(nested, "wrapper")
		if !errors.Is(err, ErrSizeLimit) {
			t.Fatalf("nested object with 101 keys should be rejected with ErrSizeLimit, got: %v", err)
		}
	})
}

// ============================================================================
// SECURITY BOUNDARY TESTS (merged from security_boundary_test.go)
// ============================================================================

// TestToInternalPatterns exercises toInternalPatterns (security.go).
func TestToInternalPatterns(t *testing.T) {
	out := toInternalPatterns([]DangerousPattern{
		{Pattern: "eval", Name: "eval-injection"},
	})
	if len(out) != 1 {
		t.Errorf("got %d internal patterns, want 1", len(out))
	}
	if len(toInternalPatterns(nil)) != 0 {
		t.Error("nil input should yield empty result")
	}
}

// TestSecurity_CustomDangerousPattern pins ONLY the AdditionalDangerousPatterns field form
// (scanCustomPatterns, security.go): a per-processor pattern rejects a document carrying it.
// This is the field-side complement of TestConfigAddDangerousPattern_Method, which covers
// the method form, encode paths, Clone survival, and the default-config control.
func TestSecurity_CustomDangerousPattern(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "mybomb", Name: "bomb"}}
	p, _ := New(cfg)
	defer p.Close()

	var target map[string]any
	err := p.Parse(`{"x":"this has mybomb in it"}`, &target)
	if err == nil {
		t.Error("expected custom dangerous pattern to be rejected")
	}
}

// TestSecurity_EmptyGlobalPatternDropped pins the global registry's empty-pattern guard:
// an empty/whitespace-only Pattern can never match (IndexIgnoreCase returns -1 for an empty
// needle), so registering one must not leave a silently inert entry in ListDangerousPatterns
// — the same fail-open Config.Validate closes on AdditionalDangerousPatterns.
func TestSecurity_EmptyGlobalPatternDropped(t *testing.T) {
	before := len(ListDangerousPatterns())
	RegisterDangerousPattern(DangerousPattern{Pattern: "", Name: "empty"})
	RegisterDangerousPattern(DangerousPattern{Pattern: "   \t", Name: "whitespace"})
	after := len(ListDangerousPatterns())
	if after != before {
		t.Fatalf("empty patterns must be dropped: before=%d after=%d", before, after)
	}
}

// TestSecurity_NonASCIIPath exercises validatePathSecurity non-ASCII / NFC path
// (security.go): must not panic and must remain usable.
func TestSecurity_NonASCIIPath(t *testing.T) {
	// Package-level Get: no processor receiver needed (the dead
	// `p, _ := New()` receiver was removed).
	v, err := Get(`{"café":1}`, "café")
	if err != nil {
		t.Errorf("non-ASCII property path should resolve, got %v", err)
	}
	if v != float64(1) {
		t.Errorf("Get(non-ASCII path) = %v, want 1", v)
	}
}

// TestWindowPrefilterEquivalence guards the scanWindowForPatterns single-pass scanner's
// existence mode: scanWindowPatterns(w, nil) must report true exactly when at least one built-in
// dangerous pattern occurs case-insensitively in the window (context-free — the word-boundary
// check stays with the ordered loop). If this equivalence breaks in EITHER direction, scanning
// either misses dangerous content (false negative) or the pass gains
// nothing (always-true degeneration).
func TestWindowPrefilterEquivalence(t *testing.T) {
	corpus := []string{
		// Clean windows: candidate first letters present, no full pattern.
		`{"id":1,"name":"user42","email":"user42@example.com","active":true}`,
		`{"note":"evaluate options on time; once done, proceed"}`,
		`{"html":"bold text here"}`,
		`{"proto_col":"x","construct":"y"}`,
		// Pattern occurrences, various shapes and cases.
		`{"x":"onerror"}`,
		`{"x":"ONERROR"}`,
		`{"x":"myonerrorx"}`, // mid-word: context check declines, pattern still occurs
		`{"x":"<script>alert(1)</script>"}`,
		`{"x":"<SCRIPT"}`,
		`{"x":"javascript:alert(1)"}`,
		`{"x":"eval(1)"}`,
		`{"x":"new function(){}"}`,
		`{"x":"__defineGetter__"}`,
		`{"x":"setTimeout(x,1)"}`,
		`{"x":"document.cookie"}`,
		`{"x":"expression(a)"}`,
		`{"x":"atob(ZXZhbA==)"}`,
		`{"x":"constructor["}`,
		`{"x":"prototype.v"}`,
		`{"x":"__proto__"}`,
		`{"x":"VbScRiPt:go"}`, // scattered case
		// Edge shapes.
		``,
		`e`,
		`<`,
		`_`,
		`onload`,
		`{"a":"eval(`, // truncated at pattern boundary
		strings.Repeat("o", 100) + "nerror",
		strings.Repeat("x", 5000) + "eval(",
	}

	for _, w := range corpus {
		// Reference: the pre-optimization semantics — any pattern found by fastIndexIgnoreCase
		// anywhere in the window.
		reference := false
		for _, dp := range dangerousPatterns {
			if fastIndexIgnoreCase(w, dp.pattern) != -1 {
				reference = true
				break
			}
		}
		if got := scanWindowPatterns(w, nil); got != reference {
			t.Errorf("window %q: prefilter=%v, reference(any pattern occurrence)=%v", w, got, reference)
		}
	}
}

// TestFirstOccurrenceRecording guards the recording mode of scanWindowPatterns: the position
// filed for every built-in pattern must equal what a per-pattern fastIndexIgnoreCase scan reports
// (its FIRST occurrence). scanWindowForPatterns builds its ordered reporting loop
// on these positions, so a drift here would change which occurrence the word-context check sees.
func TestFirstOccurrenceRecording(t *testing.T) {
	corpus := []string{
		// Clean window: nothing recorded.
		`{"id":1,"name":"user42","note":"evaluate options on time"}`,
		// Single occurrences, several patterns, mixed case.
		`{"x":"ONERROR"}`,
		`{"x":"<script>alert(1)</script>"}`,
		`{"x":"setTimeout(f,10)"}`,
		// Same pattern twice: only the FIRST position may be recorded.
		`{"a":"onerror later","b":"earlier onerror"}`,
		// Position order vs pattern order: "atob(" occurs EARLIER in the window than "__proto__",
		// but both must be recorded independently.
		`{"a":"atob(x)","b":"__proto__"}`,
		// First occurrence in benign word context, second standalone.
		`{"x":"myonerrorx and onerror"}`,
		// Edge shapes.
		``,
		`onload`,
		`{"a":"eval(`,
		strings.Repeat("x", 5000) + "eval(",
	}

	for _, w := range corpus {
		first := make([]int32, len(dangerousPatterns))
		for i := range first {
			first[i] = -1
		}
		scanWindowPatterns(w, first)

		for i, dp := range dangerousPatterns {
			want := fastIndexIgnoreCase(w, dp.pattern)
			if got := int(first[i]); got != want {
				t.Errorf("window %q pattern %q: recorded first=%d, fastIndexIgnoreCase=%d",
					w, dp.pattern, got, want)
			}
		}
	}
}

// TestScanWindowErrorEquivalence pins scanWindowForPatterns to the reference shape (existence
// prefilter, then one fastIndexIgnoreCase rescan per pattern): both must select the SAME error —
// same pattern (list order, not position order) and same message — or both return nil. the re-gate contract
// P0-3 closed the historical quirk that only a pattern's FIRST occurrence got the word-context
// check (a benign first occurrence shielded a dangerous second one); both shapes now
// context-check every occurrence. TestGEN001_FirstOccurrenceShieldingClosed is a pipeline-level
// regression test for the a first-occurrence-shielding bypass fix: a benign word-internal first occurrence
// of a dangerous pattern must not shield a later standalone occurrence. The pre-fix scanner
// context-checked only the FIRST occurrence per pattern, so this payload passed validation.
func TestGEN001_FirstOccurrenceShieldingClosed(t *testing.T) {
	shielded := []string{
		`{"x":"myonerrorx then onerror"}`,
		`{"a":"evaluate it","b":"eval(1)"}`,
		`{"a":"myatobx","b":"atob(ZXZhbA==)"}`,
	}
	for _, in := range shielded {
		var v any
		if err := Unmarshal([]byte(in), &v); err == nil {
			t.Errorf("Unmarshal(%s) = nil error, want security violation", in)
		}
		if Valid([]byte(in)) {
			t.Errorf("Valid(%s) = true, want false", in)
		}
	}
	// Benign word-internal occurrences alone must still pass.
	for _, in := range []string{`{"x":"myonerrorx"}`, `{"x":"evaluate the options"}`} {
		var v any
		if err := Unmarshal([]byte(in), &v); err != nil {
			t.Errorf("Unmarshal(%s) = %v, want nil", in, err)
		}
	}
}

func TestScanWindowErrorEquivalence(t *testing.T) {
	sv := newSecurityValidator(
		100*1024*1024, // maxJSONSize
		1024,          // maxPathLength
		200,           // maxNestingDepth
		false,         // fullSecurityScan
		false,         // disableDefaultPatterns
		false,         // detectDuplicateKeys
		nil,           // additionalPatterns
		100000,        // maxObjectKeys
		100000,        // maxArrayElements
	)
	// scanCustomPatterns reads the global registry live; keep it empty so the comparison isolates
	// the built-in path.
	clearDangerousPatterns()
	defer clearDangerousPatterns()

	legacyErr := func(w string) error {
		if scanWindowPatterns(w, nil) {
			for _, dp := range dangerousPatterns {
				if idx := fastIndexIgnoreCase(w, dp.pattern); idx != -1 {
					// every occurrence context-checked — matching
					// the fixed production semantics.
					if sv.indexInDangerousContext(w, dp.pattern, idx) >= 0 {
						return newSecurityError("validate_json_security", fmt.Sprintf("dangerous pattern: %s", dp.name))
					}
				}
			}
		}
		return nil
	}

	corpus := []string{
		// Clean.
		`{"id":1,"note":"plain"}`,
		// Dangerous in context: each must error identically on both paths.
		`{"x":"<script>alert(1)</script>"}`,
		`{"x":"javascript:alert(1)"}`,
		`{"x":"eval(1)"}`,
		`{"x":"__proto__"}`,
		`{"x":"constructor[0]"}`,
		`{"x":"prototype.x"}`,
		`{"x":"document.cookie"}`,
		`{"x":"__defineGetter__"}`,
		// Occurs but word context declines: both paths return nil.
		`{"x":"myonerrorx"}`,
		`{"x":"evaluate the options"}`,
		// the benign FIRST occurrence must NOT shield
		// the SECOND standalone one — both paths must now error.
		`{"x":"myonerrorx then onerror"}`,
		// Position vs list order: "atob(" appears before "__proto__", but __proto__ (list index
		// 0) wins the error on both paths.
		`{"a":"atob(x)","b":"__proto__"}`,
		// Case variations.
		`{"x":"OnErRoR=y"}`,
		`{"x":"VbScRiPt:go"}`,
		// Truncated at pattern boundary.
		`{"a":"eval(`,
		// Standalone edge shapes.
		``,
		`onerror`,
		`<svg`,
	}

	for _, w := range corpus {
		want := legacyErr(w)
		_, got := sv.scanWindowForPatterns(w, nil) // nil = empty global snapshot

		switch {
		case want == nil && got == nil:
			// agree: benign
		case want == nil || got == nil:
			t.Errorf("window %q: legacy error=%v, new error=%v", w, want, got)
		case want.Error() != got.Error():
			t.Errorf("window %q: legacy error=%q, new error=%q", w, want.Error(), got.Error())
		}
	}
}

// TestSensitivePatternScan guards the single-pass sensitive-pattern scan:
// the first-byte-bucketed walk must report true exactly when the previous
// per-pattern strings.Contains loop did (same lowercasing, same existence
// semantics), for benign keys/values, occurrences in any position or case,
// boundary lengths, and strings dense in bucket-first-bytes.
func TestSensitivePatternScan(t *testing.T) {
	sv := newSecurityValidator(
		100*1024*1024, 1024, 200,
		false, false, false, nil, 100000, 100000,
	)
	defer sv.Close()

	reference := func(s string) bool {
		if len(s) < minSensitivePatternLen {
			return false
		}
		if !isLowercaseASCII(s) {
			s = strings.ToLower(s)
		}
		for _, p := range sensitivePatterns {
			if strings.Contains(s, p) {
				return true
			}
		}
		return false
	}

	corpus := []string{
		// Benign keys and values.
		"user", "name", "email", "description", "note about nothing special",
		"created_at", "isActive", "plain data 42",
		strings.Repeat("description_", 200),
		// Occurrences: prefix, suffix, mid-word, mixed case, exact pattern.
		"password", "user_password", "PASSWORD", "paSSwordX", "x-password-y",
		"bearer token", "X-API-KEY", "authorization", "social_security_number",
		"aws_secret", "session_id", "creditcard", "jwt", "cvv",
		// Substring traps: benign words CONTAINING a short pattern.
		"pinned", "authentication", "secretsauce", "keyed",
		// Boundary lengths: below/above the shortest pattern (3).
		"s", "cv", "jw", "pwd", "pw",
		// Non-ASCII that lowercases differently than the pattern.
		"PÄSSWORD", "pässword",
		"",
	}

	for _, s := range corpus {
		want := reference(s)
		if got := sv.containsSensitivePatterns(s); got != want {
			t.Errorf("containsSensitivePatterns(%q) = %v, reference(per-pattern loop) = %v", s, got, want)
		}
	}
}

// TestStructureLimits pins validateStructureLimits to the two-pass shape: nesting
// scan to completion, then the container scan only when nesting passed. The merged single pass
// must select the SAME error for every (validator, document) pair — including the precedence rule
// that a nesting violation beats a container violation even when the container one occurs EARLIER
// in the text, the first-textual-violation order within each class, the end-of-scan unbalanced
// check, and the large-input-only bracket anomaly checks (consecutive opens / total brackets,
// ≥64KB).
func TestStructureLimits(t *testing.T) {
	validators := []struct {
		name                string
		maxNestingDepth     int
		maxObjectKeys       int
		maxArrayElements    int
		detectDuplicateKeys bool
	}{
		{"defaults", 200, 100000, 100000, false},
		{"tight-depth", 3, 100000, 100000, false},
		{"tight-keys", 200, 5, 100000, false},
		{"tight-elements", 200, 100000, 5, false},
		{"dup-detection", 200, 100000, 100000, true},
		{"unlimited-containers", 200, -1, -1, false},
		{"zero-depth-defaults-to-100", 0, 100000, 100000, false},
	}

	pad := strings.Repeat(" ", securityNestingValidationThreshold) // pushes docs over 64KB
	oversizedObj := `{"k0":0,"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9}`

	docs := []string{
		// Clean documents of various shapes.
		`{}`,
		`[]`,
		`[[[]]]`,
		`{"a":[1,2,{"b":3}],"s":"x\"y\\z","t":true}`,
		`{"brackets":"[not a bracket] {also not}","esc":"\\"quoted\\""}`,
		`  [ 1 , 2 ]  `,
		`"just a string"`,
		`123`,
		`null`,
		// Nesting-class violations.
		strings.Repeat("[", 4),         // exceeds tight-depth(3); unbalanced
		`{"a":{"b":{"c":{"d":1}}}}`,    // depth 4 via objects
		strings.Repeat("[", 101),       // exceeds zero-depth fallback (100)
		pad + strings.Repeat("[", 101), // large path: consecutive opens fire first
		strings.Repeat("[]", 500001),   // large path: total brackets > 1M
		// Unbalanced (end-of-scan, nesting class).
		`[`,
		`]`,
		`{]`,
		`{"a":1]`,
		// Container-class violations.
		oversizedObj,                // 10 keys > tight-keys(5)
		`[1,2,3,4,5,6]`,             // 6 elements > tight-elements(5)
		`{"a":1,"a":2}`,             // duplicate key (dup-detection validator)
		`{"a":1,"a":2,"b":3,"c":4}`, // dup fires before oversized-pop
		// Both classes: container violation textually EARLIER, nesting later —
		// the nesting error must win (the container scan never used to run).
		oversizedObj + strings.Repeat("[", 4),
		// Clean large documents.
		`{"pad":"` + strings.Repeat("a", securityNestingValidationThreshold) + `"}`,
		pad + `[[[[]]]]`,
	}

	for _, v := range validators {
		sv := newSecurityValidator(
			100*1024*1024, 1024, v.maxNestingDepth,
			false, false, v.detectDuplicateKeys, nil,
			v.maxObjectKeys, v.maxArrayElements,
		)
		reference := func(doc string) error {
			if err := sv.validateNestingDepth(doc); err != nil {
				return err
			}
			return sv.validateContainerCounts(doc)
		}

		for _, doc := range docs {
			want := reference(doc)
			got := sv.validateStructureLimits(doc)

			switch {
			case want == nil && got == nil:
				// agree: valid
			case want == nil || got == nil:
				t.Errorf("validator %s doc %.40q: reference=%v, merged=%v", v.name, doc, want, got)
			case want.Error() != got.Error():
				t.Errorf("validator %s doc %.40q: reference=%q, merged=%q", v.name, doc, want.Error(), got.Error())
			}
		}
	}
}

// ============================================================================
// TEST-ONLY SECURITY HELPERS (moved from security.go in the hardening cleanup:
// they had no production callers and exist only as test conveniences).
// ============================================================================

// clearDangerousPatterns removes all custom patterns from the global registry.
// Use with caution - this does not affect built-in patterns.
func clearDangerousPatterns() {
	globalPatternRegistry.clear()
}

// validateNestingDepth and validateContainerCounts below are the pre-P-003 two-pass structural
// scans, preserved verbatim (moved from security.go when validateStructureLimits merged them
// into one pass) as the REFERENCE implementation TestStructureLimits checks the merged walk
// against: reference = validateNestingDepth to completion, then validateContainerCounts only
// if nesting passed. They have no production callers. Their direct test
// (TestValidateContainerCounts* table) also keeps exercising them unchanged.
func (sv *securityValidator) validateNestingDepth(jsonStr string) error {
	// SECURITY: Validate nesting depth for all inputs regardless of size.
	// Use a faster scan for small JSON (< 64KB) by only checking depth,
	// and full scan for larger inputs that also track total brackets.
	// Small but deeply nested JSON can still cause stack overflow during processing.
	if len(jsonStr) < securityNestingValidationThreshold {
		// Fast path for small JSON: only check max depth, no bracket counting
		depth := 0
		inString := false
		escaped := false
		maxCheckDepth := sv.maxNestingDepth
		if maxCheckDepth <= 0 {
			maxCheckDepth = 100
		}
		for i := 0; i < len(jsonStr); i++ {
			c := jsonStr[i]
			if escaped {
				escaped = false
				continue
			}
			if inString {
				if c == byte(0x5c) {
					escaped = true
				} else if c == '"' {
					inString = false
				}
				continue
			}
			switch c {
			case '"':
				inString = true
			case '{', '[':
				depth++
				if depth > maxCheckDepth {
					return newOperationError("validate_nesting_depth",
						fmt.Sprintf("nesting depth %d exceeds maximum %d", depth, maxCheckDepth), ErrDepthLimit)
				}
			case '}', ']':
				depth--
			}
			// A backslash outside a string (unreachable as an escape marker) is simply ignored,
			// matching the parser's tolerance for stray bytes — malformed JSON is rejected
			// downstream by encoding/json anyway.
		}
		if depth != 0 {
			return newOperationError("validate_nesting_depth",
				"unbalanced brackets in JSON structure", ErrInvalidJSON)
		}
		return nil
	}

	depth := 0
	inString := false
	escaped := false
	maxCheckDepth := sv.maxNestingDepth
	if maxCheckDepth <= 0 {
		maxCheckDepth = 100 // Default max depth
	}

	// SECURITY: Track total bracket count to prevent DoS attacks
	// Attackers can create shallow but massive bracket structures
	// Set limit high enough for normal use but prevent excessive structures
	totalBrackets := 0
	maxTotalBrackets := securityMaxTotalBrackets

	// SECURITY: Track consecutive opening brackets for anomaly detection
	consecutiveOpens := 0
	maxConsecutiveOpens := securityMaxConsecutiveOpens

	// Use byte-level iteration for better performance
	// Check all JSON regardless of size to prevent depth-based attacks
	for i := 0; i < len(jsonStr); i++ {
		c := jsonStr[i]

		if escaped {
			escaped = false
			continue
		}

		switch c {
		case '\\':
			if inString {
				escaped = true
			}
		case '"':
			inString = !inString
		case '{', '[':
			if !inString {
				depth++
				totalBrackets++
				consecutiveOpens++

				// SECURITY: Check for too many consecutive opens (potential attack)
				if consecutiveOpens > maxConsecutiveOpens {
					return newOperationError("validate_nesting_depth",
						fmt.Sprintf("too many consecutive opening brackets at position %d", i), ErrDepthLimit)
				}

				if depth > maxCheckDepth {
					return newOperationError("validate_nesting_depth",
						fmt.Sprintf("nesting depth %d exceeds maximum %d", depth, maxCheckDepth), ErrDepthLimit)
				}

				// SECURITY: Check total bracket count
				if totalBrackets > maxTotalBrackets {
					return newOperationError("validate_nesting_depth",
						fmt.Sprintf("total bracket count %d exceeds maximum %d", totalBrackets, maxTotalBrackets), ErrDepthLimit)
				}
			}
		case '}', ']':
			if !inString {
				depth--
				totalBrackets++
				consecutiveOpens = 0 // Reset on closing bracket
			}
		default:
			consecutiveOpens = 0 // Reset on non-bracket character
		}
	}

	// SECURITY: Check for unbalanced brackets
	if depth != 0 {
		return newOperationError("validate_nesting_depth",
			"unbalanced brackets in JSON structure", ErrInvalidJSON)
	}

	return nil
}

// validateContainerCounts is the container scan (reference for TestStructureLimits;
// see the comment above validateNestingDepth).
func (sv *securityValidator) validateContainerCounts(jsonStr string) error {
	maxKeys := sv.maxObjectKeys
	maxElements := sv.maxArrayElements
	// Both unlimited — nothing to enforce. (Config validation clamps these to >=100,
	// so this is a defensive guard for the unlimited sentinel.) Duplicate-key detection reuses
	// this same walk, so it must also proceed.
	if maxKeys <= 0 && maxElements <= 0 && !sv.detectDuplicateKeys {
		return nil
	}

	detectDup := sv.detectDuplicateKeys

	stack := make([]containerFrame, 0, 32)

	inString := false
	escaped := false

	for i := 0; i < len(jsonStr); i++ {
		c := jsonStr[i]

		if escaped {
			escaped = false
			continue
		}
		if inString {
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
				// Duplicate-key check: a string just closed in key position
				// of an object frame. Containers cannot open inside a string, so the frame seen
				// here is the one that was on top when the key opened. Keys are compared as raw
				// bytes: two spellings that differ only by escape encoding (same key written once
				// plainly and once as a unicode-escape sequence) are treated as DISTINCT here —
				// one deliberate divergence from the production scan, which normalizes unicode
				// escapes before comparing and therefore rejects such pairs (see the EQUIVALENCE
				// CONTRACT exemption in scanStructureLimits). Keep this corpus free
				// of escape-encoded duplicate keys or add an explicit divergence table
				// before adding any.
				if detectDup && len(stack) > 0 {
					top := &stack[len(stack)-1]
					if !top.isArray && top.keyStart >= 0 {
						key := jsonStr[top.keyStart:i]
						top.keyStart = -1
						if top.keySet == nil {
							top.keySet = make(map[string]struct{}, 8)
						}
						if _, dup := top.keySet[key]; dup {
							return newOperationError("validate_container_counts",
								fmt.Sprintf("duplicate object key %q", key), ErrDuplicateKey)
						}
						top.keySet[key] = struct{}{}
					}
				}
			}
			continue
		}

		switch c {
		case '"':
			inString = true
			if detectDup && len(stack) > 0 {
				top := &stack[len(stack)-1]
				// In an object, a string opening while expecting a child is a KEY (a value string
				// only follows ':', which clears expectingChild). Array strings are values —
				// not tracked.
				if !top.isArray && top.expectingChild {
					top.keyStart = i + 1
				}
			}
			noteValueStart(stack)
		case '{', '[':
			// A container open is itself a value start in its parent...
			noteValueStart(stack)
			// ...then descend into the new container.
			stack = append(stack, containerFrame{
				isArray:        c == '[',
				expectingChild: true,
				keyStart:       -1,
			})
		case '}', ']':
			if len(stack) > 0 {
				frame := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if frame.isArray {
					if maxElements > 0 && frame.count > maxElements {
						return newOperationError("validate_container_counts",
							fmt.Sprintf("array has %d elements, exceeds maximum %d", frame.count, maxElements),
							ErrSizeLimit)
					}
				} else {
					if maxKeys > 0 && frame.count > maxKeys {
						return newOperationError("validate_container_counts",
							fmt.Sprintf("object has %d keys, exceeds maximum %d", frame.count, maxKeys),
							ErrSizeLimit)
					}
				}
			}
		case ',':
			if len(stack) > 0 {
				stack[len(stack)-1].expectingChild = true
			}
		case ':':
			// Object key/value separator. The key was already counted as a value
			// start; nothing to do. (A ':' outside an object is malformed JSON
			// and is rejected by the parser downstream.)
		default:
			// Whitespace is structural; any other byte is the leading byte of a primitive value
			// (digit, '-', 't'/'f'/'n', etc.).
			if !isSpace(c) {
				noteValueStart(stack)
			}
		}
	}

	return nil
}

// getDefaultPatterns returns the built-in dangerous patterns as DangerousPattern values.
// All default patterns are considered Critical level.
// PERFORMANCE: Cached to avoid repeated allocation — the result is immutable.
var getDefaultPatterns = sync.OnceValue(func() []DangerousPattern {
	result := make([]DangerousPattern, len(dangerousPatterns))
	for i, p := range dangerousPatterns {
		result[i] = DangerousPattern{
			Pattern: p.pattern,
			Name:    p.name,
			Level:   PatternLevelCritical,
		}
	}
	return result
})

// getCriticalPatterns returns patterns that are always fully scanned.
// PERFORMANCE: Cached to avoid repeated allocation — the result is immutable.
var getCriticalPatterns = sync.OnceValue(func() []DangerousPattern {
	result := make([]DangerousPattern, len(criticalPatterns))
	for i, p := range criticalPatterns {
		result[i] = DangerousPattern{
			Pattern: p.pattern,
			Name:    p.name,
			Level:   PatternLevelCritical,
		}
	}
	return result
})

// TestValidateFilePath_Matrix consolidates the eight identical-scaffold
// validateFilePath tables (device names, traversal, ADS, path length, null
// bytes, UNC, edge cases, Windows components) plus the former standalone
// invalid-chars / real-paths / normalization / cross-platform tables into one
// table-driven test. Rows flagged windows=true replace the per-function
// runtime.GOOS skips and are skipped silently on other platforms.
func TestValidateFilePath_Matrix(t *testing.T) {
	processor, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer processor.Close()

	rows := []struct {
		group       string
		windows     bool
		name        string
		filePath    string
		expectError bool
	}{
		{
			group:       "device-names",
			windows:     true,
			name:        "CON device",
			filePath:    "CON",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "PRN device",
			filePath:    "PRN",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "AUX device",
			filePath:    "AUX",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "NUL device",
			filePath:    "NUL",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "COM1 device",
			filePath:    "COM1",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "COM9 device",
			filePath:    "COM9",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "COM0 device",
			filePath:    "COM0",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "LPT1 device",
			filePath:    "LPT1",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "LPT9 device",
			filePath:    "LPT9",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "LPT0 device",
			filePath:    "LPT0",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "CONIN device",
			filePath:    "CONIN$",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "CONOUT device",
			filePath:    "CONOUT$",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "device with extension",
			filePath:    "CON.txt",
			expectError: true,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "normal file",
			filePath:    "normal.json",
			expectError: false,
		},
		{
			group:       "device-names",
			windows:     true,
			name:        "path with device",
			filePath:    "data/CON",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "double dot traversal",
			filePath:    "../../etc/passwd",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "URL encoded traversal",
			filePath:    "%2e%2e/%2e%2e/etc/passwd",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "double URL encoded",
			filePath:    "%252e%252e/%252e%252e",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "mixed encoding traversal",
			filePath:    "..%2fetc/passwd",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "Windows backslash encoded",
			filePath:    "..%5cetc/passwd",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "UTF-8 overlong encoding",
			filePath:    "..%c0%af/etc/passwd",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "partial double encoding",
			filePath:    "..%2e",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "null byte injection",
			filePath:    "file.txt\x00",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "newline injection",
			filePath:    "file.txt%0a",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "carriage return injection",
			filePath:    "file.txt%0d",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "tab injection",
			filePath:    "file.txt%09",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "five consecutive dots",
			filePath:    ".....//etc/passwd",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "six consecutive dots",
			filePath:    "......//etc/passwd",
			expectError: true,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "normal path",
			filePath:    "data/user/profile.json",
			expectError: false,
		},
		{
			group:       "traversal",
			windows:     false,
			name:        "absolute path",
			filePath:    "/home/user/data.json",
			expectError: false,
		},
		{
			group:       "alternate-data-stream",
			windows:     true,
			name:        "ADS with colon",
			filePath:    "file.txt:stream",
			expectError: true,
		},
		{
			group:       "alternate-data-stream",
			windows:     true,
			name:        "ADS with $DATA",
			filePath:    "file.txt:$DATA",
			expectError: true,
		},
		{
			group:       "alternate-data-stream",
			windows:     true,
			name:        "complex ADS",
			filePath:    "file.txt:stream:$DATA",
			expectError: true,
		},
		{
			group:       "alternate-data-stream",
			windows:     true,
			name:        "drive letter not ADS",
			filePath:    "C:/data/file.txt",
			expectError: false,
		},
		{
			group:       "alternate-data-stream",
			windows:     true,
			name:        "drive letter with colon",
			filePath:    "C:data/file.txt",
			expectError: false,
		},
		{
			group:       "path-length",
			windows:     false,
			name:        "exceeds max length",
			filePath:    strings.Repeat("a", maxPathLength+1),
			expectError: true,
		},
		{
			group:   "path-length",
			windows: false,
			name:    "exactly max length (absolute)",
			// The cap applies to the RESOLVED (absolute) form, so at-cap acceptance is
			// pinned with a platform-absolute path — Abs is the identity on it.
			filePath: func() string {
				if runtime.GOOS == "windows" {
					return `C:\` + strings.Repeat("b", maxPathLength-8) + ".json" // 3 + fill + 5 = 5000
				}
				return "/" + strings.Repeat("b", maxPathLength-6) + ".json" // 1 + fill + 5 = 5000
			}(),
			expectError: false,
		},
		{
			group:   "path-length",
			windows: false,
			name:    "relative at cap resolves over cap",
			// A RELATIVE path at the cap grows by the working-directory prefix during Abs
			// and is rejected against the resolved form (the length check moved after Abs).
			filePath:    strings.Repeat("b", maxPathLength),
			expectError: true,
		},
		{
			group:       "path-length",
			windows:     false,
			name:        "normal length",
			filePath:    "data/user/profile.json",
			expectError: false,
		},
		{
			group:       "null-bytes",
			windows:     false,
			name:        "null at start",
			filePath:    "\x00file.txt",
			expectError: true,
		},
		{
			group:       "null-bytes",
			windows:     false,
			name:        "null in middle",
			filePath:    "file\x00.txt",
			expectError: true,
		},
		{
			group:       "null-bytes",
			windows:     false,
			name:        "null at end",
			filePath:    "file.txt\x00",
			expectError: true,
		},
		{
			group:       "null-bytes",
			windows:     false,
			name:        "multiple nulls",
			filePath:    "file\x00\x00.txt",
			expectError: true,
		},
		{
			group:       "unc",
			windows:     true,
			name:        "UNC with backslashes",
			filePath:    "\\\\server\\share\\file.txt",
			expectError: true,
		},
		{
			group:       "unc",
			windows:     true,
			name:        "UNC with forward slashes",
			filePath:    "//server/share/file.txt",
			expectError: true,
		},
		{
			group:       "unc",
			windows:     true,
			name:        "local path",
			filePath:    "C:/data/file.txt",
			expectError: false,
		},
		{
			group:       "edge-cases",
			windows:     false,
			name:        "empty path",
			filePath:    "",
			expectError: true,
		},
		{
			group:       "edge-cases",
			windows:     false,
			name:        "single character",
			filePath:    "a",
			expectError: false,
		},
		{
			group:       "edge-cases",
			windows:     false,
			name:        "current directory",
			filePath:    ".",
			expectError: false,
		},
		{
			group:       "edge-cases",
			windows:     false,
			name:        "parent directory",
			filePath:    "..",
			expectError: true,
		},
		{
			group:       "edge-cases",
			windows:     false,
			name:        "file with extension",
			filePath:    "document.pdf",
			expectError: false,
		},
		{
			group:       "edge-cases",
			windows:     false,
			name:        "deep path",
			filePath:    "a/b/c/d/e/f/g/h/i/j/file.txt",
			expectError: false,
		},
		{
			group:       "components",
			windows:     true,
			name:        "valid absolute path",
			filePath:    "C:/Users/user/data.json",
			expectError: false,
		},
		{
			group:       "components",
			windows:     true,
			name:        "valid relative path",
			filePath:    "data/config.json",
			expectError: false,
		},
		{
			group:       "components",
			windows:     true,
			name:        "path with spaces",
			filePath:    "C:/Program Files/data.json",
			expectError: false,
		},
		{
			group:       "components",
			windows:     true,
			name:        "path with underscore",
			filePath:    "my_data/file.json",
			expectError: false,
		},
		{
			group:       "components",
			windows:     true,
			name:        "path with hyphen",
			filePath:    "my-data/file.json",
			expectError: false,
		},
		{
			group:       "components",
			windows:     true,
			name:        "path with pipe",
			filePath:    "data|file.json",
			expectError: true,
		},
		{
			group:       "components",
			windows:     true,
			name:        "path with asterisk",
			filePath:    "data/*.json",
			expectError: true,
		},
		{
			group:       "components",
			windows:     true,
			name:        "path with question mark",
			filePath:    "data/file?.json",
			expectError: true,
		},
		{
			group:       "windows-invalid-chars",
			windows:     true,
			name:        "path with less-than",
			filePath:    "data<file.json",
			expectError: true,
		},
		{
			group:       "windows-invalid-chars",
			windows:     true,
			name:        "path with greater-than",
			filePath:    "data>file.json",
			expectError: true,
		},
		{
			group:       "windows-invalid-chars",
			windows:     true,
			name:        "path with quote",
			filePath:    `data"file.json`,
			expectError: true,
		},
		{
			group:       "windows-invalid-chars",
			windows:     true,
			name:        "colon is not a drive letter",
			filePath:    `data:\file.json`,
			expectError: true,
		},
		{
			group:       "normalization",
			name:        "extra separators",
			filePath:    "data///config.json",
			expectError: false,
		},
	}

	for _, tt := range rows {
		if tt.windows && runtime.GOOS != "windows" {
			continue
		}
		t.Run(tt.group+"/"+tt.name, func(t *testing.T) {
			err := processor.validateFilePath(tt.filePath)
			if tt.expectError && err == nil {
				t.Errorf("path %q: expected rejection, got nil error", tt.filePath)
			}
			if !tt.expectError && err != nil {
				t.Errorf("path %q: unexpected error: %v", tt.filePath, err)
			}
		})
	}
}

// ============================================================================
// Pattern registry len/restore (folded from coverage_gaps_test.go)
// ============================================================================
// -----------------------------------------------------------------------------
// Pattern registry Len + restore contract (security.go)
// -----------------------------------------------------------------------------

// TestPatternRegistryLenAndRestore covers registry.size() and verifies the save/clear/restore
// cycle used by registry tests leaves defaults intact.
func TestPatternRegistryLenAndRestore(t *testing.T) {
	clearDangerousPatterns()
	// TEST-ISOLATION: the defaults repopulated below must NOT survive this test — the global
	// registry is read live by every later validation, and duplicated built-ins registered as
	// "custom" patterns would switch them to the any-match (no word-boundary exemption) rule,
	// breaking later benign-context pins (e.g. priority's "myonerrorx").
	t.Cleanup(clearDangerousPatterns)
	if got := globalPatternRegistry.size(); got != 0 {
		t.Fatalf("after Clear: Len = %d, want 0", got)
	}

	// The registry starts empty by default (built-ins live in the packaged dangerousPatterns
	// slice, not the runtime registry), so registering the defaults is the documented way
	// to repopulate it.
	for _, p := range getDefaultPatterns() {
		RegisterDangerousPattern(p)
	}
	if got, want := globalPatternRegistry.size(), len(getDefaultPatterns()); got != want || want == 0 {
		t.Errorf("after restore: Len = %d, want %d (and defaults must be non-empty)", got, want)
	}
}

// ============================================================================
// CONFIG-SCOPED SECURITY REGISTRATION
// ============================================================================

// TestConfigAddDangerousPattern_Method pins the Config.AddDangerousPattern method form:
// a processor-scoped pattern rejects documents carrying it on read and encode paths, the same
// document passes under the default config, and the pattern survives Config.Clone. Nil
// receivers are safe.
//
// Note (disclosed behavior): DangerousPattern.Level is currently metadata
// only — toInternalPatterns drops it, so every detected pattern rejects
// identically regardless of level.
func TestConfigAddDangerousPattern_Method(t *testing.T) {
	doc := `{"payload":"secret_marker_value"}`

	// The former nilReceiverNoPanic subtest was deleted:
	// boundary_test.go TestNilReceiverHelpers_Boundary pins the same nil-Config AddDangerousPattern
	// guard alongside the nil AddHook arm.

	t.Run("rejectsGet", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.AddDangerousPattern(DangerousPattern{
			Pattern: "secret_marker_value",
			Name:    "method-form probe",
			Level:   PatternLevelCritical,
		})
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()

		if _, err := p.Get(doc, "payload"); err == nil {
			t.Error("Get must reject a document carrying the scoped pattern")
		}
	})

	t.Run("marshalSkipsInputSideScan", func(t *testing.T) {
		// Disclosed current behavior (not a permanent guarantee): the dangerous-pattern scanner
		// guards untrusted JSON INPUT. Marshal receives an in-memory Go value — trusted
		// by construction — so its encoder output is not pattern-scanned; only
		// size/depth limits apply.
		cfg := DefaultConfig()
		cfg.AddDangerousPattern(DangerousPattern{Pattern: "secret_marker_value", Name: "encode-side probe"})
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer p.Close()
		if _, err := p.Marshal(map[string]any{"v": "has secret_marker_value inside"}); err != nil {
			t.Errorf("Marshal of a Go value is not pattern-scanned, got: %v", err)
		}
	})

	t.Run("survivesConfigClone", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.AddDangerousPattern(DangerousPattern{Pattern: "secret_marker_value", Name: "clone probe"})
		p, err := New(*cfg.Clone())
		if err != nil {
			t.Fatalf("New(clone): %v", err)
		}
		defer p.Close()
		if _, err := p.Get(doc, "payload"); err == nil {
			t.Error("cloned config must still carry the scoped pattern")
		}
	})

	t.Run("defaultConfigPassesSameDoc", func(t *testing.T) {
		if _, err := Get(doc, "payload"); err != nil {
			t.Errorf("default config must accept the document: %v", err)
		}
	})
}

// ============================================================================
// the re-gate contract production-hardening round (merged from hardening_test.go):
// root-path Set, duplicate-key detection, file-directory allowlist,
// SaveFileMode, indicator case invariants, TOCTOU-narrowed file opening.
// ============================================================================

// ============================================================================
// Root-path Set
// ============================================================================

func TestRootSetReplacesDocument(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	cases := []struct {
		name string
		path string
		want string
	}{
		{"empty path", "", `42`},
		{"dot path", ".", `{"fresh":true}`},
		{"json pointer root", "/", `["x"]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var value any
			switch tc.want {
			case `42`:
				value = 42
			case `{"fresh":true}`:
				value = map[string]any{"fresh": true}
			default:
				value = []string{"x"}
			}
			result, err := p.Set(`{"a":1}`, tc.path, value)
			if err != nil {
				t.Fatalf("root Set: %v", err)
			}
			assertJSONEqual(t, tc.want, result)
		})
	}

	// Root Get keeps returning the whole document.
	root, err := p.Get(`{"a":1}`, "")
	if err != nil {
		t.Fatalf("root Get: %v", err)
	}
	if _, ok := root.(map[string]any); !ok {
		t.Errorf("root Get should return the document, got %T", root)
	}

	// Root Delete remains unsupported.
	if _, err := p.Delete(`{"a":1}`, ""); err == nil {
		t.Error("expected error for root Delete")
	}
}

// ============================================================================
// Duplicate-key detection
// ============================================================================

func TestDetectDuplicateKeys(t *testing.T) {
	t.Run("default accepts last-wins", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		if _, err := p.Set(`{"a":1,"a":2}`, "a", 3); err != nil {
			t.Fatalf("default semantics must accept duplicate keys: %v", err)
		}
	})

	t.Run("opt-in rejects with ErrDuplicateKey", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DetectDuplicateKeys = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		_, err = p.Set(`{"a":1,"a":2}`, "a", 3)
		if !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("expected ErrDuplicateKey, got %v", err)
		}
	})

	t.Run("escape-spelling duplicates converge", func(t *testing.T) {
		// AD-002 R8: the parser folds \n and \u000a (likewise \t/\u0009, \"/\u0022, \//\u002f)
		// to the same key, so the detector must fold them identically — the short-escape
		// spelling previously stayed raw bytes in the comparison and evaded detection.
		cfg := DefaultConfig()
		cfg.DetectDuplicateKeys = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		for _, doc := range []string{
			`{"a\nb":1,"a\u000ab":2}`,
			`{"a\tb":1,"a\u0009b":2}`,
			`{"a\"b":1,"a\u0022b":2}`,
			`{"a\/b":1,"a\u002fb":2}`,
			`{"ab":1,"\u0061b":2}`, // \u0061='a': decodes to the same "ab" key
		} {
			if _, err := p.Set(doc, "a", 3); !errors.Is(err, ErrDuplicateKey) {
				t.Errorf("%s: expected ErrDuplicateKey, got %v", doc, err)
			}
		}
		// Control: genuinely distinct spellings must stay accepted.
		if _, err := p.Set(`{"a\nb":1,"a\\nb":2}`, "a", 3); err != nil {
			t.Errorf("distinct escaped keys must stay accepted: %v", err)
		}
	})

	t.Run("per-call config enables detection", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		_, err = p.Set(`{"a":1,"a":2}`, "a", 3, Config{DetectDuplicateKeys: true})
		if !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("expected ErrDuplicateKey from per-call cfg, got %v", err)
		}
	})

	t.Run("nested duplicates rejected", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DetectDuplicateKeys = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		_, err = p.Set(`{"a":1,"b":{"x":1,"x":2}}`, "a", 3)
		if !errors.Is(err, ErrDuplicateKey) {
			t.Fatalf("expected ErrDuplicateKey for nested duplicate, got %v", err)
		}
	})

	t.Run("array string repeats are not keys", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DetectDuplicateKeys = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		if _, err := p.Set(`["d","d"]`, "0", "e"); err != nil {
			t.Fatalf("repeated array elements must not be flagged: %v", err)
		}
	})

	t.Run("distinct keys accepted", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DetectDuplicateKeys = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		if _, err := p.Set(`{"a":1,"b":2}`, "a", 3); err != nil {
			t.Fatalf("distinct keys must be accepted: %v", err)
		}
	})
}

// ============================================================================
// File-directory allowlist
// ============================================================================

func TestAllowedFileDirs(t *testing.T) {
	allowed := t.TempDir()
	other := t.TempDir() // outside the allowlist

	cfg := DefaultConfig()
	cfg.AllowedFileDirs = []string{allowed}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	t.Run("write and read inside allowed dir", func(t *testing.T) {
		path := filepath.Join(allowed, "sub", "data.json")
		if err := p.SaveToFile(path, map[string]any{"k": 1}); err != nil {
			t.Fatalf("SaveToFile inside allowlist: %v", err)
		}
		if _, err := p.LoadFromFile(path); err != nil {
			t.Fatalf("LoadFromFile inside allowlist: %v", err)
		}
	})

	t.Run("write outside rejected", func(t *testing.T) {
		path := filepath.Join(other, "data.json")
		err := p.SaveToFile(path, map[string]any{"k": 1})
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("expected ErrSecurityViolation, got %v", err)
		}
	})

	t.Run("read outside rejected", func(t *testing.T) {
		path := filepath.Join(other, "data.json")
		if err := os.WriteFile(path, []byte(`{"a":1}`), 0644); err != nil {
			t.Fatal(err)
		}
		_, err := p.LoadFromFile(path)
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("expected ErrSecurityViolation, got %v", err)
		}
	})

	t.Run("per-call override replaces list", func(t *testing.T) {
		// The per-call list widens access to `other` but no longer includes
		// `allowed` — override semantics, not union.
		override := Config{AllowedFileDirs: []string{other}}
		if err := p.SaveToFile(filepath.Join(other, "ovr.json"), map[string]any{"k": 1}, override); err != nil {
			t.Fatalf("per-call allowlist should permit other: %v", err)
		}
		err := p.SaveToFile(filepath.Join(allowed, "ovr.json"), map[string]any{"k": 1}, override)
		if !errors.Is(err, ErrSecurityViolation) {
			t.Fatalf("per-call override should exclude allowed dir, got %v", err)
		}
	})
}

func TestAllowedFileDirsValidation(t *testing.T) {
	t.Run("relative entries are absolutized with a warning", func(t *testing.T) {
		cfg := Config{AllowedFileDirs: []string{"data", ""}}
		warnings := cfg.ValidateWithWarnings()

		if len(cfg.AllowedFileDirs) != 1 {
			t.Fatalf("empty entry must be dropped, got %v", cfg.AllowedFileDirs)
		}
		if !filepath.IsAbs(cfg.AllowedFileDirs[0]) {
			t.Errorf("relative entry must be absolutized, got %q", cfg.AllowedFileDirs[0])
		}
		found := false
		for _, w := range warnings {
			if w.Field == "AllowedFileDirs" {
				found = true
			}
		}
		if !found {
			t.Error("expected an AllowedFileDirs warning")
		}
	})

	t.Run("sibling-prefix directory is not inside", func(t *testing.T) {
		// /a/base-secret must not be reachable via allowlist /a/base
		if pathWithinDir("/a/base-secret/f.json", "/a/base") {
			t.Error("sibling directory with shared prefix must not match")
		}
		if !pathWithinDir("/a/base/f.json", "/a/base") {
			t.Error("direct child must match")
		}
	})
}

// ============================================================================
// SaveFileMode
// ============================================================================

func TestSaveFileMode(t *testing.T) {
	t.Run("new file honors configured mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows only honors the read-only bit; permission-bit assertions are POSIX-only")
		}
		cfg := DefaultConfig()
		cfg.SaveFileMode = 0600
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		path := filepath.Join(t.TempDir(), "secret.json")
		if err := p.SaveToFile(path, map[string]any{"k": 1}); err != nil {
			t.Fatalf("SaveToFile: %v", err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0600 {
			t.Errorf("new file mode = %o, want 600", fi.Mode().Perm())
		}
	})

	t.Run("per-call override", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX-only permission-bit assertion")
		}
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		path := filepath.Join(t.TempDir(), "secret.json")
		if err := p.SaveToFile(path, map[string]any{"k": 1}, Config{SaveFileMode: 0600}); err != nil {
			t.Fatalf("SaveToFile: %v", err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0600 {
			t.Errorf("new file mode = %o, want 600", fi.Mode().Perm())
		}
	})

	t.Run("invalid bits are masked with a warning", func(t *testing.T) {
		cfg := Config{SaveFileMode: os.ModeDir | 0644}
		warnings := cfg.ValidateWithWarnings()
		if cfg.SaveFileMode != 0644 {
			t.Errorf("SaveFileMode = %v, want masked to 0644", cfg.SaveFileMode)
		}
		found := false
		for _, w := range warnings {
			if w.Field == "SaveFileMode" {
				found = true
			}
		}
		if !found {
			t.Error("expected a SaveFileMode warning")
		}
	})
}

// ============================================================================
// Indicator-set case invariant
// ============================================================================

// TestIndicatorCaseInvariant enforces the security.go indicatorChars invariant: every built-in
// pattern must contain at least one byte position whose every attacker-selectable rendering (both
// letter casings, or the fixed symbol byte) is an indicator byte. Otherwise the pattern can
// be written with zero indicator bytes and the large-input scan-skip shortcut would never scan
// it. Guards future pattern additions.
func TestIndicatorCaseInvariant(t *testing.T) {
	all := append(append([]dangerousPattern{}, dangerousPatterns...), criticalPatterns...)
	if len(all) == 0 {
		t.Fatal("pattern lists must not be empty")
	}
	for _, dp := range all {
		blocked := false
		for i := 0; i < len(dp.pattern); i++ {
			b := dp.pattern[i]
			isLower := b >= 'a' && b <= 'z'
			isUpper := b >= 'A' && b <= 'Z'
			if isLower || isUpper {
				other := b ^ 0x20 // flip case
				if indicatorChars[b] && indicatorChars[other] {
					blocked = true
					break
				}
			} else if indicatorChars[b] {
				blocked = true
				break
			}
		}
		if !blocked {
			t.Errorf("pattern %q can be rendered without any indicator byte; "+
				"add its letters (both cases) to indicatorChars", dp.pattern)
		}
	}
}

// TestIndicatorUppercaseNoFalsePositives: adding uppercase indicator bytes
// must not reject legitimate uppercase-only JSON.
func TestIndicatorUppercaseNoFalsePositives(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Uppercase letters trigger the full scan path now; none match a pattern.
	big := `["` + strings.Repeat("DATAVALUE", 600) + `"]` // >4KB, uppercase-only
	if _, err := p.Get(big, "[0]"); err != nil {
		t.Fatalf("uppercase-only payload must validate: %v", err)
	}
}

// ============================================================================
// TOCTOU-narrowed file open
// ============================================================================

func TestOpenValidatedFileSymlinkResolution(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	if err := os.WriteFile(real, []byte(`{"ok":true}`), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable on this platform/session: %v", err)
	}

	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Reading through the link still works: the resolved physical path is opened, and it passed
	// the same validation.
	data, err := p.LoadFromFile(link)
	if err != nil {
		t.Fatalf("LoadFromFile via symlink: %v", err)
	}
	if !strings.Contains(data, `"ok"`) {
		t.Fatalf("expected file content via symlink, got %q", data)
	}
}

// ============================================================================
// U+2028/U+2029 escaping on the fast paths
// ============================================================================

// TestLineSeparatorEscapingFastPaths pins encoding/json parity: the line
// separators U+2028/U+2029 must appear as  /  in EVERY output path,
// including the fast encoder consumed without the caller's HTML-escape
// post-pass (mutation results, Encoder with SetEscapeHTML(false)).
func TestLineSeparatorEscapingFastPaths(t *testing.T) {
	// lsRaw/psRaw carry real U+2028/U+2029 runes; the esc* constants hold
	// the six-character escape TEXT the output must contain (built via byte
	// 92 = backslash, avoiding literal escape sequences in this source).
	lsRaw := "x" + string(rune(0x2028)) + "y"
	psRaw := "x" + string(rune(0x2029)) + "y"
	escLS := string([]byte{92, 'u', '2', '0', '2', '8'})
	escPS := string([]byte{92, 'u', '2', '0', '2', '9'})
	escAmp := string([]byte{92, 'u', '0', '0', '2', '6'})

	t.Run("Set result escapes line separators", func(t *testing.T) {
		p, err := New()
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		result, err := p.Set(`{"a":1}`, "a", lsRaw)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
		if !strings.Contains(result, escLS) {
			t.Errorf("Set result must carry the U+2028 escape text, got %q", result)
		}
		if strings.Contains(result, lsRaw) {
			t.Errorf("Set result leaked a raw U+2028: %q", result)
		}
	})

	t.Run("Encoder with SetEscapeHTML(false) still escapes", func(t *testing.T) {
		var buf bytes.Buffer
		enc := NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(map[string]any{"v": lsRaw, "w": psRaw, "h": "<&>"}); err != nil {
			t.Fatalf("Encode: %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, escLS) || !strings.Contains(out, escPS) {
			t.Errorf("line separators must be escaped even without EscapeHTML, got %q", out)
		}
		if strings.Contains(out, lsRaw) || strings.Contains(out, psRaw) {
			t.Errorf("raw line separator leaked: %q", out)
		}
		// The HTML option itself must still be honored: < and & stay raw.
		if !strings.Contains(out, "<&>") || strings.Contains(out, escAmp) {
			t.Errorf("SetEscapeHTML(false) must not escape HTML characters, got %q", out)
		}
	})

	t.Run("Marshal escapes (always-HTML contract)", func(t *testing.T) {
		out, err := Marshal(map[string]any{"v": lsRaw})
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if !strings.Contains(string(out), escLS) {
			t.Errorf("Marshal must escape U+2028, got %q", out)
		}
	})
}

// ============================================================================
// sanitizeError redaction
// ============================================================================

func TestSanitizeErrorRedaction(t *testing.T) {
	t.Run("nil error", func(t *testing.T) {
		if got := sanitizeError(nil); got != "" {
			t.Errorf("nil error should sanitize to empty, got %q", got)
		}
	})

	t.Run("sensitive keyword redacts whole message", func(t *testing.T) {
		if got := sanitizeError(errors.New("validation failed for api_key value")); got != "[REDACTED_ERROR]" {
			t.Errorf("expected full redaction, got %q", got)
		}
	})

	t.Run("long quoted spans are masked", func(t *testing.T) {
		msg := sanitizeError(fmt.Errorf("string 'aaaaaaaaaaaaaaaaaaaa' does not match pattern '^\\d+$'"))
		if strings.Contains(msg, "aaaaaaaaaaaaaaaaaaaa") {
			t.Errorf("long quoted value leaked: %q", msg)
		}
		if !strings.Contains(msg, "[REDACTED]") {
			t.Errorf("expected [REDACTED] markers, got %q", msg)
		}
	})

	t.Run("short quoted spans are kept for debugging", func(t *testing.T) {
		msg := sanitizeError(fmt.Errorf("failed to parse path 'a.b': bad segment"))
		if !strings.Contains(msg, "'a.b'") {
			t.Errorf("short spans should stay readable, got %q", msg)
		}
	})

	t.Run("unterminated quote fails closed", func(t *testing.T) {
		// The message also contains the sensitive keyword "token", so the whole-message redaction
		// fires first — either marker is acceptable.
		msg := sanitizeError(errors.New("value 'secret-token-value-truncated-at-200"))
		if strings.Contains(msg, "secret-token") {
			t.Errorf("unterminated span must be masked, got %q", msg)
		}
		if !strings.Contains(msg, "REDACTED") {
			t.Errorf("expected a redaction marker, got %q", msg)
		}
	})

	t.Run("messages without quotes pass through", func(t *testing.T) {
		const in = "context deadline exceeded while decoding"
		if got := sanitizeError(errors.New(in)); got != in {
			t.Errorf("plain message altered: %q", got)
		}
	})
}

// -----------------------------------------------------------------------------
// Recover-net panic classification (CWE-209 redaction)
// -----------------------------------------------------------------------------

// panickingMarshaler is a leaf whose MarshalJSON panics with a value embedding a
// caller-document fragment — the CWE-209 shape the classified panic errors exist to redact
// from the client-safe channel while preserving the text for operators.
type panickingMarshaler struct{ Name string }

func (p panickingMarshaler) MarshalJSON() ([]byte, error) {
	panic("marshal boom: SECRET-DOC-FRAGMENT")
}

// panickingUnmarshaler is the decode-side twin.
type panickingUnmarshaler struct{ V int }

func (p *panickingUnmarshaler) UnmarshalJSON(data []byte) error {
	panic("unmarshal boom: SECRET-DOC-FRAGMENT")
}

// TestAudit002_InternalPanicClassification pins the panic-class wrap shapes the SafeError
// redaction relies on: both markers are reachable via errors.Is, the historical Error()
// texts are preserved verbatim, and SafeError renders the class statically — including the
// interpolated-Message JsonsError shape the path-parse wrappers produce.
func TestAudit002_InternalPanicClassification(t *testing.T) {
	t.Run("root_classified_shape", func(t *testing.T) {
		err := newClassifiedPanicError("custom text: fragment")
		if err.Error() != "custom text: fragment" {
			t.Errorf("Error() = %q, want the historical text verbatim", err.Error())
		}
		if !errors.Is(err, errInternalPanic) {
			t.Error("root classified error must unwrap to errInternalPanic")
		}
	})
	t.Run("internal_marker_shape", func(t *testing.T) {
		err := internal.NewClassifiedPanicError("internal text: fragment")
		if err.Error() != "internal text: fragment" {
			t.Errorf("Error() = %q, want the historical text verbatim", err.Error())
		}
		if !errors.Is(err, internal.ErrInternalPanic) {
			t.Error("internal classified error must unwrap to internal.ErrInternalPanic")
		}
		family := internal.NewPanicError("fast encode", "value-fragment")
		if want := "fast encode panicked: value-fragment"; family.Error() != want {
			t.Errorf("family Error() = %q, want %q", family.Error(), want)
		}
		if !errors.Is(family, internal.ErrInternalPanic) {
			t.Error("family-shape error must unwrap to internal.ErrInternalPanic")
		}
	})
	t.Run("root_recognizes_both_markers", func(t *testing.T) {
		if !isInternalPanicClass(newClassifiedPanicError("x")) {
			t.Error("isInternalPanicClass must match the root marker")
		}
		if !isInternalPanicClass(internal.NewClassifiedPanicError("x")) {
			t.Error("isInternalPanicClass must match internal.ErrInternalPanic — internal cannot import the root, so the root must recognize this marker")
		}
	})
	t.Run("safe_error_renders_statically", func(t *testing.T) {
		// Bare classified error (non-JsonsError fallback path).
		if got := SafeError(newClassifiedPanicError("fragment-in-text")); got != "internal error" {
			t.Errorf("SafeError(bare classified) = %q, want the static class text", got)
		}
		// The interpolated-Message wrap shape (Message: err.Error()) — the Message carries
		// the panic text, but a recovered panic value can embed document fragments, so the
		// client-safe channel must still render statically.
		classified := newClassifiedPanicError("fragment-in-text")
		wrapped := &JsonsError{Op: "parse", Message: classified.Error(), Err: classified}
		if got := SafeError(wrapped); got != "internal error" {
			t.Errorf("SafeError(interpolated Message wrap) = %q, want the static class text", got)
		}
	})
}

// TestAudit002_UserMarshalerPanicClassification pins the END-TO-END guard behavior: a user
// MarshalJSON/UnmarshalJSON that panics surfaces as a classified error on every guarded
// route — the panic text is preserved on the operator-facing Error() channel, the chain
// carries errInternalPanic, and SafeError renders statically (no fragment leak).
// The stdlib routes rely on the json/v2-backed toolchain re-panicking marshaler panics
// (probed on go1.27: json.Marshal re-panics; a v1 toolchain would return a MarshalerError
// instead and skip the recover net, which is equally safe — no crash either way).
func TestAudit002_UserMarshalerPanicClassification(t *testing.T) {
	assertClassified := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected an error from the panicking marshaler, got nil")
		}
		if !strings.Contains(err.Error(), "SECRET-DOC-FRAGMENT") {
			t.Errorf("Error() must preserve the panic text for operators, got %q", err.Error())
		}
		if !errors.Is(err, errInternalPanic) {
			t.Errorf("errors.Is(err, errInternalPanic) = false, want classified; err = %v", err)
		}
		if got := SafeError(err); got != "internal error" {
			t.Errorf("SafeError = %q, want the static class text (fragment leak)", got)
		}
	}

	t.Run("custom_encode_route", func(t *testing.T) {
		// Custom encoder funnel (FloatPrecision >= 0 triggers encodingNeedsCustomBase) —
		// the user's MarshalJSON is invoked via callMarshalerSafe.
		_, err := Marshal(panickingMarshaler{Name: "x"}, Config{FloatPrecision: 2})
		assertClassified(t, err)
	})
	t.Run("pretty_route", func(t *testing.T) {
		// marshalIndentStdSafe (root-level struct, custom opts) — the indented net was the
		// one unclassified member of the family (bare fmt.Errorf) until this round.
		_, err := MarshalIndent(panickingMarshaler{Name: "x"}, "", "  ", Config{FloatPrecision: 2})
		assertClassified(t, err)
	})
	t.Run("decode_route", func(t *testing.T) {
		// Processor.Unmarshal's no-cfg branch routes through unmarshalStdSafe; the stdlib
		// decoder re-panics the user UnmarshalJSON on this toolchain.
		var target panickingUnmarshaler
		err := Unmarshal([]byte(`{"V":1}`), &target)
		assertClassified(t, err)
	})
}

// TestSetFromParsed_PlantedSubtreeEncodePanicFailOpen pins guardParsedTreeCritical's
// fail-open contract for encode-time-text shapes: a planted value whose MarshalJSON PANICS
// makes encodePlantedSubtree convert the panic to an error (and drop the encoder from its
// pool), and the guard treats that as "this value produces no document at read time either"
// — no gate error, no crash.
func TestSetFromParsed_PlantedSubtreeEncodePanicFailOpen(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	pj, err := p.PreParse(`{"m":0}`)
	if err != nil {
		t.Fatalf("PreParse: %v", err)
	}
	defer pj.Release()

	out, err := p.SetFromParsed(pj, "m", panickingMarshaler{Name: "x"})
	if err != nil {
		t.Fatalf("SetFromParsed with a panicking-marshaler value err = %v, want the fail-open nil", err)
	}
	if out == nil {
		t.Fatal("SetFromParsed returned nil output with nil error")
	}
	// And the planted value stays inert at read time: reading it back must fail cleanly.
	if _, err := p.GetFromParsed(out, "m"); err == nil {
		t.Error("GetFromParsed over a panicking-marshaler value must error at conversion time")
	}
}

// TestDuplicateKeyErrorMessageTruncated: a long duplicate key reaches
// the error text display-capped — detection and the sentinel are unchanged; only the rendered
// message is bounded.
func TestDuplicateKeyErrorMessageTruncated(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DetectDuplicateKeys = true
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	key := strings.Repeat("k", 400)
	doc := `{"` + key + `":1,"` + key + `":2}`
	_, err = p.Set(doc, key, 3)
	if !errors.Is(err, ErrDuplicateKey) {
		t.Fatalf("err = %v, want ErrDuplicateKey", err)
	}
	if len(err.Error()) > 2*errDisplayMaxLen+len(`JSON validate_container_counts failed: duplicate object key "" (caused by: duplicate key)`) {
		t.Errorf("error text = %d bytes, want display-capped", len(err.Error()))
	}
}

// ============================================================================
// Absorbed from coverage_test.go (dissolution)
// ============================================================================

func TestValidateInputEssential(t *testing.T) {
	t.Run("oversized input with SkipValidation", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxJSONSize = 100
		cfg.SkipValidation = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New() failed: %v", err)
		}
		defer p.Close()

		largeJSON := `{"a":"` + strings.Repeat("x", 200) + `"}`
		_, err = p.Get(largeJSON, "a")
		if err == nil {
			t.Error("expected error for oversized JSON even with SkipValidation")
		}
	})

	t.Run("valid input with SkipValidation", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.SkipValidation = true
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New() failed: %v", err)
		}
		defer p.Close()

		val, err := p.Get(`{"key":"value"}`, "key")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if val != "value" {
			t.Errorf("val = %v, want value", val)
		}
	})
}

// --- Recursive processor: array index with delete ---

// ============================================================================ Validation-cache
// behavior cluster (folded from coverage_gaps_test.go)
// ============================================================================
func TestValidationCacheLRUEviction(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	sv := p.securityValidator
	if sv == nil {
		t.Fatal("processor has no security validator")
	}

	// Distinct valid inputs, each small enough to qualify for caching
	// (validationCacheMaxInputSize = 2MB).
	const inserts = securityCacheHighWatermark + 300
	for i := range inserts {
		input := fmt.Sprintf(`{"evict":%d,"pad":"%06d"}`, i, i)
		if err := sv.validateJSONInput(input); err != nil {
			t.Fatalf("input %d unexpectedly rejected: %v", i, err)
		}
	}

	sv.cache.Load().mu.Lock()
	size := len(sv.cache.Load().entries)
	sv.cache.Load().mu.Unlock()

	if size > inserts {
		t.Errorf("cache size %d exceeds inserts %d", size, inserts)
	}
	if size >= inserts {
		t.Errorf("cache size %d == inserts; eviction never ran (want <= ~75%% of %d)", size, inserts)
	}
	if size < securityCacheHighWatermark/2 {
		t.Errorf("cache size %d collapsed below half the watermark; eviction too aggressive", size)
	}
}

// TestValidationCacheLargeInputCached (P-003): inputs between the historical
// 256KB cutoff and the current per-entry cap are cached, so the full security
// scan no longer re-runs on every operation for mid-sized documents.
// cachedBytes must track the pinned input exactly after the first insert.
func TestValidationCacheLargeInputCached(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	sv := p.securityValidator

	// 300KB document: above the old 256KB cutoff, below the 2MB per-entry cap.
	input := `{"pad":"` + strings.Repeat("a", 300*1024) + `"}`
	if err := sv.validateJSONInput(input); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}

	sv.cache.Load().mu.RLock()
	entry, ok := sv.cache.Load().entries[validationCacheKeyFor(input)]
	pinned := sv.cache.Load().cachedBytes
	sv.cache.Load().mu.RUnlock()

	if !ok || entry == nil {
		t.Fatal("300KB input not cached after successful validation (P-003 regression)")
	}
	if pinned != len(input) {
		t.Errorf("cachedBytes = %d, want %d (len of pinned input)", pinned, len(input))
	}
}

// TestValidationCacheInputSizeCutoff: inputs above validationCacheMaxInputSize
// are never cached (revalidated on every use) and never counted in cachedBytes.
func TestValidationCacheInputSizeCutoff(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	sv := p.securityValidator

	tooBig := `{"pad":"` + strings.Repeat("a", validationCacheMaxInputSize+1024) + `"}`
	if err := sv.validateJSONInput(tooBig); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}

	// The oversized input never reaches the cache: store() returns before the lazy map
	// is created, so sv.cache is still nil here.
	var n, pinned int
	if c := sv.cache.Load(); c != nil {
		c.mu.RLock()
		n, pinned = len(c.entries), c.cachedBytes
		c.mu.RUnlock()
	}

	if n != 0 || pinned != 0 {
		t.Errorf("oversized input cached: entries=%d cachedBytes=%d, want 0/0", n, pinned)
	}
}

// TestValidationCacheByteBudget (P-003): pinned bytes stay within validationCacheBytesBudget
// (plus one in-flight insert), and cachedBytes always equals the sum of live entry input lengths
// (no accounting drift). Drives validationCache.store directly so 40 inserts of 1MB inputs skip
// the O(size) validation scan.
func TestValidationCacheByteBudget(t *testing.T) {
	sv := newSecurityValidator(
		100*1024*1024, // maxJSONSize
		internal.MaxPathLength,
		200,    // maxNestingDepth
		false,  // fullSecurityScan
		false,  // disableDefaultPatterns
		false,  // detectDuplicateKeys
		nil,    // additionalPatterns
		100000, // maxObjectKeys
		100000, // maxArrayElements
	)
	defer sv.Close()

	input := strings.Repeat("x", 1024*1024)
	for i := range 40 {
		sv.cacheForStore().store(validationKey{length: len(input), h1: uint64(i + 1)}, input, globalPatternGeneration.Load())
	}

	vc := sv.cache.Load()
	vc.mu.RLock()
	defer vc.mu.RUnlock()

	if vc.cachedBytes > validationCacheBytesBudget+validationCacheMaxInputSize {
		t.Errorf("cachedBytes %d exceeds budget %d (+ one in-flight entry %d)",
			vc.cachedBytes, validationCacheBytesBudget, validationCacheMaxInputSize)
	}
	sum := 0
	for _, e := range vc.entries {
		sum += len(e.input)
	}
	if sum != vc.cachedBytes {
		t.Errorf("cachedBytes %d != sum of entry sizes %d (accounting drift)", vc.cachedBytes, sum)
	}
	if len(vc.entries) >= 40 {
		t.Error("no entries evicted despite exceeding the byte budget")
	}
}

// TestInvalidateJSONCacheHashed (round 4): the hash-threaded invalidation used
// by Set/Delete/SetMultiple must remove the mutated document's cache entries exactly
// like the former re-hashing path — a subsequent Get re-parses rather than serving the stale tree
// — and a cache-disabled processor must be unaffected.
func TestInvalidateJSONCacheHashed(t *testing.T) {
	// >256KB so the document also exercises the P-003 validation cache path.
	doc := `{"a":1,"pad":"` + strings.Repeat("x", 300*1024) + `"}`

	mutate := []struct {
		name string
		run  func(p *Processor) (string, error)
	}{
		{"Set", func(p *Processor) (string, error) {
			return p.Set(doc, "a", 2)
		}},
		{"Delete", func(p *Processor) (string, error) {
			return p.Delete(doc, "a")
		}},
		{"SetMultiple", func(p *Processor) (string, error) {
			return p.SetMultiple(doc, map[string]any{"a": 3})
		}},
	}

	for _, m := range mutate {
		t.Run(m.name, func(t *testing.T) {
			p, err := New()
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()

			// Populate parse + result entries for the document.
			if _, err := p.Get(doc, "."); err != nil {
				t.Fatalf("Get: %v", err)
			}
			if n := p.cache.EntryCount(); n == 0 {
				t.Fatal("no cache entries after Get; cannot test invalidation")
			}

			mutated, err := m.run(p)
			if err != nil {
				t.Fatalf("%s: %v", m.name, err)
			}
			if n := p.cache.EntryCount(); n != 0 {
				t.Errorf("%s left %d cache entries; invalidation via shared hash failed", m.name, n)
			}

			// Post-invalidation Get on the ORIGINAL string must re-parse it
			// and answer from the true content (a==1: mutations return a new
			// string; the input string itself never changes), proving no stale
			// tree is served through the invalidated keys.
			v, err := p.Get(doc, "a")
			if err != nil {
				t.Fatalf("Get after %s: %v", m.name, err)
			}
			if v != float64(1) {
				t.Errorf("Get(a) on original doc after %s = %v, want 1 (re-parsed original content)", m.name, v)
			}

			// The mutation's RETURNED string carries the new value (and its own distinct cache
			// identity must not collide with the original's invalidated entries).
			if m.name != "Delete" {
				want := float64(2)
				if m.name == "SetMultiple" {
					want = 3
				}
				v2, err := p.Get(mutated, "a")
				if err != nil {
					t.Fatalf("Get(mutated) after %s: %v", m.name, err)
				}
				if v2 != want {
					t.Errorf("Get(a) on mutated doc after %s = %v, want %v", m.name, v2, want)
				}
			}
		})
	}

	t.Run("cache-disabled", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.EnableCache = false
		p, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		if _, err := p.Set(doc, "a", 9); err != nil {
			t.Fatalf("Set with cache disabled: %v", err)
		}
		if _, err := p.Delete(doc, "a"); err != nil {
			t.Fatalf("Delete with cache disabled: %v", err)
		}
	})
}

// TestValidationCacheReplacementAccounting (P-003): re-inserting an existing
// key with a different input (the hash-collision path) releases the old
// entry's bytes, so cachedBytes cannot drift upward across replacements.
func TestValidationCacheReplacementAccounting(t *testing.T) {
	sv := newSecurityValidator(
		100*1024*1024,
		internal.MaxPathLength,
		200,
		false,
		false,
		false,
		nil,
		100000,
		100000,
	)
	defer sv.Close()

	key := validationKey{length: 8, h1: 42}
	sv.cacheForStore().store(key, "12345678", globalPatternGeneration.Load())
	sv.cacheForStore().store(key, "1234567890", globalPatternGeneration.Load()) // same key, longer input

	vc := sv.cache.Load()
	vc.mu.RLock()
	defer vc.mu.RUnlock()

	if n := len(vc.entries); n != 1 {
		t.Fatalf("replacement produced %d entries, want 1", n)
	}
	if vc.cachedBytes != 10 {
		t.Errorf("cachedBytes = %d after replacement, want 10 (new input only)", vc.cachedBytes)
	}
}

// ============================================================================ Result-cache
// invalidation + truncateString (folded from coverage_gaps_test.go)
// ============================================================================
// ----------------------------------------------------------------------------- Processor cache
// invalidation + truncateString (processor_cache.go / processor_stats.go)
// -----------------------------------------------------------------------------

// TestInvalidateCachedResult covers the cache-invalidation helper
// and the disabled-cache no-op guard.
func TestInvalidateCachedResult(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EnableCache = true
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	seedKey := internal.CacheKey{Op: "get", JSONHash: 0xC0FFEE, Path: "invalidate/me"}
	p.setCachedResultInternal(seedKey, "v", 0)
	if v, ok := p.getCachedResult(seedKey); !ok || v != "v" {
		t.Fatalf("seed failed: got (%v, %v)", v, ok)
	}

	p.invalidateCachedResult(seedKey)
	if _, ok := p.getCachedResult(seedKey); ok {
		t.Error("entry survived invalidateCachedResult")
	}

	// No-op when caching is disabled.
	cfg2 := DefaultConfig()
	cfg2.EnableCache = false
	p2, err := New(cfg2)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	disabledKey := internal.CacheKey{Op: "get", JSONHash: 0xC0FFEE, Path: "k"}
	p2.setCachedResultInternal(disabledKey, "v", 0) // must be dropped
	p2.invalidateCachedResult(disabledKey)          // must not panic
	if _, ok := p2.getCachedResult(disabledKey); ok {
		t.Error("disabled cache returned an entry")
	}
}

// TestHasEnforcedPatternOccurrence pins the fast-liner3 wrapper: it delegates
// to scanWindowPatterns in existence mode (nil recording slice), so it must
// report exactly the enforced set's presence - true for any built-in pattern
// occurrence at any casing, false for clean input.
func TestHasEnforcedPatternOccurrence(t *testing.T) {
	// The wrapper is stateless (scanWindowPatterns with a nil recording slice), so no
	// validator instance is needed here.

	tests := []struct {
		name string
		doc  string
		want bool
	}{
		{"clean document", `{"id":1,"name":"user42","email":"u@example.com","active":true}`, false},
		{"empty", ``, false},
		{"candidate prefix only", `{"x":"onerr"}`, false},
		{"pattern lowercase", `{"x":"<script>alert(1)</script>"}`, true},
		{"pattern uppercase", `{"x":"ONERROR"}`, true},
		{"mid-word occurrence", `{"x":"myonerrorx"}`, true},
		{"truncated at boundary", `{"a":"eval(`, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasEnforcedPatternOccurrence(tt.doc); got != tt.want {
				t.Errorf("hasEnforcedPatternOccurrence(%q) = %v, want %v", tt.doc, got, tt.want)
			}
		})
	}
}

// ============================================================================
// P1-2(b): indexInDangerousContext fast-jump equivalence
// ============================================================================

// indexInDangerousContextRef is the pre-fast-jump byte-walk implementation of
// indexInDangerousContext, kept verbatim as the equivalence reference for
// TestIndexInDangerousContext_FastJumpEquivalence.
func (sv *securityValidator) indexInDangerousContextRef(s, pattern string, from int) int {
	n := len(pattern)
	for i := from; i+n <= len(s); i++ {
		if internal.IsMatchPatternIgnoreCase(s[i:i+n], pattern) &&
			sv.isDangerousContextIgnoreCase(s, i, n) {
			return i
		}
	}
	return -1
}

// TestIndexInDangerousContext_FastJumpEquivalence pins that the fastIndexIgnoreCase-jump
// rewrite returns exactly what the byte-walk reference returns: same comparator, so the
// occurrence set is identical; the context check is unchanged.
func TestIndexInDangerousContext_FastJumpEquivalence(t *testing.T) {
	sv := newSecurityValidator(1<<30, maxPathLength, 200, false, false, false, nil, 100000, 100000)

	// Deterministic pseudo-random docs over an alphabet mixing pattern fragments,
	// word characters, and context delimiters, so matches land in benign, dangerous,
	// and straddling positions alike.
	alphabets := []string{
		"onerror(myevalx <script>jAVAsCrIpT:abc",
		"EvAl( onError <IFrame> document. proto_():;",
		"vbscript:x onload= constructor[ __proto__.function(",
	}
	rng := rand.New(rand.NewSource(42))
	for ai, alphabet := range alphabets {
		for round := 0; round < 30; round++ {
			size := 1 + rng.Intn(300)
			buf := make([]byte, size)
			for i := range buf {
				buf[i] = alphabet[rng.Intn(len(alphabet))]
			}
			doc := string(buf)
			for _, dp := range dangerousPatterns {
				for from := 0; from <= len(doc); from++ {
					got := sv.indexInDangerousContext(doc, dp.pattern, from)
					want := sv.indexInDangerousContextRef(doc, dp.pattern, from)
					if got != want {
						t.Fatalf("alphabet %d round %d doc %q pattern %q from %d: got %d, want %d",
							ai, round, doc, dp.pattern, from, got, want)
					}
				}
			}
		}
	}

	// Crafted boundary cases: benign word-internal first hit, delimiter-anchored hits,
	// document-edge occurrences, and empty/short search suffixes.
	crafted := []struct {
		doc     string
		pattern string
	}{
		{"myonerrorx", "onerror"},
		{"x eval(y", "eval("},
		{"<script>alert(1)</script>", "<script"},
		{"javascript:", "javascript:"},
		{"ajavascript:", "javascript:"},
		{"javascript", "javascript:"},
		{"xx", "onerror"},
		{"", "onerror"},
	}
	for _, c := range crafted {
		for from := 0; from <= len(c.doc); from++ {
			got := sv.indexInDangerousContext(c.doc, c.pattern, from)
			want := sv.indexInDangerousContextRef(c.doc, c.pattern, from)
			if got != want {
				t.Fatalf("crafted %q pattern %q from %d: got %d, want %d", c.doc, c.pattern, from, got, want)
			}
		}
	}
}

// ============================================================================
// P1-2(a): armed-gate probe fusion
// ============================================================================

// newArmedGateTestValidator mirrors newArmedGateValidator locally: production shape plus one
// oversized registered pattern that arms scanWithRollingWindow's gate
// (overlapSize >= securityScanWindowSize), with the validation cache disabled.
func newArmedGateTestValidator(extraPattern string, disableDefaults bool) *securityValidator {
	sv := newSecurityValidator(
		1<<30, maxPathLength, 200, false, disableDefaults, false,
		toInternalPatterns([]DangerousPattern{{Pattern: extraPattern, Name: "p004-armed"}}),
		100000, 100000,
	)
	sv.disableValidationCache()
	return sv
}

// p004Pad places payload at pos inside a total-size benign filler.
func p004Pad(payload string, pos, total int) string {
	// Space filler: a non-word char before the payload keeps context checks decisive
	// (a letter would exempt word-internal payloads from the dangerous-context rule).
	b := make([]byte, total)
	for i := range b {
		b[i] = ' '
	}
	if pos+len(payload) <= total {
		copy(b[pos:], payload)
	}
	return string(b)
}

// TestArmedGateProbeFusion pins the fused armed-gate probe: the OR of per-window
// first-hit flags equals the standalone full-document probe, and gate verdicts are
// unchanged for benign-context-only, dangerous, straddle-region, and
// disableDefaultPatterns documents.
func TestArmedGateProbeFusion(t *testing.T) {
	armed := newArmedGateTestValidator(strings.Repeat("Q", securityScanWindowSize+232), false)
	total := securityScanWindowSize * 5 // ~160KB: well past 2x the grown window

	t.Run("fusedFlagEqualsProbe", func(t *testing.T) {
		// Reproduce the engine's window slicing and OR the flags the fusion consumes;
		// the result must equal the standalone probe on the same document.
		docs := []string{
			p004Pad("myonerrorx", 33000, total),
			p004Pad("myonerrorx", 70000, total),
			p004Pad("clean as it gets", 40000, total),
			p004Pad("myonerrorx", 33000, total) + strings.Repeat("z", 100) + "eval(function(){})",
		}
		overlap := (securityScanWindowSize + 232) + 8
		windowSize := overlap + securityScanWindowSize
		for _, doc := range docs {
			globalPats := liveGlobalPatterns()
			orFlag := false
			for offset := 0; offset < len(doc); offset += windowSize - overlap {
				found, err := armed.scanWindowForPatterns(doc[offset:min(offset+windowSize, len(doc))], globalPats)
				if err != nil {
					t.Fatalf("window scan errored: %v", err)
				}
				orFlag = orFlag || found
			}
			probe := hasEnforcedPatternOccurrence(doc)
			if orFlag != probe {
				t.Fatalf("fused OR flag %v != probe %v for doc len %d", orFlag, probe, len(doc))
			}
		}
	})

	t.Run("benignContextClean", func(t *testing.T) {
		// "myonerrorx" holds a word-internal onerror (probe true, context benign) spread
		// across multiple windows: gate fires, round-2 re-declines, verdict stays clean.
		doc := p004Pad("myonerrorx", 33000, total)
		doc = doc[:70000] + "myonerrorx" + doc[70010:]
		if err := armed.validateJSONSecurityOptimized(doc); err != nil {
			t.Fatalf("benign-context occurrences must stay clean: %v", err)
		}
	})

	t.Run("dangerousContextErrors", func(t *testing.T) {
		doc := p004Pad("eval(function(){})", 70000, total)
		if err := armed.validateJSONSecurityOptimized(doc); err == nil {
			t.Fatal("context-dangerous eval( occurrence must be rejected")
		}
	})

	t.Run("straddleRegionCaught", func(t *testing.T) {
		// Payload past the first window's end (only later windows cover it) must be caught:
		// pins the stride continuation the gate's coverage argument relies on.
		doc := p004Pad("eval(function(){})", 70000, total)
		doc = doc[:65900] + "eval(function(){})" + doc[65918:]
		if err := armed.validateJSONSecurityOptimized(doc); err == nil {
			t.Fatal("payload beyond the first window must be caught")
		}
	})

	t.Run("disableDefaultPatternsFallback", func(t *testing.T) {
		// Defaults disabled: no first-hits are recorded, so the gate falls back to the
		// standalone probe; a benign onerror occurrence still arms and round-2 (critical-only)
		// must keep the verdict clean, while a critical pattern anywhere is rejected.
		disabled := newArmedGateTestValidator(strings.Repeat("Q", securityScanWindowSize+232), true)
		benign := p004Pad("myonerrorx", 33000, total)
		if err := disabled.validateJSONSecurityOptimized(benign); err != nil {
			t.Fatalf("disabled-defaults benign doc must stay clean: %v", err)
		}
		hostile := p004Pad("__proto__.pollution", 70000, total)
		if err := disabled.validateJSONSecurityOptimized(hostile); err == nil {
			t.Fatal("disabled-defaults critical-pattern doc must be rejected")
		}
	})
}

// ============================================================================
// P1-3: securityFieldsMatch — cached-validator routing for equal per-call cfgs
// ============================================================================

// TestSecurityFieldsMatch pins the equivalence gate of the per-call-cfg cached-validator
// routing: only an exact match of the eight validator-shaping fields (patterns by value,
// order-sensitive; nil≡empty; Level included — deliberately over-strict because
// toInternalPatterns drops it) may share the baked validator.
func TestSecurityFieldsMatch(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	base := DefaultConfig()
	if !p.securityFieldsMatch(&base) {
		t.Fatal("identical DefaultConfig must match")
	}

	// Each validator-shaping field, singly perturbed, must break the match.
	perturbs := []struct {
		name string
		mut  func(c *Config)
	}{
		{"MaxJSONSize", func(c *Config) { c.MaxJSONSize = 1 << 20 }},
		{"MaxNestingDepthSecurity", func(c *Config) { c.MaxNestingDepthSecurity = 10 }},
		{"FullSecurityScan", func(c *Config) { c.FullSecurityScan = true }},
		{"DisableDefaultPatterns", func(c *Config) { c.DisableDefaultPatterns = true }},
		{"DetectDuplicateKeys", func(c *Config) { c.DetectDuplicateKeys = true }},
		{"MaxObjectKeys", func(c *Config) { c.MaxObjectKeys = 5 }},
		{"MaxArrayElements", func(c *Config) { c.MaxArrayElements = 5 }},
		{"AdditionalDangerousPatterns", func(c *Config) {
			c.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "mu-777", Name: "extra"}}
		}},
	}
	for _, pt := range perturbs {
		c := DefaultConfig()
		pt.mut(&c)
		if p.securityFieldsMatch(&c) {
			t.Errorf("%s perturbation must break securityFieldsMatch", pt.name)
		}
	}

	// nil vs empty patterns are equal.
	empty := DefaultConfig()
	empty.AdditionalDangerousPatterns = []DangerousPattern{}
	if !p.securityFieldsMatch(&empty) {
		t.Error("nil vs empty AdditionalDangerousPatterns must match")
	}

	// Order-sensitive patterns.
	ordered := DefaultConfig()
	ordered.AdditionalDangerousPatterns = []DangerousPattern{
		{Pattern: "aa-1", Name: "one"}, {Pattern: "bb-2", Name: "two"},
	}
	swapped := DefaultConfig()
	swapped.AdditionalDangerousPatterns = []DangerousPattern{
		{Pattern: "bb-2", Name: "two"}, {Pattern: "aa-1", Name: "one"},
	}
	if p.securityFieldsMatch(&ordered) || p.securityFieldsMatch(&swapped) {
		t.Fatal("non-nil patterns must NOT match the nil-pattern baseline")
	}
	// Against a processor BAKED with the ordered slice, the swapped order must NOT match.
	p2, err := New(func() Config {
		c := DefaultConfig()
		c.AdditionalDangerousPatterns = []DangerousPattern{
			{Pattern: "aa-1", Name: "one"}, {Pattern: "bb-2", Name: "two"},
		}
		return c
	}())
	if err != nil {
		t.Fatalf("New(ordered): %v", err)
	}
	defer p2.Close()
	if !p2.securityFieldsMatch(&ordered) {
		t.Error("same baked patterns must match")
	}
	if p2.securityFieldsMatch(&swapped) {
		t.Error("order-swapped patterns must NOT match")
	}

	// Level-only difference stays transient (== includes Level; toInternalPatterns drops it).
	leveled := DefaultConfig()
	leveled.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "aa-1", Name: "one", Level: 1}}
	leveled2 := DefaultConfig()
	leveled2.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "aa-1", Name: "one", Level: 2}}
	if leveled.AdditionalDangerousPatterns[0] == leveled2.AdditionalDangerousPatterns[0] {
		t.Fatal("Level-only difference must compare unequal (over-strict is safe)")
	}
}

// TestSecurityFieldsMatch_BehaviorParity pins that an equal per-call cfg validates identically
// to the no-cfg path — accept/reject decisions must not move for either clean or violating
// documents now that equal cfgs share the baked validator's cache.
func TestSecurityFieldsMatch_BehaviorParity(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	equal := DefaultConfig()
	clean := `{"user":{"name":"Alice","roles":["a","b"]},"n":1}`
	hostile := `{"k":"` + strings.Repeat("x", 64) + `"} eval(function(){})`

	for _, doc := range []string{clean, hostile} {
		want, wantErr := ValidWithConfig(doc)
		got, gotErr := ValidWithConfig(doc, equal)
		if (wantErr == nil) != (gotErr == nil) || want != got {
			t.Errorf("verdict drift for %q: no-cfg (%v,%v) vs equal-cfg (%v,%v)", doc, want, wantErr, got, gotErr)
		}
		// Repeat the equal-cfg call: exercises the shared baked cache path.
		got2, gotErr2 := ValidWithConfig(doc, equal)
		if got2 != got || (gotErr == nil) != (gotErr2 == nil) {
			t.Errorf("repeat equal-cfg call drifted for %q", doc)
		}
		// A DIFFERENT cfg (tighter depth) must keep its strict transient behavior.
		strict := DefaultConfig()
		strict.MaxNestingDepthSecurity = 2
		strictOK, _ := ValidWithConfig(doc, strict)
		baseOK, _ := ValidWithConfig(doc)
		if doc == clean && strictOK == baseOK {
			// clean is depth-3, so the strict depth-2 cfg must reject what the base accepts.
			t.Errorf("strict cfg must differ from base on clean doc: strict=%v base=%v", strictOK, baseOK)
		}
	}
}

// TestP13_UnequalPatternsEnforced is the end-to-end security pin for P1-3: a per-call cfg with an EXTRA pattern must keep its transient
// (non-shared) validator — the doc violating ONLY that pattern must be rejected
// under the cfg and accepted without it.
func TestP13_UnequalPatternsEnforced(t *testing.T) {
	p, _ := New()
	defer p.Close()
	cfg := DefaultConfig()
	cfg.AdditionalDangerousPatterns = []DangerousPattern{{Pattern: "mu-777", Name: "audit-probe"}}
	doc := `{"k":"value with mu-777 inside"}`

	without, errWithout := ValidWithConfig(doc)
	with, errWith := ValidWithConfig(doc, cfg)
	if !without || errWithout != nil {
		t.Fatalf("no-cfg must accept: %v %v", without, errWithout)
	}
	if with || errWith == nil {
		t.Fatalf("cfg with extra pattern must REJECT (transient path enforced): %v %v", with, errWith)
	}
	// Repeat: verdicts must be stable across calls.
	for range 5 {
		if w, _ := ValidWithConfig(doc); !w {
			t.Fatal("no-cfg verdict drifted")
		}
		if w, _ := ValidWithConfig(doc, cfg); w {
			t.Fatal("cfg verdict drifted")
		}
	}
}

// ============================================================================
// the panic-net audit PANIC-SAFETY PINS — merged from panic_safety_test.go.
// Every public entry point that runs library internals carries a recover guard
// converting an unexpected internal panic into an error (or the documented
// default for typed getters). These tests exercise the net with a zero-value
// Processor: its nil internals (securityValidator, metrics, cache) make the
// operation funnels panic on entry — exactly the internal-fault class the
// guards exist for. The package-level channel helpers (withProcessor*) are
// pinned separately by injecting a panicking closure, without touching global
// processor state. assertPanicNetError stays distinct from
// sec003AssertPanicked: the panic net asserts the errInternalPanic sentinel,
// the callback family asserts only the 'panicked' text contract.
// ============================================================================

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
		// the panic becomes an error, never a crash.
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
		// Zero processor: MaxJSONSize=0 rejects the re-encode cleanly before any internal fault.
		// Pin only the the panic-net audit contract: error, no crash.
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
		// Foreach has no error return: the iterRoot net must degrade to the documented
		// silent-skip behavior (zero callback invocations).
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

// panicOnReadReader is an io.Reader whose Read always panics — the reader double for
// the stream/LoadFromReader panic nets.
type panicOnReadReader struct{}

func (panicOnReadReader) Read(p []byte) (int, error) { panic("boom from reader") }

// panicOnWriteWriter is an io.Writer whose Write always panics — the writer double
// for the SaveToWriter panic net.
type panicOnWriteWriter struct{}

func (panicOnWriteWriter) Write(p []byte) (int, error) { panic("boom from writer") }

// TestSEC003_StreamIteratorReaderPanicNet pins the recover nets in StreamIterator.Next
// and StreamObjectIterator.Next: a panic escaping the caller's io.Reader must surface
// via Err() as an errInternalPanic error and latch done — never crash the caller.
// The happy-path subtest proves the net is per-iterator state, not a poisoned global.
func TestSEC003_StreamIteratorReaderPanicNet(t *testing.T) {
	t.Run("StreamIterator", func(t *testing.T) {
		it := NewStreamIterator(panicOnReadReader{})
		if it.Next() {
			t.Fatal("a panicking reader must not yield an element")
		}
		assertPanicNetError(t, "StreamIterator.Next", it.Err())
		// done latched: repeated Next stays false with the same error.
		if it.Next() {
			t.Fatal("done must latch after a recovered panic")
		}
		assertPanicNetError(t, "StreamIterator.Next", it.Err())
	})

	t.Run("StreamObjectIterator", func(t *testing.T) {
		it := NewStreamObjectIterator(panicOnReadReader{})
		if it.Next() {
			t.Fatal("a panicking reader must not yield a pair")
		}
		assertPanicNetError(t, "StreamObjectIterator.Next", it.Err())
		if it.Next() {
			t.Fatal("done must latch after a recovered panic")
		}
	})

	t.Run("HappyPathAfterNet", func(t *testing.T) {
		// A clean iterator constructed after a net firing is unaffected: the recover
		// state lives on the fired iterator, so element delivery and the clean
		// empty-array contract stay intact.
		it := NewStreamIterator(strings.NewReader(`[1,2]`))
		var got []any
		for it.Next() {
			got = append(got, it.Value())
		}
		if it.Err() != nil || len(got) != 2 {
			t.Fatalf("vals = %v, Err = %v; want [1 2] with nil Err", got, it.Err())
		}
		empty := NewStreamIterator(strings.NewReader(``))
		if empty.Next() || empty.Err() != nil {
			t.Fatalf("empty = yielded/%v; want no yield with nil Err (clean end)", empty.Err())
		}
	})
}

// TestSEC003_NilReceiverMatrix pins the nil-receiver guards across all five iterator
// types (house convention, see Processor): a nil receiver degrades to the type's
// zero-value answer instead of panicking. Constructors never return nil, so these
// guards serve callers that store iterators in nullable fields or pass results of
// nil-typed pointer variables directly.
func TestSEC003_NilReceiverMatrix(t *testing.T) {
	t.Run("Iterator", func(t *testing.T) {
		var it *Iterator
		if it.HasNext() {
			t.Fatal("nil Iterator.HasNext = true; want false")
		}
		if v, ok := it.Next(); v != nil || ok {
			t.Fatalf("nil Iterator.Next = %v/%v; want nil/false", v, ok)
		}
		it.Reset()        // must not panic
		it.ResetWith(nil) // must not panic
	})

	t.Run("BatchIterator", func(t *testing.T) {
		var it *BatchIterator
		if b := it.NextBatch(); b != nil {
			t.Fatalf("nil BatchIterator.NextBatch = %v; want nil", b)
		}
		if it.HasNext() {
			t.Fatal("nil BatchIterator.HasNext = true; want false")
		}
		it.Reset() // must not panic
		if got := it.TotalBatches(); got != 0 {
			t.Fatalf("nil BatchIterator.TotalBatches = %d; want 0", got)
		}
		if got := it.CurrentIndex(); got != 0 {
			t.Fatalf("nil BatchIterator.CurrentIndex = %d; want 0", got)
		}
		if got := it.Remaining(); got != 0 {
			t.Fatalf("nil BatchIterator.Remaining = %d; want 0", got)
		}
	})

	t.Run("StreamIterator", func(t *testing.T) {
		var it *StreamIterator
		if it.Next() {
			t.Fatal("nil StreamIterator.Next = true; want false")
		}
		if v := it.Value(); v != nil {
			t.Fatalf("nil StreamIterator.Value = %v; want nil", v)
		}
		if got := it.Index(); got != -1 {
			t.Fatalf("nil StreamIterator.Index = %d; want -1 (no element ever yielded)", got)
		}
		if err := it.Err(); err != nil {
			t.Fatalf("nil StreamIterator.Err = %v; want nil", err)
		}
	})

	t.Run("StreamObjectIterator", func(t *testing.T) {
		var it *StreamObjectIterator
		if it.Next() {
			t.Fatal("nil StreamObjectIterator.Next = true; want false")
		}
		if k := it.Key(); k != "" {
			t.Fatalf("nil StreamObjectIterator.Key = %q; want empty", k)
		}
		if v := it.Value(); v != nil {
			t.Fatalf("nil StreamObjectIterator.Value = %v; want nil", v)
		}
		if err := it.Err(); err != nil {
			t.Fatalf("nil StreamObjectIterator.Err = %v; want nil", err)
		}
	})

	t.Run("ParallelIterator", func(t *testing.T) {
		var it *ParallelIterator
		if err := it.ForEach(func(int, any) error { return nil }); err != nil {
			t.Fatalf("nil ParallelIterator.ForEach = %v; want nil", err)
		}
		if err := it.ForEachWithContext(context.Background(), func(int, any) error { return nil }); err != nil {
			t.Fatalf("nil ParallelIterator.ForEachWithContext = %v; want nil", err)
		}
		if err := it.ForEachBatchWithContext(context.Background(), 2, func(int, []any) error { return nil }); err != nil {
			t.Fatalf("nil ParallelIterator.ForEachBatchWithContext = %v; want nil", err)
		}
		if m, err := it.Map(func(int, any) (any, error) { return nil, nil }); m != nil || err != nil {
			t.Fatalf("nil ParallelIterator.Map = %v/%v; want nil/nil", m, err)
		}
		if f := it.Filter(func(int, any) bool { return true }); f != nil {
			t.Fatalf("nil ParallelIterator.Filter = %v; want nil", f)
		}
		it.Close() // must not panic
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

	// The former ForeachReturn subtest was deleted — the identical
	// call/assert lives in TestSEC003_IterationPanicNet (ForeachReturn is an iteration API,
	// not a format-path one).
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

// ============================================================================
// OPTIMIZED-PATH DENSITY ESCALATION — boundary pins for the suspicious-character
// density gate and its validateJSONSecurityAfterCritical escalation (the branch
// that previously had no test coverage): a large document (>= securitySmallJSONThreshold)
// whose critical-pattern gate passes but whose <>()&= density exceeds the local/overall
// thresholds must go straight to the window scan — clean content passes, dangerous
// content is still caught there.
// ============================================================================

// buildHighDensityDoc returns a JSON object array of n records stuffed with the
// six density-table characters (<>()&=) in benign context — well past the density
// thresholds, past the 4KB optimized-path threshold, and free of any registered pattern.
func buildHighDensityDoc(n int) string {
	var b strings.Builder
	b.Grow(n*24 + 2)
	b.WriteByte('[')
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"cmp":"(a&b)<(c>=d)"}`)
	}
	b.WriteByte(']')
	return b.String()
}

func TestValidateJSONSecurity_DensityEscalation(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr bool
	}{
		{
			name: "high density clean content passes the escalation scan",
			// ~2.3KB of records; duplicate to clear the 4KB optimized threshold
			// with wide margin so every sample window sees the density.
			doc:     strings.Repeat(buildHighDensityDoc(100), 2),
			wantErr: false,
		},
		{
			name: "density escalation still catches dangerous content",
			// Same over-threshold shape as the clean row, with a registered
			// pattern planted inside — the escalation window scan must reject it.
			doc:     strings.Repeat(buildHighDensityDoc(100), 2) + `,"payload":"javascript:alert(1)"`,
			wantErr: true,
		},
	}

	// Sanity: the clean fixture really is over the optimized-path threshold and
	// really carries the density-table characters.
	big := strings.Repeat(buildHighDensityDoc(100), 2)
	if len(big) < 4096 {
		t.Fatalf("test setup: clean fixture is %d bytes, want >= 4096", len(big))
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sv := newSecurityValidator(
				100*1024*1024, 1024, DefaultConfig().MaxNestingDepthSecurity,
				false, false, false, nil,
				DefaultConfig().MaxObjectKeys, DefaultConfig().MaxArrayElements,
			)
			err := sv.validateJSONSecurity(tt.doc)
			if tt.wantErr && err == nil {
				t.Errorf("validateJSONSecurity accepted dangerous high-density content")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("validateJSONSecurity rejected clean high-density content: %v", err)
			}
		})
	}
}

// noteValueStart is the pre-bounded form of the scan-stack child counter, kept here because
// production code settled on noteValueStartBounded; the tests below pin its expectingChild
// handshake in isolation.
func noteValueStart(stack []containerFrame) {
	if len(stack) == 0 {
		return
	}
	top := &stack[len(stack)-1]
	if top.expectingChild {
		top.count++
		top.expectingChild = false
	}
}

// hasPrefixIgnoreCase is the ASCII-only prefix fold the removed file.go helper provided;
// kept test-local since the production critical-deny-list folded to strings.EqualFold
// (full Unicode simple fold). The unit corpus below is pure ASCII, where the two agree.
func hasPrefixIgnoreCase(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		a, b := s[i], prefix[i]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

// TestSetFromParsed_PlantedTreeGuard pins guardParsedTreeCritical and its verdict helpers (checkPlantedText,
// scanPlantedEncodedCritical, encodePlantedSubtree, securityPatternDetail): every shape a planted Go value can
// take must receive the read funnel's enforced-pattern verdict before it enters the parsed tree.
type panickingTreeMarshaler struct{}

// MarshalJSON always panics; the planted-tree guard must treat the encode failure as fail-open.
func (panickingTreeMarshaler) MarshalJSON() ([]byte, error) { panic("boom") }

type failingTreeMarshaler struct{}

// MarshalJSON always errors; the planted-tree guard must treat the encode failure as fail-open.
func (failingTreeMarshaler) MarshalJSON() ([]byte, error) { return nil, errors.New("no encode") }

func TestSetFromParsed_PlantedTreeGuard(t *testing.T) {
	cases := []struct {
		name    string
		value   any
		wantErr string // empty = plant must succeed
	}{
		{"criticalStringValue", "__proto__", "prototype pollution"},
		{"criticalMapKey", map[string]any{"__proto__": 1}, "prototype pollution"},
		{"enforcedStringValue", "eval(x)", "dynamic code execution"},
		{"nestedSliceValue", []any{"ok", []any{"__proto__"}}, "prototype pollution"},
		{"numberLiteralPlain", Number("__proto__"), "prototype pollution"},
		{"numberLiteralEscaped", Number(`\u005f\u005fproto__`), "prototype pollution"},
		{"marshalerEmitsPattern", json.RawMessage(`"eval(x)"`), "dynamic code execution"},
		{"marshalerPanicsFailOpen", panickingTreeMarshaler{}, ""},
		{"marshalerErrorsFailOpen", failingTreeMarshaler{}, ""},
		{"cleanScalar", 42, ""},
		{"nilValue", nil, ""},
		{"typedNilMap", map[string]any(nil), ""},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			pj, err := PreParse(`{"existing":1}`)
			if err != nil {
				t.Fatalf("PreParse: %v", err)
			}
			defer pj.Release()

			out, err := SetFromParsed(pj, "payload", tt.value)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("SetFromParsed = %v, want success (fail-open or clean value)", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("SetFromParsed = success, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("SetFromParsed error = %v, want containing %q", err, tt.wantErr)
			}
			if out != nil {
				t.Errorf("SetFromParsed out = %v, want nil on rejection", out)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 1. Nil-reader Decoder regression (SEC-003 fix): NewDecoder(nil) previously
// panicked inside bufio on the un-netted More/Buffered peeks.
// ---------------------------------------------------------------------------

func TestSEC003_NewDecoderNilReaderNoPanic(t *testing.T) {
	dec := NewDecoder(nil) // must not panic, must not panic on any method

	if dec.More() {
		t.Fatal("More() on nil reader must report false")
	}
	// Buffered() always returns a live bytes.Reader snapshot — here it must be empty
	// (the stand-in reader never fills the buffer) rather than a nil interface.
	if n, err := dec.Buffered().Read(make([]byte, 8)); n != 0 || err != io.EOF {
		t.Fatalf("Buffered() reader = (%d, %v), want (0, io.EOF)", n, err)
	}

	// Decode/Token surface the stand-in reader's error, not an internal panic.
	var v any
	err := dec.Decode(&v)
	if err == nil {
		t.Fatal("Decode on nil reader must return an error")
	}
	if errors.Is(err, errInternalPanic) {
		t.Fatalf("Decode error must be the clean nil-reader error, got internal-panic class: %v", err)
	}
	tok, err := dec.Token()
	if err == nil {
		t.Fatal("Token on nil reader must return an error")
	}
	if tok != nil {
		t.Fatalf("Token on nil reader must return a nil token, got %v", tok)
	}
}

// ---------------------------------------------------------------------------
// 2. Panic injection: user extension points.
// ---------------------------------------------------------------------------

type sec003PanickingMarshaler struct{}

func (m sec003PanickingMarshaler) MarshalJSON() ([]byte, error) { panic("marshaler boom") }

type sec003PanickingTextMarshaler struct{}

func (m sec003PanickingTextMarshaler) MarshalText() ([]byte, error) { panic("text marshaler boom") }

type sec003PanickingUnmarshaler struct{ V int }

func (m *sec003PanickingUnmarshaler) UnmarshalJSON([]byte) error { panic("unmarshaler boom") }

type sec003PanickingParser struct{}

func (p *sec003PanickingParser) ParsePath(string) ([]PathSegment, error) { panic("parser boom") }

type sec003PanickingWriter struct{}

func (w *sec003PanickingWriter) Write([]byte) (int, error) { panic("writer boom") }

type sec003PanickingReader struct{}

func (r *sec003PanickingReader) Read([]byte) (int, error) { panic("reader boom") }

type sec003PanickingHook struct{}

func (h *sec003PanickingHook) Before(HookContext) error { panic("before hook boom") }
func (h *sec003PanickingHook) After(ctx HookContext, result any, err error) (any, error) {
	panic("after hook boom")
}

func TestSEC003_PanickingMarshalersReturnErrors(t *testing.T) {
	cases := []struct {
		name  string
		label string
		call  func() error
	}{
		{"MarshalJSON via Marshal", "Marshal", func() error {
			_, err := Marshal(map[string]any{"v": sec003PanickingMarshaler{}})
			return err
		}},
		{"MarshalText via Marshal", "Marshal", func() error {
			_, err := Marshal(map[string]any{"v": sec003PanickingTextMarshaler{}})
			return err
		}},
		{"MarshalJSON via Encoder.Encode", "Encoder.Encode", func() error {
			var buf strings.Builder
			enc := NewEncoder(&buf)
			return enc.Encode(sec003PanickingMarshaler{})
		}},
		{"MarshalJSON via Encode", "Encode", func() error {
			_, err := Encode(sec003PanickingMarshaler{})
			return err
		}},
		{"MarshalJSON via Set re-encode", "Set", func() error {
			_, err := Set(`{"a":1}`, "a", sec003PanickingMarshaler{})
			return err
		}},
		{"MarshalJSON via Processor.Encode", "Processor.Encode", func() error {
			p, cerr := New()
			if cerr != nil {
				return cerr
			}
			defer p.Close()
			_, err := p.Encode(sec003PanickingMarshaler{})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic escaped %s: %v", tc.label, r)
				}
			}()
			if err := tc.call(); err == nil {
				t.Fatalf("%s must return an error for a panicking marshaler", tc.label)
			}
		})
	}
}

func TestSEC003_PanickingUnmarshalersReturnErrors(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic escaped unmarshal paths: %v", r)
		}
	}()

	if err := Unmarshal([]byte(`{"V":1}`), &sec003PanickingUnmarshaler{}); err == nil {
		t.Fatal("Unmarshal must return an error for a panicking UnmarshalJSON")
	}
	if err := Parse(`{"V":1}`, &sec003PanickingUnmarshaler{}); err == nil {
		t.Fatal("Parse must return an error for a panicking UnmarshalJSON")
	}
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()
	if err := p.Parse(`{"V":1}`, &sec003PanickingUnmarshaler{}); err == nil {
		t.Fatal("Processor.Parse must return an error for a panicking UnmarshalJSON")
	}

	// Decoder.Decode routes through decodeSingleValue/decodeStdSafe.
	dec := NewDecoder(strings.NewReader(`{"V":1}`))
	var target sec003PanickingUnmarshaler
	if err := dec.Decode(&target); err == nil {
		t.Fatal("Decoder.Decode must return an error for a panicking UnmarshalJSON")
	}
}

func TestSEC003_PanickingCustomPathParserReturnsError(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic escaped custom parser path: %v", r)
		}
	}()
	p, err := New(Config{CustomPathParser: &sec003PanickingParser{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()
	if _, err := p.Get(`{"a":{"b":1}}`, "a.b"); err == nil {
		t.Fatal("Get with a panicking CustomPathParser must return an error")
	}
}

func TestSEC003_PanickingWriterAndReaderReturnErrors(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic escaped io boundary: %v", r)
		}
	}()

	// Panicking writer through Encoder.
	enc := NewEncoder(&sec003PanickingWriter{})
	if err := enc.Encode(map[string]any{"a": 1}); err == nil {
		t.Fatal("Encoder.Encode with a panicking writer must return an error")
	}

	// Panicking writer through SaveToWriter.
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()
	if err := p.SaveToWriter(&sec003PanickingWriter{}, map[string]any{"a": 1}); err == nil {
		t.Fatal("SaveToWriter with a panicking writer must return an error")
	}

	// Panicking reader through LoadFromReader.
	if _, err := p.LoadFromReader(&sec003PanickingReader{}); err == nil {
		t.Fatal("LoadFromReader with a panicking reader must return an error")
	}

	// Panicking reader through Decoder.Decode (constructor cfg path).
	dec := NewDecoder(&sec003PanickingReader{})
	var v any
	if err := dec.Decode(&v); err == nil {
		t.Fatal("Decoder.Decode with a panicking reader must return an error")
	}
}

func TestSEC003_PanickingHooksContained(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic escaped hook execution: %v", r)
		}
	}()
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()
	p.AddHook(&sec003PanickingHook{})

	// Before-hook panic aborts the operation with a classified error (never a crash).
	_, err = p.Get(`{"a":1}`, "a")
	if err == nil {
		t.Fatal("Get with a panicking Before hook must return an error")
	}
	if !errors.Is(err, errInternalPanic) {
		t.Fatalf("Before-hook panic error must classify as internal panic, got: %v", err)
	}

	// SafeError renders the static form (no document fragments).
	if s := SafeError(err); strings.Contains(s, "boom") {
		t.Fatalf("SafeError must render statically for hook panics, got %q", s)
	}

	// A panicking After hook is logged and swallowed; the operation's result still returns.
	p2, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p2.Close()
	p2.AddHook(&afterPanickingSec003Hook{})
	v, err := p2.Get(`{"a":1}`, "a")
	if err != nil {
		t.Fatalf("Get with panicking After hook must still succeed, got: %v", err)
	}
	if v == nil {
		t.Fatal("Get result must survive a panicking After hook")
	}
}

type afterPanickingSec003Hook struct{}

func (h *afterPanickingSec003Hook) Before(HookContext) error { return nil }
func (h *afterPanickingSec003Hook) After(HookContext, any, error) (any, error) {
	panic("after boom")
}

func TestSEC003_PanickingCallbacksReturnErrors(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic escaped callbacks: %v", r)
		}
	}()
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()
	doc := `{"items":[{"id":1},{"id":2}]}`

	// ForeachWithError: callback panic surfaces as an error.
	err = p.ForeachWithError(doc, "items", func(key any, item *IterableValue) error {
		panic("foreach boom")
	})
	if err == nil {
		t.Fatal("ForeachWithError must surface a panicking callback as an error")
	}
	if !errors.Is(err, errInternalPanic) {
		t.Fatalf("foreach panic error must classify as internal panic, got: %v", err)
	}

	// Void Foreach: callback panic is logged and swallowed, no crash.
	p.Foreach(doc, func(key any, item *IterableValue) {
		panic("void foreach boom")
	})

	// StreamJSONL callback panic: worker net + abort channel deliver an error.
	streamErr := p.StreamJSONL(strings.NewReader("{\"a\":1}\n{\"a\":2}\n"), func(lineNum int, item *IterableValue) error {
		panic("stream boom")
	})
	if streamErr == nil {
		t.Fatal("StreamJSONL must surface a panicking callback as an error")
	}

	// ParallelIterator callback panic: worker net delivers an error, workers join.
	it := NewParallelIterator([]any{1, 2, 3})
	if err := it.ForEach(func(idx int, val any) error { panic("parallel boom") }); err == nil {
		t.Fatal("ParallelIterator.ForEach must surface a panicking callback as an error")
	}
	it.Close()
}

// ---------------------------------------------------------------------------
// 3. Nil-input matrix over public entry points.
// ---------------------------------------------------------------------------

func TestSEC003_NilInputMatrix(t *testing.T) {
	cases := []struct {
		name string
		call func()
	}{
		{"nil Processor Get", func() { _, _ = (*Processor)(nil).Get(`{"a":1}`, "a") }},
		{"nil Processor Set", func() { _, _ = (*Processor)(nil).Set(`{"a":1}`, "a", 1) }},
		{"nil Processor Close", func() { _ = (*Processor)(nil).Close() }},
		{"nil Processor GetStats", func() { _ = (*Processor)(nil).GetStats() }},
		{"nil Processor GetHealthStatus", func() { _ = (*Processor)(nil).GetHealthStatus() }},
		{"nil Processor ClearCache", func() { (*Processor)(nil).ClearCache() }},
		{"nil Processor CompilePath", func() { _, _ = (*Processor)(nil).CompilePath("a") }},
		{"nil target Unmarshal", func() { _ = Unmarshal([]byte(`{}`), nil) }},
		{"nil non-pointer Unmarshal", func() { _ = Unmarshal([]byte(`{}`), 42) }},
		{"nil parsed GetFromParsed", func() { _, _ = GetFromParsed(nil, "a") }},
		{"nil parsed SetFromParsed", func() { _, _ = SetFromParsed(nil, "a", 1) }},
		{"nil CompiledPath GetCompiled", func() { _, _ = GetCompiled(`{}`, nil) }},
		{"nil CompiledPath methods", func() {
			var cp *CompiledPath
			_ = cp.Path()
			_ = cp.Len()
			_ = cp.IsEmpty()
			_ = cp.Segments()
			_ = cp.String()
			cp.Release()
			_, _ = cp.Get(map[string]any{})
			_ = cp.Exists(map[string]any{})
		}},
		{"nil schema ValidateSchema", func() { _, _ = ValidateSchema(`{}`, nil) }},
		{"nil dst CompactBuffer", func() {
			p, _ := New()
			defer p.Close()
			_ = p.CompactBuffer(nil, []byte(`{}`))
		}},
		{"nil dst HTMLEscape", func() {
			p, _ := New()
			defer p.Close()
			p.HTMLEscape(nil, []byte(`{}`))
		}},
		{"nil dst Indent", func() {
			p, _ := New()
			defer p.Close()
			_ = p.Indent(nil, []byte(`{}`), "", "  ")
		}},
		{"nil IterableValue accessors", func() {
			var iv *IterableValue
			_ = iv.Get("a")
			_ = iv.GetData()
			_ = iv.GetString("a")
			_ = iv.GetInt("a")
			_ = iv.GetFloat64("a")
			_ = iv.GetBool("a")
			_ = iv.GetArray("a")
			_ = iv.GetObject("a")
			_ = iv.GetWithDefault("a", 1)
			_ = iv.GetStringWithDefault("a", "d")
			_ = iv.GetIntWithDefault("a", 1)
			_ = iv.GetFloat64WithDefault("a", 1)
			_ = iv.GetBoolWithDefault("a", true)
			_ = iv.Exists("a")
			_ = iv.IsNull("a")
			_ = iv.IsNullData()
			_ = iv.IsEmpty("a")
			_ = iv.IsEmptyData()
			iv.Release()
			_ = iv.Break()
			iv.ForeachNested("a", func(key any, item *IterableValue) {})
		}},
		{"nil ParallelIterator", func() {
			var it *ParallelIterator
			_ = it.ForEach(func(idx int, val any) error { return nil })
			// nil ctx: pinned on purpose — ForEachWithContext normalizes it to
			// context.Background at entry (see its nil-ctx SAFETY note).
			_ = it.ForEachWithContext(nil, func(idx int, val any) error { return nil }) //nolint:staticcheck // SA1012: nil-ctx normalization is the contract under test
			_, _ = it.Map(func(idx int, val any) (any, error) { return val, nil })
			_ = it.Filter(func(idx int, val any) bool { return true })
			_ = it.ForEachBatch(2, func(idx int, batch []any) error { return nil })
			it.Close()
		}},
		{"nil Iterator", func() {
			var it *Iterator
			_ = it.HasNext()
			_, _ = it.Next()
			it.Reset()
			it.ResetWith(nil)
		}},
		{"nil StreamIterator", func() {
			var si *StreamIterator
			_ = si.Next()
			_ = si.Value()
			_ = si.Index()
			_ = si.Err()
			var soi *StreamObjectIterator
			_ = soi.Next()
			_ = soi.Key()
			_ = soi.Value()
			_ = soi.Err()
		}},
		{"nil AccessResult conversions", func() {
			var r AccessResult
			_, _ = r.AsString()
			_, _ = r.AsInt()
			_, _ = r.AsFloat64()
			_, _ = r.AsBool()
			_ = r.Unwrap()
			_ = r.UnwrapOr("d")
			_ = r.Ok()
		}},
		{"nil error SafeError/RedactedPath", func() {
			if s := SafeError(nil); s != "" {
				t.Errorf("SafeError(nil) = %q, want empty", s)
			}
			_ = RedactedPath("")
		}},
		{"nil Hook AddHook", func() {
			p, _ := New()
			defer p.Close()
			p.AddHook(nil) // documented no-op
			var typedNil *sec003PanickingHook
			p.AddHook(typedNil)
			if _, err := p.Get(`{"a":1}`, "a"); err == nil {
				t.Errorf("Get after AddHook(typed-nil hook) must fail: a typed-nil hook invoked is an error path, got nil")
			}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic escaped %s: %v", tc.name, r)
				}
			}()
			tc.call()
		})
	}
}

// ---------------------------------------------------------------------------
// 4. Boundary/edge inputs that historically crash naive parsers (fuzz-adjacent,
// but the public-API contract is "error, never panic").
// ---------------------------------------------------------------------------

func TestSEC003_PathologicalInputsNoPanic(t *testing.T) {
	inputs := []string{
		"",
		" ",
		"\x00",
		"nul",
		`{"a":`,
		`{"a":}`,
		`{"a"`,
		`[1,2`,
		`{"a":1}{"b":2}`,
		"[1e999]",
		`{"a":"\ud800"}`,
		`{"a":"\uD800\uD800"}`,
		strings.Repeat("[", 5000),
		`{"` + strings.Repeat("k", 10000) + `":1}`,
		`[{"a":[` + strings.Repeat(`{"b":[`, 200) + `1`,
		"NaN",
		"Infinity",
		`{"a":01}`,
		`{"a":+1}`,
		`{"a":.5}`,
		`"\x"`,
		`{"dup":1,"dup":2}`,
		"\xff\xfe",
	}
	paths := []string{"", ".", "a", "a.b", "items[0]", "items[*].id", "[0]", "a{b}", "..", "$..a", "x[999999999]"}
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer p.Close()

	for i, in := range inputs {
		for _, path := range paths {
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("panic escaped Get(input #%d %q, path %q): %v", i, truncateForLog(in), path, r)
					}
				}()
				_, _ = p.Get(in, path)     // error or value, never a panic
				_, _ = p.Set(in, path, 1)  // error or result, never a panic
				_, _ = p.Delete(in, path)  // error or result, never a panic
				_, _ = p.Prettify(in)      // error or result, never a panic
				_, _ = p.Compact(in)       // error or result, never a panic
				_, _ = p.ParseAny(in)      // error or value, never a panic
				_, _ = p.Valid(in)         // (false, err) never a panic
				_, _ = p.CompilePath(path) // error or path, never a panic
			}()
		}
	}
}

func truncateForLog(s string) string {
	if len(s) > 40 {
		return s[:40] + "..."
	}
	return s
}

// Compile-time guard: the panic-classification entry points must keep wrapping
// errInternalPanic (documented errors.Is contract).
func TestSEC003_RecoverNetsClassifyInternalPanic(t *testing.T) {
	_, err := Marshal(map[string]any{"v": sec003PanickingMarshaler{}})
	if err == nil {
		t.Fatal("expected marshal error")
	}
	var cbErr *JsonsError
	if !errors.As(err, &cbErr) && !errors.Is(err, errInternalPanic) {
		t.Fatalf("marshal panic error must be classified, got %T: %v", err, err)
	}
}

// TestSEC003_TypedGetterPanicDegrades pins the typed getters' panic-degrade contract: a
// user UnmarshalJSON that panics inside convertToTypedCore's marshal fallback is caught by
// the entry nets, and BOTH wrappers degrade to the caller's default (logged through the
// slog channel) instead of crashing.
func TestSEC003_TypedGetterPanicDegrades(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	doc := `{"a":{"x":1}}`
	def := sec003PanickingUnmarshaler{V: 42}

	got := GetTyped[sec003PanickingUnmarshaler](doc, "a", def)
	if got.V != 42 {
		t.Errorf("package GetTyped degrade = %+v, want the default {42}", got)
	}
	viaP := GetTypedWithProcessor[sec003PanickingUnmarshaler](p, doc, "a", def)
	if viaP.V != 42 {
		t.Errorf("GetTypedWithProcessor degrade = %+v, want the default {42}", viaP)
	}
}
