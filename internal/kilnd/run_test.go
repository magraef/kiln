package kilnd

import (
	"context"
	"flag"
	"log/slog"
	"testing"
)

func TestConfigFlagsAndLogLevelParsing(t *testing.T) {
	cfg := DefaultConfig()
	fs := flag.NewFlagSet("kilnd", flag.ContinueOnError)
	cfg.BindFlags(fs)

	if err := fs.Parse([]string{"--log-level=debug", "--pprof-bind-address=127.0.0.1:6060", "--version"}); err != nil {
		t.Fatalf("Parse flags: %v", err)
	}
	if cfg.PprofAddr != "127.0.0.1:6060" {
		t.Fatalf("expected pprof addr 127.0.0.1:6060, got %q", cfg.PprofAddr)
	}

	lvl, err := parseLogLevel(cfg.LogLevel)
	if err != nil || lvl != slog.LevelDebug {
		t.Fatalf("parseLogLevel(debug) = (%v, %v), want Debug", lvl, err)
	}
	if _, err := parseLogLevel("bogus"); err == nil {
		t.Fatalf("expected error for invalid log level")
	}

	if err := Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run(--version) unexpected error: %v", err)
	}
}
