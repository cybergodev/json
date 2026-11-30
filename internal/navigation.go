package internal

// navigation.go holds the two path-shape helpers consumed by the mutation
// routing and cleanup paths. The path PARSING that used to live here
// (NeedsPathPreprocessing / PreprocessPath / ParsePathSegment /
// ParseArraySegment / ParseExtractionSegment / SplitPathIntoSegments) was
// removed in AD-002 M20: internal/path.go's ParsePath is now the single
// canonical parser on both layers — root splitPath delegates to it directly.

// IsComplexPath checks if a path contains complex patterns
// Optimized: single scan instead of multiple Contains calls
func IsComplexPath(path string) bool {
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c == '{' || c == '}' || c == '[' || c == ']' || c == ':' || c == '*' {
			return true
		}
	}
	return false
}

// IsNilOrEmpty checks if a value is nil or empty
func IsNilOrEmpty(data any) bool {
	if data == nil {
		return true
	}

	switch v := data.(type) {
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	case map[any]any:
		return len(v) == 0
	default:
		return false
	}
}
