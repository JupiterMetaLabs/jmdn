package locking

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
)

// A stand-in signature scheme for the tests: a member's "public key" is its
// name and its signature on msg is sha256(name || msg). The logic under test
// (which votes count, which messages are bound) does not depend on BLS.

func fakeSign(member string, msg []byte) []byte {
	h := sha256.Sum256(append([]byte(member+"|"), msg...))
	return h[:]
}

func fakeVerify(pub, msg, sig []byte) error {
	if !bytes.Equal(fakeSign(string(pub), msg), sig) {
		return errors.New("bad signature")
	}
	return nil
}

const testChain = 7000

// seats builds a committee from member names.
func seats(names ...string) Committee {
	m := make(map[string][]byte, len(names))
	for _, n := range names {
		m[n] = []byte(n)
	}
	return Committee{Members: m}
}

// fixedCommittees returns a CommitteeSource with one committee per period
// (height ignored).
func fixedCommittees(byPeriod map[uint64]Committee) CommitteeSource {
	return func(_, p uint64) (Committee, error) {
		c, ok := byPeriod[p]
		if !ok {
			return Committee{}, fmt.Errorf("no committee for period %d", p)
		}
		return c, nil
	}
}

func verifierFor(byPeriod map[uint64]Committee) Verifier {
	return Verifier{ChainID: testChain, Committee: fixedCommittees(byPeriod), Verify: fakeVerify}
}

func consensusHash(block string, p uint64) string { return fmt.Sprintf("ch-%s-%d", block, p) }

func makePQC(h, p uint64, block string, signers ...string) *PQC {
	ch := consensusHash(block, p)
	q := &PQC{Height: h, Period: p, BlockHash: block, ConsensusHash: ch}
	for _, s := range signers {
		q.Votes = append(q.Votes, Vote{Signer: s, Sig: fakeSign(s, PrepareMessage(testChain, h, p, block, ch))})
	}
	return q
}

func makeTimeout(signer string, h, p uint64, high *PQC) Timeout {
	return Timeout{Signer: signer, Height: h, Period: p, HighPQC: high, Sig: fakeSign(signer, TimeoutMessage(testChain, h, p, high))}
}

func makeTC(h, p uint64, tos ...Timeout) *TC {
	return &TC{Height: h, Period: p, Timeouts: tos}
}

type memStore struct {
	m       map[string][]byte
	failPut bool
	failGet bool
}

func newMemStore() *memStore { return &memStore{m: map[string][]byte{}} }

func (s *memStore) Get(k string) ([]byte, error) {
	if s.failGet {
		return nil, errors.New("read failed")
	}
	return s.m[k], nil
}

func (s *memStore) Put(k string, v []byte) error {
	if s.failPut {
		return errors.New("disk full")
	}
	if len(v) == 0 {
		delete(s.m, k)
		return nil
	}
	s.m[k] = append([]byte(nil), v...)
	return nil
}
