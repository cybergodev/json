package json

import (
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

// goosWindows is the runtime.GOOS value this file's path validation special-cases (goconst: single definition for the repeated literal).
const goosWindows = "windows"

// goosDarwin is the other GOOS whose path validation case-folds like Windows (HFS+/APFS are case-insensitive by default; same single-definition rationale as goosWindows).
const goosDarwin = "darwin"

// LoadFromFile loads JSON data from a file and returns the raw JSON string.
// The file path is validated for security (path traversal, symlinks, etc.).
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrSecurityViolation: path contains traversal or unsafe patterns
// - ErrSizeLimit: file exceeds MaxJSONSize
// - File system errors (wrapped in JsonsError)
//
// Example:
//
//	jsonStr, err := processor.LoadFromFile("data.json")
//	if err != nil {
//	 // Handle error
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
// which can LOOSEN a tight processor (the read layer trusts the per-call limit).
// The validation layer (validateInputForOptions) applies the raw per-call value after Config.Validate clamps it,
// so the two agree only when the cfg's value is positive;
// a per-call cfg with MaxJSONSize <= 0 leaves the read at the processor default while validation uses the clamped value.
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

// readValidatedFile validates the file path and reads the file content.
// Shared helper to eliminate duplicate validation+reading code. Uses io.LimitReader to enforce size limits during read,
// preventing TOCTOU races. Honors a per-call cfg.MaxJSONSize so tightened limits take effect during the read itself,
// not only at the subsequent Parse/Unmarshal step.
func (p *Processor) readValidatedFile(filePath string, cfg ...Config) ([]byte, error) {
	return p.readValidatedFileOp("load_from_file", filePath, cfg...)
}

// readValidatedFileOp is readValidatedFile with a caller-specific error Op
// so each public API reports its own operation name
// (load_from_file, unmarshal_from_file, ...) while sharing one implementation.
func (p *Processor) readValidatedFileOp(op, filePath string, cfg ...Config) (data []byte, err error) {
	// SAFETY: shared read pipeline of LoadFromFile / UnmarshalFromFile / the ForeachFile family.
	// A panic in path validation or file I/O surfaces as the caller's error, never as a process
	// crash; content validation runs downstream in already-netted frames (Parse/Get/Unmarshal).
	defer func() {
		if r := recover(); r != nil {
			data = nil
			err = recoverInternalPanic(op, r)
		}
	}()
	if err := p.checkClosed(); err != nil {
		return nil, err
	}
	// Validate → resolve symlinks → revalidate → open the resolved string (shared
	// implementation — see openValidatedFile; its first step validates the caller-supplied
	// path, so no pre-pass here).
	f, err := openValidatedFile(filePath,
		func(s string) error { return p.validateFilePath(s, cfg...) },
		func(e error) error {
			// SECURITY (CWE-209): e is a raw *fs.PathError whose text embeds the
			// symlink-resolved absolute path. Keep it in .Err only — Error() appends the
			// cause for operators, while SafeError's sentinel allowlist falls back to this
			// static Message for client-facing output instead of the path-bearing cause.
			return &JsonsError{
				Op:      op,
				Message: "failed to open file",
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
	// same error shape as the size gate's callers expect — a Stat error on the open fd is a
	// probe failure, the same fail-closed direction as the parent-pin Lstat checks, not a
	// pass (AUDIT-003: the former serr==nil precondition silently skipped the gate).
	if fi, serr := f.Stat(); serr != nil {
		// The fstat failed — that is a different failure mode from a non-regular leaf, and
		// collapsing the two mislabels it ("not a regular file" for a stat error); keep the
		// raw cause in .Err (CWE-209: SafeError output still omits OS error text).
		return nil, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("cannot stat opened file: %s", RedactedPath(filePath)),
			Err:     serr,
		}
	} else if fi.Mode()&os.ModeType != 0 {
		return nil, &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("not a regular file: %s", RedactedPath(filePath)),
			Err:     errOperationFailed,
		}
	}

	maxSize := p.effectiveReadMaxSize(cfg...)

	// Read up to maxSize+1 bytes: if we get more than maxSize, the file is too large
	limitedReader := io.LimitReader(f, maxSize+1)
	data, err = io.ReadAll(limitedReader) // named results: reuse, not redeclare
	if err != nil {
		// SECURITY (CWE-209): keep the raw cause in .Err only (see the open-failure note above)
		// so client-facing SafeError output cannot carry OS error text.
		return nil, &JsonsError{
			Op:      op,
			Message: "failed to read file",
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

// resolveExistingAncestor resolves dir to its physical form even when dir itself does not
// exist yet: it walks up to the nearest ancestor that EXISTS, resolves that through
// EvalSymlinks, and rejoins the not-yet-created tail. The tail components carry no symlinks
// (they do not exist), so the rejoined result is where dir would physically live if created
// now. Walking to the nearest existing ancestor is required because EvalSymlinks fails with
// ENOENT for the WHOLE path when any tail component is missing — even when the existing
// prefix contains a symlink whose redirection the lexical form never shows. Only non-ENOENT
// failures (permissions, loops) fail closed.
func resolveExistingAncestor(dir string) (string, error) {
	var tail []string
	cur := dir
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// Walked to the volume root without finding an existing anchor — unresolvable.
			return "", err
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

// resolvePhysicalPath returns the symlink-resolved form of path. When the leaf does not exist (a file about to be created),
// the PARENT is resolved instead so intermediate symlink redirections are still folded away.
// A parent that does not exist yet is resolved through the nearest existing ancestor
// (resolveExistingAncestor) — treating the whole-path ENOENT as "nothing to resolve" would
// return the lexical path while an EXISTING prefix symlink silently redirects the eventual
// mkdir/write outside the checked tree. Any other resolution failure (permissions, loops)
// fails closed: returning the lexical path would let the caller's allowlist check run
// on a location an intermediate symlink may not lead to.
func resolvePhysicalPath(path string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved, nil
	}
	resolvedParent, err := resolveExistingAncestor(filepath.Dir(path))
	if err != nil {
		return path, err
	}
	return filepath.Join(resolvedParent, filepath.Base(path)), nil
}

// anchorValidatedPath is the shared CWD-anchoring step of the read (openValidatedFile) and
// write (writeFileJSON) pipelines: pin the absolute form ONCE and re-validate that one string
// when it differs from the raw form. A relative path is otherwise resolved against the CURRENT
// working directory at every syscall — a concurrent os.Chdir between validate and open would
// land the operation in a directory the allowlist never checked. The caller validates the raw
// form first (its literal traversal/encoding gates see text Abs+Clean would erase); the
// anchored form is re-validated here (idempotent verdicts; extra full validate passes on
// relative inputs — each pass internally re-resolves symlinks more than once, so a relative
// open costs several directory traversals in total; consolidating those resolution results
// is a tracked follow-up, not done here because the pass pipeline is security-critical).
// FAIL-CLOSED: an Abs failure (broken Getwd) means the anchor cannot be pinned — the
// caller must not proceed on the raw relative path. Keeping both pipelines on this one helper
// means a future anchoring hardening cannot be applied to one side and missed on the other.
func anchorValidatedPath(path string, validate func(string) error) (string, error) {
	abs, aerr := filepath.Abs(path)
	if aerr != nil {
		return "", fmt.Errorf("cannot anchor %s to an absolute path: %w", RedactedPath(path), aerr)
	}
	if abs == path {
		return path, nil
	}
	if err := validate(abs); err != nil {
		return "", err
	}
	return abs, nil
}

// openValidatedFile is the single implementation of the security-critical file-open sequence
// shared by every file-opening site: validate the path → resolve symlinks →
// re-validate the resolved textual form when it changed → open THAT resolved string.
// Centralizing the sequence means a future hardening fix cannot miss one of the copies (five sites funnel through here).
//
// validate is applied to the caller-supplied path and again to the resolved form.
// wrapOpen shapes raw os.Open errors into the caller's error contract (bare fmt.Errorf for the JSONL engines, *JsonsError with the caller's Op for the document family);
// validation errors pass through untouched. The caller owns the returned file (defer Close).
func openValidatedFile(path string, validate func(string) error, wrapOpen func(error) error) (*os.File, error) {
	if err := validate(path); err != nil {
		return nil, err
	}
	anchored, aerr := anchorValidatedPath(path, validate)
	if aerr != nil {
		return nil, wrapOpen(aerr)
	}
	path = anchored
	// Mirror atomicWriteFileValidated — re-apply the security checks on the resolved location
	// before opening it, and then open THAT resolved string directly. Validating and opening
	// the same string narrows the read window to the write path's exact shape: replacing
	// the resolved file itself between the re-check and open remains inherent to path-based APIs.
	// Same semantics as the write side: a textual form change under resolution (Windows 8.3 short
	// names, unclean separators) also re-validates idempotently.
	resolved, rerr := resolvePhysicalPath(path)
	if rerr != nil {
		return nil, wrapOpen(fmt.Errorf("cannot resolve physical path %s: %w", RedactedPath(path), ErrSecurityViolation))
	}
	if resolved != path {
		if err := validate(resolved); err != nil {
			return nil, err
		}
	}
	// SECURITY (TOCTOU parent pin): capture the parent's filesystem identity right after the
	// final validation and re-verify it immediately before os.Open — the write path's pin
	// (atomicWriteFileValidated) read-side counterpart, closing the same parent-swap window the
	// write side covers from validation time. Only the leaf type-gate Lstat below sits between
	// the two probes. Fail closed on capture failure.
	parentBefore, lerr := os.Lstat(filepath.Dir(resolved))
	if lerr != nil {
		return nil, wrapOpen(fmt.Errorf("cannot verify parent directory of %s: %w", RedactedPath(resolved), ErrSecurityViolation))
	}
	// A capture landing on a symlink/junction (planted inside the resolve→probe window) would
	// anchor the pin on the link's own file ID: every later SameFile re-check passes while all
	// I/O follows the attacker's target. Classify the anchor as a real directory — fail closed.
	if cerr := verifyParentDirClass(parentBefore); cerr != nil {
		return nil, wrapOpen(cerr)
	}
	// PRE-OPEN TYPE GATE: reject non-regular leaves BEFORE os.Open. On POSIX, opening a
	// writer-less FIFO blocks inside open(2) itself, so the post-open Stat gate can never
	// fire for the hang-DoS case it exists to prevent. Lstat the already-resolved leaf and
	// reject non-regular shapes (symlinks excluded — they carry no mode signal of their own
	// and neither arm below can reject them pre-open). An Lstat ERROR skips this gate (the
	// `serr == nil` precondition) — the post-open f.Stat regular-file gate covers that gap.
	// wrapOpen gives the rejection each caller's error shape. TOCTOU: this NARROWS the swap
	// window to the Lstat→Open gap but cannot eliminate it (path-based API limit) — a leaf
	// swapped to a writer-less FIFO inside that gap still blocks in open(2).
	if fi, serr := os.Lstat(resolved); serr == nil && fi.Mode()&os.ModeType != 0 && fi.Mode()&os.ModeSymlink == 0 {
		return nil, wrapOpen(fmt.Errorf("not a regular file: %s", RedactedPath(resolved)))
	}
	parentAfter, perr := os.Lstat(filepath.Dir(resolved))
	if perr != nil || verifyParentDirClass(parentAfter) != nil || !os.SameFile(parentBefore, parentAfter) {
		return nil, wrapOpen(fmt.Errorf("read target parent directory changed during open (possible symlink race): %w", ErrSecurityViolation))
	}
	// openLeafFile: POSIX adds O_NOFOLLOW; Windows emulates it post-open (Lstat↔handle
	// SameFile) — a leaf swapped to a symlink inside the Lstat→open gap above fails closed
	// on both platforms instead of following the attacker's link (the swap window the
	// path-based API cannot eliminate, narrowed to fail-closed).
	f, err := openLeafFile(resolved)
	if err != nil {
		return nil, wrapOpen(err)
	}
	return f, nil
}

// pathWithinDir reports whether path is dir itself or located inside it. Both must be cleaned,
// absolute paths (Config.Validate enforces this for AllowedFileDirs). Windows and macOS comparisons
// are case-insensitive, matching their case-insensitive default filesystems (NTFS / APFS) — the same
// fold validateUnixPath applies to the deny list, so both sides judge spelling variants identically;
// a '/' separator is accepted alongside the platform separator for defensiveness.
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
	if runtime.GOOS == goosWindows || runtime.GOOS == goosDarwin {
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

// normalizeAllowedDirs applies the per-entry normalization the allowlist check needs: empty entries dropped,
// every entry resolved to absolute (Clean+Abs) so it can match the physical path (an entry
// whose Abs fails is dropped too, silently). Sole caller: validateFileDirAllowlist's per-call
// branch, which keeps the RAW list when EVERY entry drops — fail-closed. NDJSON gates iterate
// their processor-level list RAW — Validate already normalized those entries, and all-junk
// lists stay fail-closed via pathWithinDir.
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

// validateFileDirAllowlist enforces Config.AllowedFileDirs: when configured,
// every file path must resolve inside one of the allowed directories.
// The check runs on the PHYSICAL path (symlinks resolved) so a link cannot bridge out of an allowed tree.
// A per-call cfg with a non-empty AllowedFileDirs overrides the processor's list, mirroring effectiveReadMaxSize.
func (p *Processor) validateFileDirAllowlist(absPath string, cfg ...Config) error {
	dirs := p.config.AllowedFileDirs
	if len(cfg) > 0 && len(cfg[0].AllowedFileDirs) > 0 {
		// Per-call entries bypass Config.Validate, so a relative or uncleaned entry never matches
		// the absolute, symlink-resolved physical path — every operation fails closed with no
		// hint why (processor-level entries are normalized to absolute by Validate). Apply
		// the same Abs(Clean()) normalization here.
		perCall := normalizeAllowedDirs(cfg[0].AllowedFileDirs)
		// SECURITY: a per-call slice whose entries ALL normalize away must not disable the
		// allowlist for the call. "Empty and unresolvable entries are dropped" holds per
		// entry; the aggregate must not turn a configured restriction into an unrestricted
		// call. The processor's list stays in force when one exists; with none, keep the RAW
		// entries — pathWithinDir rejects "" outright and a relative entry can never
		// prefix-match the absolute physical path, so every operation fails closed (the same
		// verdict Config.Validate keeps for an all-junk processor-level list).
		if len(perCall) > 0 {
			dirs = perCall
		} else if len(dirs) == 0 {
			dirs = cfg[0].AllowedFileDirs
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	physical, rerr := resolvePhysicalPath(absPath)
	if rerr != nil {
		// Fail closed: the physical location cannot be verified, so no allowlist verdict is
		// sound (an intermediate symlink may redirect the eventual open elsewhere).
		return newSecurityError("validate_file_dir_allowlist",
			fmt.Sprintf("cannot resolve physical path: %v", rerr))
	}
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
// - ErrProcessorClosed: processor has been closed
// - ErrSizeLimit: data exceeds MaxJSONSize
// - Reader errors (wrapped in JsonsError)
//
// Example:
//
//	file, _ := os.Open("data.json")
//	defer file.Close()
//	jsonStr, err := processor.LoadFromReader(file)
func (p *Processor) LoadFromReader(reader io.Reader, cfg ...Config) (result string, err error) {
	// SAFETY: the caller's io.Reader runs inside io.ReadAll below; a panic escaping it must
	// surface as an error, not crash the caller.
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
// Shared helper to eliminate duplicate reader validation code. Honors a per-call cfg.MaxJSONSize (see effectiveReadMaxSize).
//
// NOTE: like Unmarshal's no-config branch, this pure-I/O path is not registered via beginGovernedOp —
// it reads only immutable processor config,
// so Close-drain and the MaxConcurrency slot do not apply (accepted divergence; the governed
// entry points are the Parse/Get calls layered on top of this reader by the public callers).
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
// cfg (when supplied) is honored by the internal parse,
// so a caller passing custom size limits to SaveToFile/SaveToWriter gets the same parsing rules as the encoding step.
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

// renameSharingRetryBounds bounds the Windows rename retry for a target held open by another handle: Go's Windows os.Open does not grant FILE_SHARE_DELETE,
// so MoveFileEx(REPLACE_EXISTING) fails with ERROR_ACCESS_DENIED / ERROR_SHARING_VIOLATION while any reader (another goroutine, an editor, a tailer, antivirus) holds the file open —
// a failure POSIX does not have. A short bounded retry covers the common transient case (an in-library LoadFromFile closes its handle in milliseconds);
// a permanently-open target still errors after ~0.5s instead of hanging.
const (
	renameSharingRetries = 10
	renameSharingBackoff = 50 * time.Millisecond
)

// verifyParentDirClass classifies a parent-directory probe for the TOCTOU pin: the anchor
// must be a REAL non-symlink directory. os.Lstat on an attacker-planted symlink reports the
// link itself (Windows junctions too — Go sets ModeSymlink for IO_REPARSE_TAG_MOUNT_POINT),
// and os.SameFile would then compare the link's own file ID against itself: every pin
// re-check passes while all I/O follows the attacker's target. Symlink components of
// legitimate paths are rewritten away by resolvePhysicalPath before any pin is captured,
// so a link-shaped anchor here is always adversarial — fail closed.
func verifyParentDirClass(parent os.FileInfo) error {
	if parent.Mode()&os.ModeSymlink != 0 || !parent.IsDir() {
		return fmt.Errorf("pinned parent directory is not a real directory (possible symlink race): %w", ErrSecurityViolation)
	}
	return nil
}

// atomicWriteFile writes data to path atomically: it writes to a sibling temp file in the same directory,
// then renames it over the target. Rename is atomic on POSIX (rename(2)) and on Windows (MoveFileEx with REPLACE_EXISTING),
// so a PROCESS crash or I/O error mid-write cannot leave the existing file truncated/half-written.
// Scope note: rename atomicity protects the NAME swap, not data durability —
// syncFile=false (the default, matching os.WriteFile) leaves the temp file unfsynced before the rename,
// so a POWER-LOSS can still surface the target with unflushed/zero blocks, filesystem-dependent;
// syncFile=true fsyncs the temp before the rename and the parent directory after it (best-effort on platforms where a directory handle cannot be synced).
// Existing file permissions are preserved (matching os.WriteFile, which does not change perms on truncate);
// the NEW-file mode is applied through the process umask on POSIX (os.WriteFile parity — a hardened umask 077 yields 0600, not the literal 0644).
// An EXISTING unwritable target is rejected via the O_WRONLY parity probe before the temp
// write — os.WriteFile refuses such a file with EACCES, and the bare rename would instead
// silently replace it (changing its owner/ACL), so the probe keeps the documented parity.
// A Windows target carrying the readonly attribute rejects the write (os.WriteFile parity,
// now at the probe instead of the rename): such files are an explicit immutability marker and must be unlocked by the caller.
// atomicWriteFile writes data to path via temp-file + atomic rename.
// path must already be symlink-resolved (atomicWriteFileValidated, its sole caller, does that): os.Rename replaces the directory ENTRY,
// so renaming onto a symlinked path would destroy the link and leave the real target stale —
// the opposite of os.WriteFile, which follows the link and updates the target.
// Resolving before the rename lands it on the target file, matching the write-through semantics callers had before atomization.
func atomicWriteFile(path string, data []byte, mode os.FileMode, syncFile bool, parentBefore os.FileInfo) error {
	existed := false
	dir := filepath.Dir(path)
	if fi, err := os.Stat(path); err != nil {
		// FAIL-CLOSED (AUDIT-003 parity with the read path's Stat gate): a Stat error OTHER
		// than NotExist (an unreadable-ACL target on Windows can deny FILE_READ_ATTRIBUTES
		// while the rename's DELETE grant survives) must not silently skip the parity probe
		// and the regular-file gate — the rename would then replace a target this process
		// cannot even inspect, discarding its owner/ACL/xattrs where os.WriteFile would have
		// refused. NotExist proceeds to the temp-write path (the file is created fresh).
		if !os.IsNotExist(err) {
			return fmt.Errorf("cannot stat write target %s: %w", RedactedPath(path), err)
		}
	} else {
		// os.WriteFile PARITY: os.WriteFile opens the existing target O_WRONLY and fails with
		// EACCES (POSIX) / a sharing-or-attribute error (Windows) when the file is not writable
		// by this process. The rename below needs only DIRECTORY write permission and would
		// silently swap the inode over a read-only or foreign-owned target — replacing the
		// file's owner and its ACL/xattrs (POSIX), where os.WriteFile refuses. Probe the same
		// O_WRONLY open os.WriteFile performs so an unwritable target fails with the same error
		// class instead of being replaced; on Windows this also rejects a readonly-attribute
		// target BEFORE the temp write (previously rejected at rename time, same verdict).
		// The probe closes immediately; it never truncates.
		// REGULAR-FILE GATE (read-path parity): a non-regular existing target (a FIFO, a
		// device, a directory) is not a JSON destination. A writer-less FIFO blocks the
		// O_WRONLY probe below inside open(2) until a reader appears — the same hang-DoS the
		// read path rejects — and a writer-attached FIFO would be swapped out by the rename
		// (replacing the pipe object), which is neither write-through nor os.WriteFile parity.
		// Fail closed; the cause carries the RedactedPath form only.
		if fi.Mode()&os.ModeType != 0 {
			return fmt.Errorf("not a regular file: %s", RedactedPath(path))
		}
		if probe, perr := os.OpenFile(path, os.O_WRONLY, 0); perr != nil {
			return perr
		} else {
			_ = probe.Close() // probe only; close error carries no write-path signal
		}
		// Preserve existing permissions; os.WriteFile keeps them on truncate.
		mode = fi.Mode()
		existed = true
	}
	// SECURITY (TOCTOU pin): parentBefore was captured by the caller (atomicWriteFileValidated)
	// immediately after the final validation — the earliest possible baseline. The temp file and
	// the final rename both re-resolve the parent chain at USE time; a symlink retargeted inside
	// the validate→rename window would land both outside the validated (allowlisted) tree, and the
	// rename re-verifies the captured identity before EVERY attempt (renameWithSharingRetry can
	// span ~0.5s of retries — far wider than a micro-window). A dirfd/openat design would close
	// the residual in-place-retarget gap fully but has no portable os-level form (POSIX-only);
	// this pin is the cross-platform mitigation, covering the window from validation time onward.
	// SECURITY (pin verification, pre-temp): re-verify the parent BEFORE the payload is
	// written — previously the first re-check lived only in renameWithSharingRetry, so a
	// parent swapped between capture and CreateTemp received the full payload in the
	// attacker-chosen directory before any check ran.
	if parentNow, perr := os.Lstat(dir); perr != nil || verifyParentDirClass(parentNow) != nil || !os.SameFile(parentBefore, parentNow) {
		return fmt.Errorf("write target parent directory changed during atomic write (possible symlink race): %w", ErrSecurityViolation)
	}
	f, err := os.CreateTemp(dir, ".json-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	// Belt-and-braces: a panic between CreateTemp and the explicit Closes below would
	// otherwise unwind past every close site and leak the fd until process exit.
	// Discarded error after an explicit Close already ran (second Close on *os.File).
	defer func() { _ = f.Close() }() // best-effort; explicit Closes own the error paths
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
	if err := renameWithSharingRetry(tmp, path, dir, parentBefore); err != nil {
		return err
	}
	if syncFile {
		// POSIX durability: the rename is a directory-entry change — sync the parent
		// directory so the new entry survives a crash. Best-effort: platforms/filesystems
		// that refuse a directory sync (Windows FlushFileBuffers on a read-only dir handle)
		// have already committed the file data by the f.Sync above.
		if d, derr := os.Open(dir); derr == nil {
			// Future-proofing: no branch between Sync and Close may skip the handle release.
			defer func() { _ = d.Close() }() // best-effort durability cleanup
			_ = d.Sync()                     // best-effort durability
		}
	}
	return nil
}

// renameWithSharingRetry renames tmp over target,
// retrying briefly when the failure is a Windows sharing violation (target held open by another handle — see renameSharingRetryBounds).
// Non-Windows platforms return the first error untouched.
//
// SECURITY (TOCTOU pin, per attempt): before EVERY attempt the parent directory's identity is re-verified against parentBefore (captured before CreateTemp).
// The retry loop can span ~0.5s — long enough for a parent swap to land between attempts —
// so the pin must cover the whole window, not just the first attempt. os.SameFile compares dev/inode (file IDs on Windows),
// detecting any swap-in replacement; a failed verification Lstat also fails closed.
// The residual gap (an in-place reparse-point retarget that preserves the file ID) is inherent to path-based APIs and documented in the security guide.
func renameWithSharingRetry(tmp, target, dir string, parentBefore os.FileInfo) error {
	var err error
	for attempt := 0; attempt <= renameSharingRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(renameSharingBackoff)
		}
		if parentAfter, lerr := os.Lstat(dir); lerr != nil || verifyParentDirClass(parentAfter) != nil || !os.SameFile(parentBefore, parentAfter) {
			return fmt.Errorf("write target parent directory changed during atomic write (possible symlink race): %w", ErrSecurityViolation)
		}
		err = os.Rename(tmp, target)
		if err == nil || !isWindowsSharingViolation(err) {
			return err
		}
	}
	return err
}

// isWindowsSharingViolation reports whether err is an os rename/access failure caused by another handle holding the target open: ERROR_ACCESS_DENIED (5) or ERROR_SHARING_VIOLATION (32) —
// the two errnos MoveFileEx(REPLACE_EXISTING) yields when the destination is open without FILE_SHARE_DELETE.
// Checked only on Windows. TRADEOFF (documented): errno 5 also comes from permanent causes (ACL denial, the readonly attribute),
// so those pay the ~0.5s retry budget before failing with the same error.
// Keeping 5 is deliberate: MoveFileEx yields it for some share modes where a retry DOES succeed once the conflicting handle closes —
// the retry's documented purpose.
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

// atomicWriteFileValidated re-applies the write-path security checks on the symlink-resolved location immediately before writing,
// then creates the parent directory on the RESOLVED form (never on the T0-validated lexical path — see the mkdir comment in the body).
// writeFileJSON validates the path at T0, but atomicWriteFile resolves the leaf again at T1 so the rename lands on a swapped-in symlink's TARGET —
// a location that may fail validateUnixPath/validateFileDirAllowlist and is not re-checked by atomicWriteFile alone.
// The read path mirrors this re-check (readValidatedFileOp); both paths give the same "validation inspected the location used" guarantee.
// When the path has no resolvable symlink (common case: new file, no links),
// the resolution equals the lexical path and no re-validation runs.
// A path whose TEXTUAL form changes under resolution (Windows 8.3 short names, unclean separators) also re-validates —
// the verdict is identical, only one extra pass.
func (p *Processor) atomicWriteFileValidated(op, filePath string, data []byte, mode os.FileMode, cfg ...Config) error {
	resolved, rerr := resolvePhysicalPath(filePath)
	if rerr != nil {
		// Fail closed: the T1 location cannot be verified (see resolvePhysicalPath).
		return &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("cannot resolve physical path: %v", rerr),
			Err:     ErrSecurityViolation,
		}
	}
	if resolved != filePath {
		if err := p.validateFilePathForWrite(resolved, cfg...); err != nil {
			return err
		}
	}
	// SECURITY (TOCTOU pin baseline): capture the parent's filesystem identity as early as
	// possible — BEFORE directory creation when the parent already exists (the common case),
	// otherwise immediately after we create it. Capturing inside atomicWriteFile instead let
	// the validate→pin window span mkdir plus the caller's Stat syscalls; a parent swap landing
	// before a late capture would record the attacker's directory as the baseline and sail
	// through every later os.SameFile re-check. Fail closed when the identity cannot be captured.
	parentBefore, lerr := os.Lstat(filepath.Dir(resolved))
	if lerr != nil {
		if !os.IsNotExist(lerr) {
			// A non-ENOENT probe failure (EACCES is the common operator case) is a filesystem
			// problem, not a security violation — createDirectoryIfNotExists would no-op on it
			// and the re-probe would mint a false ErrSecurityViolation signal for audit tooling.
			// Fail closed with the real cause instead (CWE-209: raw text stays in .Err only).
			return &JsonsError{
				Op:      op,
				Message: fmt.Sprintf("cannot verify parent directory of %s: %v", RedactedPath(resolved), lerr),
				Err:     fmt.Errorf("parent directory probe error: %w", lerr),
			}
		}
		// Directory creation runs only AFTER the T1 re-validation above: creating it at the
		// T0-validated lexical path let an intermediate symlink retargeted inside the
		// validate→mkdir window land the new directory outside the allowlisted tree. The FILE
		// itself was protected by the re-check; the escaped primitive was directory creation.
		if err := p.createDirectoryIfNotExists(resolved); err != nil {
			return &JsonsError{
				Op:      op,
				Message: "failed to create directory for output file",
				Err:     fmt.Errorf("directory creation error: %w", err),
			}
		}
		// Freshly created parent: capture now — the earliest identity probe a new directory allows.
		if parentBefore, lerr = os.Lstat(filepath.Dir(resolved)); lerr != nil {
			return &JsonsError{
				Op:      op,
				Message: fmt.Sprintf("cannot verify parent directory of %s: %v", RedactedPath(resolved), lerr),
				Err:     ErrSecurityViolation,
			}
		}
	}
	// SECURITY (pin classification): reject a parent anchor that is itself a symlink/junction —
	// planted inside the resolve→mkdir→capture window it would no-op MkdirAll (os.Stat follows
	// the link), anchor the pin on the link's own file ID and land the write outside the
	// validated tree with every SameFile re-check passing. Fail closed.
	if cerr := verifyParentDirClass(parentBefore); cerr != nil {
		return &JsonsError{
			Op:      op,
			Message: fmt.Sprintf("cannot verify parent directory of %s: %v", RedactedPath(resolved), cerr),
			Err:     ErrSecurityViolation,
		}
	}
	// A successful Lstat above already proves the parent chain exists — no directory
	// creation call is needed on that path.
	// Per-call cfg REPLACES the baked durability switch (the resolveBoolOption convention —
	// SaveFileSync participates in cfg equality/hash, and MarshalToFile's doc promises the
	// supplied cfg is honored in full). OVERRIDE-RULE NOTE: this is the UNCONDITIONAL replace
	// rule — sibling SaveFileMode uses zero-inherits instead (see Config field docs, the sibling-option override rules).
	syncFile := p.config.SaveFileSync
	if len(cfg) > 0 {
		syncFile = cfg[0].SaveFileSync
	}
	return atomicWriteFile(resolved, data, mode, syncFile, parentBefore)
}

// SaveToFile saves data to a JSON file using Config. This is the unified API that accepts variadic Config.
// Creates parent directories if they don't exist.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrSecurityViolation: path contains traversal or unsafe patterns
// - ErrInvalidJSON: data contains invalid JSON string
// - File system errors (wrapped in JsonsError)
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

// writeFileJSON is the single encode-and-atomic-write pipeline shared by SaveToFile and MarshalToFile.
// op is the caller's operation name so each public API keeps its own error Op. Encoding goes through Encode exclusively,
// so one pipeline serves both.
func (p *Processor) writeFileJSON(op, filePath string, data any, cfg ...Config) (err error) {
	// SAFETY: shared encode-and-write pipeline of SaveToFile / MarshalToFile. A panic in path
	// validation, directory creation, or the atomic write surfaces as the caller's error, never
	// as a process crash; encoding itself is already netted (p.Encode).
	defer func() {
		if r := recover(); r != nil {
			err = recoverInternalPanic(op, r)
		}
	}()
	if err := p.checkClosed(); err != nil {
		return err
	}

	// Validate file path for security (write variant: no existing-file size
	// check — the payload being written is what MaxJSONSize governs)
	if err := p.validateFilePathForWrite(filePath, cfg...); err != nil {
		return err
	}

	// CWD ANCHOR: pin the absolute form ONCE and validate/create/write that one string
	// (shared helper anchorValidatedPath — its doc carries the Chdir-hazard rationale).
	anchored, aerr := anchorValidatedPath(filePath, func(s string) error {
		return p.validateFilePathForWrite(s, cfg...)
	})
	if aerr != nil {
		return aerr
	}
	filePath = anchored

	// Preprocess data to prevent double-encoding of string/[]byte inputs
	processedData, err := p.preprocessDataForEncoding(data, cfg...)
	if err != nil {
		return err
	}

	// Encode data to JSON. Forward the caller's cfg verbatim instead of fabricating
	// a DefaultConfig value — with no cfg, Encode resolves the processor's baked configuration,
	// which also keeps effectiveEncodeMaxSize on the baked MaxJSONSize.
	jsonStr, err := p.Encode(processedData, cfg...)
	if err != nil {
		return err
	}

	// Permission bits for a newly created file: existing files keep
	// their permissions (see atomicWriteFile); zero falls back to 0644,
	// matching os.WriteFile. A per-call cfg overrides the processor setting
	// only when non-zero — the ZERO-INHERITS rule, deliberately different from
	// sibling SaveFileSync's unconditional replace (see Config field docs, the sibling-option override rules).
	// The per-call value is masked to permission bits here (defensive normalization, mirroring
	// normalizeAllowedDirs' per-call treatment): Config.Validate masks the PROCESSOR-level
	// field, but a per-call cfg value reaches this site without that pass — without the mask a
	// setuid/setgid/sticky bit would reach os.Chmod and a chmod 4755 file would be created.
	mode := os.FileMode(0644)
	if p.config.SaveFileMode != 0 {
		mode = p.config.SaveFileMode
	}
	if len(cfg) > 0 && cfg[0].SaveFileMode != 0 {
		mode = cfg[0].SaveFileMode & 0777
	}

	// Write to file atomically (temp + rename) so a crash mid-write cannot truncate the existing
	// file. The validated wrapper re-checks the symlink-resolved location first and creates the
	// parent directory only after that re-check passes.
	if err := p.atomicWriteFileValidated(op, filePath, []byte(jsonStr), mode, cfg...); err != nil {
		// SECURITY (CWE-209): write-path errors are *fs.PathError-shaped (temp/rename carry
		// resolved paths) — keep the cause in .Err only (see the open-failure note above).
		return &JsonsError{
			Op:      op,
			Message: "failed to write file",
			Err:     err,
		}
	}

	return nil
}

// SaveToWriter saves data to an io.Writer using Config. This is the unified API that accepts variadic Config.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: data contains invalid JSON string
// - Writer errors (wrapped in JsonsError)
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
	// inside Encode (see writeFileJSON).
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

// MarshalToFile converts data to JSON and saves it to the specified file. Parent directories are created if they don't exist.
// The supplied cfg is honored in full (indent, prefix, HTML escaping, and other encoding options).
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrSecurityViolation: path contains traversal or unsafe patterns
// - ErrInvalidJSON: data cannot be marshaled
// - File system errors (wrapped in JsonsError)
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

// UnmarshalFromFile reads JSON data from the specified file, and unmarshals it into the provided value.
// The file path is validated for security before reading.
//
// Parameters:
// - path: JSON file to read
// - v: pointer to the unmarshal target
// - opts: optional Config for security validation and processing
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - ErrInvalidJSON: file content is not valid JSON
// - ErrSecurityViolation: path contains traversal or unsafe patterns
// - ErrSizeLimit: file exceeds MaxJSONSize
// - File system errors (wrapped in JsonsError)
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

// checkLineStructureLimits validates a JSON line's nesting depth AND per-container entry
// counts against the operator's limits: maxDepth (stack-overflow bound), maxObjectKeys /
// maxArrayElements (the same per-TYPE caps the document family enforces on parsed containers —
// an object is measured against MaxObjectKeys, an array against MaxArrayElements; a unified
// min-of-caps bound would over-reject the larger-cap shape on configs where the two differ).
// This closes the envelope gap where a 400k-element array line under the default 1MB
// JSONLMaxLineSize was rejected by every non-streaming entry point but sailed through the
// JSONL engines (~8-13x decoded-memory inflation over raw bytes per line).
// The string/escape/depth state machine is shared with validateStructureLimits (internal.JSONScanState).
// PERFORMANCE: string bodies are skipped in bulk via IndexByte (plain-body fast path);
// an escape inside the string re-enters the per-byte walk on the backslash, keeping
// escape-pair and escaped-quote semantics exact. The per-container counters ride the SAME
// walk: one stack of packed entries (count<<1 | kindBit — counts stay under 2^30 because
// the caps are ≤ 100000); entries in a container are commas+1 for both objects (key:value
// pairs) and arrays, while the open byte decides which cap applies. The stack starts in a
// 512-slot array frame and only a line nested deeper than 512 (already past the 200 default
// depth gate) spills it to the heap.
//
// TWIN: security.go's scanStructureLimits drives the same internal.JSONScanState machine
// and shares the string-body bulk-skip (JSONScanLocateStringBodyEnd), but keeps its own
// container bookkeeping — and a KNOWN error-priority divergence: this line gate returns an
// early container violation immediately, while the document gate defers container errors
// so a later nesting violation always wins. An escape/counter fix here must be mirrored
// there (and vice versa) or the JSONL gate and the document gate classify the same shape
// differently.
func checkLineStructureLimits(data []byte, maxDepth, maxObjectKeys, maxArrayElements int) error {
	if maxDepth <= 0 {
		maxDepth = DefaultMaxNestingDepth
	}
	if maxObjectKeys <= 0 {
		maxObjectKeys = DefaultMaxObjectKeys
	}
	if maxArrayElements <= 0 {
		maxArrayElements = DefaultMaxArrayElements
	}
	var sc internal.JSONScanState
	var stackArr [512]int32
	stack := stackArr[:0]
	for i := 0; i < len(data); i++ {
		switch sc.Step(data[i]) {
		case internal.JSONScanContainerOpen:
			if sc.Depth() > maxDepth {
				return lineDepthLimitError(sc.Depth(), maxDepth)
			}
			kindBit := int32(0) // '[' → array (bit 0); '{' → object (bit 1)
			if data[i] == '{' {
				kindBit = 1
			}
			stack = append(stack, kindBit)
		case internal.JSONScanContainerClose:
			if n := len(stack); n > 0 {
				top := stack[n-1]
				stack = stack[:n-1]
				// commas+1 = entries (objects: key:value pairs; arrays: elements). On an
				// empty container the formula yields 1 — the same verdict as 0 entries at
				// every legal (≥1) cap, so no empty special-case is needed.
				entries := int(top)>>1 + 1
				if isObject := top&1 == 1; isObject {
					if entries > maxObjectKeys {
						return fmt.Errorf("object has %d keys, exceeds maximum %d: %w", entries, maxObjectKeys, ErrSizeLimit)
					}
				} else if entries > maxArrayElements {
					return fmt.Errorf("array has %d elements, exceeds maximum %d: %w", entries, maxArrayElements, ErrSizeLimit)
				}
			}
		case internal.JSONScanComma:
			if n := len(stack); n > 0 {
				stack[n-1] += 1 << 1
				// Early bound: a container's entries are commas+1, so the violation
				// (commas+1 > cap) is fully determined at the comma — reject here without
				// waiting for the close. Bounds the counter width on hostile lines too.
				count, isObject := int(stack[n-1])>>1, stack[n-1]&1 == 1
				typeCap := maxArrayElements
				if isObject {
					typeCap = maxObjectKeys
				}
				if count+1 > typeCap {
					return lineContainerCountError(isObject, typeCap)
				}
			}
		case internal.JSONScanQuoteOpen:
			// PERFORMANCE: bulk-skip the string body to its next structural byte — the
			// closing quote or an escape backslash — at memmove speed (shared
			// JSONScanLocateStringBodyEnd); -1 on an unterminated body keeps the per-byte walk.
			if land := internal.JSONScanLocateStringBodyEnd(data[i+1:]); land >= 0 {
				i += land // loop's i++ lands on the backslash or the closing quote
			}
		}
	}
	return nil
}

// lineDepthLimitError is the nesting-depth gate error, shared verbatim by the standalone
// line gate (checkLineStructureLimits) and the parser-fused gate orchestration
// (prepareAndDecodeJSONLLine) so the two routes cannot drift.
func lineDepthLimitError(depth, max int) error {
	return fmt.Errorf("nesting depth %d exceeds maximum allowed depth %d: %w", depth, max, ErrDepthLimit)
}

// lineContainerCountError is the early comma-arm container-count error (entries are
// commas+1, so the violation is fully determined before the close), shared by both gate
// routes. isObject selects the object (keys) wording and ErrSizeLimit either way.
func lineContainerCountError(isObject bool, max int) error {
	if isObject {
		return fmt.Errorf("object has more than %d keys, exceeds maximum %d: %w", max, max, ErrSizeLimit)
	}
	return fmt.Errorf("array has more than %d elements, exceeds maximum %d: %w", max, max, ErrSizeLimit)
}

// ============================================================================
// FILE-BASED FOREACH METHODS
// Direct file iteration for convenience
// ============================================================================

// ForeachFile iterates over JSON arrays or objects directly from a file. The callback returns an error to signal iteration control:
// - nil: continue iteration
// - item.Break(): stop iteration without error
// - other error: stop iteration and return the error
//
// Example:
//
//	err := processor.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
//	 fmt.Println(item.GetString("name"))
//	 return nil // continue
//	})
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - errors from LoadFromFile (ErrSecurityViolation, file read, ErrSizeLimit, ErrInvalidJSON)
// - any error returned by fn (item.Break() stops iteration without an error)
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
//	 fmt.Println(item.GetString("name"))
//	 return nil
//	})
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - errors from LoadFromFile (ErrSecurityViolation, file read, ErrSizeLimit, ErrInvalidJSON)
// - errors from resolving path (ErrPathNotFound, ErrTypeMismatch)
// - any error returned by fn (item.Break() stops iteration without an error)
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

// ForeachFileChunked iterates over JSON arrays from a file in chunks (batches). It loads and parses the whole file first,
// then delivers elements in chunks — memory is O(file size);
// for genuinely streaming batch processing use StreamJSONLChunked on a JSONL reader.
//
// Example:
//
//	err := processor.ForeachFileChunked("data.json", 100, func(chunk []*json.IterableValue) error {
//	 // Process batch of 100 items
//	 for _, item := range chunk {
//	  fmt.Println(item.GetString("name"))
//	 }
//	 return nil
//	})
//
// ITEM LIFETIME: chunk items are pooled *IterableValue objects, recycled as soon as fn returns for that chunk —
// the same contract StreamJSONLChunked documents. Copy any data a callback must retain past fn's return;
// a retained item is silently cleared and reused by the next chunk.
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - errors from LoadFromFile (ErrSecurityViolation, file read, ErrSizeLimit, ErrInvalidJSON)
// - ErrTypeMismatch: the root value is not a JSON array
// - any error returned by fn (item.Break() stops iteration without an error)
//
// Accepts an optional Config for per-call parsing and security-validation options, forwarded to LoadFromFile and the underlying Get.
func (p *Processor) ForeachFileChunked(filePath string, chunkSize int, fn func(chunk []*IterableValue) error, cfg ...Config) (err error) {
	// SAFETY: a panicking user callback must not crash the program.
	// A pooled IterableValue held in the current chunk at panic time is simply not
	// returned — sync.Pool tolerates that (best-effort by design).
	defer func() {
		if r := recover(); r != nil {
			err = callbackPanic("foreach file callback", r)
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
//	 fmt.Printf("Key: %v, Type: %T\n", key, item.Value)
//	 return nil
//	})
//
// Errors:
// - ErrProcessorClosed: processor has been closed
// - errors from LoadFromFile (ErrSecurityViolation, file read, ErrSizeLimit, ErrInvalidJSON)
// - any error returned by fn (item.Break() stops iteration without an error)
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

// ForeachFile iterates over JSON arrays or objects directly from a file. The callback returns an error to signal iteration control:
// - nil: continue iteration
// - item.Break(): stop iteration without error
// - other error: stop iteration and return the error
//
// Example:
//
//	err := json.ForeachFile("data.json", func(key any, item *json.IterableValue) error {
//	 fmt.Println(item.GetString("name"))
//	 return nil // continue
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
//	 fmt.Println(item.GetString("name"))
//	 return nil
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
// NOTE: this loads and parses the WHOLE file first, then delivers elements in chunks — memory is O(file size).
// For genuinely streaming batch processing use StreamJSONLChunked on a JSONL reader.
//
// Example:
//
//	err := json.ForeachFileChunked("data.json", 100, func(chunk []*json.IterableValue) error {
//	 // Process batch of 100 items
//	 for _, item := range chunk {
//	  fmt.Println(item.GetString("name"))
//	 }
//	 return nil
//	})
//
// ITEM LIFETIME: chunk items are pooled and recycled after fn returns (see Processor.ForeachFileChunked) —
// copy anything a callback must retain.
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
//	 fmt.Printf("Key: %v, Type: %T\n", key, item.Value)
//	 return nil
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
