package internal

// Test-only helpers moved here from path.go: none of these has a production caller
// (the parser builds segments via struct literals and reads flags/fields directly).
// Same package, so their callers in path_test.go / array_utils_test.go are unaffected.

// hasEscapeSequence checks if path contains backslash escape sequences. Test-only:
// the parser scans escapes inline. PERFORMANCE: Single scan, returns early on first match
func hasEscapeSequence(path string) bool {
	pathLen := len(path)
	for i := 0; i < pathLen; i++ {
		if path[i] == '\\' && i+1 < pathLen {
			next := path[i+1]
			// Support escaping: . \ [ ] { }
			if next == '.' || next == '\\' || next == '[' || next == ']' || next == '{' || next == '}' {
				return true
			}
		}
	}
	return false
}

// isNegativeIndex reports whether Index is negative. Test-only
// (production reads the FlagIsNegative bit directly).
func (ps *PathSegment) isNegativeIndex() bool { return ps.Flags&FlagIsNegative != 0 }

// isWildcardSegment returns true for WildcardSegment. Test-only
// (production checks Type directly).
func (ps *PathSegment) isWildcardSegment() bool { return ps.Flags&FlagIsWildcard != 0 }

// getStart returns the start value and whether it was set. Test-only
// (production reads HasStart/Index directly).
func (ps *PathSegment) getStart() (int, bool) { return ps.Index, ps.HasStart() }

// getEnd returns the end value and whether it was set. Test-only
// (production reads HasEnd/End directly).
func (ps *PathSegment) getEnd() (int, bool) { return ps.End, ps.HasEnd() }

// getStep returns the step value and whether it was set. Test-only
// (production reads HasStep/Step directly).
func (ps *PathSegment) getStep() (int, bool) { return ps.Step, ps.HasStep() }

// newPropertySegment creates a property access segment. Test-only convenience.
func newPropertySegment(key string) PathSegment {
	return PathSegment{
		Type: PropertySegment,
		Key:  key,
	}
}

// newArrayIndexSegment creates an array index access segment. Test-only convenience.
func newArrayIndexSegment(index int) PathSegment {
	var flags PathSegmentFlags
	if index < 0 {
		flags |= FlagIsNegative
	}
	return PathSegment{
		Type:  ArrayIndexSegment,
		Index: index,
		Flags: flags,
	}
}

// isArrayAccess returns true if this segment accesses an array. Test-only
// (production switches on Type directly).
func (ps PathSegment) isArrayAccess() bool {
	return ps.Type == ArrayIndexSegment || ps.Type == ArraySliceSegment || ps.Type == WildcardSegment
}
