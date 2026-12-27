//go:build example

package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cybergodev/json"
)

// Error Handling Example
//
// This example demonstrates comprehensive error handling in the cybergodev/json library.
// Learn about error classification, suggestions, and structured error information.
//
// Topics covered:
// - JsonsError structured error information
// - Error classification functions
// - Error suggestions for common issues
// - Retry logic for recoverable errors
// - Error wrapping with context
// - Client-safe errors (SafeError) and path redaction (RedactedPath)
//
// Run: go run -tags=example ./examples/4_error_handling

func main() {
	fmt.Println("JSON Library - Error Handling")
	fmt.Println("================================")

	// 1. STRUCTURED ERRORS
	demonstrateStructuredErrors()

	// 2. ERROR CLASSIFICATION
	demonstrateErrorClassification()

	// 3. ERROR SUGGESTIONS
	demonstrateErrorSuggestions()

	// 4. RETRY LOGIC
	demonstrateRetryLogic()

	// 5. ERROR WRAPPING
	demonstrateErrorWrapping()

	// 6. CLIENT-SAFE ERRORS
	demonstrateClientSafeErrors()

	fmt.Println("\nError handling complete!")
}

func demonstrateStructuredErrors() {
	fmt.Println("1. Structured Errors (JsonsError)")
	fmt.Println("----------------------------------")

	// Invalid JSON example
	invalidJSON := `{"name": "John", "age": }`

	_, err := json.Get(invalidJSON, "name")
	if err != nil {
		// Check if it's a JsonsError
		var jsonErr *json.JsonsError
		if errors.As(err, &jsonErr) {
			fmt.Printf("   Structured error detected:\n")
			fmt.Printf("   - Operation: %s\n", jsonErr.Op)
			fmt.Printf("   - Path: %s\n", jsonErr.Path)
			fmt.Printf("   - Message: %s\n", jsonErr.Message)
			fmt.Printf("   - Underlying error: %v\n", jsonErr.Err)
		}
	}

	// Path not found example
	validJSON := `{"user": {"name": "Alice"}}`
	_, err = json.Get(validJSON, "user.email")
	if err != nil {
		var jsonErr *json.JsonsError
		if errors.As(err, &jsonErr) {
			fmt.Printf("\n   Path error details:\n")
			fmt.Printf("   - Operation: %s\n", jsonErr.Op)
			fmt.Printf("   - Missing path: %s\n", jsonErr.Path)
		}
	}
}

func demonstrateErrorClassification() {
	fmt.Println("\n2. Error Classification")
	fmt.Println("-------------------------")

	// Build the table from REAL operation errors — not bare sentinels — so the classification
	// shows exactly what callers see in production. Each entry triggers one failure mode
	// and records which sentinel the library wraps.
	good := `{"user": {"name": "Alice"}}`

	type op struct {
		name string
		run  func() error
	}
	ops := []op{
		{"Invalid JSON", func() error {
			_, err := json.Get(`{"broken":`, "user")
			return err
		}},
		{"Path not found", func() error {
			_, err := json.Get(good, "user.email")
			return err
		}},
		{"Invalid path syntax", func() error {
			_, err := json.Get(good, "user[")
			return err
		}},
		{"Type mismatch", func() error {
			// EncodeFields requires an object; a scalar surfaces as ErrTypeMismatch.
			_, err := json.EncodeFields(42, []string{"name"})
			return err
		}},
		{"Size limit", func() error {
			tight := json.DefaultConfig()
			tight.MaxJSONSize = 16
			_, err := json.Get(good, "user.name", tight)
			return err
		}},
		{"Depth limit", func() error {
			deep := strings.Repeat(`{"a":`, 40) + "1" + strings.Repeat(`}`, 40)
			tight := json.DefaultConfig()
			tight.MaxNestingDepthSecurity = 10
			_, err := json.Get(deep, "a", tight)
			return err
		}},
		{"Security violation", func() error {
			// Non-builtin needle so the fired error names OUR registration,
			// not the built-in "eval(" pattern the library already ships.
			pat := json.DefaultConfig()
			pat.AddDangerousPattern(json.DangerousPattern{
				Pattern: "DROP TABLE users",
				Name:    "SQL drop-table injection",
				Level:   json.PatternLevelCritical,
			})
			_, err := json.Get(`{"sql": "DROP TABLE users"}`, "sql", pat)
			return err
		}},
	}

	fmt.Println("   Error classification results:")
	for _, o := range ops {
		err := o.run()
		if err == nil {
			fmt.Printf("   [%s]\n     (no error — probe input needs updating)\n", o.name)
			continue
		}

		isSecurity := errors.Is(err, json.ErrSecurityViolation)
		isUser := errors.Is(err, json.ErrInvalidJSON) || errors.Is(err, json.ErrPathNotFound) ||
			errors.Is(err, json.ErrTypeMismatch) || errors.Is(err, json.ErrInvalidPath)
		// Retryable: the caller can raise a Config limit (MaxJSONSize /
		// MaxNestingDepthSecurity) and retry the same input successfully.
		isRetryable := errors.Is(err, json.ErrSizeLimit) || errors.Is(err, json.ErrDepthLimit)

		fmt.Printf("   [%s] %v\n", o.name, json.SafeError(err))
		fmt.Printf("     Security-related: %t\n", isSecurity)
		fmt.Printf("     User error: %t\n", isUser)
		fmt.Printf("     Retryable: %t\n", isRetryable)
	}
}

func demonstrateErrorSuggestions() {
	fmt.Println("\n3. Error Suggestions")
	fmt.Println("----------------------")

	// Simulate various errors
	errs := []error{
		json.ErrInvalidJSON,
		json.ErrPathNotFound,
		json.ErrTypeMismatch,
		json.ErrInvalidPath,
		json.ErrSizeLimit,
		json.ErrDepthLimit,
		json.ErrSecurityViolation,
	}

	fmt.Println("   Error suggestions (use errors.Is for matching):")
	for _, err := range errs {
		fmt.Printf("\n   [%v]\n", err)
		if errors.Is(err, json.ErrInvalidJSON) {
			fmt.Printf("   Suggestion: Check JSON syntax - ensure proper quotes, brackets, and commas\n")
		} else if errors.Is(err, json.ErrPathNotFound) {
			fmt.Printf("   Suggestion: Verify the path exists in the JSON structure\n")
		} else {
			fmt.Printf("   Suggestion: Check the error message for specific details\n")
		}
	}
}

func demonstrateRetryLogic() {
	fmt.Println("\n4. Retry Logic")
	fmt.Println("---------------")

	// This library is synchronous and local, so a true "transient fault" rarely
	// occurs. "Retryable" here means the caller can change something and try
	// again: size/depth limits are configurable — raise them in Config and retry
	// the same input. Malformed input, a missing path, or a security violation
	// is permanent and will not succeed no matter how many times it is retried.
	testErrors := []struct {
		name string
		err  error
	}{
		{"Invalid JSON", json.ErrInvalidJSON},
		{"Path not found", json.ErrPathNotFound},
		{"Size limit", json.ErrSizeLimit},
		{"Depth limit", json.ErrDepthLimit},
		{"Security violation", json.ErrSecurityViolation},
	}

	fmt.Println("   Retry decision for each error:")
	for _, test := range testErrors {
		configurable := errors.Is(test.err, json.ErrSizeLimit) || errors.Is(test.err, json.ErrDepthLimit)
		action := "Skip retry (permanent)"
		if configurable {
			action = "Retry with raised Config limit"
		}
		fmt.Printf("   [%s]: %s\n", test.name, action)
	}
}

func demonstrateErrorWrapping() {
	fmt.Println("\n5. Error Wrapping")
	fmt.Println("-----------------")

	// Wrap errors with additional context
	baseErr := json.ErrPathNotFound

	// WrapError and WrapPathError are internal helpers; users receive JsonsError
	// from library operations. To create wrapped errors, use fmt.Errorf with %w:
	wrapped1 := fmt.Errorf("get_user: failed to retrieve user data: %w", baseErr)
	fmt.Printf("   Wrapped error 1: %v\n", wrapped1)

	wrapped2 := fmt.Errorf("get_field [user.profile.email]: email field not found: %w", baseErr)
	fmt.Printf("   Wrapped error 2: %v\n", wrapped2)

	// Unwrap to get original error
	unwrapped := errors.Unwrap(wrapped1)
	if errors.Is(unwrapped, baseErr) {
		fmt.Println("\n   ✓ Successfully unwrapped to original error")
	}

	// Error matching with errors.Is
	if errors.Is(wrapped1, json.ErrPathNotFound) {
		fmt.Println("   ✓ Error matches using errors.Is()")
	}
}

func demonstrateClientSafeErrors() {
	fmt.Println("\n6. Client-Safe Errors (SafeError / RedactedPath)")
	fmt.Println("--------------------------------------------------")

	// A failed operation's Error() can embed the full path and internal structure — fine
	// for logs, wrong for HTTP responses (CWE-209). Use a missing path so the operation actually
	// fails; note how the full message quotes the path, while SafeError reduces it
	// to the bare reason.
	sensitiveJSON := `{"user": {"password": "hunter2"}}`
	_, err := json.Get(sensitiveJSON, "user.payment.secret")
	if err != nil {
		fmt.Printf("   Full error (for logs):      %v\n", err)
		fmt.Printf("   SafeError (for API reply):  %s\n", json.SafeError(err))
	}

	// RedactedPath masks a path for safe logging. Every non-empty path is fully
	// masked to "***" so no segment can leak, regardless of length.
	paths := []string{"user.email", "payments[3].card_number"}
	for _, p := range paths {
		fmt.Printf("   RedactedPath(%q): %q\n", p, json.RedactedPath(p))
	}
}
