package internal

import "hash/maphash"

const (
	// FNV-1a algorithm constants - single source of truth
	FNVOffsetBasis uint64 = 14695981039346656037
	FNVPrime       uint64 = 1099511628211
)

// identityHashSeed 是进程级 memhash 种子。身份哈希只作进程内缓存/校验键
// （不序列化、不持久化、不出进程），跨进程值稳定性不是契约——运行期随机种子无碍正确性。
var identityHashSeed = maphash.MakeSeed()

// HashStringIdentity 计算进程内身份哈希（缓存键/校验键）。
// PERFORMANCE: 走 runtime memhash（amd64 AES-NI 硬件加速、字级吞吐）——对比 FNV-1a
// 逐块串行乘法链（每块 ~5 cycle，延迟受限），全文档扫描（EnableCache 下每次 Get 一遍）
// 的 CPU 占比从 ~30% 降至个位数（pprof 实测）。64 位非加密哈希，碰撞语义与 FNV 全扫
// 同级：结果缓存键碰撞 → 进程内错误命中（64 位碰撞概率与原实现同级）；校验缓存键
// 碰撞 → 一次冗余重校验（validationCache.lookup 以精确字符串复核，绝不误信）。
// 值不作跨进程序列化——换算法须同批身份调用点（hashStringToUint64 /
// validationCacheKeyFor / validateJSONInputPrehashed）一致切换，禁止只改一侧。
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

// HashStringFNV1a computes a hash for a string (full scan).
// AD-002 P3 (naming correction): strings <16 bytes get true FNV-1a; longer
// strings get an 8-byte-word XOR/prime variant — NOT byte-wise FNV-1a. The
// two branches are individually deterministic but mutually INCOMPATIBLE
// (different values for the same input across the length boundary); any
// persisted hash must pin one path. Shard selection and in-process keys are
// unaffected (see the CORRECTNESS note on HashBytesFNV1a).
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

// HashBytesFNV1a computes FNV-1a hash for a byte slice.
// This is a fast, non-cryptographic hash function suitable for cache keys.
// PERFORMANCE: Uses 8-byte batch loading for ~40% improvement.
// CORRECTNESS (AD-002 M6): the <16-byte fast path MUST match
// HashStringFNV1a's byte-for-byte — the two were used as shard keys for the
// same intern table (Intern stores under HashStringFNV1a, InternBytes probes
// under HashBytesFNV1a), and without the fast path the interleaved per-byte
// mixing vs one word-XOR/multiply disagreed for lengths 8-15, so every
// common-length key missed its shard and paid the string conversion fallback.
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
