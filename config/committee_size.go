package config

// GrowingCommitteeSize is the W2 committee size schedule:
//
//	k(p) = min(N, base + ⌊p/10⌋ × ⌈N/10⌉)
//
// base is the period-0 size (7), pool N the number of eligible validators in
// the signed snapshot (not the max_validators cap). The committee keeps base
// members for periods 0-9 and grows by 10% of the pool every tenth period
// until it covers the pool. A pool smaller than base gives the whole pool.
func GrowingCommitteeSize(base, pool int, period uint64) int {
	if pool <= 0 {
		return 0
	}
	if base <= 0 || base > pool {
		base = pool
	}
	step := (pool + 9) / 10 // ⌈N/10⌉
	bands := period / 10
	// Grow without overflow: once the committee covers the pool it stops.
	if bands >= uint64(pool) {
		return pool
	}
	k := base + int(bands)*step
	if k > pool {
		k = pool
	}
	return k
}

// FormulaCommitteeSize is the base committee size for an eligible pool of
// pool validators: floor(pool/2) + 3, at most limit (0 = no limit) and at
// most pool. 14 -> 10, 29 -> 17, 49 -> 25 (limit 25).
func FormulaCommitteeSize(pool, limit int) int {
	if pool <= 0 {
		return 0
	}
	k := pool/2 + 3
	if limit > 0 && k > limit {
		k = limit
	}
	if k > pool {
		k = pool
	}
	return k
}
