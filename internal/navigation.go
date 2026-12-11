package internal

// navigation.go holds the two path-shape helpers consumed by the mutation
// routing and cleanup paths. Path PARSING lives in internal/path.go:
// ParsePath is the single canonical parser on both layers — root splitPath
// delegates to it directly.

// IsComplexPath checks if a path contains complex patterns.
// Single scan instead of multiple Contains calls.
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
