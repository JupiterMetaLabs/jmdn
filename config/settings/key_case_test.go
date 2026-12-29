package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Without the case check, viper lower-cases keys as it reads the file, so of
// two keys that differ only in letter case one replaces the other whole: a
// correct consensus section next to a "Consensus:" one runs its heights at 0.
// Load must refuse such a file, naming both keys and where they are.
func TestLoad_RefusesKeysDifferingOnlyInCase(t *testing.T) {
	const heights = "consensus:\n  header_binding_from_height: 24800\n  compact_certificate_from_height: 22500\n"
	for _, c := range []struct{ name, body, keys, where string }{
		{"section, upper second", heights + "Consensus:\n  max_validators: 7\n", `"Consensus" and "consensus"`, "at the top level"},
		{"section, upper first", "Consensus:\n  max_validators: 7\n" + heights, `"Consensus" and "consensus"`, "at the top level"},
		{"section, same height", heights + "Consensus:\n  header_binding_from_height: 24800\n", `"Consensus" and "consensus"`, "at the top level"},
		{"section, all upper", heights + "CONSENSUS:\n  header_binding_from_height: 24800\n", `"CONSENSUS" and "consensus"`, "at the top level"},
		{"leaf, upper second", heights + "  Header_Binding_From_Height: 5\n", `"Header_Binding_From_Height" and "header_binding_from_height"`, "under consensus"},
		{"leaf, upper first", "consensus:\n  HEADER_BINDING_FROM_HEIGHT: 24800\n  header_binding_from_height: 24800\n", `"HEADER_BINDING_FROM_HEIGHT" and "header_binding_from_height"`, "under consensus"},
		{"dotted keys", "consensus.header_binding_from_height: 24800\nConsensus.Header_Binding_From_Height: 1\n", `"Consensus.Header_Binding_From_Height" and "consensus.header_binding_from_height"`, "at the top level"},
		{"deeper", "security:\n  services:\n    explorer_api:\n      tls: true\n    Explorer_API:\n      tls: false\n", `"Explorer_API" and "explorer_api"`, "under security.services"},
		{"under a mixed-case parent", "Security:\n  Services:\n    a:\n      tls: true\n    A:\n      tls: false\n", `"A" and "a"`, "under Security.Services"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := loadErrFromTempConfig(t, c.body)
			if err == nil {
				t.Fatal("Load accepted keys that differ only in letter case")
			}
			for _, s := range []string{"config file ", "jmdn.yaml: ", "keys " + c.keys + " " + c.where + " differ only in letter case", "merge them into one"} {
				if !strings.Contains(err.Error(), s) {
					t.Fatalf("error %q does not contain %q", err, s)
				}
			}
			if w := LoadWarnings(); len(w) != 0 {
				t.Fatalf("warnings after a refused Load: %q", w)
			}
		})
	}
	// One spelling per key, whatever its case, loads.
	for name, body := range map[string]string{
		"one mixed-case section": "Consensus:\n  Header_Binding_From_Height: 24800\n",
		"nested and dotted":      "consensus:\n  compact_certificate_from_height: 22500\nconsensus.header_binding_from_height: 24800\n",
		"similar names":          "consensus:\n  header_binding_from_height: 24800\nconsensus2: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := loadFromTempConfig(t, body).Consensus.HeaderBindingFromHeight; got != 24800 {
				t.Fatalf("header_binding_from_height=%d, want 24800", got)
			}
		})
	}
}

// checkKeyCase also walks lists of maps and maps with non-string keys, both of
// which viper lower-cases too, and reports nothing for a file without
// duplicates.
func TestCheckKeyCase(t *testing.T) {
	for name, c := range map[string]struct {
		node any
		want string
	}{
		"nil":            {nil, ""},
		"scalar":         {5, ""},
		"no duplicates":  {map[string]any{"a": map[string]any{"b": 1, "c": 2}, "d": []any{1, "x"}}, ""},
		"list of maps":   {map[string]any{"peers": []any{map[string]any{"id": 1}, map[string]any{"ID": 1, "id": 2}}}, `keys "ID" and "id" under peers[1]`},
		"non-string key": {map[string]any{"s": map[any]any{1: "x", "Name": 1, "name": 2}}, `keys "Name" and "name" under s`},
		"top level":      {map[string]any{"Node": 1, "node": 2}, `keys "Node" and "node" at the top level`},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkKeyCase(c.node, "")
			if c.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want an error containing %q, got %v", c.want, err)
			}
		})
	}
}

// The shipped configs must pass the case check.
func TestCheckKeyCase_ShippedConfigs(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "jmdn*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no shipped jmdn*.yaml found: %v", err)
	}
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			t.Fatal(err)
		}
		raw, err := readConfigFile(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if err := checkKeyCase(raw, ""); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
}
