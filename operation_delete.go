package json

import (
	"fmt"
	"strings"

	"github.com/cybergodev/json/internal"
)

func (p *Processor) deleteValueAtPath(data any, path string) error {
	// Custom path syntax routes through the recursive engine exclusively — the dot-notation
	// walker below assumes standard '.'-separated keys and would mis-split custom syntax.
	// The existence pre-check preserves the "delete missing path → error" contract for precise
	// custom paths (batch-style custom paths tolerate misses, same
	// as built-in wildcard/extract paths).
	if p.config.CustomPathParser != nil {
		if _, err := p.recursiveProcessor.processRecursively(data, path, opGet, nil); err != nil {
			return err
		}
		_, err := p.recursiveProcessor.processRecursively(data, path, opDelete, nil)
		return err
	}

	// Handle JSON Pointer format
	if strings.HasPrefix(path, "/") {
		return p.deleteValueJSONPointer(data, path)
	}

	// Complex paths go through the unified recursive processor — the same engine used by Get/Set
	// — which fully supports wildcard, slice, extract, and index segments.
	if p.isComplexPath(path) {
		// Precise complex paths (property/index only, no wildcard/extract/slice) must keep
		// the "delete non-existent path → error" public contract. Pre-check existence via Get.
		// Batch paths (containing * / { / :) carry tolerant semantics where missing targets
		// are skipped, so they skip the pre-check; out-of-bounds indices are still caught
		// by opDelete itself.
		if p.isPreciseComplexPath(path) {
			if _, err := p.recursiveProcessor.processRecursively(data, path, opGet, nil); err != nil {
				return err
			}
		}
		_, err := p.recursiveProcessor.processRecursively(data, path, opDelete, nil)
		return err
	}

	// Use dot notation for simple paths
	return p.deleteValueDotNotation(data, path)
}

// isPreciseComplexPath reports whether a complex path targets a precise location (property/index only) rather than a batch/container operation.
// Batch-shaped paths (wildcard/extract/slice/...) carry tolerant semantics where missing targets are skipped, so they skip the existence pre-check;
// precise paths require it to preserve the "delete missing path → error" public contract.
//
// The classification is SEMANTIC — it runs the same cached parser the engine itself uses and
// admits only Property/ArrayIndex segments — so it cannot drift from the parser's token model.
// The previous raw-byte scan classified any literal '*'/'{'/'}' byte as batch syntax, so a
// precise path whose KEY contains one (the parser resolves "a*b" to one literal property,
// '*' is standalone-token-only grammar) silently skipped the pre-check and Delete reported
// success while returning the document unchanged, where Get("a*b") correctly errored.
// A parse failure classifies batch: the engine's own parse error then surfaces unchanged.
func (p *Processor) isPreciseComplexPath(path string) bool {
	segments, err := p.getCachedPathSegments(path)
	if err != nil {
		return false
	}
	if len(segments) == 0 {
		return false
	}
	for i := range segments {
		switch segments[i].Type {
		case internal.PropertySegment, internal.ArrayIndexSegment:
			// Precise target — keep walking.
		default:
			return false
		}
	}
	return true
}

// navigateToParent navigates through data to the parent container of the final segment.
// Returns the parent container and the final segment key/index.
// Shared by deleteValueDotNotation and deleteValueJSONPointer to avoid duplicating the map[string]any/map[any]any/[]any switch logic.
func (p *Processor) navigateToParent(data any, segments []string) (any, string, error) {
	if len(segments) == 0 {
		return nil, "", fmt.Errorf("empty path")
	}

	current := data
	for i := 0; i < len(segments)-1; i++ {
		segment := segments[i]

		switch v := current.(type) {
		case map[string]any:
			if next, exists := v[segment]; exists {
				current = next
			} else {
				return nil, "", fmt.Errorf("path not found: %s: %w", segment, ErrPathNotFound)
			}
		case map[any]any:
			if next, exists := v[segment]; exists {
				current = next
			} else {
				return nil, "", fmt.Errorf("path not found: %s: %w", segment, ErrPathNotFound)
			}
		case []any:
			if index, ok := internal.ParseAndValidateArrayIndex(segment, len(v)); ok && internal.IsCanonicalIndexToken(segment) {
				current = v[index]
			} else {
				// Get no longer broadcasts property reads across array
				// elements ("g.a" is a type error since engine convergence);
				// this walker only accepts numeric indexes — say so instead of
				// reporting the property as a bad index. IsCanonicalIndexToken
				// puts non-canonical digit tokens ("01") in the same class: they
				// are object keys, not element addresses.
				return nil, "", fmt.Errorf("invalid array index: %s (property broadcast over array elements was removed; use explicit element paths like g[0].a or g[*].a)", segment)
			}
		default:
			return nil, "", fmt.Errorf("cannot navigate through %T at segment %s", current, segment)
		}
	}

	return current, segments[len(segments)-1], nil
}

func (p *Processor) deleteValueDotNotation(data any, path string) error {
	segments, err := p.parsePath(path)
	if err != nil {
		return err
	}

	parent, finalSegment, err := p.navigateToParent(data, segments)
	if err != nil {
		return err
	}
	return p.deletePropertyValue(parent, finalSegment)
}

func (p *Processor) deleteValueJSONPointer(data any, path string) error {
	if path == "/" {
		return fmt.Errorf("cannot delete root")
	}

	// Canonical tokenizer (see internal.SplitJSONPointer): the same parseJSONPointer Get uses,
	// so overflow digit tokens and the depth cap carry identical verdicts on both layers.
	// Tokens arrive unescaped ("~0"/"~1" already decoded).
	segments, err := internal.SplitJSONPointer(path)
	if err != nil {
		return err
	}

	parent, finalSegment, err := p.navigateToParent(data, segments)
	if err != nil {
		return err
	}
	return p.deletePropertyValue(parent, finalSegment)
}

func (p *Processor) deletePropertyValue(current any, property string) error {
	switch current.(type) {
	case []any:
		// internal.ParseArrayIndex, not strconv.Atoi — RFC 6901 indices are unsigned
		// digits, so "+5" is a property key here, and a lone Atoi pre-gate would accept
		// it only for deleteArrayElement's identical parse to reject it one call later.
		// IsCanonicalIndexToken puts non-canonical digit tokens ("01") in the same
		// property-key class — matching the Get pointer parser on every syntax form.
		if _, ok := internal.ParseArrayIndex(property); ok && internal.IsCanonicalIndexToken(property) {
			return p.deleteArrayElement(current, property)
		}
		// Get no longer broadcasts property reads across array
		// elements (engine convergence); this walker only accepts numeric indexes — say so.
		return fmt.Errorf("invalid array index: %s (property broadcast over array elements was removed; use explicit element paths like g[0].a or g[*].a)", property)
	default:
		return p.deletePropertyFromContainer(current, property)
	}
}

func (p *Processor) deletePropertyFromContainer(current any, property string) error {
	if containerDeleteProperty(current, property) {
		return nil
	}
	if containerIsMap(current) {
		return fmt.Errorf("property not found: %s: %w", property, ErrPathNotFound)
	}
	return fmt.Errorf("cannot delete property '%s' from type %T", property, current)
}

func (p *Processor) deleteArrayElement(current any, indexStr string) error {
	index, ok := internal.ParseArrayIndex(indexStr)
	if !ok {
		return fmt.Errorf("invalid array index: %s", indexStr)
	}
	return p.deleteArrayElementByIndex(current, index)
}

func (p *Processor) deleteArrayElementByIndex(current any, index int) error {
	arr, ok := current.([]any)
	if !ok {
		return fmt.Errorf("cannot delete array element from type %T", current)
	}

	index, err := normalizeNegativeIndex(index, len(arr))
	if err != nil {
		return err
	}

	// Mark element for deletion (set to special marker)
	arr[index] = deletedMarker
	return nil
}
