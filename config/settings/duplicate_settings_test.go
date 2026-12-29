package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// dupHeights is a correct consensus section the duplicate cases build on.
const dupHeights = "consensus:\n  header_binding_from_height: 24800\n  compact_certificate_from_height: 22500\n"

func topKey(k string) string       { return `"` + k + `" (at the top level)` }
func underKey(k, at string) string { return `"` + k + `" (under ` + at + `)` }

// duplicateRefusals are files that set one setting twice. Without the check,
// viper keeps only one of the two keys: of two letter cases in one mapping the
// upper-case one replaces the other whole (a correct consensus section next to
// a "Consensus:" one runs its heights at 0), and of a nested and a dotted
// spelling it reads one value.
var duplicateRefusals = []struct{ name, body, first, second, setting string }{
	// Letter case.
	{"section, upper second", dupHeights + "Consensus:\n  max_validators: 7\n", topKey("Consensus"), topKey("consensus"), "consensus"},
	{"section, upper first", "Consensus:\n  max_validators: 7\n" + dupHeights, topKey("Consensus"), topKey("consensus"), "consensus"},
	{"section, same height", dupHeights + "Consensus:\n  header_binding_from_height: 24800\n", topKey("Consensus"), topKey("consensus"), "consensus"},
	{"section, all upper", dupHeights + "CONSENSUS:\n  header_binding_from_height: 24800\n", topKey("CONSENSUS"), topKey("consensus"), "consensus"},
	{"leaf, upper second", dupHeights + "  Header_Binding_From_Height: 5\n", underKey("Header_Binding_From_Height", "consensus"), underKey("header_binding_from_height", "consensus"), "consensus.header_binding_from_height"},
	{"leaf, upper first", "consensus:\n  HEADER_BINDING_FROM_HEIGHT: 24800\n  header_binding_from_height: 24800\n", underKey("HEADER_BINDING_FROM_HEIGHT", "consensus"), underKey("header_binding_from_height", "consensus"), "consensus.header_binding_from_height"},
	{"dotted keys", "consensus.header_binding_from_height: 24800\nConsensus.Header_Binding_From_Height: 1\n", topKey("Consensus.Header_Binding_From_Height"), topKey("consensus.header_binding_from_height"), "consensus.header_binding_from_height"},
	{"deeper", "security:\n  services:\n    explorer_api:\n      tls: true\n    Explorer_API:\n      tls: false\n", underKey("Explorer_API", "security.services"), underKey("explorer_api", "security.services"), "security.services.explorer_api"},
	{"under a mixed-case parent", "Security:\n  Services:\n    a:\n      tls: true\n    A:\n      tls: false\n", underKey("A", "Security.Services"), underKey("a", "Security.Services"), "security.services.a"},
	// Nested and dotted.
	{"nested then dotted, other value", dupHeights + "consensus.header_binding_from_height: 1\n", underKey("header_binding_from_height", "consensus"), topKey("consensus.header_binding_from_height"), "consensus.header_binding_from_height"},
	{"dotted then nested, other value", "consensus.header_binding_from_height: 1\n" + dupHeights, underKey("header_binding_from_height", "consensus"), topKey("consensus.header_binding_from_height"), "consensus.header_binding_from_height"},
	{"nested and dotted, same value", dupHeights + "consensus.header_binding_from_height: 24800\n", underKey("header_binding_from_height", "consensus"), topKey("consensus.header_binding_from_height"), "consensus.header_binding_from_height"},
	{"dotted upper-case, nested", dupHeights + "Consensus.Header_Binding_From_Height: 24800\n", topKey("Consensus.Header_Binding_From_Height"), underKey("header_binding_from_height", "consensus"), "consensus.header_binding_from_height"},
	{"dotted inside a section", "security:\n  services.explorer_api.tls: true\n  services:\n    explorer_api:\n      tls: true\n", underKey("tls", "security.services.explorer_api"), underKey("services.explorer_api.tls", "security"), "security.services.explorer_api.tls"},
	{"deep dotted at the top level", "security.services.explorer_api.tls: false\nsecurity:\n  services:\n    explorer_api:\n      tls: true\n", underKey("tls", "security.services.explorer_api"), topKey("security.services.explorer_api.tls"), "security.services.explorer_api.tls"},
	{"section and a dotted value", "consensus:\n  flags:\n    enforce_block_linkage: true\nconsensus.flags: 5\n", underKey("flags", "consensus"), topKey("consensus.flags"), "consensus.flags"},
	{"dotted section and nested, same leaf", "consensus:\n  flags:\n    committee_v2: false\nconsensus.flags:\n  committee_v2: true\n", underKey("committee_v2", "consensus.flags"), underKey("committee_v2", `"consensus.flags"`), "consensus.flags.committee_v2"},
	{"dotted section and nested, same leaf deeper", "a:\n  b:\n    c:\n      d: 1\na.b:\n  c:\n    d: 2\n", underKey("d", "a.b.c"), underKey("d", `"a.b".c`), "a.b.c.d"},
	{"two dotted spellings", "consensus.flags.enforce_block_linkage: true\nconsensus:\n  flags.enforce_block_linkage: false\n", underKey("flags.enforce_block_linkage", "consensus"), topKey("consensus.flags.enforce_block_linkage"), "consensus.flags.enforce_block_linkage"},
	// One section in two letter cases inside one mapping, when the setting
	// was first seen from another mapping (PP-421e8d): viper keeps one of the
	// two, so a value written in the other is lost.
	{"case sections in one mapping, after a nested one", "consensus:\n  flags:\n    committee_v2: true\nconsensus.Flags:\n  enforce_block_linkage: false\nconsensus.flags:\n  enforce_body_binding: false\n", topKey("consensus.Flags"), topKey("consensus.flags"), "consensus.flags"},
	{"case sections in one mapping, after a dotted one", "Consensus.flags:\n  agg_cert: false\nconsensus:\n  Flags:\n    enforce_block_linkage: false\n  flags:\n    enforce_body_binding: false\n", underKey("Flags", "consensus"), underKey("flags", "consensus"), "consensus.flags"},
	{"case sections in one mapping, deeper", "security:\n  services:\n    explorer_api:\n      tls: true\nsecurity.Services:\n  cli_admin:\n    rate_limit: 7\nsecurity.services:\n  did_service:\n    rate_limit: 9\n", topKey("security.Services"), topKey("security.services"), "security.services"},
	// A null or scalar key for a section beside a dotted key below it
	// (PP-a373e6): viper reads the null or scalar over the dotted value on
	// about half of the starts.
	{"empty section, dotted child", "consensus:\n  # header_binding_from_height: 24800\nconsensus.header_binding_from_height: 24800\n", topKey("consensus"), topKey("consensus.header_binding_from_height"), "consensus"},
	{"null section, dotted child", "consensus: ~\nconsensus.header_binding_from_height: 24800\n", topKey("consensus"), topKey("consensus.header_binding_from_height"), "consensus"},
	{"scalar section, dotted child", "consensus: 5\nconsensus.header_binding_from_height: 24800\n", topKey("consensus"), topKey("consensus.header_binding_from_height"), "consensus"},
	{"dotted child first, null section", "Consensus.Header_Binding_From_Height: 24800\nconsensus:\n", topKey("Consensus.Header_Binding_From_Height"), topKey("consensus"), "consensus"},
	{"null subsection, deeper dotted child", "security:\n  services: ~\nsecurity.services.cli_admin.rate_limit: 7\n", underKey("services", "security"), topKey("security.services.cli_admin.rate_limit"), "security.services"},
	{"null section, dotted child in one mapping", "consensus:\n  flags:\n  flags.committee_v2: false\n", underKey("flags", "consensus"), underKey("flags.committee_v2", "consensus"), "consensus.flags"},
	{"all seven heights dotted beside an empty section", "consensus:\nconsensus.contract_value_rules_height: 29050\nconsensus.tx_gas_rules_height: 0\nconsensus.header_binding_from_height: 24800\nconsensus.compact_certificate_from_height: 22500\nconsensus.period_cap_raise_from_height: 22464\nconsensus.evm_unstamped_account_revert_height: 22464\nconsensus.reward_split_from_height: 0\n", topKey("consensus"), topKey("consensus.compact_certificate_from_height"), "consensus"},
}

// acceptedSpellings are files jmdn accepts although they spell settings in
// more than one way (letter case, nested and dotted, merge keys): no setting
// is written twice where viper would keep only one.
var acceptedSpellings = map[string]string{
	"one mixed-case section":            "Consensus:\n  Header_Binding_From_Height: 24800\n",
	"nested and dotted, other settings": "consensus:\n  compact_certificate_from_height: 22500\nconsensus.header_binding_from_height: 24800\n",
	"similar names":                     "consensus:\n  header_binding_from_height: 24800\nconsensus2: {}\n",
	"dotted section after":              "consensus:\n  flags:\n    committee_v2: false\nconsensus.flags:\n  enforce_block_linkage: false\n",
	"dotted section first":              "consensus.flags:\n  enforce_block_linkage: false\nconsensus:\n  flags:\n    committee_v2: false\n",
	"dotted, other case":                "Consensus.Flags:\n  enforce_block_linkage: false\nconsensus:\n  flags:\n    committee_v2: false\n",
	"dotted inside section":             "consensus:\n  flags:\n    committee_v2: false\n  flags.x: {}\nconsensus.flags:\n  enforce_block_linkage: false\n",
	"empty dotted section":              "consensus:\n  flags:\n    committee_v2: false\nconsensus.flags: {}\n",
	"dotted deeper than a section":      "consensus:\n  flags:\n    committee_v2: false\nconsensus.flags.enforce_block_linkage: false\n",
	"sections and a dotted leaf":        "consensus:\n  flags:\n    committee_v2: false\n  flags.enforce_body_binding: false\nconsensus.flags:\n  enforce_block_linkage: false\n",
	"merge key with an override":        "x-defaults: &d\n  committee_v2: false\n  enforce_block_linkage: true\nconsensus:\n  flags:\n    <<: *d\n    enforce_block_linkage: false\n",
	"chained merge with an override":    "x-defaults: &d\n  auth_type: none\nsecurity:\n  services:\n    cli: &cli\n      <<: *d\n      auth_type: token\nx-copy:\n  <<: *cli\n",
	"empty-map section, dotted child":   "consensus: {}\nconsensus.header_binding_from_height: 24800\n",
	"dotted service beside services":    "security:\n  services:\n    explorer_api:\n      tls: true\nsecurity.services.cli_admin.tls: false\n",
}

func TestLoad_RefusesDuplicateSettings(t *testing.T) {
	for _, c := range duplicateRefusals {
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
	for _, name := range []string{"one mixed-case section", "nested and dotted, other settings", "similar names"} {
		t.Run(name, func(t *testing.T) {
			if got := loadFromTempConfig(t, acceptedSpellings[name]).Consensus.HeaderBindingFromHeight; got != 24800 {
				t.Fatalf("header_binding_from_height=%d, want 24800", got)
			}
		})
	}
	// Two sections of one setting in different mappings (a dotted
	// consensus.flags: {...} beside the nested one) with distinct settings
	// below them: viper reads both, in either order; so does a dotted setting
	// below a nested section.
	for _, name := range []string{"dotted section after", "dotted section first", "dotted, other case", "dotted inside section", "dotted deeper than a section"} {
		t.Run(name, func(t *testing.T) {
			cfg := loadFromTempConfig(t, acceptedSpellings[name])
			if cfg.Consensus.Flags.CommitteeV2 || cfg.Consensus.Flags.EnforceBlockLinkage {
				t.Fatalf("flags %+v, want committee_v2 and enforce_block_linkage both false", cfg.Consensus.Flags)
			}
		})
	}
	t.Run("empty dotted section", func(t *testing.T) {
		if cfg := loadFromTempConfig(t, acceptedSpellings["empty dotted section"]); cfg.Consensus.Flags.CommitteeV2 {
			t.Fatalf("flags %+v, want committee_v2 false", cfg.Consensus.Flags)
		}
	})
}

// The safety net for the duplicate check: in every file of the two tables
// that Load accepts, each value written in the file is the value Load returns
// for that setting, on every one of netRuns starts (viper's choice between two
// spellings can depend on map order, so one start is not enough). A file in
// which viper silently keeps one of two spellings fails here even if the
// duplicate check misses it.
func TestLoad_AcceptedFilesLoseNoSetting(t *testing.T) {
	const netRuns = 20
	bodies := map[string]string{}
	for name, body := range acceptedSpellings {
		bodies["accepted/"+name] = body
	}
	for _, c := range duplicateRefusals {
		bodies["refused/"+c.name] = c.body
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			for run := 0; run < netRuns; run++ {
				if !loadLosesNoSetting(t, body) {
					if strings.HasPrefix(name, "accepted/") {
						t.Fatal("Load refused an accepted file")
					}
					return
				}
				if t.Failed() {
					t.Fatalf("lost a setting on start %d of %d", run+1, netRuns)
				}
			}
		})
	}
}

// A nested section beside a dotted key below it, at another leaf, loads every
// value on every start (200 starts, so a map-order dependency would show).
func TestLoad_SectionBesideDottedChildIsDeterministic(t *testing.T) {
	for _, name := range []string{"nested and dotted, other settings", "empty-map section, dotted child", "dotted deeper than a section", "dotted section after", "dotted service beside services"} {
		t.Run(name, func(t *testing.T) {
			for run := 0; run < 200; run++ {
				if !loadLosesNoSetting(t, acceptedSpellings[name]) {
					t.Fatal("Load refused an accepted file")
				}
				if t.Failed() {
					t.Fatalf("lost a setting on start %d of 200", run+1)
				}
			}
		})
	}
}

// The shipped configs load as they are, with no warning.
func TestLoad_ShippedConfigs(t *testing.T) {
	for _, f := range []string{"jmdn_default.yaml", "jmdn_exchange.yaml", "jmdn_testnet.yaml"} {
		t.Run(f, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("..", "..", f))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := loadOrErrFromTempConfig(t, string(b)); err != nil {
				t.Fatalf("Load refused a shipped config: %v", err)
			}
			if w := LoadWarnings(); len(w) != 0 {
				t.Fatalf("warnings for a shipped config: %q", w)
			}
		})
	}
}

// loadLosesNoSetting runs Load on body once. It returns false when Load
// refuses the file; otherwise it reports (t.Errorf) every scalar written in
// the file whose setting Load returns with another value, and every setting
// written twice.
func loadLosesNoSetting(t *testing.T, body string) bool {
	t.Helper()
	cfg, err := loadOrErrFromTempConfig(t, body)
	if err != nil {
		t.Logf("Load: %v", err)
		return false
	}
	raw, err := readConfigFile("jmdn.yaml")
	if err != nil {
		t.Fatal(err)
	}
	leaves := map[string][]any{}
	collectLeaves(raw, "", leaves)
	checked := 0
	for setting, vals := range leaves {
		if len(vals) > 1 {
			t.Errorf("%s is written %d times in an accepted file: %v", setting, len(vals), vals)
			continue
		}
		got, ok := settingField(reflect.ValueOf(*cfg), strings.Split(setting, "."))
		if !ok {
			continue // not a jmdn setting (an anchor holder, a made-up key)
		}
		checked++
		want := fmt.Sprint(vals[0])
		if d, isDuration := got.Interface().(time.Duration); isDuration {
			if p, err := time.ParseDuration(want); err == nil && p == d {
				continue
			}
		}
		if fmt.Sprint(got.Interface()) != want {
			t.Errorf("%s: the file writes %v, Load returns %v", setting, vals[0], got.Interface())
		}
	}
	if checked == 0 {
		t.Fatal("no setting of the file was checked")
	}
	return true
}

// loadOrErrFromTempConfig runs Load on body in a temp directory that stays
// the working directory until the test ends.
func loadOrErrFromTempConfig(t *testing.T, body string) (*NodeConfig, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "jmdn.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(wd)
		globalCfg = nil
	})
	return Load()
}

// collectLeaves records under its setting path (lower-case, dot-separated)
// every scalar value raw holds; null values, lists and empty sections are
// skipped.
func collectLeaves(node any, canon string, out map[string][]any) {
	visit := func(name string, val any) {
		setting := strings.ToLower(name)
		if canon != "" {
			setting = canon + "." + setting
		}
		switch val.(type) {
		case nil, []any:
		case map[string]any, map[any]any:
			collectLeaves(val, setting, out)
		default:
			out[setting] = append(out[setting], val)
		}
	}
	switch m := node.(type) {
	case map[string]any:
		for k, v := range m {
			visit(k, v)
		}
	case map[any]any:
		for k, v := range m {
			visit(fmt.Sprintf("%v", k), v)
		}
	}
}

// settingField returns the field of v (a NodeConfig, walked by mapstructure
// tag and map key) that holds the setting at path, when it is a scalar.
func settingField(v reflect.Value, path []string) (reflect.Value, bool) {
	for _, seg := range path {
		switch v.Kind() {
		case reflect.Struct:
			found := false
			for i := 0; i < v.NumField(); i++ {
				if tag, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("mapstructure"), ","); tag == seg {
					v, found = v.Field(i), true
					break
				}
			}
			if !found {
				return reflect.Value{}, false
			}
		case reflect.Map:
			if v.Type().Key().Kind() != reflect.String {
				return reflect.Value{}, false
			}
			v = v.MapIndex(reflect.ValueOf(seg).Convert(v.Type().Key()))
			if !v.IsValid() {
				return reflect.Value{}, false
			}
		default:
			return reflect.Value{}, false
		}
	}
	switch v.Kind() {
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array, reflect.Pointer, reflect.Interface:
		return reflect.Value{}, false
	}
	return v, true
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
