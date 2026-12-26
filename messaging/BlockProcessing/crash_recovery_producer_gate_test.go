//go:build applygate

package BlockProcessing_test

// The producer applies a block before any peer has it. If it dies on the way, no
// one delivers that block again and the next proposal may hold other
// transactions. Whatever the write it died at, after a restart it must hold the
// complete block or nothing of it, or be halted: never go on producing blocks a
// clean node rejects.

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/internal/applygate"
	"gossipnode/messaging"
	"gossipnode/messaging/BlockProcessing"
)

type gateNode struct {
	t        *testing.T
	dir, dsn string
	ks       *killSwitch
	closeFn  func()
}

func newGateNode(t *testing.T) *gateNode {
	t.Helper()
	n := &gateNode{t: t, dir: t.TempDir(), dsn: applygate.FreshPGDatabase(t)}
	if err := n.open(&killSwitch{}); err != nil {
		t.Fatal(err)
	}
	seedGenesis(t)
	return n
}

// open starts the node on its disks. The plain store is opened first: ThebeDB's
// own check at open needs methods that the kill switch hides.
func (n *gateNode) open(ks *killSwitch) error {
	closeFn, err := applygate.OpenHandle(n.t, n.dir, n.dsn, nil)
	if err != nil {
		return err
	}
	closeFn()
	BlockProcessing.ResetForRestartTest()
	messaging.ResetProducerForRestartTest()
	DB_OPs.ResetStateApplyLockForTest()
	closeFn, err = applygate.OpenHandle(n.t, n.dir, n.dsn, func(s kv.Store) kv.Store { ks.Store = s; return ks })
	if err != nil {
		return err
	}
	n.ks, n.closeFn = ks, closeFn
	return nil
}

func (n *gateNode) stop() {
	n.ks.armed = false
	n.closeFn()
}

// kill runs fn with the kill switch armed and reports where the node died, ""
// when it did not.
func (n *gateNode) kill(at int, after bool, fn func() error) (point string, err error) {
	defer func() {
		if r := recover(); r != nil {
			k, ok := r.(killed)
			if !ok {
				panic(r)
			}
			point = k.point
		}
	}()
	*n.ks = killSwitch{Store: n.ks.Store, armed: true, at: at, after: after}
	err = fn()
	n.ks.armed = false
	return "", err
}

// boot does what main.go does to a store after a crash.
func boot() error {
	if _, err := DB_OPs.RecoverPendingTxApply(); err != nil {
		return err
	}
	return messaging.ResumeProducedBlock(context.Background())
}

func mustProduce(t *testing.T, b *config.ZKBlock) {
	t.Helper()
	if err := messaging.ProduceBlockForTest(b); err != nil {
		t.Fatalf("produce block %d: %v", b.BlockNumber, err)
	}
}

func tip(t *testing.T) uint64 {
	t.Helper()
	n, err := DB_OPs.GetLatestDataCompleteBlock()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func haltReason(t *testing.T) string {
	t.Helper()
	reason, err := BlockProcessing.ApplyHaltReason()
	if err != nil {
		t.Fatal(err)
	}
	return reason
}

type producerCase struct {
	name string
	txs  func(counter common.Address) []config.Transaction
}

func producerCases() []producerCase {
	return []producerCase{
		{"contract_call", func(c common.Address) []config.Transaction {
			return []config.Transaction{callTx(acctA, c, 1, nil, big.NewInt(1000))}
		}},
		{"plain_transfer", func(common.Address) []config.Transaction {
			return []config.Transaction{callTx(acctA, acctB, 1, nil, big.NewInt(1000))}
		}},
		{"mixed", func(c common.Address) []config.Transaction {
			return []config.Transaction{
				callTx(acctB, acctA, 0, nil, big.NewInt(7)),
				callTx(acctA, c, 1, nil, big.NewInt(1000)),
				callTx(acctB, c, 1, nil, big.NewInt(5)),
				callTx(acctA, acctB, 2, nil, big.NewInt(9)),
			}
		}},
	}
}

func deployCounterBlock(t *testing.T) *config.ZKBlock {
	t.Helper()
	code, err := hex.DecodeString(counterCode)
	if err != nil {
		t.Fatal(err)
	}
	return makeBlock(t, 1, common.Hash{}, []config.Transaction{deployTx(acctA, 0, code)})
}

// otherTxs is a proposal at height 2 that shares no transaction with a case.
func otherTxs() []config.Transaction {
	return []config.Transaction{callTx(acctB, common.HexToAddress("0xcafe"), 0, nil, big.NewInt(3))}
}

// acceptedByCleanNode applies the blocks as a validator that never crashed,
// comparing the fingerprints they carry.
func acceptedByCleanNode(t *testing.T, blocks ...*config.ZKBlock) error {
	t.Helper()
	v := newGateNode(t)
	defer v.stop()
	for _, b := range blocks {
		if b.StateFingerprint == "" {
			t.Fatalf("block %d carries no fingerprint", b.BlockNumber)
		}
		if _, err := applyBlock(copyBlock(b, b.StateFingerprint)); err != nil {
			return err
		}
	}
	return nil
}

func TestProducerCrash_EveryWrite(t *testing.T) {
	counter := contractAddr(acctA, 0)
	for _, tc := range producerCases() {
		t.Run(tc.name, func(t *testing.T) {
			died, finished, nothing, refused := 0, 0, 0, 0
			for at, done := 1, false; !done; at++ {
				for _, after := range []bool{false, true} {
					n := newGateNode(t)
					b1 := deployCounterBlock(t)
					mustProduce(t, b1)
					b2 := makeBlock(t, 2, b1.BlockHash, tc.txs(counter))
					point, err := n.kill(at, after, func() error { return messaging.ProduceBlockForTest(b2) })
					n.stop()
					if point == "" {
						if err != nil {
							t.Fatalf("produce without a crash: %v", err)
						}
						done = true
						break
					}
					died++

					if err := n.open(&killSwitch{}); err != nil {
						if isStoreDiverged(err) && point == "before log-commit" {
							refused++ // ThebeDB v0.2.1
							continue
						}
						t.Fatalf("write %d (%s): reopen: %v", at, point, err)
					}
					if err := boot(); err != nil {
						t.Fatalf("write %d (%s): boot: %v", at, point, err)
					}
					if r := haltReason(t); r != "" {
						t.Errorf("write %d (%s): halted: %s", at, point, r)
					}
					if rec, err := DB_OPs.RecordedProducedBlock(); err != nil || rec != nil {
						t.Errorf("write %d (%s): record after boot: %+v, %v", at, point, rec, err)
					}
					chain := []*config.ZKBlock{b1}
					var next *config.ZKBlock
					if tip(t) == 2 {
						finished++
						stored, err := DB_OPs.GetZKBlockByNumber(nil, 2)
						if err != nil || stored.BlockHash != b2.BlockHash {
							t.Fatalf("write %d (%s): tip is 2 but the block is not stored: %v", at, point, err)
						}
						chain = append(chain, stored)
						next = makeBlock(t, 3, b2.BlockHash, []config.Transaction{callTx(acctB, common.HexToAddress("0xcafe"), 9, nil, big.NewInt(3))})
					} else {
						nothing++
						next = makeBlock(t, 2, b1.BlockHash, otherTxs())
					}
					mustProduce(t, next)
					n.stop()
					if err := acceptedByCleanNode(t, append(chain, next)...); err != nil {
						t.Errorf("write %d (%s): a clean node rejects what the restarted producer made: %v", at, point, err)
					}
				}
			}
			if finished == 0 || nothing == 0 {
				t.Fatalf("premise: finished %d, nothing applied %d", finished, nothing)
			}
			t.Logf("%d crash points: %d finished the same block, %d had applied nothing, %d refused by ThebeDB as diverged", died, finished, nothing, refused)
		})
	}
}

// What boot does with a record it must not simply finish.
func TestResumeProducedBlock_NotFinished(t *testing.T) {
	setup := func(t *testing.T, killAt string) (*gateNode, *config.ZKBlock) {
		n := newGateNode(t)
		b1 := deployCounterBlock(t)
		mustProduce(t, b1)
		b2 := makeBlock(t, 2, b1.BlockHash, producerCases()[1].txs(common.Address{}))
		for at := 1; ; at++ {
			point, err := n.kill(at, true, func() error { return messaging.ProduceBlockForTest(b2) })
			if strings.HasPrefix(point, killAt) {
				break
			}
			if point == "" {
				t.Fatalf("premise: no write %q (%v)", killAt, err)
			}
			n.stop() // too early: start over
			n = newGateNode(t)
			mustProduce(t, deployCounterBlock(t))
		}
		n.stop()
		if err := n.open(&killSwitch{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(n.stop)
		return n, b2
	}
	const marker = "after put sync-state:tx_processed"

	t.Run("already halted", func(t *testing.T) {
		setup(t, marker)
		BlockProcessing.HaltApply(context.Background(), "earlier")
		if err := boot(); err != nil || haltReason(t) != "earlier" || tip(t) != 1 {
			t.Fatalf("boot: %v, halt %q, tip %d; want the halt left alone", err, haltReason(t), tip(t))
		}
	})
	t.Run("partly applied above a gap", func(t *testing.T) {
		_, b2 := setup(t, marker)
		rec := *b2
		rec.BlockNumber = 5
		if err := DB_OPs.ClearProducedBlock(); err != nil {
			t.Fatal(err)
		}
		if _, err := DB_OPs.RecoverPendingTxApply(); err != nil {
			t.Fatal(err)
		}
		if err := DB_OPs.RevokeTxProcessedMarkers(nil, []string{b2.Transactions[0].Hash.Hex()}); err != nil {
			t.Fatal(err)
		}
		if err := DB_OPs.SaveProducedBlock(&rec); err != nil {
			t.Fatal(err)
		}
		if err := DB_OPs.WriteTxProcessedMarkers(nil, map[string]int64{b2.Transactions[0].Hash.Hex(): 1}); err != nil {
			t.Fatal(err)
		}
		if err := boot(); err != nil || !strings.Contains(haltReason(t), "ends at block 1") {
			t.Fatalf("boot: %v, halt %q", err, haltReason(t))
		}
	})
	t.Run("damaged record", func(t *testing.T) {
		n, _ := setup(t, marker)
		if err := n.ks.Store.PutDerived([]byte("sync-state:produced_block_part:0"), []byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := boot(); err == nil || !strings.Contains(err.Error(), "digest") {
			t.Fatalf("boot: %v; want a refusal to start", err)
		}
	})
}

// The producer dies again while it finishes the block at boot, at every write of
// that. The next start still finishes it, or, when the first crash came before
// any of the block was applied, drops it.
func TestProducerCrash_AgainWhileFinishing(t *testing.T) {
	counter := contractAddr(acctA, 0)
	for _, first := range []string{"after put sync-state:produced_block", "after put contract:", "before put sync-state:block_processed"} {
		t.Run(first, func(t *testing.T) {
			// Find the first crash point by name.
			firstAt := 0
			died, refused := 0, 0
			for at, done := 1, false; !done; at++ {
				n := newGateNode(t)
				b1 := deployCounterBlock(t)
				mustProduce(t, b1)
				b2 := makeBlock(t, 2, b1.BlockHash, producerCases()[2].txs(counter))
				if firstAt == 0 {
					names := []string{}
					n.ks.trace = &names
					mustProduce(t, b2)
					n.stop()
					op, name, _ := strings.Cut(first, " ")
					_ = op
					for i, w := range names {
						if strings.HasPrefix(w, name) && !strings.HasPrefix(w, "put sync-state:produced_block_part") {
							firstAt = i + 1
							break
						}
					}
					if firstAt == 0 {
						t.Fatalf("premise: no write %q in %q", name, names)
					}
					at--
					continue
				}
				if point, _ := n.kill(firstAt, strings.HasPrefix(first, "after"), func() error { return messaging.ProduceBlockForTest(b2) }); point == "" {
					t.Fatal("premise: the first crash did not happen")
				}
				n.stop()
				if err := n.open(&killSwitch{}); err != nil {
					t.Fatal(err)
				}
				point, err := n.kill(at, at%2 == 0, boot)
				if point == "" {
					if err != nil {
						t.Fatal(err)
					}
					done = true
				} else {
					died++
					n.stop()
					if err := n.open(&killSwitch{}); err != nil {
						if isStoreDiverged(err) && point == "before log-commit" {
							refused++
							continue
						}
						t.Fatal(err)
					}
					if err := boot(); err != nil {
						t.Fatalf("second crash at write %d (%s): boot: %v", at, point, err)
					}
				}
				if rec, err := DB_OPs.RecordedProducedBlock(); err != nil || rec != nil {
					t.Errorf("second crash at write %d (%s): record after boot: %+v, %v", at, point, rec, err)
				}
				if first == "after put sync-state:produced_block" {
					// Nothing of the block was applied: boot drops it, and the
					// height is proposed again with other transactions.
					if r := haltReason(t); r != "" || tip(t) != 1 {
						t.Errorf("second crash at write %d (%s): tip %d, halt %q; want the block dropped", at, point, tip(t), r)
					}
					other := makeBlock(t, 2, b1.BlockHash, otherTxs())
					mustProduce(t, other)
					n.stop()
					if err := acceptedByCleanNode(t, b1, other); err != nil {
						t.Errorf("second crash at write %d (%s): %v", at, point, err)
					}
					continue
				}
				if r := haltReason(t); r != "" || tip(t) != 2 {
					t.Errorf("second crash at write %d (%s): tip %d, halt %q; want the block finished", at, point, tip(t), r)
				}
				stored, err := DB_OPs.GetZKBlockByNumber(nil, 2)
				if err != nil {
					t.Fatal(err)
				}
				n.stop()
				if err := acceptedByCleanNode(t, b1, stored); err != nil {
					t.Errorf("second crash at write %d (%s): %v", at, point, err)
				}
			}
			t.Logf("%d second crash points, %d refused by ThebeDB as diverged", died, refused)
		})
	}
}

// The producer's block fails and is rolled back, and the node dies at every write
// on the way. After the restart it is halted, or its state holds nothing of the
// block and the next one is accepted by a clean node.
func TestProducerCrash_WhileRollingBack(t *testing.T) {
	defer BlockProcessing.SetGroupedApplyForTest(false, 0)() // one commit per tx, so there is a prefix to undo
	died, clean, halted, refused := 0, 0, 0, 0
	for at, done := 1, false; !done; at++ {
		for _, after := range []bool{false, true} {
			n := newGateNode(t)
			b1 := deployCounterBlock(t)
			mustProduce(t, b1)
			b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{
				callTx(acctB, acctA, 0, nil, big.NewInt(1000)),
				callTx(acctA, acctB, 1, nil, big.NewInt(5)),
				callTx(acctA, acctB, 0, nil, big.NewInt(5)), // stale nonce: fails the block
			})
			point, err := n.kill(at, after, func() error { return messaging.ProduceBlockForTest(b2) })
			if point == "" {
				done = true
				if err == nil {
					t.Fatal("premise: the block must fail")
				}
			} else {
				died++
				n.stop()
				if err := n.open(&killSwitch{}); err != nil {
					if isStoreDiverged(err) && point == "before log-commit" {
						refused++
						continue
					}
					t.Fatalf("write %d (%s): %v", at, point, err)
				}
				if err := boot(); err != nil {
					t.Fatalf("write %d (%s): boot: %v", at, point, err)
				}
			}
			next := makeBlock(t, 2, b1.BlockHash, otherTxs())
			err = messaging.ProduceBlockForTest(next)
			if r := haltReason(t); r != "" {
				if point == "" {
					t.Fatalf("a rollback that completed halted the producer: %s", r)
				}
				if !errors.Is(err, BlockProcessing.ErrApplyHalted) {
					t.Fatalf("write %d (%s): halted but the next block returned %v", at, point, err)
				}
				halted++
				n.stop()
				continue
			}
			if err != nil {
				t.Fatalf("write %d (%s): next block: %v", at, point, err)
			}
			clean++
			n.stop()
			if err := acceptedByCleanNode(t, b1, next); err != nil {
				t.Errorf("write %d (%s): %v", at, point, err)
			}
			if done {
				break
			}
		}
	}
	t.Logf("%d crash points: %d went on with a clean state, %d halted, %d refused by ThebeDB as diverged", died, clean-1, halted, refused)
}

// revertCode deploys a contract whose every call reverts.
const revertCode = "6005600c60003960056000f3" + "60006000fd"

// A block whose contract transaction succeeded cannot be rolled back any more. If
// a later attempt at it fails, the node halts, also when that attempt skips the
// transaction because an earlier attempt, or a run before a restart, completed it.
func TestContractApply_FailedRetryStillHalts(t *testing.T) {
	badFP := common.HexToHash("0xbad").Hex()
	for _, restart := range []bool{false, true} {
		name := "same process"
		if restart {
			name = "after a restart"
		}
		t.Run(name, func(t *testing.T) {
			runs := 0
			for at := 1; ; at++ {
				n := newGateNode(t)
				b1 := deployCounterBlock(t)
				mustApply(t)(b1)
				b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{callTx(acctA, contractAddr(acctA, 0), 1, nil, big.NewInt(1000))})
				point := ""
				if restart {
					point, _ = n.kill(at, true, func() error { _, err := applyBlockNoRecover(copyBlock(b2, "")); return err })
					n.stop()
					if err := n.open(&killSwitch{}); err != nil {
						if isStoreDiverged(err) && point == "before log-commit" {
							continue
						}
						t.Fatalf("write %d (%s): %v", at, point, err)
					}
					if err := boot(); err != nil {
						t.Fatal(err)
					}
				} else {
					*n.ks = killSwitch{Store: n.ks.Store, armed: true, at: at, fail: 1}
					_, _ = applyBlock(copyBlock(b2, badFP))
					point = n.ks.point
					n.ks.armed = false
				}
				if point == "" || strings.Contains(point, "block_processed") {
					n.stop()
					break
				}
				runs++
				_, _ = applyBlock(copyBlock(b2, badFP))
				_, _ = applyBlock(copyBlock(b2, badFP))
				if haltReason(t) == "" {
					t.Errorf("write %d (%s): the block failed with its contract state in place and the node did not halt", at, point)
				}
				n.stop()
			}
			if runs < 8 {
				t.Fatalf("premise: only %d runs", runs)
			}
			t.Logf("%d runs, all halted", runs)
		})
	}

	// A reverted contract tx leaves no contract state: its block does not halt.
	t.Run("reverted", func(t *testing.T) {
		code, _ := hex.DecodeString(revertCode)
		runs := 0
		for at := 1; ; at++ {
			n := newGateNode(t)
			b1 := makeBlock(t, 1, common.Hash{}, []config.Transaction{deployTx(acctA, 0, code)})
			mustApply(t)(b1)
			b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{callTx(acctA, contractAddr(acctA, 0), 1, nil, big.NewInt(0))})
			*n.ks = killSwitch{Store: n.ks.Store, armed: true, at: at, fail: 1}
			_, _ = applyBlock(copyBlock(b2, badFP))
			point := n.ks.point
			n.ks.armed = false
			_, err := applyBlock(copyBlock(b2, badFP))
			r := haltReason(t)
			n.stop()
			if point == "" {
				break
			}
			if point == "log-commit" {
				continue // the store latches as diverged and halts by itself
			}
			runs++
			if err == nil || r != "" {
				t.Errorf("write %d (%s): err %v, halt %q; want the mismatch and no halt", at, point, err, r)
			}
		}
		if runs == 0 {
			t.Fatal("premise: no write failed")
		}
		t.Logf("%d runs, none halted", runs)
	})
}

func applyBlockNoRecover(b *config.ZKBlock) (string, error) {
	return "", BlockProcessing.ProcessBlockTransactionsAndStore(context.Background(), b, nil, func() error { return nil })
}

// Another block's contract transaction is recorded but not written when this
// block, which already committed contract state, commits its last transfers. That
// is refused before any write, so the block is retried, not halted.
func TestContractApply_OtherBlockPendingAtFinalCommit(t *testing.T) {
	const redo = "sync-state:tx_apply_redo"
	counter := contractAddr(acctA, 0)

	// The record another block's failed transaction leaves behind.
	n := newGateNode(t)
	b1 := deployCounterBlock(t)
	mustApply(t)(b1)
	other := makeBlock(t, 2, b1.BlockHash, []config.Transaction{callTx(acctB, counter, 0, nil, big.NewInt(0))})
	*n.ks = killSwitch{Store: n.ks.Store, armed: true, at: 2, fail: 1 << 30}
	if _, err := applyBlock(copyBlock(other, "")); !errors.Is(err, DB_OPs.ErrContractApplyPending) {
		t.Fatalf("premise: %v", err)
	}
	pending, err := n.ks.Get([]byte(redo))
	if err != nil || len(pending) == 0 {
		t.Fatalf("premise: record %d bytes, %v", len(pending), err)
	}
	n.stop()

	n = newGateNode(t)
	defer n.stop()
	b1 = deployCounterBlock(t)
	mustApply(t)(b1)
	block := makeBlock(t, 2, b1.BlockHash, []config.Transaction{
		callTx(acctA, counter, 1, nil, big.NewInt(1000)),
		callTx(acctA, common.HexToAddress("0xcafe"), 2, nil, big.NewInt(3)),
	})
	// It appears right after this block's contract transaction ended its own.
	placed := false
	n.ks.wrote = func(key, value []byte) {
		if string(key) == redo && len(value) == 0 && !placed {
			placed = true
			if err := n.ks.Store.PutDerived(key, pending); err != nil {
				t.Error(err)
			}
		}
	}
	_, err = applyBlock(copyBlock(block, ""))
	if !placed || !errors.Is(err, DB_OPs.ErrContractApplyPending) {
		t.Fatalf("placed=%v err=%v; want ErrContractApplyPending", placed, err)
	}
	if r := haltReason(t); r != "" {
		t.Fatalf("halted instead of retrying: %s", r)
	}
	if _, err := applyBlock(copyBlock(block, "")); err != nil {
		t.Fatalf("applied again: %v", err)
	}
	if applied, err := DB_OPs.IsMarkerApplied(nil, DB_OPs.TxProcessedKey(other.Transactions[0].Hash.String())); err != nil || !applied {
		t.Fatalf("the other block's transaction was not completed: %v, %v", applied, err)
	}
}
