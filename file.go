package json

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/text/unicode/norm"

	"github.com/cybergodev/json/internal"
)

// goosWindows is the runtime.GOOS value this file's path validation special-cases
// (goconst: single definition for the repeated literal).
const goosWindows = "windows"

// LoadFromFile loads JSON data from a file and returns the raw JSON string.
// The file path is validated for security (path traversal, symlinks, etc.).
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrSecurityViolation: path contains traversal or unsafe patterns
//   - ErrSizeLimit: file exceeds MaxJSONSize
//   - File system errors (wrapped in JsonsError)
//
// Example:
//
//	jsonStr, err := processor.LoadFromFile("data.json")
//	if err != nil {
//	    // Handle error
//	}
func (p *Processor) LoadFromFile(filePath string, cfg ...Config) (string, error) {
	data, err := p.readValidatedFile(filePath, cfg...)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// effectiveReadMaxSize returns the byte cap to apply when reading input for an
// operation. When the caller supplies a per-call Config with a positive
// MaxJSONSize it takes effect — which can LOOSEN a tight processor (the read
// layer trusts the per-call limit). The validation layer
// (validateInputForOptions) applies the raw per-call value after
// Config.Validate clamps it, so the two agree only when the cfg's value is
// positive; a per-call cfg with MaxJSONSize <= 0 leaves the read at the
// processor default while validation uses the clamped value. A non-positive
// processor limit falls back to DefaultMaxJSONSize here.
func (p *Processor) effectiveReadMaxSize(cfg ...Config) int64 {
	maxSize := p.config.MaxJSONSize
	if maxSize <= 0 {
		maxSize = int64(DefaultMaxJSONSize)
	}
	if len(cfg) > 0 && cfg[0].MaxJSONSize > 0 {
		maxSize = cfg[0].MaxJSONSize
		// GEN-001 P1: Config.Validate caps MaxJSONSize at DefaultMaxJSONSize
		// (100MB). The read layer previously trusted the raw per-call value,
		// so a cfg with MaxJSONSize=1GB read (and buffered) up to 1GB before
		// the subsequent validation clamped it to 100MB and rejected the file
		// anyway — a pure memory-amplification window.
		if maxSize > int64(DefaultMaxJSONSize) {
			maxSize = int64(DefaultMaxJSONSize)
		}
	}
	return maxSize
}

// readValidatedFile validates the file path and reads the file content.
// Shared helper to eliminate duplicate validation+reading code.
// Uses io.LimitReader to enforce size limits during read, preventing TOCTOU races.
// Honors a per-call cfg.MaxJSONSize so tightened limits take effect during the
// read itself, not only at the subsequent Parse/Unmarshal step.
func (p *Processor) readValidatedFile(filePath string, cfg ...Config) ([]byte, error) {
	return p.readValidatedFileOp("load_from_file", filePath, cfg...)
}

// readValidatedFileOp is readValidatedFile with a caller-specific error Op so
// each public API reports its own operation name (load_from_file,
// unmarshal_from_file, ...) while sharing one implementation.
func (p *Processor) readValidatedFileOp(op, filePath string, cfg ...Config) ([]byte, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}
	if err := p.validateFilePath(filePath, cfg...); err != nil {
		return nil, err
	}

	// AD-002 P1/P2 (F2, TOCTOU): mirror atomicWriteFileValidated — re-apply
	// the security checks on the resolved location before opening it, and
	// then open THAT resolved string directly. P2 tightening: the previous
	// form re-validated the resolved path (T1) but opened via
	// openValidatedFile(filePath), which resolves a SECOND time (T2) — a leaf
	// swapped in between T1 and T2 redirected the open past the re-check.
	// Validating and opening the same string narrows the read window to the
	// write path's exact shape: replacing the resolved file itself between
	// the re-check and open remains inherent to path-based APIs. Same
	// semantics as the write side: a textual form change under resolution
	// (Windows 8.3 short names, unclean separators) also re-validates
	// idempotently.
	resolved := resolvePhysicalPath(filePath)
	if resolved != filePath {
		if err := p.validateFilePath(resolved, cfg...); err != nil {
			return nil, err
		}
	}

	maxSize := p.effectiveReadMaxSize(cfg...)

	f, err := os.Open(resolved)
	if err != nil {
		return nil, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("failed to open file: %v", err),
			Err:     err,
		}
	}
	defer func() { _ = f.Close() }() // best-effort cleanup

	// Read up to maxSize+1 bytes: if we get more than maxSize, the file is too large
	limitedReader := io.LimitReader(f, maxSize+1)
	data, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("failed to read file: %v", err),
			Err:     err,
		}
	}
	if int64(len(data)) > maxSize {
		return nil, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("file size exceeds maximum allowed size %d bytes", maxSize),
			Err:     ErrSizeLimit,
		}
	}
	return data, nil
}

// resolvePhysicalPath returns the symlink-resolved form of path. When the leaf
// does not exist (a file about to be created), the PARENT is resolved instead
// so intermediate symlink redirections are still folded away.
func resolvePhysicalPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	if resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(resolvedParent, filepath.Base(path))
	}
	return path
}

// pathWithinDir reports whether path is dir itself or located inside it.
// Both must be cleaned, absolute paths (Config.Validate enforces this for
// AllowedFileDirs). Windows comparison is case-insensitive, matching its
// case-insensitive filesystem; a '/' separator is accepted alongside the
// platform separator for defensiveness.
func pathWithinDir(path, dir string) bool {
	if len(path) < len(dir) {
		return false
	}
	if runtime.GOOS == goosWindows {
		if !strings.EqualFold(path[:len(dir)], dir) {
			return false
		}
	} else if path[:len(dir)] != dir {
		return false
	}
	rest := path[len(dir):]
	return rest == "" || rest[0] == os.PathSeparator || rest[0] == '/'
}

// validateFileDirAllowlist enforces Config.AllowedFileDirs (GEN-001): when
// configured, every file path must resolve inside one of the allowed
// directories. The check runs on the PHYSICAL path (symlinks resolved) so a
// link cannot bridge out of an allowed tree. A per-call cfg with a non-empty
// AllowedFileDirs overrides the processor's list, mirroring
// effectiveReadMaxSize.
func (p *Processor) validateFileDirAllowlist(absPath string, cfg ...Config) error {
	dirs := p.config.AllowedFileDirs
	if len(cfg) > 0 && len(cfg[0].AllowedFileDirs) > 0 {
		// AD-002 M18: per-call entries bypass Config.Validate, so a relative
		// or uncleaned entry never matched the absolute, symlink-resolved
		// physical path — every operation failed closed with no hint why
		// (processor-level entries are normalized to absolute by Validate).
		// Apply the same Abs(Clean()) normalization here; empty and
		// unresolvable entries are dropped, never widened.
		perCall := make([]string, 0, len(cfg[0].AllowedFileDirs))
		for _, dir := range cfg[0].AllowedFileDirs {
			if dir == "" {
				continue
			}
			abs, err := filepath.Abs(filepath.Clean(dir))
			if err != nil {
				continue
			}
			perCall = append(perCall, abs)
		}
		dirs = perCall
	}
	if len(dirs) == 0 {
		return nil
	}
	physical := resolvePhysicalPath(absPath)
	for _, dir := range dirs {
		if pathWithinDir(physical, dir) {
			return nil
		}
	}
	return newSecurityError("validate_file_dir_allowlist",
		"path resolves outside the configured AllowedFileDirs")
}

// LoadFromReader loads JSON data from an io.Reader and returns the raw JSON string.
// The reader is limited to MaxJSONSize to prevent excessive memory usage.
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrSizeLimit: data exceeds MaxJSONSize
//   - Reader errors (wrapped in JsonsError)
//
// Example:
//
//	file, _ := os.Open("data.json")
//	defer file.Close()
//	jsonStr, err := processor.LoadFromReader(file)
func (p *Processor) LoadFromReader(reader io.Reader, cfg ...Config) (string, error) {
	data, err := p.readValidatedReader(reader, cfg...)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// readValidatedReader reads from a reader with size limiting and validation.
// Shared helper to eliminate duplicate reader validation code.
// Honors a per-call cfg.MaxJSONSize (see effectiveReadMaxSize).
//
// NOTE (D-002/R11 m1): like Unmarshal's no-config branch, this pure-I/O path
// is not registered via beginGovernedOp — it reads only immutable processor
// config, so Close-drain and the MaxConcurrency slot do not apply (accepted
// divergence; the governed entry points are the Parse/Get calls layered on
// top by callers like loadFromReaderAsData).
func (p *Processor) readValidatedReader(reader io.Reader, cfg ...Config) ([]byte, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}
	// R6 (m8): degenerate calls surface as errors, not panics inside
	// io.ReadAll — matching UnmarshalFromFile's explicit nil-target guard.
	if reader == nil {
		return nil, &JsonsError{
			Op:      "load_from_reader",
			Message: "reader cannot be nil",
			Err:     errOperationFailed,
		}
	}
	// Guard against zero-value MaxJSONSize which would limit reads to 1 byte
	maxSize := p.effectiveReadMaxSize(cfg...)
	// Read one byte beyond MaxJSONSize to detect truncation
	limitedReader := io.LimitReader(reader, maxSize+1)
	data, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, &JsonsError{
			Op:      "load_from_reader",
			Message: fmt.Sprintf("failed to read from reader: %v", err),
			Err:     err,
		}
	}
	// If we read beyond maxSize bytes, the input was truncated
	if int64(len(data)) > maxSize {
		return nil, &JsonsError{
			Op:      "load_from_reader",
			Message: fmt.Sprintf("JSON size exceeds maximum %d bytes", maxSize),
			Err:     ErrSizeLimit,
		}
	}
	return data, nil
}

// ============================================================================
// STREAMING PROCESSING METHODS
// Memory-efficient processing for large JSON files
// ============================================================================

// preprocessDataForEncoding normalizes string/[]byte inputs to prevent double-encoding.
// cfg (when supplied) is honored by the internal parse, so a caller passing
// AllowComments or custom size limits to SaveToFile/SaveToWriter gets the same
// parsing rules as the encoding step — previously the parse silently used only
// the processor's baked-in config and could reject input the cfg allows.
func (p *Processor) preprocessDataForEncoding(data any, cfg ...Config) (any, error) {
	switch v := data.(type) {
	case string:
		// Parse JSON string to prevent double-encoding
		var parsed any
		if err := p.Parse(v, &parsed, cfg...); err != nil {
			return nil, &JsonsError{
				Op:      "preprocess_data",
				Message: "invalid JSON string input",
				Err:     err,
			}
		}
		return parsed, nil
	case []byte:
		// Parse JSON bytes to prevent double-encoding
		var parsed any
		if err := p.Parse(string(v), &parsed, cfg...); err != nil {
			return nil, &JsonsError{
				Op:      "preprocess_data",
				Message: "invalid JSON byte input",
				Err:     err,
			}
		}
		return parsed, nil
	default:
		// Return other types as-is (will be encoded normally)
		return data, nil
	}
}

// createDirectoryIfNotExists creates the directory structure for a file path if needed.
func (p *Processor) createDirectoryIfNotExists(filePath string) error {
	dir := filepath.Dir(filePath)
	if dir == "." || dir == "/" {
		return nil // No directory to create
	}

	// Check if directory already exists
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		// Create directory with appropriate permissions
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	return nil
}

// atomicWriteFile writes data to path atomically: it writes to a sibling temp
// file in the same directory, then renames it over the target. Rename is
// atomic on POSIX (rename(2)) and on Windows (MoveFileEx with
// REPLACE_EXISTING), so a PROCESS crash or I/O error mid-write cannot leave
// the existing file truncated/half-written — the previous os.WriteFile opened
// with O_TRUNC and could. (R6, scope note: rename atomicity protects the
// NAME swap, not data durability — the temp file is not fsynced before the
// rename, so a POWER-LOSS can still surface the target with unflushed/zero
// blocks, filesystem-dependent. Callers needing power-loss durability must
// fsync themselves.) Existing file permissions are preserved (matching
// os.WriteFile, which does not change perms on truncate).
func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	// SYMLINK PRESERVATION: os.Rename replaces the directory ENTRY, so writing
	// to a symlinked path would destroy the link and leave the real target
	// stale — the opposite of os.WriteFile, which followed the link and
	// updated the target. Resolve the link first so the atomic rename lands
	// on the target file, matching the write-through semantics callers had
	// before atomization. (A dangling link cannot be resolved and is replaced,
	// as os.Rename alone would.)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	dir := filepath.Dir(path)
	if fi, err := os.Stat(path); err == nil {
		// Preserve existing permissions; os.WriteFile keeps them on truncate.
		mode = fi.Mode()
	}
	f, err := os.CreateTemp(dir, ".json-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	// Best-effort cleanup: no-op after a successful rename (tmp no longer
	// exists at that name), removes the temp on any failure path.
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close() // best-effort; the primary Write error is being returned
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// atomicWriteFileValidated re-applies the write-path security checks on the
// symlink-resolved location immediately before writing (AD-002 C3, TOCTOU).
// writeFileJSON validates the path at T0, but atomicWriteFile resolves the
// leaf again at T1 so the rename lands on a swapped-in symlink's TARGET —
// a location that may fail validateUnixPath/validateFileDirAllowlist and was
// never re-checked. The read path mirrors this re-check as of AD-002 P1
// (readValidatedFileOp); both paths now give the same "validation inspected
// the location used" guarantee. When the path has no resolvable symlink
// (common case: new file, no links), the resolution equals the lexical path
// and no re-validation runs. A path whose TEXTUAL form changes under
// resolution (Windows 8.3 short names, unclean separators) also re-validates
// — the verdict is identical, only one extra pass.
func (p *Processor) atomicWriteFileValidated(filePath string, data []byte, mode os.FileMode, cfg ...Config) error {
	resolved := resolvePhysicalPath(filePath)
	if resolved != filePath {
		if err := p.validateFilePathForWrite(resolved, cfg...); err != nil {
			return err
		}
	}
	return atomicWriteFile(resolved, data, mode)
}

// SaveToFile saves data to a JSON file using Config.
// This is the unified API that accepts variadic Config.
// Creates parent directories if they don't exist.
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrSecurityViolation: path contains traversal or unsafe patterns
//   - ErrInvalidJSON: data contains invalid JSON string
//   - File system errors (wrapped in JsonsError)
//
// Example:
//
//	// Simple save
//	err := processor.SaveToFile("data.json", data)
//
//	// Pretty-printed save
//	err = processor.SaveToFile("data.json", data, json.PrettyConfig())
func (p *Processor) SaveToFile(filePath string, data any, cfg ...Config) error {
	return p.writeFileJSON("save_to_file", filePath, data, cfg...)
}

// writeFileJSON is the single encode-and-atomic-write pipeline shared by
// SaveToFile and MarshalToFile. op is the caller's operation name so each
// public API keeps its own error Op. Encoding goes through Encode
// exclusively — Marshal/MarshalIndent were proven byte-equivalent for the
// configurations MarshalToFile historically used (see
// TestA2EncoderEquivalence), so one pipeline serves both.
func (p *Processor) writeFileJSON(op, filePath string, data any, cfg ...Config) error {
	if err := p.checkClosed(); err != nil {
		return err
	}

	// Validate file path for security (write variant: no existing-file size
	// check — the payload being written is what MaxJSONSize governs)
	if err := p.validateFilePathForWrite(filePath, cfg...); err != nil {
		return err
	}

	// Create directory if it doesn't exist
	if err := p.createDirectoryIfNotExists(filePath); err != nil {
		return &JsonsError{
			Op:      op,
			Message: "failed to create directory for output file",
			Err:     fmt.Errorf("directory creation error: %w", err),
		}
	}

	// Preprocess data to prevent double-encoding of string/[]byte inputs
	processedData, err := p.preprocessDataForEncoding(data, cfg...)
	if err != nil {
		return err
	}

	// Encode data to JSON. D-002/R10: forward the caller's cfg verbatim instead
	// of fabricating a DefaultConfig value — with no cfg, Encode resolves the
	// processor's baked configuration (D-006), which also keeps M1's
	// effectiveEncodeMaxSize on the baked MaxJSONSize. (R11 m3: EncodeWithConfig
	// is the deprecated alias of Encode — call the live name.)
	jsonStr, err := p.Encode(processedData, cfg...)
	if err != nil {
		return err
	}

	// Permission bits for a newly created file (GEN-001): existing files keep
	// their permissions (see atomicWriteFile); zero falls back to 0644,
	// matching os.WriteFile. A per-call cfg overrides the processor setting.
	mode := os.FileMode(0644)
	if p.config.SaveFileMode != 0 {
		mode = p.config.SaveFileMode
	}
	if len(cfg) > 0 && cfg[0].SaveFileMode != 0 {
		mode = cfg[0].SaveFileMode
	}

	// Write to file atomically (temp + rename) so a crash mid-write cannot
	// truncate the existing file. The validated wrapper re-checks the
	// symlink-resolved location first (AD-002 C3).
	if err := p.atomicWriteFileValidated(filePath, []byte(jsonStr), mode, cfg...); err != nil {
		return &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("failed to write file: %v", err),
			Err:     err,
		}
	}

	return nil
}

// SaveToWriter saves data to an io.Writer using Config.
// This is the unified API that accepts variadic Config.
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrInvalidJSON: data contains invalid JSON string
//   - Writer errors (wrapped in JsonsError)
//
// Example:
//
//	var buf bytes.Buffer
//	err := processor.SaveToWriter(&buf, data, json.PrettyConfig())
func (p *Processor) SaveToWriter(writer io.Writer, data any, cfg ...Config) error {
	if err := p.checkClosed(); err != nil {
		return err
	}
	// R6 (m8): nil writer would panic inside io.WriteString/Write — reject
	// it as an error, matching the package's degenerate-call contract.
	if writer == nil {
		return &JsonsError{
			Op:      "save_to_writer",
			Message: "writer cannot be nil",
			Err:     errOperationFailed,
		}
	}

	// Preprocess data to prevent double-encoding of string/[]byte inputs
	processedData, err := p.preprocessDataForEncoding(data, cfg...)
	if err != nil {
		return err
	}

	// Encode data to JSON. D-002/R10: forward cfg verbatim — no-cfg resolves
	// the baked configuration inside Encode (see writeFileJSON; R11 m3: call
	// the live name, EncodeWithConfig is its deprecated alias).
	jsonStr, err := p.Encode(processedData, cfg...)
	if err != nil {
		return err
	}

	// Write to writer — io.WriteString skips the []byte(jsonStr) copy for
	// writers that implement io.StringWriter (bytes.Buffer, os.File, ...)
	// while writing byte-identical output (P-001).
	if _, err := io.WriteString(writer, jsonStr); err != nil {
		return &JsonsError{
			Op:      "save_to_writer",
			Message: "failed to write to writer",
			Err:     err,
		}
	}

	return nil
}

// MarshalToFile converts data to JSON and saves it to the specified file using Config.
// This is the unified API that accepts variadic Config.
// Creates parent directories if they don't exist.
//
// MarshalToFile shares the SaveToFile encode-and-write pipeline (see
// writeFileJSON). The supplied cfg is honored in full — historically only the
// Pretty flag was read, silently dropping Indent/Prefix/EscapeHTML and other
// encoding options. Output for the previously-supported inputs
// (no cfg, or PrettyConfig) is byte-identical to the old pipeline.
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrSecurityViolation: path contains traversal or unsafe patterns
//   - ErrInvalidJSON: data cannot be marshaled
//   - File system errors (wrapped in JsonsError)
//
// Example:
//
//	// Simple save
//	err := processor.MarshalToFile("data.json", data)
//
//	// Pretty-printed save
//	err = processor.MarshalToFile("data.json", data, json.PrettyConfig())
func (p *Processor) MarshalToFile(path string, data any, cfg ...Config) error {
	return p.writeFileJSON("marshal_to_file", path, data, cfg...)
}

// UnmarshalFromFile reads JSON data from the specified file and unmarshals it into the provided value.
// The file path is validated for security before reading.
//
// Parameters:
//   - path: file path to read JSON from
//   - v: pointer to the target variable where JSON will be unmarshaled
//   - opts: optional Config for security validation and processing
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - ErrInvalidJSON: file content is not valid JSON
//   - ErrSecurityViolation: path contains traversal or unsafe patterns
//   - ErrSizeLimit: file exceeds MaxJSONSize
//   - File system errors (wrapped in JsonsError)
//
// Example:
//
//	var config Config
//	err := processor.UnmarshalFromFile("config.json", &config)
func (p *Processor) UnmarshalFromFile(path string, v any, cfg ...Config) error {
	if err := p.checkClosed(); err != nil {
		return err
	}

	// Validate input parameters
	if v == nil {
		return &JsonsError{
			Op:      "unmarshal_from_file",
			Message: "unmarshal target cannot be nil",
			Err:     errOperationFailed,
		}
	}

	// Read the file through the shared validated reader (checkClosed +
	// validateFilePath + size-limited read), keeping this API's error Op.
	data, err := p.readValidatedFileOp("unmarshal_from_file", path, cfg...)
	if err != nil {
		return err
	}

	// Unmarshal JSON data using processor's Unmarshal method
	if err := p.Unmarshal(data, v, cfg...); err != nil {
		return &JsonsError{
			Op:      "unmarshal_from_file",
			Message: fmt.Sprintf("failed to unmarshal JSON: %v", err),
			Err:     err,
		}
	}

	return nil
}

// validatePathCommon runs the shared steps 1-5 of path validation: basic
// checks, security patterns, normalization to an absolute path, platform
// validation on that path, and symlink resolution with restricted-area checks
// on the physical target. AD-002 R6 (M2): the sequence was triplicated across
// validateFilePath / validateFilePathForWrite / validateFilePathStandalone —
// exactly where a step added to one copy (the P2 TOCTOU re-validation fix)
// was missed in the others. Single implementation, single place to add steps.
func validatePathCommon(filePath string) (absPath string, info os.FileInfo, err error) {
	// Step 1: Basic validation
	if err := validatePathBasic(filePath); err != nil {
		return "", nil, err
	}

	// Step 2: Security pattern validation
	if err := validatePathSecurity(filePath); err != nil {
		return "", nil, err
	}

	// Step 3: Normalize and get absolute path
	absPath, err = normalizeAndAbsPath(filePath)
	if err != nil {
		return "", nil, err
	}

	// Step 4: Platform-specific validation on absolute path
	if err := validatePathPlatform(absPath); err != nil {
		return "", nil, err
	}

	// Step 5: Symlink validation (returns the leaf's FileInfo; readers reuse
	// it for the size check, the other callers discard it)
	info, err = validatePathSymlinks(absPath)
	if err != nil {
		return "", nil, err
	}
	return absPath, info, nil
}

// validateFilePath provides enhanced security validation for file paths.
// Uses smaller helper functions for better maintainability and testability.
// The optional cfg honors a per-call MaxJSONSize for the existing-file size
// check, matching effectiveReadMaxSize so validation and the actual read
// agree (see that method's doc comment).
func (p *Processor) validateFilePath(filePath string, cfg ...Config) error {
	absPath, info, err := validatePathCommon(filePath)
	if err != nil {
		return err
	}

	// Step 6: Directory allowlist on the physical path (GEN-001)
	if err := p.validateFileDirAllowlist(absPath, cfg...); err != nil {
		return err
	}

	// Step 7: File size validation (against the effective per-call limit)
	return p.validatePathFileSize(absPath, info, p.effectiveReadMaxSize(cfg...))
}

// validateFilePathForWrite validates a path that is about to be written.
// It applies the same security checks as validateFilePath but skips the
// existing-file size check: the size of the file being replaced is
// irrelevant to the write, and MaxJSONSize applies to the payload being
// written (enforced by the encoder), not to the stale target file.
// The optional cfg honors a per-call AllowedFileDirs override (GEN-001),
// matching validateFilePath.
func (p *Processor) validateFilePathForWrite(filePath string, cfg ...Config) error {
	absPath, _, err := validatePathCommon(filePath)
	if err != nil {
		return err
	}
	// Directory allowlist on the physical path (GEN-001) — writes are
	// restricted exactly like reads when the list is configured.
	return p.validateFileDirAllowlist(absPath, cfg...)
}

// validatePathBasic performs basic path validation
func validatePathBasic(filePath string) error {
	if filePath == "" {
		return newOperationError("validate_file_path", "file path cannot be empty", errOperationFailed)
	}

	// SECURITY: Check for null bytes before any processing
	if strings.Contains(filePath, "\x00") {
		return newSecurityError("validate_file_path", "null byte in path")
	}

	return nil
}

// validatePathSecurity checks for path traversal and platform-specific security issues
func validatePathSecurity(filePath string) error {
	// SECURITY: Check for path traversal patterns BEFORE normalization
	if containsPathTraversal(filePath) {
		return newSecurityError("validate_file_path", "path traversal pattern detected")
	}

	// Platform-specific security checks on original path (before normalization)
	if runtime.GOOS == goosWindows {
		if err := validateWindowsPath(filePath); err != nil {
			return err
		}
	}

	return nil
}

// normalizeAndAbsPath normalizes the path and returns its absolute form
func normalizeAndAbsPath(filePath string) (string, error) {
	// Normalize the path after security checks
	cleanPath := filepath.Clean(filePath)

	// Check path length after cleaning
	if len(cleanPath) > maxPathLength {
		return "", newOperationError("validate_file_path",
			fmt.Sprintf("path too long: %d > %d", len(cleanPath), maxPathLength),
			errOperationFailed)
	}

	// Convert to absolute path for further validation
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return "", newOperationError("validate_file_path", "invalid path", err)
	}

	return absPath, nil
}

// validatePathPlatform performs platform-specific security checks on absolute path
func validatePathPlatform(absPath string) error {
	if runtime.GOOS != goosWindows {
		if err := validateUnixPath(absPath); err != nil {
			return err
		}
	}
	return nil
}

// validatePathSymlinks checks for symlink security issues. It returns the
// leaf's Lstat FileInfo (nil when the path does not exist) so the caller's
// existing-file size check can reuse it instead of issuing a second,
// full-walk Stat syscall (P-001).
func validatePathSymlinks(absPath string) (os.FileInfo, error) {
	// INTERMEDIATE SYMLINKS: a symlink anywhere in the directory chain
	// redirects the eventual open() to a different physical location, and the
	// lexical-path platform checks above never see it (e.g. /home/u/data →
	// /etc makes /home/u/data/config.json read /etc/config.json while the
	// lexical path passes validation). Resolve the parent directory and re-run
	// the restricted-area checks on the physical location. Resolution errors
	// (parent doesn't exist yet, permissions) leave nothing to validate — the
	// leaf checks below still apply.
	parent := filepath.Dir(absPath)
	if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil && resolvedParent != parent {
		if runtime.GOOS != goosWindows {
			if err := validateUnixPath(resolvedParent); err != nil {
				return nil, err
			}
		} else if err := validateWindowsPath(resolvedParent); err != nil {
			return nil, err
		}
	}

	info, err := os.Lstat(absPath)
	if err != nil {
		// File doesn't exist yet, no symlink check needed
		return nil, nil
	}

	if info.Mode()&os.ModeSymlink == 0 {
		// Not a symlink, no check needed. The FileInfo is returned for the
		// size check: for a non-symlink, Lstat and Stat report identical
		// sizes, so the separate Stat in validatePathFileSize is skipped.
		return info, nil
	}

	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return nil, newOperationError("validate_file_path", "cannot resolve symlink", err)
	}

	// Ensure symlink doesn't escape to restricted areas
	if runtime.GOOS != goosWindows {
		return nil, validateUnixPath(realPath)
	}
	return nil, validateWindowsPath(realPath)
}

// validateFilePathStandalone performs security validation without Processor dependency.
// This is used by NDJSONProcessor and other standalone types.
func validateFilePathStandalone(filePath string) error {
	_, _, err := validatePathCommon(filePath)
	return err
}

// validatePathFileSize checks if file size is within limits.
// maxSize is the effective limit (processor config or per-call cfg — see
// effectiveReadMaxSize), not always the processor's baked-in value: a per-call
// Config with a larger MaxJSONSize loosens the read cap here, and the two
// sources must agree or validation rejects input the read path would accept.
//
// info is the leaf's FileInfo from validatePathSymlinks when available: for a
// non-symlink it carries the same size a separate os.Stat would report, so
// that syscall is skipped (P-001). A symlink leaf still falls back to Stat —
// its on-disk "size" describes the link, not the target — and a nil info
// means the path does not exist yet (no size check, as before).
func (p *Processor) validatePathFileSize(absPath string, info os.FileInfo, maxSize int64) error {
	if info != nil && info.Mode()&os.ModeSymlink != 0 {
		statted, err := os.Stat(absPath)
		if err != nil {
			// Target of the symlink is not reachable; no size check possible
			return nil
		}
		info = statted
	}

	if info != nil && info.Size() > maxSize {
		return newSizeLimitError("validate_file_path", info.Size(), maxSize)
	}
	return nil
}

// containsPathTraversal checks for path traversal patterns comprehensively.
// Uses case-insensitive matching with Unicode normalization and recursive URL decoding.
// NOTE: For JSON path validation, see security.go:validatePathSecurity which provides
// JSON-specific security checks. This function is for file system path validation.
func containsPathTraversal(path string) bool {
	// SECURITY: Apply Unicode NFC normalization to detect homograph attacks
	normalized := norm.NFC.String(path)
	// SECURITY: Recursively decode URL encoding to catch multi-layered obfuscation
	decoded := recursiveURLDecode(normalized)

	// Check both decoded and original for all pattern types
	for _, s := range []string{decoded, path} {
		if containsBasicTraversalPattern(s) || containsEncodedPattern(s) || containsUnicodeLookalike(s) {
			return true
		}
	}
	return false
}

// containsBasicTraversalPattern checks for standalone ".." path components.
func containsBasicTraversalPattern(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '.' && i+1 < len(s) && s[i+1] == '.' {
			beforeOK := i == 0 || s[i-1] == '/' || s[i-1] == '\\'
			afterOK := i+2 >= len(s) || s[i+2] == '/' || s[i+2] == '\\'
			if beforeOK && afterOK {
				return true
			}
			i++ // Skip past ".." to avoid false matches
		}
	}
	// NOTE: a bare run of 3+ dots (e.g. "report...draft.json") is a legal
	// filename, not traversal. The dangerous multi-dot forms ("....//",
	// ".....", "......", encoded variants) are covered by containsEncodedPattern
	// via getTraversalPatterns, and parent-dir ".." is caught above. Flagging
	// any 3-dot run here only rejected legitimate filenames (false positive).
	return false
}

// getTraversalPatterns returns the list of known traversal attack patterns.
// Uses sync.OnceValue for lazy initialization to avoid allocating the slice at package init.
var getTraversalPatterns = sync.OnceValue(func() []string {
	return []string{
		// URL encoded patterns
		"%2e%2e", "%252e%252e", "%25252e%25252e",
		// Mixed encoding patterns
		"..%2f", "..%5c", "..%c0%af", "..%c1%9c",
		// Partial encoding patterns
		".%2e", "%2e.", "%2e%2e%2f", "%2e%2e%5c",
		// Windows patterns
		"..\\", "..\\/",
		// Injection patterns (control chars)
		"..%00", "..%0a", "..%0d", "..%09", "..%20",
		"%00", "%0a", "%0d", "%09", "%20",
		// Double patterns
		"....//", "....\\\\", ".....", "......",
		// Mixed case patterns
		"%2E%2E", "%2E%2e", "%2e%2E", "..%2F", "..%5C",
		// UTF-8 overlong encoding
		"%c0%ae", "%c1%1c", "%c1%9c", "..%255c",
		// Fullwidth encoding
		"%uff0e%uff0e", "..%ef%bc%8f",
		// Partial double encoding
		"%2e%2", "%25%2e", "%2f%2", "%5c%2",
	}
})

// containsEncodedPattern checks for encoded path traversal patterns.
func containsEncodedPattern(s string) bool {
	patterns := getTraversalPatterns()
	for _, pattern := range patterns {
		if fastIndexIgnoreCase(s, pattern) != -1 {
			return true
		}
	}
	return false
}

// recursiveURLDecode recursively decodes URL-encoded strings (max 3 levels).
func recursiveURLDecode(s string) string {
	decoded := s
	for i := 0; i < 3; i++ {
		newDecoded, err := url.PathUnescape(decoded)
		if err != nil || newDecoded == decoded {
			break
		}
		decoded = newDecoded
	}
	return decoded
}

// containsUnicodeLookalike checks for Unicode characters that resemble path separators or dots.
func containsUnicodeLookalike(s string) bool {
	for _, r := range s {
		switch r {
		// Dot lookalikes
		case '\uFF0E', '\u2024', '\u2025', '\u2026':
			return true
		// Slash lookalikes
		case '\uFF0F', '\uFF3C', '\u2044', '\u2215', '\u29F8', '\uFE68':
			return true
		// Dangerous invisible/formatting characters
		case '\uFEFF', '\u2060', '\u200B', '\u200C', '\u200D', '\u3000', '\u00AD', '\u034F', '\u061C', '\u115F', '\u1160', '\u180E':
			return true
		}
	}
	return false
}

// hasPrefixIgnoreCase checks if s starts with prefix case-insensitively
func hasPrefixIgnoreCase(s, prefix string) bool {
	if len(prefix) > len(s) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c1 := s[i]
		c2 := prefix[i]
		if c1 >= 'A' && c1 <= 'Z' {
			c1 += 32
		}
		if c2 >= 'A' && c2 <= 'Z' {
			c2 += 32
		}
		if c1 != c2 {
			return false
		}
	}
	return true
}

// criticalUnixDirs lists critical system directories blocked by validateUnixPath.
// Package-level and immutable after init (P-001): the per-call literal slice
// allocated on every validation for no benefit.
var criticalUnixDirs = []string{
	"/dev/",
	"/proc/",
	"/sys/",
	"/etc/passwd",
	"/etc/shadow",
	"/etc/sudoers",
	"/etc/hosts",
	"/etc/fstab",
	"/etc/crontab",
	"/root/",
	"/boot/",
	"/var/log/",
	"/usr/bin/",
	"/usr/sbin/",
	"/sbin/",
	"/bin/",
}

// validateUnixPath validates Unix-specific path security
func validateUnixPath(absPath string) error {
	// GEN-001 P1: match case-sensitively on case-sensitive filesystems. The
	// previous unconditional case-insensitive prefix match rejected
	// legitimate paths on Linux (/Var/log/app/events.json and /ROOT2/… are
	// ordinary directories there, distinct from /var/log and /root). Windows
	// and macOS default filesystems are case-insensitive, so the folded match
	// is kept for them.
	caseFold := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	for _, dir := range criticalUnixDirs {
		blocked := caseFold && hasPrefixIgnoreCase(absPath, dir) ||
			!caseFold && strings.HasPrefix(absPath, dir)
		if blocked {
			return newSecurityError("validate_unix_path", "access to system directory not allowed")
		}
	}

	// Note: Path traversal (..) is already handled by filepath.Clean() in
	// normalizeAndAbsPath(), so no redundant .. check is needed here.

	return nil
}

// validateWindowsPath validates Windows-specific path security
func validateWindowsPath(absPath string) error {
	// Check for UNC paths
	if strings.HasPrefix(absPath, "\\\\") || strings.HasPrefix(absPath, "//") {
		return newSecurityError("validate_windows_path", "UNC paths not allowed")
	}

	// SECURITY FIX: Comprehensive Alternate Data Streams (ADS) detection
	// ADS format examples: file.txt:stream, C:\path\file.txt:stream
	// Valid Windows paths can have at most 1 colon for drive letter
	// Exception: Drive-relative paths like "C:path\file.txt" are valid
	colonCount := strings.Count(absPath, ":")
	if colonCount > 1 {
		return newSecurityError("validate_windows_path", "alternate data streams not allowed")
	}
	if colonCount == 1 {
		// Check if this is a valid drive letter pattern
		colonIdx := strings.Index(absPath, ":")
		// Drive letter must be at position 1
		if colonIdx == 1 && len(absPath) >= 2 {
			driveLetter := absPath[0]
			if !((driveLetter >= 'A' && driveLetter <= 'Z') || (driveLetter >= 'a' && driveLetter <= 'z')) {
				return newSecurityError("validate_windows_path", "alternate data streams not allowed")
			}
			// Valid drive letter - both "C:\path" and "C:path" (drive-relative) are allowed.
			// This is NOT an ADS.
		} else if colonIdx == 0 {
			// Colon at position 0 is invalid (e.g., ":stream")
			return newSecurityError("validate_windows_path", "alternate data streams not allowed")
		} else if colonIdx > 1 {
			// Colon not at position 1 (e.g., "file.txt:stream") - this is ADS
			return newSecurityError("validate_windows_path", "alternate data streams not allowed")
		}
	}

	// Extract filename for device name checking
	filename := strings.ToUpper(filepath.Base(absPath))
	if idx := strings.LastIndex(filename, "."); idx > 0 {
		filename = filename[:idx]
	}

	// Check reserved device names (complete list including extended)
	for _, name := range windowsReservedDeviceNames {
		if filename == name {
			return newSecurityError("validate_windows_path", "Windows reserved device name")
		}
	}

	// Check COM0-9 and LPT0-9 (expanded range with proper validation)
	if len(filename) >= 4 && len(filename) <= 5 {
		prefix := filename[:3]
		suffix := filename[3:]
		if prefix == "COM" || prefix == "LPT" {
			// Check if suffix is a valid number (0-9 for single digit, 10-99 for double)
			validDevice := false
			if len(suffix) == 1 && suffix[0] >= '0' && suffix[0] <= '9' {
				validDevice = true
			} else if len(suffix) == 2 {
				// Allow COM10-COM99, LPT10-LPT99
				if (suffix[0] >= '1' && suffix[0] <= '9') && (suffix[1] >= '0' && suffix[1] <= '9') {
					validDevice = true
				}
			}
			if validDevice {
				return newSecurityError("validate_windows_path", "Windows reserved device name")
			}
		}
	}

	// Check for invalid characters in Windows paths (excluding drive letter portion)
	pathToCheck := absPath
	if len(absPath) > 2 && absPath[1] == ':' {
		pathToCheck = absPath[2:]
	}

	for _, char := range windowsInvalidPathChars {
		if strings.Contains(pathToCheck, char) {
			return newSecurityError("validate_windows_path", "invalid character in path")
		}
	}

	return nil
}

// windowsReservedDeviceNames and windowsInvalidPathChars back
// validateWindowsPath' device-name and invalid-character checks.
// Package-level and immutable after init (P-001): the per-call literal slices
// allocated on every validation for no benefit.
var (
	windowsReservedDeviceNames = []string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$"}
	windowsInvalidPathChars    = []string{"<", ">", ":", "\"", "|", "?", "*"}
)

// ============================================================================
// LINE-DELIMITED JSON PROCESSOR
// For processing NDJSON (newline-delimited JSON) files
// ============================================================================

// NDJSONProcessor processes newline-delimited JSON files
//
// Deprecated: NDJSONProcessor duplicates the StreamJSONL family with a
// map[string]any callback instead of *IterableValue (D-005 U8). Use a
// Processor and StreamJSONL / StreamJSONLFile, which enforce the same limits
// (the engines were unified in D-002) and offer typed access:
//
//	p, err := json.New(cfg)
//	if err != nil { return err }
//	defer p.Close()
//	err = p.StreamJSONLFile("data.ndjson", func(lineNum int, item *json.IterableValue) error {
//	    name := item.GetString("name") // typed access; item.GetData() yields the map
//	    _ = name
//	    return nil
//	})
//
// NDJSONProcessor will not be removed within v1 (per D-005 the module stays
// on v1.x); it is a permanent deprecated alias of the functionality above.
type NDJSONProcessor struct {
	bufferSize int
	config     Config
}

// NewNDJSONProcessor creates a new NDJSON processor.
// The optional cfg parameter allows customization using the unified Config pattern.
// When config is provided, cfg.JSONLBufferSize is used as the buffer size.
//
// Deprecated: use json.New(cfg) plus the StreamJSONL
// family (StreamJSONL, StreamJSONLFile, and their per-call Config variants).
func NewNDJSONProcessor(cfg ...Config) *NDJSONProcessor {
	var config Config
	if len(cfg) > 0 {
		config = cfg[0]
	} else {
		config = DefaultConfig()
	}

	// Validate and clamp like every other constructor (Processor.New does the
	// same): without this a zero-value JSONLMaxLineSize bypassed the clamp and
	// hit the legacy MaxJSONSize fallback chain, letting NDJSON accept lines
	// up to 100MB that the StreamJSONL family rejects at 1MB (D-002).
	//
	// The error is deliberately discarded: this deprecated constructor cannot
	// return an error, and only the clamping side effect is wanted. The
	// StreamJSONL family — its replacement — validates properly.
	_ = config.Validate() // side effect: clamps JSONL limits into range

	bufferSize := config.JSONLBufferSize
	if bufferSize <= 0 {
		bufferSize = 64 * 1024 // Default buffer size
	}
	return &NDJSONProcessor{bufferSize: bufferSize, config: config}
}

// ProcessFile processes an NDJSON file line by line
//
// Deprecated: use Processor.StreamJSONLFile, which
// validates paths the same way and hands the callback a *json.IterableValue
// (item.GetData() returns the decoded map when a map[string]any is needed).
//
// Errors:
//   - ErrSecurityViolation: filename is rejected by path-traversal validation
//   - any error from os.Open (e.g. file not found), or any error from ProcessReader
//     (per-line parse/depth errors or fn errors; see ProcessReader)
func (np *NDJSONProcessor) ProcessFile(filename string, fn func(lineNum int, obj map[string]any) error) error {
	if np == nil {
		return &JsonsError{Op: "ndjson_process", Message: "nil NDJSONProcessor", Err: errInternalError}
	}
	// SECURITY: Validate file path to prevent path traversal attacks
	if err := validateFilePathStandalone(filename); err != nil {
		return err
	}

	// AD-002 R6 (M1): mirror readValidatedFileOp's tightened shape — the
	// previous openValidatedFile(filename) form resolved symlinks a SECOND
	// time after validation, so a leaf swapped between the two resolutions
	// redirected the open past every check. Validate and open the same
	// resolved string instead.
	resolved := resolvePhysicalPath(filename)
	if resolved != filename {
		if err := validateFilePathStandalone(resolved); err != nil {
			return err
		}
	}
	file, err := os.Open(resolved)
	if err != nil {
		return &JsonsError{Op: "ndjson_process", Message: fmt.Sprintf("failed to open file: %v", err), Err: err}
	}
	defer func() { _ = file.Close() }() // best-effort cleanup; error ignored in defer

	return np.ProcessReader(file, fn)
}

// ProcessReader processes NDJSON from a reader.
// Enforces per-line size limits and nesting depth checks to prevent DoS attacks.
//
// Deprecated: use Processor.StreamJSONL (same limits,
// same JSONL config knobs, *IterableValue callback).
//
// The JSONL config knobs apply as they do for the StreamJSONL family:
// JSONLMaxLineSize caps a single line (zero clamps to the 1MB default via
// jsonlScanLimits), JSONLMaxMemory (or MaxMemory) caps total processed bytes,
// and JSONLSkipComments/JSONLSkipEmpty skip comment and blank lines.
// Historically this method ignored all four knobs and used different
// fallbacks (MaxJSONSize → 100MB for line size), so the two JSONL entry
// points silently enforced different rules.
//
// Errors:
//   - a per-line error, wrapped with the line number, when a line exceeds the
//     nesting-depth limit or fails to parse (skipped when JSONLContinueOnErr is set)
//   - ErrSizeLimit (wrapped) when the JSONL memory limit is exceeded
//   - any error returned by fn, or while reading reader
//     (including bufio.ErrTooLong when a line exceeds the line-size limit)
func (np *NDJSONProcessor) ProcessReader(reader io.Reader, fn func(lineNum int, obj map[string]any) error) (err error) {
	// SAFETY (SEC-003): a panicking user callback must not crash the program.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ndjson callback panicked: %v", r)
		}
	}()
	// Per-line cap and buffer capacity via the shared JSONL limits helper —
	// same fallback (1MB default) and same +1 token cap as the StreamJSONL
	// family and StreamLinesInto, so one file meets one limit everywhere
	// (D-002: this engine previously fell back to MaxJSONSize → 100MB).
	scanBufCap, maxToken := jsonlScanLimits(&np.config)

	// Total-bytes cap and depth cap via the shared JSONL helpers (AD-002 M9).
	// The memory limit is always active here: NewNDJSONProcessor validates its
	// config, which clamps zero to the 10MB minimum — the zero branch is
	// defensive only.
	memLimit := jsonlMemLimit(&np.config)

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, scanBufCap), maxToken)

	maxDepth := jsonlMaxDepth(&np.config)

	lineNum := 0
	var totalBytes int64
	for scanner.Scan() {
		lineNum++
		line := scanner.Bytes()

		// Shared pre-decode pipeline with the other JSONL engines: skip filter
		// → memory charge → depth gate (AD-002 M9; JSONLContinueOnErr downgrades
		// depth failures to skips).
		status, perr := prepareJSONLLine(line, lineNum, &totalBytes, memLimit, maxDepth, "ndjson_process", &np.config)
		if perr != nil {
			return perr
		}
		if status == jsonlLineSkip {
			continue
		}

		obj, err := decodeJSONLObject(line, np.config.PreserveNumbers)
		if err != nil {
			if np.config.JSONLContinueOnErr {
				continue
			}
			return fmt.Errorf("line %d: parse error: %w", lineNum, err)
		}

		if err := fn(lineNum, obj); err != nil {
			return err
		}
	}

	// AD-002 P3: family-consistent scanner error classification (see
	// wrapJSONLScannerError in processor_streamjsonl.go).
	return wrapJSONLScannerError("ndjson_process", scanner.Err())
}

// checkNestingDepth validates that a JSON line's nesting depth does not exceed maxDepth.
// This prevents stack overflow from deeply nested JSON structures.
// AD-002 (M11): the string/escape/depth state machine is shared with
// validateStructureLimits (internal.JSONScanState) — this used to carry a
// private copy that could silently diverge from the document-level scanner.
func checkNestingDepth(data []byte, maxDepth int) error {
	var sc internal.JSONScanState
	for _, b := range data {
		if sc.Step(b) == internal.JSONScanContainerOpen && sc.Depth() > maxDepth {
			return fmt.Errorf("nesting depth %d exceeds maximum allowed depth %d", sc.Depth(), maxDepth)
		}
	}
	return nil
}

// ============================================================================
// FILE-BASED FOREACH METHODS
// Direct file iteration for convenience
// ============================================================================

// ForeachFile iterates over JSON arrays or objects directly from a file.
// The callback returns an error to signal iteration control:
//   - nil: continue iteration
//   - item.Break(): stop iteration without error
//   - other error: stop iteration and return the error
//
// Example:
//
//	err := processor.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
//	    fmt.Println(item.GetString("name"))
//	    return nil // continue
//	})
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - errors from LoadFromFile (ErrSecurityViolation, file read, ErrSizeLimit, ErrInvalidJSON)
//   - any error returned by fn (item.Break() stops iteration without an error)
//
// Accepts an optional Config for per-call parsing and security-validation options,
// forwarded to LoadFromFile and the underlying iteration. This aligns ForeachFile
// with the in-memory Foreach family.
func (p *Processor) ForeachFile(filePath string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	if err := p.checkClosed(); err != nil {
		return err
	}

	jsonStr, err := p.LoadFromFile(filePath, cfg...)
	if err != nil {
		return err
	}

	return p.ForeachWithError(jsonStr, ".", fn, cfg...)
}

// ForeachFileWithPath iterates over JSON arrays or objects at a specific path from a file.
//
// Example:
//
//	err := processor.ForeachFileWithPath("data.json", ".users", func(key any, item *json.IterableValue) error {
//	    fmt.Println(item.GetString("name"))
//	    return nil
//	})
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - errors from LoadFromFile (ErrSecurityViolation, file read, ErrSizeLimit, ErrInvalidJSON)
//   - errors from resolving path (ErrPathNotFound, ErrTypeMismatch)
//   - any error returned by fn (item.Break() stops iteration without an error)
//
// Accepts an optional Config for per-call parsing and security-validation options,
// forwarded to LoadFromFile and the underlying iteration.
func (p *Processor) ForeachFileWithPath(filePath, path string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	if err := p.checkClosed(); err != nil {
		return err
	}

	jsonStr, err := p.LoadFromFile(filePath, cfg...)
	if err != nil {
		return err
	}

	return p.ForeachWithError(jsonStr, path, fn, cfg...)
}

// ForeachFileChunked iterates over JSON arrays from a file in chunks (batches).
// NOTE (D-002): this loads and parses the WHOLE file first, then delivers
// elements in chunks — memory is O(file size). For genuinely streaming
// batch processing use StreamJSONLChunked on a JSONL reader.
//
// Example:
//
//	err := processor.ForeachFileChunked("data.json", 100, func(chunk []*json.IterableValue) error {
//	    // Process batch of 100 items
//	    for _, item := range chunk {
//	        fmt.Println(item.GetString("name"))
//	    }
//	    return nil
//	})
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - errors from LoadFromFile (ErrSecurityViolation, file read, ErrSizeLimit, ErrInvalidJSON)
//   - ErrTypeMismatch: the root value is not a JSON array
//   - any error returned by fn (item.Break() stops iteration without an error)
//
// Accepts an optional Config for per-call parsing and security-validation options,
// forwarded to LoadFromFile and the underlying Get.
func (p *Processor) ForeachFileChunked(filePath string, chunkSize int, fn func(chunk []*IterableValue) error, cfg ...Config) (err error) {
	// SAFETY (SEC-003): a panicking user callback must not crash the program.
	// A pooled IterableValue held in the current chunk at panic time is simply not
	// returned — sync.Pool tolerates that (best-effort by design).
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("foreach file callback panicked: %v", r)
		}
	}()
	if err := p.checkClosed(); err != nil {
		return err
	}

	if chunkSize <= 0 {
		chunkSize = 100
	}

	jsonStr, err := p.LoadFromFile(filePath, cfg...)
	if err != nil {
		return err
	}

	data, err := p.Get(jsonStr, ".", cfg...)
	if err != nil {
		return err
	}

	arr, ok := data.([]any)
	if !ok {
		return &JsonsError{
			Op:      "foreach_file_chunked",
			Message: "expected JSON array at root for chunked iteration",
			Err:     ErrTypeMismatch,
		}
	}

	chunk := make([]*IterableValue, 0, chunkSize)
	for _, item := range arr {
		iv := getIterableValue(item)
		chunk = append(chunk, iv)

		if len(chunk) >= chunkSize {
			if err := fn(chunk); err != nil {
				releaseIterableValues(chunk)
				if errors.Is(err, errBreak) {
					return nil
				}
				return err
			}
			releaseIterableValues(chunk)
			chunk = chunk[:0] // reset slice
		}
	}

	// Process remaining items
	if len(chunk) > 0 {
		if err := fn(chunk); err != nil {
			releaseIterableValues(chunk)
			if errors.Is(err, errBreak) {
				return nil
			}
			return err
		}
		releaseIterableValues(chunk)
	}

	return nil
}

// ForeachFileNested recursively iterates over all nested JSON structures from a file.
//
// Example:
//
//	err := processor.ForeachFileNested("data.json", func(key any, item *json.IterableValue) error {
//	    fmt.Printf("Key: %v, Type: %T\n", key, item.Value)
//	    return nil
//	})
//
// Errors:
//   - ErrProcessorClosed: processor has been closed
//   - errors from LoadFromFile (ErrSecurityViolation, file read, ErrSizeLimit, ErrInvalidJSON)
//   - any error returned by fn (item.Break() stops iteration without an error)
//
// Accepts an optional Config for per-call parsing and security-validation options,
// forwarded to LoadFromFile and the underlying iteration.
func (p *Processor) ForeachFileNested(filePath string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	if err := p.checkClosed(); err != nil {
		return err
	}

	jsonStr, err := p.LoadFromFile(filePath, cfg...)
	if err != nil {
		return err
	}

	return p.ForeachNestedWithError(jsonStr, fn, cfg...)
}

// ============================================================================
// Package-level file iteration wrappers (dual-layer design)
// ============================================================================

// ForeachFile iterates over JSON arrays or objects directly from a file.
// The callback returns an error to signal iteration control:
//   - nil: continue iteration
//   - item.Break(): stop iteration without error
//   - other error: stop iteration and return the error
//
// Example:
//
//	err := json.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
//	    fmt.Println(item.GetString("name"))
//	    return nil // continue
//	})
//
// Errors: see Processor.ForeachFile.
//
// Accepts an optional Config, forwarded to Processor.ForeachFile.
func ForeachFile(filePath string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.ForeachFile(filePath, fn, cfg...)
	})
}

// ForeachFileWithPath iterates over JSON arrays or objects at a specific path from a file.
//
// Example:
//
//	err := json.ForeachFileWithPath("data.json", ".users", func(key any, item *json.IterableValue) error {
//	    fmt.Println(item.GetString("name"))
//	    return nil
//	})
//
// Errors: see Processor.ForeachFileWithPath.
//
// Accepts an optional Config, forwarded to Processor.ForeachFileWithPath.
func ForeachFileWithPath(filePath, path string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.ForeachFileWithPath(filePath, path, fn, cfg...)
	})
}

// ForeachFileChunked iterates over JSON arrays from a file in chunks (batches).
// NOTE (D-002): this loads and parses the WHOLE file first, then delivers
// elements in chunks — memory is O(file size). For genuinely streaming
// batch processing use StreamJSONLChunked on a JSONL reader.
//
// Example:
//
//	err := json.ForeachFileChunked("data.json", 100, func(chunk []*json.IterableValue) error {
//	    // Process batch of 100 items
//	    for _, item := range chunk {
//	        fmt.Println(item.GetString("name"))
//	    }
//	    return nil
//	})
//
// Errors: see Processor.ForeachFileChunked.
//
// Accepts an optional Config, forwarded to Processor.ForeachFileChunked.
func ForeachFileChunked(filePath string, chunkSize int, fn func(chunk []*IterableValue) error, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.ForeachFileChunked(filePath, chunkSize, fn, cfg...)
	})
}

// ForeachFileNested recursively iterates over all nested JSON structures from a file.
//
// Example:
//
//	err := json.ForeachFileNested("data.json", func(key any, item *json.IterableValue) error {
//	    fmt.Printf("Key: %v, Type: %T\n", key, item.Value)
//	    return nil
//	})
//
// Errors: see Processor.ForeachFileNested.
//
// Accepts an optional Config, forwarded to Processor.ForeachFileNested.
func ForeachFileNested(filePath string, fn func(key any, item *IterableValue) error, cfg ...Config) error {
	return withProcessorError(func(p *Processor) error {
		return p.ForeachFileNested(filePath, fn, cfg...)
	})
}
