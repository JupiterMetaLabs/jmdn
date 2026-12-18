package locking

import (
	"errors"
	"testing"
)

// LearnPi sees a certificate's Pi before its committee is built, and its
// error stops verification.
func TestVerifier_LearnPiRunsFirst(t *testing.T) {
	var order []string
	v := Verifier{
		ChainID: 1,
		Committee: func(h, p uint64) (Committee, error) {
			order = append(order, "committee")
			return Committee{}, errors.New("no committee")
		},
		Verify: func(pub, msg, sig []byte) error { return nil },
		LearnPi: func(h, p uint64, pi []byte) error {
			order = append(order, "pi:"+string(pi))
			if string(pi) == "bad" {
				return errors.New("bad pi")
			}
			return nil
		},
	}
	_ = v.VerifyPQC(&PQC{Height: 5, Period: 1, Pi: []byte("ok")})
	_, _ = v.VerifyTC(&TC{Height: 5, Period: 2, Pi: []byte("ok")})
	if len(order) != 4 || order[0] != "pi:ok" || order[1] != "committee" || order[2] != "pi:ok" || order[3] != "committee" {
		t.Fatalf("pi must be learnt before the committee is built: %v", order)
	}
	order = nil
	if err := v.VerifyPQC(&PQC{Height: 5, Period: 1, Pi: []byte("bad")}); err == nil || len(order) != 1 {
		t.Fatalf("a bad pi must stop verification: err=%v order=%v", err, order)
	}
	if _, err := v.VerifyTC(&TC{Height: 5, Period: 1, Pi: []byte("bad")}); err == nil {
		t.Fatal("a bad pi must stop TC verification")
	}
}
