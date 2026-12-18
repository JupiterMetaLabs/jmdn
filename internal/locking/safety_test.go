package locking

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

// TestSecondBlockRefusedAfterCertificate: block A is certified at period 0,
// then a sequencer that does not follow the protocol proposes B at a later
// period. Members who committed A are locked and refuse; a TC for the next
// period carries A's prepare certificate, so no correct member prepares B.
func TestSecondBlockRefusedAfterCertificate(t *testing.T) {
	cs := map[uint64]Committee{
		0: seats("m1", "m2", "m3", "m4"),
		1: seats("m2", "m3", "m4", "m5"),
		2: seats("m1", "m3", "m4", "m5"),
	}
	v := verifierFor(cs)
	ledgers := map[string]*Ledger{}
	for _, m := range []string{"m1", "m2", "m3", "m5"} { // m4 is Byzantine
		ledgers[m] = NewLedger()
	}
	const h = 100

	// Period 0: m1, m2 (+ m4) prepare A, then commit it. A is certified.
	for _, m := range []string{"m1", "m2"} {
		if r := ledgers[m].Prepare(h, 0, "A", consensusHash("A", 0), nil, nil); r != None {
			t.Fatalf("%s prepare A@0: %v", m, r)
		}
	}
	qA := makePQC(h, 0, "A", "m1", "m2", "m4")
	if err := v.VerifyPQC(qA); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"m1", "m2"} {
		if r := ledgers[m].Commit(h, 0, qA); r != None {
			t.Fatalf("%s commit A@0: %v", m, r)
		}
	}

	// The model's counterexample (L0) skips period 1's entry: it asks m3 and m5
	// for TIMEOUT at period 1 directly. Without TC(0) they refuse.
	for _, m := range []string{"m3", "m5"} {
		if _, r := ledgers[m].Timeout(h, 1, nil, nil); r != Unjustified {
			t.Fatalf("%s must refuse a timeout at period 1 without TC(0), got %v", m, r)
		}
	}

	// TC(0) needs 3 of {m1..m4}: at least one of m1, m2 is in it and reports A.
	toM1, r := ledgers["m1"].Timeout(h, 0, nil, nil)
	if r != None || toM1 == nil || toM1.BlockHash != "A" {
		t.Fatalf("m1 must time out of period 0 reporting A: %v %+v", r, toM1)
	}
	toM3, _ := ledgers["m3"].Timeout(h, 0, nil, nil)
	tc0 := makeTC(h, 0, makeTimeout("m1", h, 0, toM1), makeTimeout("m3", h, 0, toM3), makeTimeout("m4", h, 0, nil))
	high0, err := v.VerifyTC(tc0)
	if err != nil || high0 == nil || high0.BlockHash != "A" {
		t.Fatalf("TC(0) must carry A: %+v %v", high0, err)
	}
	// B at period 1 is refused by everyone; A is allowed.
	for _, m := range []string{"m2", "m3", "m5"} {
		if r := ledgers[m].Prepare(h, 1, "B", consensusHash("B", 1), tc0, high0); r == None {
			t.Fatalf("%s prepared B at period 1 after A was certified", m)
		}
	}
	// Timeouts at period 1 now carry A forward, so TC(1) carries A too.
	var tos []Timeout
	for _, m := range []string{"m3", "m5"} {
		rep, r := ledgers[m].Timeout(h, 1, tc0, high0)
		if r != None || rep == nil || rep.BlockHash != "A" {
			t.Fatalf("%s timeout at period 1 must report A, got %v %+v", m, r, rep)
		}
		tos = append(tos, makeTimeout(m, h, 1, rep))
	}
	tos = append(tos, makeTimeout("m4", h, 1, nil))
	high1, err := v.VerifyTC(makeTC(h, 1, tos...))
	if err != nil || high1 == nil || high1.BlockHash != "A" {
		t.Fatalf("TC(1) must carry A: %+v %v", high1, err)
	}
	for _, m := range []string{"m1", "m3", "m5"} {
		if r := ledgers[m].Prepare(h, 2, "B", consensusHash("B", 2), makeTC(h, 1, tos...), high1); r == None {
			t.Fatalf("%s prepared B at period 2 after A was certified", m)
		}
	}
}

// TestRandomizedSchedule drives honest ledgers with a random schedule that
// controls the sequencer and one Byzantine member per committee, sees every
// signature, and builds any certificate the signatures allow. Invariant: at
// most one BlockHash ever gets a commit certificate at the height.
func TestRandomizedSchedule(t *testing.T) {
	runs, steps := 800, 1500
	if testing.Short() {
		runs = 200
	}
	var later, switched, checked int
	for seed := int64(1); seed <= int64(runs); seed++ {
		s := runSchedule(t, seed, steps, 1, true)
		if s.checkProofInvariant(t, seed) {
			checked++
		}
		for b, p := range s.certified {
			if p > 0 {
				later++
			}
			if q := s.firstPQC; q != nil && q.BlockHash != b {
				switched++
			}
		}
	}
	// The search must reach the interesting states, or a pass means nothing:
	// certificates after a failed period, and a certified block other than the
	// first one that gathered a prepare certificate.
	if checked == 0 {
		t.Fatal("no run certified a block, so A(r) and B(r) were never checked")
	}
	if later == 0 || switched == 0 {
		t.Fatalf("schedule search too weak: certified after period 0 in %d runs, switched value in %d runs", later, switched)
	}
	t.Logf("%d runs: certified after period 0 in %d, certified a block other than the first prepared one in %d; A(r) and B(r) checked in %d", runs, later, switched, checked)
}

// TestRandomizedSchedule_FindsDraftRuleCounterexample calibrates the search
// against the rule as first drafted (no TC(p-1) needed to time out): with one
// Byzantine member the schedule search must find two certified blocks, as the
// TLA+ model did (counterexample L0).
func TestRandomizedSchedule_FindsDraftRuleCounterexample(t *testing.T) {
	for seed := int64(1); seed <= 4000; seed++ {
		if s := runScheduleWith(t, seed, 1500, 1, false, true); len(s.certified) > 1 {
			t.Logf("found at seed %d: %v", seed, s.certified)
			return
		}
	}
	t.Fatal("against the draft rule the schedule search must find a violation; the search is too weak")
}

// TestRandomizedSchedule_FindsViolationBeyondF calibrates the search: with
// two Byzantine members in committees of four (f = 1 exceeded), the same
// schedule search must find two certified blocks.
func TestRandomizedSchedule_FindsViolationBeyondF(t *testing.T) {
	for seed := int64(1); seed <= 400; seed++ {
		if s := runSchedule(t, seed, 400, 2, false); len(s.certified) > 1 {
			return
		}
	}
	t.Fatal("with f exceeded the schedule search must find a violation; the search is too weak")
}

type schedState struct {
	rng       *rand.Rand
	h         uint64
	periods   uint64
	blocks    []string
	byz       map[string]bool
	cs        map[uint64]Committee
	v         Verifier
	ledgers   map[string]*Ledger
	prepares  map[string][]string // round key -> honest signers, per block (key "p|blockID")
	commits   map[string][]string
	timeouts  map[uint64][]Timeout // honest timeouts per period
	tcs       map[uint64][]*TC     // verified TCs per period
	tcHighs   map[*TC]*PQC
	certified map[string]uint64 // BlockHash -> first period certified
	firstPQC  *PQC              // first prepare certificate seen (search statistics)
	failFast  bool
}

func runSchedule(t *testing.T, seed int64, steps, nByz int, failFast bool) *schedState {
	return runScheduleWith(t, seed, steps, nByz, failFast, false)
}

func runScheduleWith(t *testing.T, seed int64, steps, nByz int, failFast, withoutTimeoutChain bool) *schedState {
	t.Helper()
	pool := []string{"m1", "m2", "m3", "m4", "m5", "m6"}
	s := &schedState{
		rng:       rand.New(rand.NewSource(seed)),
		h:         42,
		periods:   5,
		blocks:    []string{"A", "B", "C"},
		byz:       map[string]bool{},
		cs:        map[uint64]Committee{},
		ledgers:   map[string]*Ledger{},
		prepares:  map[string][]string{},
		commits:   map[string][]string{},
		timeouts:  map[uint64][]Timeout{},
		tcs:       map[uint64][]*TC{},
		tcHighs:   map[*TC]*PQC{},
		certified: map[string]uint64{},
		failFast:  failFast,
	}
	// nByz Byzantine members, seated in every committee (worst case), and
	// committees of 4 (f = 1) drawn from the pool per period.
	var byzList []string
	for _, i := range s.rng.Perm(len(pool))[:nByz] {
		byzList = append(byzList, pool[i])
		s.byz[pool[i]] = true
	}
	for p := uint64(0); p < s.periods; p++ {
		names := append([]string{}, byzList...)
		for _, i := range s.rng.Perm(len(pool)) {
			if len(names) == 4 {
				break
			}
			if !s.byz[pool[i]] {
				names = append(names, pool[i])
			}
		}
		s.cs[p] = seats(names...)
	}
	s.v = verifierFor(s.cs)
	for _, m := range pool {
		if !s.byz[m] {
			st := newMemStore()
			s.ledgers[m] = durable(st)
			s.ledgers[m].withoutTimeoutChain = withoutTimeoutChain
		}
	}

	for i := 0; i < steps; i++ {
		p := uint64(s.rng.Intn(int(s.periods)))
		member := s.honestIn(p)
		if member == "" {
			continue
		}
		block := s.blocks[s.rng.Intn(len(s.blocks))]
		switch s.rng.Intn(4) {
		case 0: // ask for PREPARE, with a random justification
			tc, high := s.randomTC(p)
			if s.ledgers[member].Prepare(s.h, p, block, consensusHash(block, p), tc, high) == None {
				s.add(s.prepares, p, block, member)
			}
		case 1: // ask for COMMIT with any prepare certificate that exists
			if q := s.pqc(p, block); q != nil {
				if s.firstPQC == nil {
					s.firstPQC = q
				}
				if s.ledgers[member].Commit(s.h, p, q) == None {
					s.add(s.commits, p, block, member)
					s.checkCertified(t, seed, p, block)
				}
			}
		case 2: // ask for TIMEOUT
			tc, high := s.randomTC(p)
			if rep, r := s.ledgers[member].Timeout(s.h, p, tc, high); r == None && !s.timedOut(p, member) {
				s.timeouts[p] = append(s.timeouts[p], makeTimeout(member, s.h, p, rep))
			}
		case 3: // build a TC from what exists
			s.buildTC(p)
		}
		if i%50 == 0 { // restart every honest member from its store
			for m, l := range s.ledgers {
				nl := NewLedger()
				nl.SetStore(l.store, l.prefix)
				nl.withoutTimeoutChain = l.withoutTimeoutChain
				s.ledgers[m] = nl
			}
		}
	}
	return s
}

func roundKey(p uint64, block string) string { return fmt.Sprintf("%d|%s", p, block) }

func (s *schedState) add(set map[string][]string, p uint64, block, m string) {
	k := roundKey(p, block)
	for _, x := range set[k] {
		if x == m {
			return
		}
	}
	set[k] = append(set[k], m)
}

func (s *schedState) honestIn(p uint64) string {
	var hs []string
	for m := range s.cs[p].Members {
		if !s.byz[m] {
			hs = append(hs, m)
		}
	}
	if len(hs) == 0 {
		return ""
	}
	sort.Strings(hs)
	return hs[s.rng.Intn(len(hs))]
}

func (s *schedState) byzIn(p uint64) []string {
	var bs []string
	for m := range s.cs[p].Members {
		if s.byz[m] {
			bs = append(bs, m)
		}
	}
	return bs
}

func (s *schedState) timedOut(p uint64, m string) bool {
	for _, to := range s.timeouts[p] {
		if to.Signer == m {
			return true
		}
	}
	return false
}

// pqc returns a verified prepare certificate for (p, block) built from the
// honest prepares that exist plus every Byzantine member, or nil.
func (s *schedState) pqc(p uint64, block string) *PQC {
	signers := append(append([]string{}, s.prepares[roundKey(p, block)]...), s.byzIn(p)...)
	q := makePQC(s.h, p, block, signers...)
	if s.v.VerifyPQC(q) != nil {
		return nil
	}
	return q
}

// allPQCs lists every prepare certificate that can be built, at periods <= max.
func (s *schedState) allPQCs(max uint64) []*PQC {
	var out []*PQC
	for p := uint64(0); p <= max && p < s.periods; p++ {
		for _, b := range s.blocks {
			if q := s.pqc(p, b); q != nil {
				out = append(out, q)
			}
		}
	}
	return out
}

// buildTC builds a TC for p from a random subset of the honest timeouts plus
// every Byzantine member, whose timeout claims a random real certificate or
// none. Keeps it if it verifies.
func (s *schedState) buildTC(p uint64) {
	var tos []Timeout
	for _, to := range s.timeouts[p] {
		if s.rng.Intn(3) > 0 {
			tos = append(tos, to)
		}
	}
	cands := s.allPQCs(p)
	for _, b := range s.byzIn(p) {
		var claim *PQC
		if len(cands) > 0 && s.rng.Intn(2) == 0 {
			claim = cands[s.rng.Intn(len(cands))]
		}
		tos = append(tos, makeTimeout(b, s.h, p, claim))
	}
	tc := makeTC(s.h, p, tos...)
	high, err := s.v.VerifyTC(tc)
	if err != nil {
		return
	}
	s.tcs[p] = append(s.tcs[p], tc)
	s.tcHighs[tc] = high
}

// randomTC picks a justification for period p: a verified TC(p-1) if one
// exists, sometimes nothing, sometimes a TC for the wrong period.
func (s *schedState) randomTC(p uint64) (*TC, *PQC) {
	if p == 0 || s.rng.Intn(5) == 0 {
		return nil, nil
	}
	want := p - 1
	if s.rng.Intn(6) == 0 && p >= 2 {
		want = p - 2
	}
	if list := s.tcs[want]; len(list) > 0 {
		tc := list[s.rng.Intn(len(list))]
		return tc, s.tcHighs[tc]
	}
	return nil, nil
}

func (s *schedState) checkCertified(t *testing.T, seed int64, p uint64, block string) {
	t.Helper()
	signers := append(append([]string{}, s.commits[roundKey(p, block)]...), s.byzIn(p)...)
	var votes []Vote
	ch := consensusHash(block, p)
	for _, m := range signers {
		votes = append(votes, Vote{Signer: m, Sig: fakeSign(m, CommitMessage(testChain, s.h, block, ch))})
	}
	if s.v.VerifyCommit(s.h, p, block, ch, votes) != nil {
		return
	}
	if _, ok := s.certified[block]; !ok {
		s.certified[block] = p
	}
	if len(s.certified) > 1 && s.failFast {
		t.Fatalf("seed %d: two blocks certified at one height: %v", seed, s.certified)
	}
}

// checkProofInvariant checks the inductive invariant of the safety proof
// (paper T2; PaperLocking.tla ProofInvariant). Once X is certified at period
// p, for every period r >= p:
//
//   - A(r): every prepare certificate at r names X;
//   - B(r): every verified TC at r has a highest prepare certificate that
//     names X and has period at least p.
//
// Reports whether a block was certified (so the invariant applied).
func (s *schedState) checkProofInvariant(t *testing.T, seed int64) bool {
	t.Helper()
	applies, violation := s.proofInvariantViolation()
	if violation != "" {
		t.Fatalf("seed %d: %s", seed, violation)
	}
	return applies
}

// proofInvariantViolation evaluates A(r) and B(r); it reports whether the
// invariant applied (one block certified) and the first violation, if any.
func (s *schedState) proofInvariantViolation() (bool, string) {
	if len(s.certified) != 1 {
		return false, "" // none certified (nothing to check), or Agreement already failed
	}
	var x string
	var p uint64
	for b, at := range s.certified {
		x, p = b, at
	}
	for r := p; r < s.periods; r++ {
		for _, b := range s.blocks {
			if b != x && s.pqc(r, b) != nil {
				return true, fmt.Sprintf("A(%d) fails: %s certified at period %d, but a prepare certificate for %s exists at period %d", r, x, p, b, r)
			}
		}
		for _, tc := range s.tcs[r] {
			high := s.tcHighs[tc]
			switch {
			case high == nil:
				return true, fmt.Sprintf("B(%d) fails: %s certified at period %d, but a verified TC at period %d carries no prepare certificate", r, x, p, r)
			case high.BlockHash != x:
				return true, fmt.Sprintf("B(%d) fails: TC at period %d carries %s, want %s", r, r, high.BlockHash, x)
			case high.Period < p:
				return true, fmt.Sprintf("B(%d) fails: TC at period %d carries a prepare certificate from period %d, below %d", r, r, high.Period, p)
			}
		}
	}
	return true, ""
}

// TestProofInvariant_CatchesDraftRule calibrates the A(r)/B(r) check: under
// the draft rule (no TC(p-1) needed to time out) it must find a violation,
// as the TLA+ model did, often before a second block is even certified.
func TestProofInvariant_CatchesDraftRule(t *testing.T) {
	for seed := int64(1); seed <= 4000; seed++ {
		s := runScheduleWith(t, seed, 1500, 1, false, true)
		if _, v := s.proofInvariantViolation(); v != "" {
			t.Logf("found at seed %d: %s", seed, v)
			return
		}
	}
	t.Fatal("against the draft rule the A(r)/B(r) check must find a violation; the check is too weak")
}
