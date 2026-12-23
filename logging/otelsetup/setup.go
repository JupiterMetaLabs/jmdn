package otelsetup

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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

		globalLogger, globalWarnings, globalInitErr = newIon(logCfg, logDir, logFileName)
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

// newIon builds the logger. ion's errors do not use jmdn's setting names, so the
// errors returned here name them.
func newIon(logCfg settings.LoggingSettings, logDir, logFileName string) (*ion.Ion, []ion.Warning, error) {
	cfg := ionConfig(logCfg, logDir, logFileName)
	// Validate never looks inside the endpoint, so its text is safe to print.
	if err := cfg.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid logging settings: %w (logging.level=%q, logging.console.format=%q, logging.otel.protocol=%q, logging.otel.level=%q, logging.file.max_size_mb=%d, logging.file.max_backups=%d, logging.file.max_age_days=%d; values come from jmdn.yaml or JMDN_LOGGING_* env)",
			err, logCfg.Level, logCfg.Console.Format, logCfg.OTEL.Protocol, logCfg.OTEL.Level,
			logCfg.File.MaxSizeMB, logCfg.File.MaxBackups, logCfg.File.MaxAgeDays)
	}
	l, warnings, err := ion.New(cfg)
	if err != nil {
		return nil, warnings, ionBuildError(err)
	}
	return l, warnings, nil
}

// otelResourceErr is the text ion (v0.5.x) wraps around a failure to detect the
// OTEL resource attributes: host, OS and process (including the process owner).
const otelResourceErr = "failed to create OTEL resource"

// ionBuildError names the cause of an ion.New failure after the settings passed
// Validate. Only the OTEL log provider can fail then, in one of two places:
//   - detecting the resource attributes. That cause holds no setting value (jmdn
//     sets no resource attributes), so it is printed, and the operator is not
//     sent to the endpoint for a host problem such as a process user with no
//     passwd entry;
//   - building the OTLP exporter. Its text can quote the endpoint, and an
//     endpoint can hold a password, so that text is never printed.
func ionBuildError(err error) error {
	msg := err.Error()
	if i := strings.Index(msg, otelResourceErr); i >= 0 {
		return fmt.Errorf("invalid logging settings: OTLP export is on but its resource attributes (host, OS, process owner) cannot be detected; this is not a logging.otel.endpoint problem: %s", msg[i:])
	}
	return errors.New("invalid logging settings: the OTLP exporter cannot be built: check logging.otel.endpoint (value not shown, it can hold credentials); use host:port, http://host:port or https://host:port")
}

// Shutdown gracefully shuts down Ion, flushing all pending logs and traces
func Shutdown(ctx context.Context, ionInstance *ion.Ion) error {
	if ionInstance == nil {
		return nil
	}
	return ionInstance.Shutdown(ctx)
}
