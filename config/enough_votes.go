package config

// EnoughVoters is how many of n expected voters end a vote wait early under
// consensus.vote_wait_enough: n minus the voters allowed to be missing,
// ⌈n × missingPercent / 100⌉, never more than f = ⌊(n-1)/3⌋ (the BFT
// tolerance), so the counted votes always keep an honest majority.
// With 10%: 14 voters -> 12 (2 missing), 29 -> 26, 49 -> 44, 99 -> 89.
// missingPercent <= 0 means wait for every voter (n). n <= 0 gives 0 (no
// voters known: never enough).
func EnoughVoters(n, missingPercent int) int {
	if n <= 0 {
		return 0
	}
	if missingPercent <= 0 {
		return n
	}
	missing := (n*missingPercent + 99) / 100 // ⌈n × pct / 100⌉
	if f := (n - 1) / 3; missing > f {
		missing = f
	}
	return n - missing
}
