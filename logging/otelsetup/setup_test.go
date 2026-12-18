package otelsetup

import (
	"testing"

	"gossipnode/config/settings"
)

func TestIonConfigOTELLevel(t *testing.T) {
	base := settings.DefaultConfig().Logging
	base.Level = "info"
	base.OTEL.Enabled = true
	base.OTEL.Endpoint = "127.0.0.1:4317"

	t.Run("export level passed through", func(t *testing.T) {
		c := base
		c.OTEL.Level = "warn"
		got := ionConfig(c, "", "")
		if got.OTEL.Level != "warn" {
			t.Fatalf("ion OTEL.Level = %q, want warn", got.OTEL.Level)
		}
		if got.Level != "info" {
			t.Fatalf("ion global Level = %q, want info (journal level unchanged)", got.Level)
		}
		if err := got.Validate(); err != nil {
			t.Fatalf("ion rejected config: %v", err)
		}
	})

	t.Run("empty follows global level", func(t *testing.T) {
		got := ionConfig(base, "", "")
		if got.OTEL.Level != "" {
			t.Fatalf("ion OTEL.Level = %q, want empty (ion falls back to Level)", got.OTEL.Level)
		}
	})

	t.Run("ignored while export is off", func(t *testing.T) {
		c := base
		c.OTEL.Enabled = false
		c.OTEL.Level = "warn"
		got := ionConfig(c, "", "")
		if got.OTEL.Enabled || got.OTEL.Level != "" {
			t.Fatalf("export off: got Enabled=%v Level=%q", got.OTEL.Enabled, got.OTEL.Level)
		}
	})

	t.Run("invalid value rejected by ion", func(t *testing.T) {
		c := base
		c.OTEL.Level = "verbose"
		if err := ionConfig(c, "", "").Validate(); err == nil {
			t.Fatal("ion accepted logging.otel.level=verbose; startup would not flag the typo")
		}
	})
}
