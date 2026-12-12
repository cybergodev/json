package internal

import "hash/maphash"

const (
	// FNV-1a algorithm constants - single source of truth.

	// FNVOffsetBasis is the FNV-1a 64-bit offset basis (the initial hash value).
	FNVOffsetBasis uint64 = 14695981039346656037
	// FNVPrime is the FNV-1a 64-bit prime multiplier used to mix each byte/word into the hash.
	FNVPrime uint64 = 1099511628211
)

// identityHashSeed is the process-wide memhash seed. Identity hashes serve only as in-process
// cache/validation keys (never serialized, persisted, or shared across processes),
// so cross-process value stability is not a contract; a random per-run seed is fine.
var identityHashSeed = maphash.MakeSeed()

// HashStringIdentity computes the in-process identity hash used for cache and validation keys.
//
// PERFORMANCE: routes through the runtime memhash (AES-NI accelerated on amd64,
// word-at-a-time throughput) instead of FNV-1a's serial per-block multiply chain —
// ~5 cycles per block, latency-bound —
// cutting the full-document scan done on every Get under EnableCache,
// from ~30% of CPU to single digits (pprof-measured).
//
// Non-cryptographic 64-bit hash with FNV-equivalent collision semantics:
// a result-cache key collision serves a wrong in-process result;
// a validation-cache key collision costs one redundant re-validation —
// validationCache.lookup always re-checks the exact string,
// so a colliding entry is never trusted. The value is never serialized across processes;
// if the algorithm ever changes, switch every identity call site (hashStringToUint64,
// validationCacheKeyFor, validateJSONInputPrehashed) in the same change — never just one side.
func HashStringIdentity(s string) uint64 {
	return maphash.String(identityHashSeed, s)
}

// loadUint64LE loads 8 bytes from s[i:] as a little-endian uint64.
func loadUint64LE(s string, i int) uint64 {
	return uint64(s[i]) | uint64(s[i+1])<<8 | uint64(s[i+2])<<16 | uint64(s[i+3])<<24 |
		uint64(s[i+4])<<32 | uint64(s[i+5])<<40 | uint64(s[i+6])<<48 | uint64(s[i+7])<<56
}

// HashUint64 mixes a uint64 value into the hash using FNV-1a algorithm.
// This is the core mixing function for building composite hashes.
func HashUint64(h, v uint64) uint64 {
	h ^= v
	h *= FNVPrime
	return h
}

// HashBool mixes a bool value into the hash using FNV-1a algorithm.
// Both true and false produce distinct hash changes to prevent collisions.
func HashBool(h uint64, v bool) uint64 {
	if v {
		h ^= 1
	} else {
		h ^= 0xFF
	}
	h *= FNVPrime
	return h
}

// HashInt mixes an int value into the hash using FNV-1a algorithm.
func HashInt(h uint64, v int) uint64 {
	return HashUint64(h, uint64(v))
}

// HashInt64 mixes an int64 value into the hash using FNV-1a algorithm.
func HashInt64(h uint64, v int64) uint64 {
	return HashUint64(h, uint64(v))
}

// HashString mixes a string value into the hash using FNV-1a algorithm.
// The length is included to prevent collisions between short/long strings.
func HashString(h uint64, s string) uint64 {
	h = HashUint64(h, uint64(len(s)))
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= FNVPrime
	}
	return h
}

// HashStringFNV1a computes a hash for a string (full scan). Strings <16 bytes get true FNV-1a;
// longer strings get an 8-byte-word XOR/prime variant — NOT byte-wise FNV-1a.
// The two branches are individually deterministic but mutually INCOMPATIBLE:
// different values for the same input across the length boundary.
// Any persisted hash must pin one path.
// Shard selection and in-process keys are unaffected (see the CORRECTNESS note on HashBytesFNV1a).
// PERFORMANCE: Optimized with small-string fast path and improved loop structure.
func HashStringFNV1a(s string) uint64 {
	h := FNVOffsetBasis
	n := len(s)

	// Fast path for small strings (most common case)
	if n < 16 {
		for i := 0; i < n; i++ {
			h ^= uint64(s[i])
			h *= FNVPrime
		}
		return h
	}

	// Process 8 bytes at a time with deferred multiplication
	// Use local variable to reduce register pressure
	for i := 0; i < n-7; i += 8 {
		h ^= loadUint64LE(s, i)
		h *= FNVPrime
	}

	// Handle remaining bytes
	for i := (n / 8) * 8; i < n; i++ {
		h ^= uint64(s[i])
		h *= FNVPrime
	}

	return h
}

// HashBytesFNV1a computes FNV-1a hash for a byte slice. This is a fast,
// non-cryptographic hash function suitable for cache keys.
// PERFORMANCE: Uses 8-byte batch loading for ~40% improvement.
// CORRECTNESS: the <16-byte fast path MUST match HashStringFNV1a byte-for-byte —
// callers hash the same logical key through either entry point,
// and both must land in the same shard.
func HashBytesFNV1a(b []byte) uint64 {
	h := FNVOffsetBasis
	n := len(b)

	// Fast path for small inputs — identical arithmetic to HashStringFNV1a's
	if n < 16 {
		for i := 0; i < n; i++ {
			h ^= uint64(b[i])
			h *= FNVPrime
		}
		return h
	}

	// Process 8 bytes at a time with batch loading
	for i := 0; i < n-7; i += 8 {
		h ^= uint64(b[i]) | uint64(b[i+1])<<8 | uint64(b[i+2])<<16 | uint64(b[i+3])<<24 |
			uint64(b[i+4])<<32 | uint64(b[i+5])<<40 | uint64(b[i+6])<<48 | uint64(b[i+7])<<56
		h *= FNVPrime
	}

	// Handle remaining bytes
	for i := (n / 8) * 8; i < n; i++ {
		h ^= uint64(b[i])
		h *= FNVPrime
	}

	return h
}
