package json

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// validatePathCommon runs the shared steps 1-5 of path validation: basic checks, security patterns,
// normalization to an absolute path, platform validation on that path,
// and symlink resolution with restricted-area checks on the physical target. Single implementation, single place to add steps.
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
// The optional cfg honors a per-call MaxJSONSize for the existing-file size check,
// matching effectiveReadMaxSize so validation and the actual read agree (see that method's doc comment).
func (p *Processor) validateFilePath(filePath string, cfg ...Config) error {
	absPath, info, err := validatePathCommon(filePath)
	if err != nil {
		return err
	}

	// Step 6: Directory allowlist on the physical path
	if err := p.validateFileDirAllowlist(absPath, cfg...); err != nil {
		return err
	}

	// Step 7: File size validation (against the effective per-call limit)
	return p.validatePathFileSize(info, p.effectiveReadMaxSize(cfg...))
}

// validateFilePathForWrite validates a path that is about to be written.
// It applies the same security checks as validateFilePath but skips the existing-file size check: the size of the file being replaced is irrelevant to the write,
// and MaxJSONSize applies to the payload being written (enforced by the encoder), not to the stale target file.
// The optional cfg honors a per-call AllowedFileDirs override, matching validateFilePath.
func (p *Processor) validateFilePathForWrite(filePath string, cfg ...Config) error {
	absPath, _, err := validatePathCommon(filePath)
	if err != nil {
		return err
	}
	// Directory allowlist on the physical path — writes are restricted exactly like reads
	// when the list is configured.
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

	// Convert to absolute path for further validation
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return "", newOperationError("validate_file_path", "invalid path", err)
	}

	// Check path length on the ABSOLUTE form: Abs prepends the working directory, so a
	// relative path under the cap can exceed it only after resolution — checking earlier
	// would let that case through to the OS with a confusing system error.
	if len(absPath) > maxPathLength {
		return "", newOperationError("validate_file_path",
			fmt.Sprintf("path too long: %d > %d", len(absPath), maxPathLength),
			errOperationFailed)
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

// validatePathSymlinks checks for symlink security issues.
// It returns the leaf's Lstat FileInfo (nil when the path does not exist) so the caller's existing-file size check can reuse it instead of issuing a second,
// full-walk Stat syscall.
func validatePathSymlinks(absPath string) (os.FileInfo, error) {
	// INTERMEDIATE SYMLINKS: a symlink anywhere in the directory chain redirects the eventual
	// open() to a different physical location, and the lexical-path platform checks above never
	// see it (e.g. /home/u/data → /etc makes /home/u/data/config.json read /etc/config.json
	// while the lexical path passes validation). Resolve the parent directory and re-run
	// the restricted-area checks on the physical location. A parent that does not exist yet
	// is resolved through the nearest existing ancestor (resolveExistingAncestor): a
	// whole-path ENOENT does NOT mean "nothing to resolve" — an existing prefix component may
	// be a symlink, and skipping resolution there would let a create-path traverse it
	// unvalidated. Any other resolution failure (permissions, loops) fails closed, because the
	// restricted-area check on the physical parent could not run.
	parent := filepath.Dir(absPath)
	resolvedParent, err := resolveExistingAncestor(parent)
	if err != nil {
		return nil, newSecurityError("validate_path_symlinks", fmt.Sprintf("parent resolution failed: %v", err))
	}
	if resolvedParent != parent {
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
		if os.IsPermission(err) {
			// SECURITY: an existing leaf we cannot inspect must fail closed — skipping
			// the symlink/size checks on permission-denied would be a silent bypass.
			return nil, newSecurityError("validate_path_symlinks", fmt.Sprintf("leaf lstat failed: %v", err))
		}
		// Everything else (NotExist, plus Windows long-path/invalid-name errors on an
		// absent leaf) is treated as "doesn't exist yet, no symlink check needed"; the
		// concrete I/O error surfaces later at open time if the caller proceeds.
		return nil, nil
	}

	if info.Mode()&os.ModeSymlink == 0 {
		// Not a symlink, no check needed. The FileInfo is returned for the size check:
		// for a non-symlink, Lstat and Stat report identical sizes, so the separate Stat
		// in validatePathFileSize is skipped.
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

// validatePathFileSize checks if file size is within limits.
// maxSize is the effective limit (processor config or per-call cfg — see effectiveReadMaxSize),
// not always the processor's baked-in value: a per-call Config with a larger MaxJSONSize loosens the read cap here,
// and the two sources must agree or validation rejects input the read path would accept.
//
// info is the leaf's FileInfo from validatePathSymlinks when available: for a non-symlink it carries the same size a separate os.Stat would report,
// so that syscall is skipped. A symlink leaf arrives as nil info —
// validatePathSymlinks hands out the target's FileInfo only for non-symlink leaves —
// so the validate-time size check does NOT run for reads through a leaf symlink;
// the read-time io.LimitReader in readValidatedFileOp enforces the cap there.
// nil info also covers a not-yet-existing path (no size check).
func (p *Processor) validatePathFileSize(info os.FileInfo, maxSize int64) error {
	if info != nil && info.Size() > maxSize {
		return newSizeLimitError("validate_file_path", info.Size(), maxSize)
	}
	return nil
}

// containsPathTraversal checks file-system paths for traversal patterns: case-insensitive matching with Unicode normalization and recursive URL decoding.
// JSON path validation lives in security.go:validatePathSecurity.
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
		// Bare %20 is excluded: percent-encoded SPACE carries no traversal semantics, and
		// security.go's containsPercentEncodingBypass — the library's percent-encoding
		// authority — classifies it as legal. Rejecting it here made LoadFromFile/SaveToFile
		// refuse legitimate file names while the input validator accepted the same text.
		// The ..%20 combination form above stays (a dot-dot prefix changes the verdict).
		"%00", "%0a", "%0d", "%09",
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

// criticalUnixDirs lists critical system directories blocked by validateUnixPath.
// The list targets the classic persistence vectors alongside the core system trees: per-file entries (/etc/passwd, ...) block that file AND same-prefix siblings (fail-closed over-ban),
// while trailing-slash entries block the whole directory subtree. An explicit AllowedFileDirs allowlist remains the strong control;
// this list is the baseline deny set. Package-level and immutable after init.
var criticalUnixDirs = []string{
	"/dev/",
	"/proc/",
	"/sys/",
	"/etc/passwd",
	"/etc/shadow",
	"/etc/sudoers",
	"/etc/sudoers.d/",
	"/etc/crontab",
	"/etc/cron.d/",
	"/etc/cron.hourly/",
	"/etc/cron.daily/",
	"/etc/cron.weekly/",
	"/etc/cron.monthly/",
	"/etc/anacrontab",
	"/etc/modules-load.d/",
	"/etc/udev/rules.d/",
	"/etc/systemd/",
	"/etc/init.d/",
	"/etc/rc.local",
	"/etc/rc.d/",
	"/etc/profile",
	"/etc/profile.d/",
	"/etc/environment",
	"/etc/default/",
	"/etc/pam.d/",
	"/etc/ld.so.preload",
	"/etc/ld.so.conf",
	"/etc/ld.so.conf.d/",
	"/etc/ssh/",
	"/etc/xinetd.conf",
	"/etc/xinetd.d/",
	"/etc/inetd.conf",
	"/etc/exports",
	"/etc/apt/",
	"/etc/yum.repos.d/",
	"/etc/NetworkManager/dispatcher.d/",
	"/etc/network/if-up.d/",
	"/etc/network/if-down.d/",
	"/etc/dhcp/dhclient-enter-hooks.d/",
	"/etc/dhcp/dhclient-exit-hooks.d/",
	"/etc/hosts",
	"/etc/fstab",
	"/root/",
	"/boot/",
	"/var/log/",
	"/var/spool/cron/",
	"/usr/bin/",
	"/usr/sbin/",
	"/usr/lib/",
	"/usr/local/bin/",
	"/usr/local/sbin/",
	"/usr/local/lib/",
	"/sbin/",
	"/bin/",
	"/lib/",
	"/lib64/",
}

// validateUnixPath validates Unix-specific path security
func validateUnixPath(absPath string) error {
	// Match case-sensitively on case-sensitive filesystems: on Linux,
	// /Var/log/app/events.json and /ROOT2/… are ordinary directories there,
	// distinct from /var/log and /root. Windows and macOS default filesystems
	// are case-insensitive, so the folded match is kept for them. (Windows never
	// reaches this function in PRODUCTION — both call sites are guarded by
	// GOOS != windows — but the windows clause is retained for the unit tests,
	// which exercise the folded arm on any GOOS; an earlier hardening round review note.)
	caseFold := runtime.GOOS == goosWindows || runtime.GOOS == goosDarwin
	for _, dir := range criticalUnixDirs {
		// The folded arm uses strings.EqualFold (full simple fold), NOT the ASCII-only
		// hasPrefixIgnoreCase: on case-insensitive filesystems an APFS spelling with a
		// Unicode case variant (e.g. U+017F 'ſ' folding to 's') is the SAME directory, and an
		// ASCII fold would let it bypass the deny list. pathWithinDir already folds the same
		// way for the allowlist (strings.EqualFold) — the two comparisons now agree.
		blocked := caseFold && len(dir) <= len(absPath) && strings.EqualFold(absPath[:len(dir)], dir) ||
			!caseFold && strings.HasPrefix(absPath, dir)
		if blocked {
			return newSecurityError("validate_unix_path", "access to system directory not allowed")
		}
	}

	// Note: Path traversal (..) is already handled by filepath.Clean() in normalizeAndAbsPath(),
	// so no redundant .. check is needed here.

	return nil
}

// validateWindowsPath validates Windows-specific path security
func validateWindowsPath(absPath string) error {
	// Check for UNC paths
	if strings.HasPrefix(absPath, "\\\\") || strings.HasPrefix(absPath, "//") {
		return newSecurityError("validate_windows_path", "UNC paths not allowed")
	}

	// SECURITY: Comprehensive Alternate Data Streams (ADS) detection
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
			// This is NOT an ADS. NOTE (documented contract, deliberately NOT changed): on modern
			// toolchains IsAbs("C:cfg.json") is FALSE and filepath.Abs anchors a drive-relative
			// form to the NAMED DRIVE ("C:cfg.json" with CWD on C: anchors to C:'s working
			// directory; with CWD on another drive it anchors to the C: root — never to the
			// other drive), so validation and the allowlist run on the
			// anchored path — the Chdir hazard is covered by that anchoring, not skipped.
			// TestFilePath_PlatformRejections ("driveRelativePassesValidation") pins
			// drive-relative paths as VALID — the accept-and-resolve-on-that-drive semantics are
			// a documented contract, and the allowlist's physical re-resolution still governs the
			// destination. Callers wanting strict cwd confinement should pass absolute paths (or
			// configure AllowedFileDirs).
		} else if colonIdx == 0 {
			// Colon at position 0 is invalid (e.g., ":stream")
			return newSecurityError("validate_windows_path", "alternate data streams not allowed")
		} else if colonIdx > 1 {
			// Colon not at position 1 (e.g., "file.txt:stream") - this is ADS
			return newSecurityError("validate_windows_path", "alternate data streams not allowed")
		}
	}

	// SECURITY (Win32 trailing trim): the Win32 path normalizer strips trailing spaces and
	// dots from the FINAL component ("secret.txt ." opens "secret.txt", "dir\.. " resolves to
	// the parent directory — verified on Windows 11; intermediate components are NOT trimmed).
	// A leaf that trims to ".." therefore RESOLVES to a directory: os.Open lands on the parent
	// (the read path's regular-file gate rejects it) and a rename target aims at it. Lexically,
	// ".."-trimming variants (".. ", ".. .") slip past containsBasicTraversalPattern, which
	// requires '/' or '\\' immediately after the dots. Reject any element whose Win32-trimmed
	// form is ".." — fail-closed and behavior-preserving: such elements cannot name a
	// resolvable file today (they ENOENT or open a directory), so no working caller changes
	// outcome, only the error class (ErrSecurityViolation instead of a downstream failure).
	{
		elemStart := 0
		for i := 0; i <= len(absPath); i++ {
			if i == len(absPath) || absPath[i] == '\\' || absPath[i] == '/' {
				elem := absPath[elemStart:i]
				if strings.TrimRight(elem, " .") == ".." {
					return newSecurityError("validate_windows_path", "path traversal detected (trailing space/dot trimmed element resolves to '..')")
				}
				elemStart = i + 1
			}
		}
	}

	// Extract filename for device name checking.
	// SECURITY: Win32 name resolution strips trailing spaces and dots before matching, so
	// "NUL " or "CON.." open the device even though the textual leaf differs. Strip them
	// here too, before the extension cut, or these variants bypass the checks below.
	filename := strings.ToUpper(filepath.Base(absPath))
	filename = strings.TrimRight(filename, " .")
	// Classic Win32 resolves the device from the portion before the FIRST dot
	// ("NUL.a.json" opens NUL), so the stem cut uses the first dot, not the last.
	if idx := strings.Index(filename, "."); idx > 0 {
		filename = filename[:idx]
	}
	// The "device<spaces>.ext" spelling ("NUL .json") survives both steps above — the leaf
	// ends in 'n' and the stem keeps the spaces — yet Win32 still resolves the stem to the
	// device. Strip the stem's trailing spaces/dots too, mirroring the resolution order the
	// comment describes.
	filename = strings.TrimRight(filename, " .")

	// Check reserved device names (complete list including extended)
	for _, name := range windowsReservedDeviceNames {
		if filename == name {
			return newSecurityError("validate_windows_path", "Windows reserved device name")
		}
	}

	// Check COM/LPT device names: COM0-9/LPT0-9 and the expanded COM10-99/LPT10-99 range are all rejected
	if len(filename) >= 4 && len(filename) <= 5 {
		prefix := filename[:3]
		suffix := filename[3:]
		if prefix == "COM" || prefix == "LPT" {
			// Check if suffix is a valid number (0-9 for single digit, 10-99 for double)
			validDevice := false
			if len(suffix) == 1 && suffix[0] >= '0' && suffix[0] <= '9' {
				validDevice = true
			} else if len(suffix) >= 1 && suffix[0] >= utf8.RuneSelf {
				// Win32's DOS-device matcher also classifies the Unicode superscript digits
				// ¹²³ (U+00B9/B2/B3) after COM/LPT as device digits — "COM¹.json" still
				// resolves to the COM1 device. The ASCII byte arms cannot see the multi-byte
				// spellings; reject them fail-closed (a 3-codepoint false-positive band).
				if r, _ := utf8.DecodeRuneInString(suffix); r == '¹' || r == '²' || r == '³' {
					validDevice = true
				}
			} else if len(suffix) == 2 {
				// COM10-COM99, LPT10-LPT99 are reserved too — rejected like the single-digit range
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

// windowsReservedDeviceNames and windowsInvalidPathChars back validateWindowsPath' device-name and invalid-character checks.
// Package-level and immutable after init.
var (
	windowsReservedDeviceNames = []string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "CLOCK$"}
	windowsInvalidPathChars    = []string{"<", ">", ":", "\"", "|", "?", "*"}
)
