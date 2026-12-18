package settings

import "testing"

// logging.otel.level is the export-only level. It must load from YAML and from
// JMDN_LOGGING_OTEL_LEVEL, and stay empty (export at logging.level) when unset.
func TestLoadOTELLevel(t *testing.T) {
	t.Run("default empty", func(t *testing.T) {
		t.Setenv("JMDN_LOGGING_OTEL_LEVEL", "")
		cfg := loadFromTempConfig(t, "logging:\n  level: info\n")
		if cfg.Logging.OTEL.Level != "" {
			t.Fatalf("default logging.otel.level = %q, want empty", cfg.Logging.OTEL.Level)
		}
		if cfg.Logging.Level != "info" {
			t.Fatalf("logging.level = %q, want info", cfg.Logging.Level)
		}
	})

	t.Run("yaml", func(t *testing.T) {
		t.Setenv("JMDN_LOGGING_OTEL_LEVEL", "")
		cfg := loadFromTempConfig(t, `
logging:
  level: info
  otel:
    enabled: true
    endpoint: "127.0.0.1:4317"
    level: warn
`)
		if cfg.Logging.OTEL.Level != "warn" {
			t.Fatalf("logging.otel.level = %q, want warn", cfg.Logging.OTEL.Level)
		}
		if cfg.Logging.Level != "info" {
			t.Fatalf("logging.level changed to %q; the export level must not touch it", cfg.Logging.Level)
		}
	})

	t.Run("env overrides yaml", func(t *testing.T) {
		t.Setenv("JMDN_LOGGING_OTEL_LEVEL", "error")
		cfg := loadFromTempConfig(t, "logging:\n  otel:\n    level: warn\n")
		if cfg.Logging.OTEL.Level != "error" {
			t.Fatalf("JMDN_LOGGING_OTEL_LEVEL not applied: got %q", cfg.Logging.OTEL.Level)
		}
	})

	// The key is absent from the file here, so only the registered default
	// lets viper's AutomaticEnv find the variable.
	t.Run("env without yaml key", func(t *testing.T) {
		t.Setenv("JMDN_LOGGING_OTEL_LEVEL", "warn")
		cfg := loadFromTempConfig(t, "logging:\n  level: info\n")
		if cfg.Logging.OTEL.Level != "warn" {
			t.Fatalf("JMDN_LOGGING_OTEL_LEVEL not applied without a yaml key: got %q", cfg.Logging.OTEL.Level)
		}
	})
}
