//go:build applygate

package BlockProcessing_test

// Crash recovery of the block-apply path, on a real store (Badger + Postgres).
//
// Each scenario is applied once on a clean store for reference. Then the same
// block is applied again and again on fresh stores, and the node "dies" at the
// first KV write, then the second, and so on until the block completes. After
// each death the store is reopened from disk, boot recovery runs, and the block
// is delivered again, as a restarted node would see it. The final state must be
// the reference state, byte for byte: every contract key, every account and the
// state fingerprint.
//
// One crash point is outside this package's control: ThebeDB commits an account
// to SQL and then to its KV log, and a death exactly between the two makes it
// refuse to open the store ("diverged"). The node then stays down until it is
// rebuilt; it never runs on wrong state. The test accepts that refusal there and
// nowhere else.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/core"
	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/internal/applygate"
	"gossipnode/messaging/BlockProcessing"
)

// counterCode deploys a contract whose every call reads three slots and writes
// each back increased (slot0 += 1, slot1 += 2, slot2 += 3), then logs slot0.
// Running a call twice therefore always shows in storage.
const counterCode = "6027600c60003960276000f3" +
	"600054600101600055" + "600154600201600155" + "600254600301600255" +
	"600054600052" + "60206000a0" + "00"

// errKilled is what the dead node's writes return; killed is the panic that
// stops the apply at the chosen write.
var errKilled = errors.New("node is dead")

// errWrite is one failed write on a node that stays up.
var errWrite = errors.New("injected write failure")

type killed struct{ point string }

// killSwitch is a KV store that dies at write number at (1-based). A write has
// two crash points: before it reaches the disk and after.
type killSwitch struct {
	kv.Store
	armed bool
	at    int
	after bool
	n     int
	dead  bool
	point string

	// fail > 0: from write number at on, that many writes return an error
	// and the node keeps running, instead of dying.
	fail int

	trace *[]string               // collects the name of every write
	wrote func(key, value []byte) // runs after every derived write
}

func (k *killSwitch) write(name string, fn func() error) error {
	if k.dead {
		return errKilled
	}
	if k.trace != nil {
		*k.trace = append(*k.trace, name)
	}
	if !k.armed {
		return fn()
	}
	k.n++
	if k.fail > 0 {
		if k.n >= k.at && k.n < k.at+k.fail {
			if k.point == "" {
				k.point = name
			}
			return errWrite
		}
		return fn()
	}
	if k.n != k.at {
		return fn()
	}
	if k.after {
		if err := fn(); err != nil {
			return err
		}
		k.point = "after " + name
	} else {
		k.point = "before " + name
	}
	k.dead = true
	panic(killed{k.point})
}

func keyName(key []byte) string {
	if len(key) > 48 {
		key = key[:48]
	}
	return string(key)
}

func (k *killSwitch) PutDerived(key, value []byte) error {
	err := k.write("put "+keyName(key), func() error { return k.Store.PutDerived(key, value) })
	if err == nil && k.wrote != nil {
		k.wrote(key, value)
	}
	return err
}

func (k *killSwitch) PutWorm(key, value []byte) error {
	return k.write("worm "+keyName(key), func() error { return k.Store.PutWorm(key, value) })
}

func (k *killSwitch) Append(r *core.CanonicalRecord) (uint64, error) {
	var seq uint64
	err := k.write("append", func() (e error) { seq, e = k.Store.Append(r); return e })
	return seq, err
}

func (k *killSwitch) BeginAppend(r *core.CanonicalRecord) (kv.KVTx, error) {
	if k.dead {
		return nil, errKilled
	}
	tx, err := k.Store.BeginAppend(r)
	if err != nil {
		return nil, err
	}
	return &killTx{KVTx: tx, k: k}, nil
}

// killTx is the KV half of ThebeDB's two-store commit: its Commit runs after
// the SQL commit, so "before log-commit" leaves SQL ahead of the KV log.
type killTx struct {
	kv.KVTx
	k *killSwitch
}

func (x *killTx) Commit() error { return x.k.write("log-commit", x.KVTx.Commit) }

// applyBlock applies b and reports the point at which the node died ("" when it
// did not).
func applyBlock(b *config.ZKBlock) (point string, err error) {
	defer func() {
		if r := recover(); r != nil {
			k, ok := r.(killed)
			if !ok {
				panic(r)
			}
			point = k.point
		}
	}()
	err = BlockProcessing.ProcessBlockTransactionsAndStore(context.Background(), b, nil, func() error { return nil })
	return "", err
}

func copyBlock(b *config.ZKBlock, fingerprint string) *config.ZKBlock {
	cp := *b
	cp.StateFingerprint = fingerprint
	return &cp
}

// localTime is the wall-clock time a storage slot's metadata records. It is
// local to the node and not part of the state fingerprint.
var localTime = regexp.MustCompile(`("updated_at":)\d+`)

// dumpState renders every contract key, every stored event log and the listed
// accounts.
func dumpState(t *testing.T, store kv.Store, accounts []common.Address) string {
	t.Helper()
	var sb strings.Builder
	for _, prefix := range []string{"contract:", "evmlog:"} {
		if err := store.ScanPrefix([]byte(prefix), func(k, v []byte) error {
			fmt.Fprintf(&sb, "%s=%s\n", k, localTime.ReplaceAll(v, []byte("$1")))
			return nil
		}); err != nil {
			t.Fatalf("scan %s: %v", prefix, err)
		}
	}
	for _, a := range accounts {
		d, err := DB_OPs.GetAccount(nil, a)
		if err != nil {
			fmt.Fprintf(&sb, "%s: %v\n", a.Hex(), DB_OPs.IsNotFound(err))
			continue
		}
		fmt.Fprintf(&sb, "%s: bal=%s nonce=%d sent=%d art=%d type=%s\n", a.Hex(), d.Balance, d.TxNonce, d.TxCountSent, d.Nonce, d.AccountType)
	}
	return sb.String()
}

type crashScenario struct {
	name string
	// setup blocks are applied before the kill switch is armed; the last block
	// built is the one the node dies in.
	build func(t *testing.T, apply func(*config.ZKBlock)) *config.ZKBlock
}

func counterScenarios(t *testing.T) []crashScenario {
	code, err := hex.DecodeString(counterCode)
	if err != nil {
		t.Fatal(err)
	}
	counter := contractAddr(acctA, 0)
	deploy := func(t *testing.T) *config.ZKBlock {
		return makeBlock(t, 1, common.Hash{}, []config.Transaction{deployTx(acctA, 0, code)})
	}
	return []crashScenario{
		{"deploy", func(t *testing.T, _ func(*config.ZKBlock)) *config.ZKBlock { return deploy(t) }},
		{"call_with_value", func(t *testing.T, apply func(*config.ZKBlock)) *config.ZKBlock {
			b1 := deploy(t)
			apply(b1)
			return makeBlock(t, 2, b1.BlockHash, []config.Transaction{callTx(acctA, counter, 1, nil, big.NewInt(1000))})
		}},
		{"mixed_block", func(t *testing.T, apply func(*config.ZKBlock)) *config.ZKBlock {
			b1 := deploy(t)
			apply(b1)
			return makeBlock(t, 2, b1.BlockHash, []config.Transaction{
				callTx(acctB, acctA, 0, nil, big.NewInt(7)),
				callTx(acctA, counter, 1, nil, big.NewInt(1000)),
				callTx(acctB, counter, 1, nil, big.NewInt(5)),
				callTx(acctA, acctB, 2, nil, big.NewInt(9)),
			})
		}},
	}
}

func mustApply(t *testing.T) func(*config.ZKBlock) {
	return func(b *config.ZKBlock) {
		t.Helper()
		if _, err := applyBlock(b); err != nil {
			t.Fatalf("apply setup block %d: %v", b.BlockNumber, err)
		}
	}
}

// isStoreDiverged reports ThebeDB's refusal to open a store whose SQL commit
// landed without its KV log commit. The node stops there by design and must be
// rebuilt (docs/block-apply-halt.md, "Store diverged").
func isStoreDiverged(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "diverged")
}

func TestCrashRecovery_EveryWrite(t *testing.T) {
	watched := []common.Address{acctA, acctB, contractAddr(acctA, 0)}
	for _, sc := range counterScenarios(t) {
		// Reference: the same blocks on a store that never dies.
		refStore := &killSwitch{}
		wrap := func(k *killSwitch) func(kv.Store) kv.Store {
			return func(s kv.Store) kv.Store { k.Store = s; return k }
		}
		BlockProcessing.ResetForRestartTest()
		closeRef, err := applygate.OpenHandle(t, t.TempDir(), applygate.FreshPGDatabase(t), wrap(refStore))
		if err != nil {
			t.Fatal(err)
		}
		seedGenesis(t)
		ref := sc.build(t, mustApply(t))
		if _, err := applyBlock(ref); err != nil {
			t.Fatalf("%s: reference apply: %v", sc.name, err)
		}
		want := dumpState(t, refStore.Store, watched)
		closeRef()

		for _, role := range []string{"validator", "producer"} {
			t.Run(sc.name+"/"+role, func(t *testing.T) {
				died, rebuilt, wrong := 0, 0, 0
				for at, done := 1, false; !done; at++ {
					for _, after := range []bool{false, true} {
						dir, dsn := t.TempDir(), applygate.FreshPGDatabase(t)
						ks := &killSwitch{at: at, after: after}
						BlockProcessing.ResetForRestartTest()
						closeNode, err := applygate.OpenHandle(t, dir, dsn, wrap(ks))
						if err != nil {
							t.Fatal(err)
						}
						seedGenesis(t)
						block := sc.build(t, mustApply(t))
						// A producer applies its own block unstamped; a
						// validator compares with the carried fingerprint.
						carried := ref.StateFingerprint
						if role == "producer" {
							carried = ""
						}
						ks.armed = true
						bad := false
						point, err := applyBlock(copyBlock(block, carried))
						closeNode()
						if point == "" {
							if err != nil {
								t.Fatalf("apply without a crash failed: %v", err)
							}
							done = true
							break
						}
						died++

						// Restart on the same disks.
						BlockProcessing.ResetForRestartTest()
						// The plain store, not a wrapped one: ThebeDB's check
						// for a diverged store needs methods a wrapper hides.
						var store kv.Store
						closeNode, err = applygate.OpenHandle(t, dir, dsn, func(s kv.Store) kv.Store { store = s; return s })
						if isStoreDiverged(err) {
							if point != "before log-commit" {
								t.Errorf("write %d (%s): store refused to open: %v", at, point, err)
							}
							rebuilt++
							continue
						}
						if err != nil {
							t.Fatalf("write %d (%s): reopen: %v", at, point, err)
						}
						if _, err := DB_OPs.RecoverPendingTxApply(); err != nil {
							t.Errorf("write %d (%s): boot recovery: %v", at, point, err)
							closeNode()
							continue
						}
						again := copyBlock(block, carried)
						if _, err := applyBlock(again); err != nil {
							bad = true
							t.Errorf("write %d (%s): block delivered again: %v", at, point, err)
						} else if again.StateFingerprint != "" && again.StateFingerprint != ref.StateFingerprint {
							// "" only when the block was already marked
							// complete, so it was skipped unstamped.
							bad = true
							t.Errorf("write %d (%s): stamped fingerprint differs from the network's", at, point)
						}
						if got := dumpState(t, store, watched); got != want {
							bad = true
							t.Errorf("write %d (%s): state differs from a node that never crashed\ngot:\n%s\nwant:\n%s", at, point, got, want)
						}
						closeNode()
						if bad {
							wrong++
						}
					}
				}
				if died == 0 {
					t.Fatal("the kill switch never fired")
				}
				t.Logf("%d crash points: %d recovered to the reference state, %d wrong, %d refused by ThebeDB as diverged", died, died-rebuilt-wrong, wrong, rebuilt)
			})
		}
	}
}

// A write that fails while the node keeps running: the block is delivered again
// to the SAME process. Nothing may be executed twice and nothing may be lost.
// Failures of the contract tx's own record or contract state must heal without a
// halt; a store ThebeDB latched as diverged halts, as before.
func TestContractApply_WriteFailsNodeKeepsRunning(t *testing.T) {
	watched := []common.Address{acctA, acctB, contractAddr(acctA, 0)}
	for _, sc := range counterScenarios(t)[:2] {
		for _, failures := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s/%d_failures", sc.name, failures), func(t *testing.T) {
				run := func(ks *killSwitch) (string, string) {
					BlockProcessing.ResetForRestartTest()
					closeNode, err := applygate.OpenHandle(t, t.TempDir(), applygate.FreshPGDatabase(t),
						func(s kv.Store) kv.Store { ks.Store = s; return ks })
					if err != nil {
						t.Fatal(err)
					}
					defer closeNode()
					seedGenesis(t)
					block := sc.build(t, mustApply(t))
					ks.armed = true
					_, first := applyBlock(copyBlock(block, ""))
					for i := 0; i < 5 && first != nil; i++ {
						_, first = applyBlock(copyBlock(block, ""))
					}
					halted, err := BlockProcessing.ApplyHaltReason()
					if err != nil {
						t.Fatal(err)
					}
					if halted == "" && first != nil {
						t.Errorf("write %d (%s): block never applied: %v", ks.at, ks.point, first)
					}
					// Event logs are best-effort: not compared here.
					state := dumpState(t, ks.Store, watched)
					var keep []string
					for _, l := range strings.Split(state, "\n") {
						if !strings.HasPrefix(l, "evmlog:") {
							keep = append(keep, l)
						}
					}
					return strings.Join(keep, "\n"), halted
				}
				want, _ := run(&killSwitch{})
				healed, halts := 0, 0
				for at := 1; ; at++ {
					ks := &killSwitch{at: at, fail: failures}
					got, halted := run(ks)
					if ks.point == "" {
						break
					}
					if halted != "" {
						halts++
						if ks.point != "log-commit" {
							t.Errorf("write %d (%s): node halted: %s", at, ks.point, halted)
						}
						continue
					}
					healed++
					if got != want {
						t.Errorf("write %d (%s): state differs\ngot:\n%s\nwant:\n%s", at, ks.point, got, want)
					}
				}
				t.Logf("%d write failures healed, %d halted (store diverged)", healed, halts)
			})
		}
	}
}
