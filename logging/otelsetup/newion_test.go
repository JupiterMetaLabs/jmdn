package otelsetup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gossipnode/config/settings"
)

// newIon must accept every configuration a node starts with today and name the
// setting when it refuses one.
func TestNewIonSettings(t *testing.T) {
	exporting := func(c *settings.LoggingSettings) {
		c.OTEL.Enabled = true
		c.OTEL.Endpoint = "127.0.0.1:4317"
		c.OTEL.Insecure = true
	}
	cases := []struct {
		name string
		set  func(*settings.LoggingSettings)
		want string // what the error must name; "" = accepted
	}{
		{"defaults", func(*settings.LoggingSettings) {}, ""},
		{"export at warn", func(c *settings.LoggingSettings) { exporting(c); c.Level = "info"; c.OTEL.Level = "warn" }, ""},
		{"export over http", func(c *settings.LoggingSettings) { exporting(c); c.OTEL.Protocol = "http" }, ""},
		{"endpoint as a URL", func(c *settings.LoggingSettings) { exporting(c); c.OTEL.Endpoint = "http://127.0.0.1:4317" }, ""},
		{"levels ignore case", func(c *settings.LoggingSettings) { exporting(c); c.Level = "INFO"; c.OTEL.Level = "Warning" }, ""},
		{"empty otel level", func(c *settings.LoggingSettings) { exporting(c); c.OTEL.Level = "" }, ""},
		{"file logging on without a path", func(c *settings.LoggingSettings) { c.File.Enabled = true; c.File.Path = ""; c.File.MaxSizeMB = -1 }, ""},
		{"tracing on, export off", func(c *settings.LoggingSettings) { c.Tracing.Enabled = true }, ""},
		// logging.otel.* is not passed to ion while export is off, or on
		// without an endpoint: such a node starts whatever the values are.
		{"bad otel values, export off", func(c *settings.LoggingSettings) {
			c.OTEL.Endpoint = "grpc://127.0.0.1:4317"
			c.OTEL.Protocol = "HTTP"
			c.OTEL.Level = "warnn"
		}, ""},
		{"bad otel values, no endpoint", func(c *settings.LoggingSettings) {
			c.OTEL.Enabled = true
			c.OTEL.Protocol = "HTTP"
			c.OTEL.Level = "warnn"
		}, ""},

		{"bad level", func(c *settings.LoggingSettings) { c.Level = "verbose" }, `logging.level="verbose"`},
		{"bad console format", func(c *settings.LoggingSettings) { c.Console.Format = "text" }, `logging.console.format="text"`},
		{"bad otel level", func(c *settings.LoggingSettings) { exporting(c); c.OTEL.Level = "warnn" }, `logging.otel.level="warnn"`},
		{"otel protocol is case-sensitive", func(c *settings.LoggingSettings) { exporting(c); c.OTEL.Protocol = "HTTP" }, `logging.otel.protocol="HTTP"`},
		{"unsupported endpoint scheme", func(c *settings.LoggingSettings) { exporting(c); c.OTEL.Endpoint = "grpc://127.0.0.1:4317" }, "logging.otel.endpoint"},
		{"negative file size", func(c *settings.LoggingSettings) {
			c.File.Enabled = true
			c.File.Path = "jmdn.log"
			c.File.MaxSizeMB = -1
		}, "logging.file.max_size_mb=-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := settings.DefaultConfig().Logging
			tc.set(&c)
			l, _, err := newIon(c, "logs", "")
			if l != nil {
				// Nothing was logged; the short limit only bounds exporters that
				// have no collector to reach.
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = l.Shutdown(ctx)
			}
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused a configuration that starts today: %v", err)
			case tc.want != "" && err == nil:
				t.Fatal("accepted")
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("error does not name %s: %v", tc.want, err)
			}
		})
	}
}

// The error is printed at boot and kept in the journal: no credential may be in
// it. ion quotes an endpoint it cannot use, with or without a scheme.
func TestNewIonErrorsHoldNoCredentials(t *testing.T) {
	for name, set := range map[string]func(*settings.LoggingSettings){
		"bad level":           func(c *settings.LoggingSettings) { c.OTEL.Level = "warnn" },
		"unparsable endpoint": func(c *settings.LoggingSettings) { c.OTEL.Endpoint = "http://user-secret:pass-secret@host:bad port" },
		"no scheme, http": func(c *settings.LoggingSettings) {
			c.OTEL.Protocol = "http"
			c.OTEL.Endpoint = "user-secret:pass-secret@127.0.0.1:4318"
		},
		"no scheme, grpc": func(c *settings.LoggingSettings) { c.OTEL.Endpoint = "user-secret:pass-secret%zz@127.0.0.1:4317" },
		"bad scheme":      func(c *settings.LoggingSettings) { c.OTEL.Endpoint = "secret://user-secret:pass-secret@host:4317" },
	} {
		t.Run(name, func(t *testing.T) {
			c := settings.DefaultConfig().Logging
			c.OTEL.Enabled = true
			c.OTEL.Endpoint = "127.0.0.1:4317"
			c.OTEL.Username = "user-secret"
			c.OTEL.Password = "pass-secret"
			c.OTEL.Headers = map[string]string{"Authorization": "Bearer header-secret"}
			set(&c)
			_, _, err := newIon(c, "logs", "")
			if err == nil {
				t.Fatal("accepted")
			}
			if name != "bad level" && !strings.Contains(err.Error(), "logging.otel.endpoint") {
				t.Fatalf("error does not name logging.otel.endpoint: %v", err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error holds a credential: %v", err)
			}
		})
	}
}

// A failure to detect the OTEL resource attributes (for example a process user
// with no passwd entry, as under docker run --user) is reported with its cause,
// not as an endpoint problem. An exporter failure still never prints its text,
// which can quote an endpoint holding credentials.
func TestIonBuildErrorNamesTheCause(t *testing.T) {
	resourceErr := fmt.Errorf("otel setup failed: %w",
		fmt.Errorf("failed to create OTEL resource: %w", errors.New("error detecting resource: user: unknown userid 54321")))
	got := ionBuildError(resourceErr).Error()
	for _, want := range []string{"resource attributes", "not a logging.otel.endpoint problem", "user: unknown userid 54321"} {
		if !strings.Contains(got, want) {
			t.Fatalf("resource failure: %q lacks %q", got, want)
		}
	}

	exporterErr := fmt.Errorf("otel setup failed: %w",
		errors.New(`parse "http://user-secret:pass-secret@host:bad port": invalid port`))
	got = ionBuildError(exporterErr).Error()
	if !strings.Contains(got, "logging.otel.endpoint") {
		t.Fatalf("exporter failure does not name logging.otel.endpoint: %q", got)
	}
	if strings.Contains(got, "secret") {
		t.Fatalf("exporter failure holds a credential: %q", got)
	}
}
