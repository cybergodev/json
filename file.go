package json

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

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

// effectiveReadMaxSize returns the byte cap to apply when reading input for an operation.
// When the caller supplies a per-call Config with a positive MaxJSONSize it takes effect —
// which can LOOSEN a tight processor (the read layer trusts the per-call limit). The validation
// layer (validateInputForOptions) applies the raw per-call value after Config.Validate clamps it,
// so the two agree only when the cfg's value is positive; a per-call cfg with MaxJSONSize <= 0
// leaves the read at the processor default while validation uses the clamped value.
// A non-positive processor limit falls back to DefaultMaxJSONSize here.
func (p *Processor) effectiveReadMaxSize(cfg ...Config) int64 {
	maxSize := p.config.MaxJSONSize
	if maxSize <= 0 {
		maxSize = int64(DefaultMaxJSONSize)
	}
	if len(cfg) > 0 && cfg[0].MaxJSONSize > 0 {
		maxSize = cfg[0].MaxJSONSize
		// Config.Validate caps MaxJSONSize at DefaultMaxJSONSize (100MB), so the read layer
		// applies the same ceiling: a per-call cfg never makes the read buffer more
		// than the subsequent validation would accept.
		if maxSize > int64(DefaultMaxJSONSize) {
			maxSize = int64(DefaultMaxJSONSize)
		}
	}
	return maxSize
}

// readValidatedFile validates the file path and reads the file content. Shared helper
// to eliminate duplicate validation+reading code. Uses io.LimitReader to enforce size limits
// during read, preventing TOCTOU races. Honors a per-call cfg.MaxJSONSize so tightened limits
// take effect during the read itself, not only at the subsequent Parse/Unmarshal step.
func (p *Processor) readValidatedFile(filePath string, cfg ...Config) ([]byte, error) {
	return p.readValidatedFileOp("load_from_file", filePath, cfg...)
}

// readValidatedFileOp is readValidatedFile with a caller-specific error Op so each public API
// reports its own operation name (load_from_file, unmarshal_from_file, ...)
// while sharing one implementation.
func (p *Processor) readValidatedFileOp(op, filePath string, cfg ...Config) ([]byte, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}
	if err := p.validateFilePath(filePath, cfg...); err != nil {
		return nil, err
	}

	// Validate → resolve symlinks → revalidate → open the resolved string (shared
	// implementation — see openValidatedFile).
	f, err := openValidatedFile(filePath,
		func(s string) error { return p.validateFilePath(s, cfg...) },
		func(e error) error {
			return &JsonsError{
				Op:      op,
				Message: fmt.Sprintf("failed to open file: %v", e),
				Err:     e,
			}
		})
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // best-effort cleanup

	// REGULAR-FILE GATE: a non-regular file inside the allowlist (a FIFO, a character device
	// such as /dev/urandom on POSIX, or a directory) is not a JSON document source. Without
	// this check a FIFO blocks os.Open/io.ReadAll until a writer appears — a hang-DoS — and a
	// character device reads unbounded device output up to the size cap. Fail closed with the
	// same error shape as the size gate's callers expect.
	if fi, serr := f.Stat(); serr == nil && fi.Mode()&os.ModeType != 0 {
		return nil, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("not a regular file: %s", RedactedPath(filePath)),
			Err:     errOperationFailed,
		}
	}

	maxSize := p.effectiveReadMaxSize(cfg...)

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

// openValidatedFile is the single implementation of the security-critical file-open sequence
// shared by every file-opening site: validate the path → resolve symlinks → re-validate the
// resolved textual form when it changed → open THAT resolved string. Centralizing the sequence
// means a future hardening fix cannot miss one of the copies (five sites funnel through here).
//
// validate is applied to the caller-supplied path and again to the resolved form. wrapOpen
// shapes raw os.Open errors into the caller's error contract (bare fmt.Errorf for the JSONL
// engines, *JsonsError with the caller's Op for the document family); validation errors pass
// through untouched. The caller owns the returned file (defer Close).
func openValidatedFile(path string, validate func(string) error, wrapOpen func(error) error) (*os.File, error) {
	if err := validate(path); err != nil {
		return nil, err
	}
	// Mirror atomicWriteFileValidated — re-apply the security checks on the resolved location
	// before opening it, and then open THAT resolved string directly. Validating and opening
	// the same string narrows the read window to the write path's exact shape: replacing
	// the resolved file itself between the re-check and open remains inherent to path-based APIs.
	// Same semantics as the write side: a textual form change under resolution (Windows 8.3 short
	// names, unclean separators) also re-validates idempotently.
	resolved := resolvePhysicalPath(path)
	if resolved != path {
		if err := validate(resolved); err != nil {
			return nil, err
		}
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, wrapOpen(err)
	}
	return f, nil
}

// pathWithinDir reports whether path is dir itself or located inside it. Both must be cleaned,
// absolute paths (Config.Validate enforces this for AllowedFileDirs). Windows comparison
// is case-insensitive, matching its case-insensitive filesystem; a '/' separator is accepted
// alongside the platform separator for defensiveness.
func pathWithinDir(path, dir string) bool {
	// An empty dir is the only entry that wildcard-matches resolved absolute paths ("" is a
	// prefix of everything): Validate keeps an all-junk allowlist raw (fail-closed), so the
	// consumer must reject that entry instead of granting everything. A relative NON-empty dir
	// can never prefix-match an absolute path, so it already fails closed via the comparison.
	if dir == "" {
		return false
	}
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
	if rest == "" {
		return true
	}
	// A cleaned absolute dir only ends in a separator when it IS a filesystem root ("/", "C:\"):
	// the anchor consumes the separator, so every continuation is inside it — without this branch
	// a root allowlist entry would match only the root itself.
	if strings.HasSuffix(dir, string(os.PathSeparator)) || strings.HasSuffix(dir, "/") {
		return true
	}
	return rest[0] == os.PathSeparator || rest[0] == '/'
}

// normalizeAllowedDirs applies the per-entry normalization the allowlist check needs: empty
// entries dropped, every entry resolved to absolute (Clean+Abs) so it can match the physical
// path. Sole caller: validateFileDirAllowlist's per-call branch (per-call entries bypass
// Config.Validate). The NDJSON gate iterates its processor-level list RAW — Validate already
// normalized those entries, and all-junk lists stay fail-closed via pathWithinDir (AD-002 R2:
// this note previously described an NDJSON use and a Validate bypass that no longer exist).
func normalizeAllowedDirs(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		abs, err := filepath.Abs(filepath.Clean(dir))
		if err != nil {
			continue
		}
		out = append(out, abs)
	}
	return out
}

// validateFileDirAllowlist enforces Config.AllowedFileDirs: when configured, every file path must
// resolve inside one of the allowed directories. The check runs on the PHYSICAL path (symlinks
// resolved) so a link cannot bridge out of an allowed tree. A per-call cfg with a non-empty
// AllowedFileDirs overrides the processor's list, mirroring effectiveReadMaxSize.
func (p *Processor) validateFileDirAllowlist(absPath string, cfg ...Config) error {
	dirs := p.config.AllowedFileDirs
	if len(cfg) > 0 && len(cfg[0].AllowedFileDirs) > 0 {
		// Per-call entries bypass Config.Validate, so a relative or uncleaned entry never matches
		// the absolute, symlink-resolved physical path — every operation fails closed with no
		// hint why (processor-level entries are normalized to absolute by Validate). Apply
		// the same Abs(Clean()) normalization here.
		perCall := normalizeAllowedDirs(cfg[0].AllowedFileDirs)
		// SECURITY: a per-call slice whose entries ALL normalize away must not disable the
		// allowlist for the call — the processor's list stays in force (fail-closed fallback).
		// "Empty and unresolvable entries are dropped" holds per entry; the aggregate must not
		// turn a configured restriction into an unrestricted call.
		if len(perCall) > 0 {
			dirs = perCall
		}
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
func (p *Processor) LoadFromReader(reader io.Reader, cfg ...Config) (result string, err error) {
	// SAFETY: the caller's io.Reader runs inside io.ReadAll below; a panic escaping it must
	// surface as an error, not crash the caller (same net as NDJSONProcessor.ProcessReader —
	// the package-level wrapper alone covered this before).
	defer func() {
		if r := recover(); r != nil {
			result = ""
			err = recoverInternalPanic("LoadFromReader", r)
		}
	}()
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
// NOTE: like Unmarshal's no-config branch, this pure-I/O path is not registered
// via beginGovernedOp — it reads only immutable processor config, so Close-drain
// and the MaxConcurrency slot do not apply (accepted divergence; the governed entry points
// are the Parse/Get calls layered on top by callers like loadFromReaderAsData).
func (p *Processor) readValidatedReader(reader io.Reader, cfg ...Config) ([]byte, error) {
	if err := p.checkClosed(); err != nil {
		return nil, err
	}
	// Degenerate calls surface as errors, not panics inside io.ReadAll — matching
	// UnmarshalFromFile's explicit nil-target guard.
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
// parsing rules as the encoding step.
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

// renameSharingRetryBounds bounds the Windows rename retry for a target held open by another
// handle: Go's Windows os.Open does not grant FILE_SHARE_DELETE, so MoveFileEx(REPLACE_EXISTING)
// fails with ERROR_ACCESS_DENIED / ERROR_SHARING_VIOLATION while any reader (another goroutine,
// an editor, a tailer, antivirus) holds the file open — a failure POSIX does not have. A short
// bounded retry covers the common transient case (an in-library LoadFromFile closes its handle
// in milliseconds); a permanently-open target still errors after ~0.5s instead of hanging.
const (
	renameSharingRetries = 10
	renameSharingBackoff = 50 * time.Millisecond
)

// atomicWriteFile writes data to path atomically: it writes to a sibling temp file in the same
// directory, then renames it over the target. Rename is atomic on POSIX (rename(2))
// and on Windows (MoveFileEx with REPLACE_EXISTING), so a PROCESS crash or I/O error mid-write
// cannot leave the existing file truncated/half-written. Scope note: rename atomicity protects
// the NAME swap, not data durability — syncFile=false (the default, matching os.WriteFile)
// leaves the temp file unfsynced before the rename, so a POWER-LOSS can still surface the target
// with unflushed/zero blocks, filesystem-dependent; syncFile=true fsyncs the temp before the
// rename and the parent directory after it (best-effort on platforms where a directory handle
// cannot be synced). Existing file permissions are preserved (matching os.WriteFile, which does
// not change perms on truncate); the NEW-file mode is applied through the process umask on POSIX
// (os.WriteFile parity — a hardened umask 077 yields 0600, not the literal 0644). A Windows
// target carrying the readonly attribute rejects the rename (os.WriteFile parity): such
// files are an explicit immutability marker and must be unlocked by the caller.
func atomicWriteFile(path string, data []byte, mode os.FileMode, syncFile bool) error {
	// SYMLINK PRESERVATION: os.Rename replaces the directory ENTRY, so writing to a symlinked
	// path would destroy the link and leave the real target stale — the opposite of os.WriteFile,
	// which followed the link and updated the target. Resolve the link first so the atomic rename
	// lands on the target file, matching the write-through semantics callers had
	// before atomization. (A dangling link is unreachable here: validateFilePathCommon rejects
	// any path whose symlink cannot be resolved at T0, fail-closed.)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	existed := false
	dir := filepath.Dir(path)
	if fi, err := os.Stat(path); err == nil {
		// Preserve existing permissions; os.WriteFile keeps them on truncate.
		mode = fi.Mode()
		existed = true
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
	if syncFile {
		// Durability (Config.SaveFileSync): flush file data+metadata to disk before the
		// rename commits the name swap, so a crash after the rename cannot surface a
		// zero-length or unflushed target.
		if err := f.Sync(); err != nil {
			_ = f.Close() // best-effort; the primary Sync error is being returned
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	// umask applies to the NEW-file mode only: os.WriteFile ignores perm for an existing
	// target, so masking preserved permissions here would silently tighten them (umask 022
	// turning an existing 0666 into 0644).
	chmodMode := mode
	if !existed {
		chmodMode = applyUmaskToMode(mode)
	}
	if err := os.Chmod(tmp, chmodMode); err != nil {
		return err
	}
	if err := renameWithSharingRetry(tmp, path); err != nil {
		return err
	}
	if syncFile {
		// POSIX durability: the rename is a directory-entry change — sync the parent
		// directory so the new entry survives a crash. Best-effort: platforms/filesystems
		// that refuse a directory sync (Windows FlushFileBuffers on a read-only dir handle)
		// have already committed the file data by the f.Sync above.
		if d, derr := os.Open(dir); derr == nil {
			_ = d.Sync() // best-effort durability
			_ = d.Close()
		}
	}
	return nil
}

// renameWithSharingRetry renames tmp over target, retrying briefly when the failure is a
// Windows sharing violation (target held open by another handle — see
// renameSharingRetryBounds). Non-Windows platforms return the first error untouched.
func renameWithSharingRetry(tmp, target string) error {
	var err error
	for attempt := 0; attempt <= renameSharingRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(renameSharingBackoff)
		}
		err = os.Rename(tmp, target)
		if err == nil || !isWindowsSharingViolation(err) {
			return err
		}
	}
	return err
}

// isWindowsSharingViolation reports whether err is an os rename/access failure caused by
// another handle holding the target open: ERROR_ACCESS_DENIED (5) or
// ERROR_SHARING_VIOLATION (32) — the two errnos MoveFileEx(REPLACE_EXISTING) yields when the
// destination is open without FILE_SHARE_DELETE. Checked only on Windows.
// TRADEOFF (documented, AD-002 R2): errno 5 also comes from permanent causes (ACL denial, the
// readonly attribute), so those pay the ~0.5s retry budget before failing with the same error.
// Keeping 5 is deliberate: MoveFileEx yields it for some share modes where a retry DOES succeed
// once the conflicting handle closes — the retry's documented purpose.
func isWindowsSharingViolation(err error) bool {
	if runtime.GOOS != goosWindows {
		return false
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == syscall.Errno(5) || errno == syscall.Errno(32)
}

// atomicWriteFileValidated re-applies the write-path security checks on the symlink-resolved
// location immediately before writing. writeFileJSON validates the path at T0,
// but atomicWriteFile resolves the leaf again at T1 so the rename lands on a swapped-in symlink's
// TARGET — a location that may fail validateUnixPath/validateFileDirAllowlist and is not
// re-checked by atomicWriteFile alone. The read path mirrors this re-check (readValidatedFileOp);
// both paths give the same "validation inspected the location used" guarantee. When the path has
// no resolvable symlink (common case: new file, no links), the resolution equals the lexical path
// and no re-validation runs. A path whose TEXTUAL form changes under resolution (Windows 8.3
// short names, unclean separators) also re-validates — the verdict is identical, only
// one extra pass.
func (p *Processor) atomicWriteFileValidated(filePath string, data []byte, mode os.FileMode, cfg ...Config) error {
	resolved := resolvePhysicalPath(filePath)
	if resolved != filePath {
		if err := p.validateFilePathForWrite(resolved, cfg...); err != nil {
			return err
		}
	}
	syncFile := p.config.SaveFileSync
	return atomicWriteFile(resolved, data, mode, syncFile)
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

// writeFileJSON is the single encode-and-atomic-write pipeline shared by SaveToFile
// and MarshalToFile. op is the caller's operation name so each public API keeps its own error Op.
// Encoding goes through Encode exclusively, so one pipeline serves both.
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

	// Encode data to JSON. Forward the caller's cfg verbatim instead of fabricating
	// a DefaultConfig value — with no cfg, Encode resolves the processor's baked configuration,
	// which also keeps effectiveEncodeMaxSize on the baked MaxJSONSize. (EncodeWithConfig
	// is the deprecated alias of Encode.)
	jsonStr, err := p.Encode(processedData, cfg...)
	if err != nil {
		return err
	}

	// Permission bits for a newly created file: existing files keep
	// their permissions (see atomicWriteFile); zero falls back to 0644,
	// matching os.WriteFile. A per-call cfg overrides the processor setting.
	mode := os.FileMode(0644)
	if p.config.SaveFileMode != 0 {
		mode = p.config.SaveFileMode
	}
	if len(cfg) > 0 && cfg[0].SaveFileMode != 0 {
		mode = cfg[0].SaveFileMode
	}

	// Write to file atomically (temp + rename) so a crash mid-write cannot truncate the existing
	// file. The validated wrapper re-checks the symlink-resolved location first.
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
func (p *Processor) SaveToWriter(writer io.Writer, data any, cfg ...Config) (err error) {
	// SAFETY: the caller's io.Writer runs inside io.WriteString below; a panic escaping it must
	// surface as an error, not crash the caller (see LoadFromReader's net).
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic("SaveToWriter", r)
		}
	}()
	if err := p.checkClosed(); err != nil {
		return err
	}
	// A nil writer would panic inside io.WriteString/Write — reject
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

	// Encode data to JSON. Forward cfg verbatim — no-cfg resolves the baked configuration
	// inside Encode (see writeFileJSON; EncodeWithConfig is its deprecated alias).
	jsonStr, err := p.Encode(processedData, cfg...)
	if err != nil {
		return err
	}

	// Write to writer — io.WriteString skips the []byte(jsonStr) copy for writers that implement
	// io.StringWriter (bytes.Buffer, os.File, ...) while writing byte-identical output.
	if _, err := io.WriteString(writer, jsonStr); err != nil {
		return &JsonsError{
			Op:      "save_to_writer",
			Message: "failed to write to writer",
			Err:     err,
		}
	}

	return nil
}

// MarshalToFile converts data to JSON and saves it to the specified file.
// Parent directories are created if they don't exist.
// The supplied cfg is honored in full (indent, prefix, HTML escaping, and other encoding options).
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

// UnmarshalFromFile reads JSON data from the specified file,
// and unmarshals it into the provided value.
// The file path is validated for security before reading.
//
// Parameters:
//   - path: JSON file to read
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

// ============================================================================
// LINE-DELIMITED JSON PROCESSOR
// For processing NDJSON (newline-delimited JSON) files
// ============================================================================

// NDJSONProcessor processes newline-delimited JSON files
//
// Deprecated: NDJSONProcessor duplicates the StreamJSONL family with a map[string]any callback,
// not *IterableValue. Use a Processor and StreamJSONL / StreamJSONLFile,
// which enforce the same limits and offer typed access:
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
// NDJSONProcessor will not be removed within v1;
// it is a permanent deprecated alias of the functionality above.
type NDJSONProcessor struct {
	bufferSize int
	config     Config
}

// NewNDJSONProcessor creates a new NDJSON processor.
// The optional cfg parameter allows customization using the unified Config pattern.
// When config is provided, cfg.JSONLBufferSize is used as the buffer size.
//
// Deprecated: use json.New(cfg) plus the StreamJSONL family
// (StreamJSONL, StreamJSONLFile, and their per-call Config variants).
func NewNDJSONProcessor(cfg ...Config) *NDJSONProcessor {
	var config Config
	if len(cfg) > 0 {
		config = cfg[0]
	} else {
		config = DefaultConfig()
	}

	// Validate and clamp like every other constructor (json.New does the same):
	// without this, a zero-value JSONLMaxLineSize would bypass the clamp and hit the MaxJSONSize
	// fallback chain, letting NDJSON accept lines up to 100MB that the StreamJSONL family
	// rejects at 1MB.
	//
	// The error is deliberately discarded: this deprecated constructor cannot return an error,
	// and only the clamping side effect is wanted. The StreamJSONL family — its replacement —
	// validates properly.
	_ = config.Validate() // side effect: clamps JSONL limits into range

	bufferSize := config.JSONLBufferSize
	if bufferSize <= 0 {
		bufferSize = 64 * 1024 // Default buffer size
	}
	return &NDJSONProcessor{bufferSize: bufferSize, config: config}
}

// validateNDJSONPath applies the standalone path checks plus the processor's AllowedFileDirs
// allowlist on the resolved physical path. Used both as the T0 check and as openValidatedFile's
// re-validation callback, so the allowlist is enforced after symlink resolution as well. The
// raw list is iterated (no per-entry re-normalization): Validate already normalized entries to
// absolute and keeps junk that matches nothing fail-closed via pathWithinDir.
func (np *NDJSONProcessor) validateNDJSONPath(path string) error {
	if err := validateFilePathStandalone(path); err != nil {
		return err
	}
	if len(np.config.AllowedFileDirs) == 0 {
		return nil
	}
	physical := resolvePhysicalPath(path)
	for _, dir := range np.config.AllowedFileDirs {
		if pathWithinDir(physical, dir) {
			return nil
		}
	}
	return newSecurityError("ndjson_process",
		"path resolves outside the configured AllowedFileDirs")
}

// ProcessFile processes an NDJSON file line by line
//
// Deprecated: use Processor.StreamJSONLFile,
// which validates paths the same way and hands the callback a *json.IterableValue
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
	// SECURITY: honor the processor's AllowedFileDirs like every other file entry point —
	// without this check a config that restricts file access to an allowlist tree was silently
	// inert on the deprecated ProcessFile path. The check runs on the resolved physical path
	// (symlinks cannot bridge out of the allowlist), mirroring validateFileDirAllowlist.
	if err := np.validateNDJSONPath(filename); err != nil {
		return err
	}
	// Validate → resolve symlinks → revalidate → open the resolved string (shared
	// implementation — see openValidatedFile). The re-validation callback carries the allowlist
	// too: validateFilePathStandalone alone re-checks only the traversal rules, so a leaf
	// symlink swapped in between the T0 check and open could point outside the configured tree
	// (ProcessFile was the one file entry point whose re-validation skipped the allowlist).
	file, err := openValidatedFile(filename,
		np.validateNDJSONPath,
		func(e error) error {
			return &JsonsError{Op: "ndjson_process", Message: fmt.Sprintf("failed to open file: %v", e), Err: e}
		})
	if err != nil {
		return err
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
// JSONLMaxLineSize caps a single line (zero clamps to the 1MB default via jsonlScanLimits),
// JSONLMaxMemory (or MaxMemory) caps total processed bytes, JSONLSkipComments skips comment lines,
// and blank lines are always skipped.
//
// Errors:
//   - a per-line error, wrapped with the line number, when a line exceeds the nesting-depth limit
//     or fails to parse (skipped when JSONLContinueOnErr is set)
//   - ErrSizeLimit (wrapped) when the JSONL memory limit is exceeded
//   - any error returned by fn, or while reading reader (including bufio.ErrTooLong when a line
//     exceeds the line-size limit)
func (np *NDJSONProcessor) ProcessReader(reader io.Reader, fn func(lineNum int, obj map[string]any) error) (err error) {
	// Nil-receiver guard, matching ProcessFile: without it the nil deref below would be
	// caught by the recover net and mis-reported as a callback panic.
	if np == nil {
		return &JsonsError{Op: "ndjson_process", Message: "nil NDJSONProcessor", Err: errInternalError}
	}
	// Nil-reader guard, matching the StreamJSONL family: bufio.Scanner panics
	// on a nil reader at first Scan, and the recover below would mis-report
	// that as a callback panic.
	if reader == nil {
		return &JsonsError{Op: "ndjson_process", Message: "reader cannot be nil", Err: errOperationFailed}
	}
	// SAFETY: a panicking user callback must not crash the program.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ndjson callback panicked: %v", r)
		}
	}()
	// Per-line cap and buffer capacity via the shared JSONL limits helper —
	// same fallback (1MB default) and same +1 token cap as the StreamJSONL
	// family and StreamLinesInto, so one file meets one limit everywhere.
	scanBufCap, maxToken := jsonlScanLimits(&np.config)

	// Total-bytes cap and depth cap via the shared JSONL helpers. The memory limit is always
	// active here: NewNDJSONProcessor validates its config, which clamps zero to the 10MB minimum
	// — the zero branch is defensive only.
	memLimit := jsonlMemLimit(&np.config)

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, scanBufCap), maxToken)

	maxDepth := jsonlMaxDepth(&np.config)
	lineScan := newJSONLLineValidator(&np.config)
	dec := newJSONLDecoder(np.config.PreserveNumbers)

	lineNum := 0
	var totalBytes int64
	for scanner.Scan() {
		lineNum++
		line := scanner.Bytes()

		// Shared pre-decode pipeline with the other JSONL engines: skip filter
		// → memory charge → depth gate (JSONLContinueOnErr downgrades
		// depth failures to skips).
		status, perr := prepareJSONLLine(line, lineNum, &totalBytes, memLimit, maxDepth, "ndjson_process", lineScan, &np.config)
		if perr != nil {
			return perr
		}
		if status == jsonlLineSkip {
			continue
		}

		obj, err := dec.decodeObject(line)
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

	// Family-consistent scanner error classification (see
	// wrapJSONLScannerError in processor_streamjsonl.go).
	return wrapJSONLScannerError("ndjson_process", scanner.Err())
}

// checkNestingDepth validates that a JSON line's nesting depth does not exceed maxDepth.
// This prevents stack overflow from deeply nested JSON structures. The string/escape/depth state
// machine is shared with validateStructureLimits (internal.JSONScanState). PERFORMANCE: string
// bodies are skipped in bulk via IndexByte (plain-body fast path); an escape inside the string
// re-enters the per-byte walk on the backslash, keeping escape-pair
// and escaped-quote semantics exact.
func checkNestingDepth(data []byte, maxDepth int) error {
	var sc internal.JSONScanState
	for i := 0; i < len(data); i++ {
		switch sc.Step(data[i]) {
		case internal.JSONScanContainerOpen:
			if sc.Depth() > maxDepth {
				return fmt.Errorf("nesting depth %d exceeds maximum allowed depth %d", sc.Depth(), maxDepth)
			}
		case internal.JSONScanQuoteOpen:
			if q := bytes.IndexByte(data[i+1:], '"'); q >= 0 {
				if bs := bytes.IndexByte(data[i+1:i+1+q], '\\'); bs >= 0 {
					i += bs // loop's i++ lands on the backslash
				} else {
					i += q // loop's i++ lands on the closing quote
				}
			}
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
// cfg accepts an optional Config for per-call parsing and security-validation options,
// forwarded to LoadFromFile and the underlying iteration.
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
// It loads and parses the whole file first,
// then delivers elements in chunks — memory is O(file size);
// for genuinely streaming batch processing use StreamJSONLChunked on a JSONL reader.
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
// ITEM LIFETIME: chunk items are pooled *IterableValue objects,
// recycled as soon as fn returns for that chunk — the same contract StreamJSONLChunked documents.
// Copy any data a callback must retain past fn's return;
// a retained item is silently cleared and reused by the next chunk.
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
	// SAFETY: a panicking user callback must not crash the program.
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

	// Cap the pre-allocation at the array length: a chunk can never exceed it, and chunkSize is
	// a raw caller argument with no Validate clamp (Config.JSONLChunkSize's [100,10000] clamp
	// does not apply here) — an unbounded cap would allocate O(chunkSize) memory up front
	// (1<<30 → 8GB) regardless of the actual element count.
	chunk := make([]*IterableValue, 0, min(chunkSize, len(arr)))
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
// NOTE: this loads and parses the WHOLE file first, then delivers elements in chunks —
// memory is O(file size).
// For genuinely streaming batch processing use StreamJSONLChunked on a JSONL reader.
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
// ITEM LIFETIME: chunk items are pooled and recycled after fn returns
// (see Processor.ForeachFileChunked) — copy anything a callback must retain.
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
