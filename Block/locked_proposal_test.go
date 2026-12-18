package Block

import (
	"reflect"
	"testing"

	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

// fillAll sets every field of b to a non-zero value derived from seed.
func fillAll(t *testing.T, b *config.ZKBlock, seed byte) {
	t.Helper()
	v := reflect.ValueOf(b).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString(string(rune('a' + seed)))
		case reflect.Uint64, reflect.Uint32:
			f.SetUint(uint64(seed) + 1)
		case reflect.Int64:
			f.SetInt(int64(seed) + 1)
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), int(seed), int(seed)))
			if f.Type().Elem().Kind() == reflect.Uint8 || f.Type().Elem().Kind() == reflect.Uint32 {
				f.Index(0).SetUint(uint64(seed) + 1)
			}
		case reflect.Array:
			f.Index(0).SetUint(uint64(seed) + 1)
		case reflect.Pointer:
			p := reflect.New(f.Type().Elem())
			if p.Elem().Kind() == reflect.Array {
				p.Elem().Index(0).SetUint(uint64(seed) + 1)
			}
			f.Set(p)
		default:
			t.Fatalf("field %s: kind %s not covered by the test", v.Type().Field(i).Name, f.Kind())
		}
	}
}

func TestAdoptLockedBlock(t *testing.T) {
	// Handover §9 Q1 (W2 item 7): a re-proposal keeps every consensus field of
	// the locked proposal (slot, reveals, parent certificate, fee split,
	// committee anchor, VDF proof) and changes only the period, which the
	// caller sets together with the consensus hash. Only fields that are not
	// proposal fields are cleared; everything else comes from the locked
	// block unchanged.
	cleared := map[string]bool{
		"ConsensusHash": true, "CommitteeCertificate": true, "StateFingerprint": true,
		"CommitteePi": true,
	}
	var submitted, locked config.ZKBlock
	fillAll(t, &submitted, 1)
	fillAll(t, &locked, 2)
	locked.BlockHash = common.HexToHash("0x0b")
	want := locked

	adoptLockedBlock(&submitted, &locked)

	got := reflect.ValueOf(submitted)
	exp := reflect.ValueOf(want)
	for i := 0; i < got.NumField(); i++ {
		name := got.Type().Field(i).Name
		if cleared[name] {
			if !got.Field(i).IsZero() {
				t.Errorf("%s must be cleared for the new round, got %v", name, got.Field(i).Interface())
			}
			continue
		}
		if !reflect.DeepEqual(got.Field(i).Interface(), exp.Field(i).Interface()) {
			t.Errorf("%s must come from the locked block: got %v want %v", name, got.Field(i).Interface(), exp.Field(i).Interface())
		}
	}
	if !reflect.DeepEqual(locked, want) {
		t.Error("the locked block itself must not be modified")
	}
}
