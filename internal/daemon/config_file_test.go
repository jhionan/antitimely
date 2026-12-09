package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadFileConfig_Missing(t *testing.T) {
	fc, err := LoadFileConfig(filepath.Join(t.TempDir(), "no-such.yaml"))
	if err != nil {
		t.Fatalf("missing should be silent: %v", err)
	}
	if !reflect.DeepEqual(fc, FileConfig{}) {
		t.Errorf("expected zero-value, got %+v", fc)
	}
}

func TestLoadFileConfig_Parse(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("interval: 10s\nidle_threshold: 30m\nagent_cpu_threshold: 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fc, err := LoadFileConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if fc.Interval != "10s" || fc.IdleThreshold != "30m" || fc.AgentCPUThreshold != 42 {
		t.Errorf("got %+v", fc)
	}
}

func TestFileConfig_ApplyTo(t *testing.T) {
	cfg := Config{
		IntervalSeconds:  5,
		IdleThresholdSec: 120,
		AgentCPUThresh:   5,
	}
	fc := FileConfig{
		Interval:          "10s",
		IdleThreshold:     "30m",
		AgentCPUThreshold: 42,
	}
	if err := fc.ApplyTo(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.IntervalSeconds != 10 || cfg.IdleThresholdSec != 1800 || cfg.AgentCPUThresh != 42 {
		t.Errorf("got %+v", cfg)
	}
}

func TestFileConfig_ApplyTo_BadDuration(t *testing.T) {
	cfg := Config{}
	fc := FileConfig{Interval: "not-a-duration"}
	if err := fc.ApplyTo(&cfg); err == nil {
		t.Fatal("expected error")
	}
}

func TestFileConfig_ApplyTo_AgentBusyTicks(t *testing.T) {
	cfg := Config{}
	fc := FileConfig{AgentBusyRiseTicks: 4, AgentBusyFallTicks: 6}
	if err := fc.ApplyTo(&cfg); err != nil {
		t.Fatalf("ApplyTo: %v", err)
	}
	if cfg.AgentBusyRiseTicks != 4 {
		t.Errorf("AgentBusyRiseTicks = %d, want 4", cfg.AgentBusyRiseTicks)
	}
	if cfg.AgentBusyFallTicks != 6 {
		t.Errorf("AgentBusyFallTicks = %d, want 6", cfg.AgentBusyFallTicks)
	}
}

// defaultFileConfigForTest builds a Config with defaults applied and (if yaml
// is non-empty) overrides from that YAML applied via LoadFileConfig + ApplyTo.
func defaultFileConfigForTest(t *testing.T, yaml string) Config {
	t.Helper()
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	if yaml == "" {
		return cfg
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	fc, err := LoadFileConfig(p)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if err := fc.ApplyTo(&cfg); err != nil {
		t.Fatalf("ApplyTo: %v", err)
	}
	return cfg
}

func TestParseConfig_TranscriptGraceBadValue(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte("transcript_grace: notaduration\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fc, err := LoadFileConfig(p)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	if err := fc.ApplyTo(&cfg); err == nil {
		t.Fatal("expected error for bad transcript_grace, got nil")
	}
}

func TestParseConfig_TranscriptDefaultsAndOverrides(t *testing.T) {
	// Defaults: tracking on, 600s grace, non-empty root.
	def := defaultFileConfigForTest(t, "")
	if !def.TranscriptTracking {
		t.Fatal("transcript tracking should default on")
	}
	if def.TranscriptGraceSec != 600 {
		t.Fatalf("grace default = %d, want 600", def.TranscriptGraceSec)
	}
	if len(def.TranscriptRoots) == 0 {
		t.Fatal("transcript roots should default to the discovered Claude config dirs")
	}

	// Overrides.
	yaml := "transcript_tracking: false\ntranscript_grace: 5m\ntranscript_root: /tmp/x\n"
	cfg := defaultFileConfigForTest(t, yaml)
	if cfg.TranscriptTracking {
		t.Fatal("override should disable tracking")
	}
	if cfg.TranscriptGraceSec != 300 {
		t.Fatalf("grace = %d, want 300", cfg.TranscriptGraceSec)
	}
	if len(cfg.TranscriptRoots) != 1 || cfg.TranscriptRoots[0] != "/tmp/x" {
		t.Fatalf("roots = %v, want [/tmp/x]", cfg.TranscriptRoots)
	}
}

func TestConfigBillingZoneAndSyncInterval(t *testing.T) {
	cfg, err := DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BillingZone != "Europe/Madrid" {
		t.Fatalf("default billing zone = %q", cfg.BillingZone)
	}
	loc, err := cfg.Location()
	if err != nil || loc.String() != "Europe/Madrid" {
		t.Fatalf("Location() = %v, %v", loc, err)
	}

	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte("billing_zone: America/Toronto\nsync_interval: 10s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fc, err := LoadFileConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if fc.BillingZone != "America/Toronto" || fc.SyncInterval != "10s" {
		t.Fatalf("parsed %+v", fc)
	}
	if err := fc.ApplyTo(&cfg); err != nil {
		t.Fatal(err)
	}
	if loc, err := cfg.Location(); err != nil || loc.String() != "America/Toronto" {
		t.Errorf("Location() = %v, %v, want America/Toronto", loc, err)
	}
	// 10s is below the client's 15s floor; rejecting it is the sync client's job.
	if cfg.Sync.Interval != 10*time.Second {
		t.Errorf("Sync.Interval = %v, want 10s", cfg.Sync.Interval)
	}

	bad := Config{BillingZone: "Europe/Madrid"}
	err = FileConfig{BillingZone: "Mars/Olympus"}.ApplyTo(&bad)
	if err == nil || !strings.Contains(err.Error(), "billing_zone") || !strings.Contains(err.Error(), "unknown time zone") {
		t.Errorf("bad zone error = %v", err)
	}
	if bad.BillingZone != "Europe/Madrid" {
		t.Errorf("a rejected zone changed the config to %q", bad.BillingZone)
	}
	if err := (FileConfig{SyncInterval: "soon"}).ApplyTo(&bad); err == nil || !strings.Contains(err.Error(), "sync_interval") {
		t.Errorf("bad sync_interval error = %v", err)
	}
	if _, err := (Config{BillingZone: "Mars/Olympus"}).Location(); err == nil {
		t.Error("Location() accepted an unknown zone")
	}
	if loc, err := (Config{}).Location(); err != nil || loc.String() != "Europe/Madrid" {
		t.Errorf("zero Config location = %v, %v, want the Europe/Madrid default", loc, err)
	}
}

func TestDefaultConfigYAMLDocumentsBillingZoneAndSyncInterval(t *testing.T) {
	y := DefaultConfigYAML()
	for _, want := range []string{"billing_zone: Europe/Madrid", "sync_interval: 5m"} {
		if !strings.Contains(y, want) {
			t.Errorf("DefaultConfigYAML lacks %q", want)
		}
	}
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	fc, err := LoadFileConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{}
	if err := fc.ApplyTo(&cfg); err != nil {
		t.Fatalf("the shipped example must apply cleanly: %v", err)
	}
}

// A bad billing_zone or sync_interval used to return before the later fields
// were applied, silently reverting them to their defaults.
func TestApplyToKeepsApplyingAfterABadSyncOrZoneValue(t *testing.T) {
	cfg := Config{BillingZone: "Europe/Madrid", IntervalSeconds: 5}
	err := FileConfig{BillingZone: "Mars/Olympus", SyncInterval: "soon", Interval: "7s", IdleThreshold: "90s",
		AgentCPUThreshold: 12, DBPath: "/tmp/x.sqlite"}.ApplyTo(&cfg)
	if err == nil || !strings.Contains(err.Error(), "billing_zone") || !strings.Contains(err.Error(), "sync_interval") {
		t.Fatalf("err = %v, want both bad values reported", err)
	}
	if cfg.IntervalSeconds != 7 || cfg.IdleThresholdSec != 90 || cfg.AgentCPUThresh != 12 || cfg.DBPath != "/tmp/x.sqlite" {
		t.Errorf("later fields not applied: interval=%d idle=%d cpu=%v db=%q", cfg.IntervalSeconds, cfg.IdleThresholdSec, cfg.AgentCPUThresh, cfg.DBPath)
	}
	if cfg.BillingZone != "Europe/Madrid" {
		t.Errorf("a rejected zone changed the config to %q", cfg.BillingZone)
	}
}
