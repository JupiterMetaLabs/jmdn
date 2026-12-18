package otelsetup

import (
	"context"
	"path/filepath"
	"sync"

	"gossipnode/config/settings"
	"gossipnode/config/version"

	"github.com/JupiterMetaLabs/ion"
)

var (
	initOnce sync.Once
	// originalLogDir  string // unused: declared but never assigned or read
	// originalLogFile string // unused: declared but never assigned or read
	globalLogger   *ion.Ion
	globalWarnings []ion.Warning
	globalInitErr  error
)

// Setup initializes Ion with logging configured via the unified settings package.
// logDir/logFileName are fallback values for file logging; settings.Logging.File
// takes precedence when explicitly configured.
// Returns the initialized Ion instance and any warnings.
// Note: This function uses sync.Once to ensure initialization only happens once.
func Setup(logDir string, logFileName string) (*ion.Ion, []ion.Warning, error) {
	initOnce.Do(func() {
		// Unit tests and standalone tools reach this through package logger()
		// helpers without ever calling settings.Load(). Logging must be
		// self-sufficient there: fall back to the compiled-in defaults instead
		// of tripping settings.Get()'s init-order panic. Production still
		// loads settings in main() before any logging, so this branch is
		// test/tool-only. settings.Get() keeps its panic for every other
		// consumer — this guard is deliberately scoped to log setup.
		logCfg := settings.DefaultConfig().Logging
		if settings.IsLoaded() {
			logCfg = settings.Get().Logging
		}

		cfg := ionConfig(logCfg, logDir, logFileName)

		// Initialize Ion
		globalLogger, globalWarnings, globalInitErr = ion.New(cfg)
	})

	return globalLogger, globalWarnings, globalInitErr
}

// ionConfig builds Ion's configuration from jmdn's logging settings.
// logDir/logFileName are the fallback for file logging when logging.file is
// not configured.
func ionConfig(logCfg settings.LoggingSettings, logDir, logFileName string) ion.Config {
	cfg := ion.Default()

	cfg.ServiceName = logCfg.ServiceName
	cfg.Version = version.GetVersionInfo().GitTag
	cfg.Development = logCfg.Development
	cfg.Level = logCfg.Level

	// Console
	cfg.Console = ion.ConsoleConfig{
		Enabled:        logCfg.Console.Enabled,
		Format:         logCfg.Console.Format,
		Color:          logCfg.Console.Color,
		ErrorsToStderr: logCfg.Console.ErrorsToStderr,
	}

	// File — prefer settings; fall back to function args
	if logCfg.File.Enabled && logCfg.File.Path != "" {
		cfg.File = ion.FileConfig{
			Enabled:    true,
			Path:       logCfg.File.Path,
			MaxSizeMB:  logCfg.File.MaxSizeMB,
			MaxAgeDays: logCfg.File.MaxAgeDays,
			MaxBackups: logCfg.File.MaxBackups,
			Compress:   logCfg.File.Compress,
		}
	} else if logDir != "" && logFileName != "" {
		cfg.File = ion.FileConfig{
			Enabled: true,
			Path:    filepath.Join(logDir, logFileName),
		}
	} else {
		cfg.File = ion.FileConfig{Enabled: false}
	}

	// OTEL export
	if logCfg.OTEL.Enabled && logCfg.OTEL.Endpoint != "" {
		cfg.OTEL.Enabled = true
		cfg.OTEL.Endpoint = logCfg.OTEL.Endpoint
		cfg.OTEL.Protocol = logCfg.OTEL.Protocol
		cfg.OTEL.Insecure = logCfg.OTEL.Insecure
		cfg.OTEL.Headers = logCfg.OTEL.Headers
		cfg.OTEL.Username = logCfg.OTEL.Username
		cfg.OTEL.Password = logCfg.OTEL.Password
		cfg.OTEL.BatchSize = logCfg.OTEL.BatchSize
		cfg.OTEL.ExportInterval = logCfg.OTEL.ExportInterval
		// Export level; empty keeps ion's default of the global level.
		cfg.OTEL.Level = logCfg.OTEL.Level

		// Tracing (inherits OTEL endpoint)
		cfg.Tracing = ion.TracingConfig{
			Enabled: logCfg.Tracing.Enabled,
			Sampler: logCfg.Tracing.Sampler,
		}
	}

	return cfg
}

// Shutdown gracefully shuts down Ion, flushing all pending logs and traces
func Shutdown(ctx context.Context, ionInstance *ion.Ion) error {
	if ionInstance == nil {
		return nil
	}
	return ionInstance.Shutdown(ctx)
}
