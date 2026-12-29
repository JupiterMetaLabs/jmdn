package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Without the duplicate check, viper keeps only one of two keys that set the
// same setting: of two letter cases the upper-case one replaces the other
// whole (a correct consensus section next to a "Consensus:" one runs its
// heights at 0), and of a nested and a dotted spelling it reads one value.
// Load must refuse such a file, naming both keys, where they are, and the
// setting.
func TestLoad_RefusesDuplicateSettings(t *testing.T) {
	const heights = "consensus:\n  header_binding_from_height: 24800\n  compact_certificate_from_height: 22500\n"
	top := func(k string) string { return `"` + k + `" (at the top level)` }
	under := func(k, at string) string { return `"` + k + `" (under ` + at + `)` }
	for _, c := range []struct{ name, body, first, second, setting string }{
		// Letter case.
		{"section, upper second", heights + "Consensus:\n  max_validators: 7\n", top("Consensus"), top("consensus"), "consensus"},
		{"section, upper first", "Consensus:\n  max_validators: 7\n" + heights, top("Consensus"), top("consensus"), "consensus"},
		{"section, same height", heights + "Consensus:\n  header_binding_from_height: 24800\n", top("Consensus"), top("consensus"), "consensus"},
		{"section, all upper", heights + "CONSENSUS:\n  header_binding_from_height: 24800\n", top("CONSENSUS"), top("consensus"), "consensus"},
		{"leaf, upper second", heights + "  Header_Binding_From_Height: 5\n", under("Header_Binding_From_Height", "consensus"), under("header_binding_from_height", "consensus"), "consensus.header_binding_from_height"},
		{"leaf, upper first", "consensus:\n  HEADER_BINDING_FROM_HEIGHT: 24800\n  header_binding_from_height: 24800\n", under("HEADER_BINDING_FROM_HEIGHT", "consensus"), under("header_binding_from_height", "consensus"), "consensus.header_binding_from_height"},
		{"dotted keys", "consensus.header_binding_from_height: 24800\nConsensus.Header_Binding_From_Height: 1\n", top("Consensus.Header_Binding_From_Height"), top("consensus.header_binding_from_height"), "consensus.header_binding_from_height"},
		{"deeper", "security:\n  services:\n    explorer_api:\n      tls: true\n    Explorer_API:\n      tls: false\n", under("Explorer_API", "security.services"), under("explorer_api", "security.services"), "security.services.explorer_api"},
		{"under a mixed-case parent", "Security:\n  Services:\n    a:\n      tls: true\n    A:\n      tls: false\n", under("A", "Security.Services"), under("a", "Security.Services"), "security.services.a"},
		// Nested and dotted.
		{"nested then dotted, other value", heights + "consensus.header_binding_from_height: 1\n", under("header_binding_from_height", "consensus"), top("consensus.header_binding_from_height"), "consensus.header_binding_from_height"},
		{"dotted then nested, other value", "consensus.header_binding_from_height: 1\n" + heights, under("header_binding_from_height", "consensus"), top("consensus.header_binding_from_height"), "consensus.header_binding_from_height"},
		{"nested and dotted, same value", heights + "consensus.header_binding_from_height: 24800\n", under("header_binding_from_height", "consensus"), top("consensus.header_binding_from_height"), "consensus.header_binding_from_height"},
		{"dotted upper-case, nested", heights + "Consensus.Header_Binding_From_Height: 24800\n", top("Consensus.Header_Binding_From_Height"), under("header_binding_from_height", "consensus"), "consensus.header_binding_from_height"},
		{"dotted inside a section", "security:\n  services.explorer_api.tls: true\n  services:\n    explorer_api:\n      tls: true\n", under("tls", "security.services.explorer_api"), under("services.explorer_api.tls", "security"), "security.services.explorer_api.tls"},
		{"deep dotted at the top level", "security.services.explorer_api.tls: false\nsecurity:\n  services:\n    explorer_api:\n      tls: true\n", under("tls", "security.services.explorer_api"), top("security.services.explorer_api.tls"), "security.services.explorer_api.tls"},
		{"section and a dotted value", "consensus:\n  flags:\n    enforce_block_linkage: true\nconsensus.flags: 5\n", under("flags", "consensus"), top("consensus.flags"), "consensus.flags"},
		{"dotted section and nested, same leaf", "consensus:\n  flags:\n    committee_v2: false\nconsensus.flags:\n  committee_v2: true\n", under("committee_v2", "consensus.flags"), under("committee_v2", `"consensus.flags"`), "consensus.flags.committee_v2"},
		{"dotted section and nested, same leaf deeper", "a:\n  b:\n    c:\n      d: 1\na.b:\n  c:\n    d: 2\n", under("d", "a.b.c"), under("d", `"a.b".c`), "a.b.c.d"},
		{"two dotted spellings", "consensus.flags.enforce_block_linkage: true\nconsensus:\n  flags.enforce_block_linkage: false\n", under("flags.enforce_block_linkage", "consensus"), top("consensus.flags.enforce_block_linkage"), "consensus.flags.enforce_block_linkage"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := loadErrFromTempConfig(t, c.body)
			if err == nil {
				t.Fatal("Load accepted one setting written twice")
			}
			for _, s := range []string{"config file ", "jmdn.yaml: ", "keys " + c.first + " and " + c.second + " both set " + c.setting + ";", "merge them into one"} {
				if !strings.Contains(err.Error(), s) {
					t.Fatalf("error %q does not contain %q", err, s)
				}
			}
			if w := LoadWarnings(); len(w) != 0 {
				t.Fatalf("warnings after a refused Load: %q", w)
			}
		})
	}
	// One spelling per setting, whatever its case or form, loads.
	for name, body := range map[string]string{
		"one mixed-case section":            "Consensus:\n  Header_Binding_From_Height: 24800\n",
		"nested and dotted, other settings": "consensus:\n  compact_certificate_from_height: 22500\nconsensus.header_binding_from_height: 24800\n",
		"similar names":                     "consensus:\n  header_binding_from_height: 24800\nconsensus2: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := loadFromTempConfig(t, body).Consensus.HeaderBindingFromHeight; got != 24800 {
				t.Fatalf("header_binding_from_height=%d, want 24800", got)
			}
		})
	}
	// Two sections of one setting in different mappings (a dotted
	// consensus.flags: {...} beside the nested one) with distinct settings
	// below them: viper reads both, in either order.
	for name, body := range map[string]string{
		"dotted section after":  "consensus:\n  flags:\n    committee_v2: false\nconsensus.flags:\n  enforce_block_linkage: false\n",
		"dotted section first":  "consensus.flags:\n  enforce_block_linkage: false\nconsensus:\n  flags:\n    committee_v2: false\n",
		"dotted, other case":    "Consensus.Flags:\n  enforce_block_linkage: false\nconsensus:\n  flags:\n    committee_v2: false\n",
		"dotted inside section": "consensus:\n  flags:\n    committee_v2: false\n  flags.x: {}\nconsensus.flags:\n  enforce_block_linkage: false\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfg := loadFromTempConfig(t, body)
			if cfg.Consensus.Flags.CommitteeV2 || cfg.Consensus.Flags.EnforceBlockLinkage {
				t.Fatalf("flags %+v, want committee_v2 and enforce_block_linkage both false", cfg.Consensus.Flags)
			}
		})
	}
	t.Run("empty dotted section", func(t *testing.T) {
		cfg := loadFromTempConfig(t, "consensus:\n  flags:\n    committee_v2: false\nconsensus.flags: {}\n")
		if cfg.Consensus.Flags.CommitteeV2 {
			t.Fatalf("flags %+v, want committee_v2 false", cfg.Consensus.Flags)
		}
	})
	// A dotted setting below a nested section is a distinct setting: both load.
	t.Run("dotted deeper than a section", func(t *testing.T) {
		cfg := loadFromTempConfig(t, "consensus:\n  flags:\n    committee_v2: false\nconsensus.flags.enforce_block_linkage: false\n")
		if cfg.Consensus.Flags.CommitteeV2 || cfg.Consensus.Flags.EnforceBlockLinkage {
			t.Fatalf("flags %+v, want committee_v2 and enforce_block_linkage both false", cfg.Consensus.Flags)
		}
	})
}

// checkDuplicateSettings also walks lists of maps and maps with non-string
// keys, both of which viper lower-cases too, and reports nothing for a file
// without duplicates.
func TestCheckDuplicateSettings(t *testing.T) {
	for name, c := range map[string]struct {
		node map[string]any
		want string
	}{
		"nil":                        {nil, ""},
		"no duplicates":              {map[string]any{"a": map[string]any{"b": 1, "c": 2}, "a.d": 3, "d": []any{1, "x"}}, ""},
		"list of maps":               {map[string]any{"peers": []any{map[string]any{"id": 1}, map[string]any{"ID": 1, "id": 2}}}, `keys "ID" (under peers[1]) and "id" (under peers[1]) both set peers[1].id`},
		"list, dotted":               {map[string]any{"peers": []any{map[string]any{"a": map[string]any{"b": 1}, "a.b": 2}}}, `keys "b" (under peers[0].a) and "a.b" (under peers[0]) both set peers[0].a.b`},
		"non-string key":             {map[string]any{"s": map[any]any{1: "x", "Name": 1, "name": 2}}, `keys "Name" (under s) and "name" (under s) both set s.name`},
		"top level":                  {map[string]any{"Node": 1, "node": 2}, `keys "Node" (at the top level) and "node" (at the top level) both set node`},
		"dotted and section":         {map[string]any{"a": map[string]any{"b": 1}, "a.b": 1}, `keys "b" (under a) and "a.b" (at the top level) both set a.b`},
		"two sections, distinct":     {map[string]any{"a": map[string]any{"b": map[string]any{"c": 1}}, "a.b": map[string]any{"d": 2}}, ""},
		"two sections, same leaf":    {map[string]any{"a": map[string]any{"b": map[string]any{"c": 1}}, "a.b": map[string]any{"c": 2}}, `keys "c" (under a.b) and "c" (under "a.b") both set a.b.c`},
		"case sections, one mapping": {map[string]any{"a": map[string]any{"x": 1}, "A": map[string]any{"y": 2}}, `keys "A" (at the top level) and "a" (at the top level) both set a`},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkDuplicateSettings(c.node)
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

// The shipped configs must pass the duplicate check.
func TestCheckDuplicateSettings_ShippedConfigs(t *testing.T) {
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
		if err := checkDuplicateSettings(raw); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
}
