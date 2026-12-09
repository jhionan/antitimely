package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"gopkg.in/yaml.v3"
)

// FileConfig is the YAML config file shape. All fields are optional; empty/zero
// means "use whatever was already in Config".
type FileConfig struct {
	SyncEndpoint          string   `yaml:"sync_endpoint,omitempty"`
	SyncTokenFile         string   `yaml:"sync_token_file,omitempty"`
	SyncInterval          string   `yaml:"sync_interval,omitempty"`
	BillingZone           string   `yaml:"billing_zone,omitempty"`
	Interval              string   `yaml:"interval,omitempty"`
	IdleThreshold         string   `yaml:"idle_threshold,omitempty"`
	AgentCPUThreshold     uint64   `yaml:"agent_cpu_threshold,omitempty"`
	AgentCPUThresholdIdle uint64   `yaml:"agent_cpu_threshold_idle,omitempty"`
	AgentBusyRiseTicks    int      `yaml:"agent_busy_rise_ticks,omitempty"`
	AgentBusyFallTicks    int      `yaml:"agent_busy_fall_ticks,omitempty"`
	SocketPath            string   `yaml:"socket_path,omitempty"`
	DBPath                string   `yaml:"db_path,omitempty"`
	PIDPath               string   `yaml:"pid_path,omitempty"`
	TranscriptTracking    *bool    `yaml:"transcript_tracking,omitempty"`
	TranscriptGrace       string   `yaml:"transcript_grace,omitempty"`
	TranscriptRoot        string   `yaml:"transcript_root,omitempty"`
	TranscriptRoots       []string `yaml:"transcript_roots,omitempty"`
	// OpencodeDB overrides opencode's database path; "off" disables the
	// opencode transcript source.
	OpencodeDB string `yaml:"opencode_db,omitempty"`
	// CodexRoot overrides Codex's rollout directory; "off" disables the Codex
	// transcript source.
	CodexRoot string `yaml:"codex_root,omitempty"`
}

// DefaultConfigFilePath returns ~/.antitimely/config.yaml.
func DefaultConfigFilePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".antitimely", "config.yaml"), nil
}

// LoadFileConfig reads the YAML config at path. Returns a zero-valued
// FileConfig (with nil error) if the file doesn't exist. Returns a non-nil
// error only for parse failures or I/O errors other than NotExist.
func LoadFileConfig(path string) (FileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return FileConfig{}, nil
		}
		return FileConfig{}, fmt.Errorf("read %s: %w", path, err)
	}
	var fc FileConfig
	if err := yaml.Unmarshal(data, &fc); err != nil {
		return FileConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return fc, nil
}

// ApplyTo merges non-empty values from fc into cfg in place. Returns an error
// if a duration field can't be parsed or a ~-prefixed path can't be expanded.
//
// A bad sync or billing-zone value never stops the other fields from being
// applied: they would silently revert to their defaults. Both groups run and
// their errors are joined.
func (fc FileConfig) ApplyTo(cfg *Config) error {
	return errors.Join(fc.applySyncAndZone(cfg), fc.applyCore(cfg))
}

func (fc FileConfig) applySyncAndZone(cfg *Config) error {
	return errors.Join(fc.applySyncEndpoint(cfg), fc.applySyncInterval(cfg), fc.applyBillingZone(cfg))
}

func (fc FileConfig) applySyncEndpoint(cfg *Config) error {
	if fc.SyncEndpoint == "" && fc.SyncTokenFile == "" {
		return nil
	}
	filename, err := expandHome(fc.SyncTokenFile)
	if err != nil {
		return fmt.Errorf("sync_token_file: %w", err)
	}
	cfg.Sync.Endpoint, cfg.Sync.TokenFile = fc.SyncEndpoint, filename
	return nil
}

func (fc FileConfig) applySyncInterval(cfg *Config) error {
	if fc.SyncInterval == "" {
		return nil
	}
	d, err := time.ParseDuration(fc.SyncInterval)
	if err != nil {
		return fmt.Errorf("sync_interval: %w", err)
	}
	if d <= 0 {
		return fmt.Errorf("sync_interval: must be positive, got %q", fc.SyncInterval)
	}
	// The 15s..1h range is enforced where the worker is configured.
	cfg.Sync.Interval = d
	return nil
}

func (fc FileConfig) applyBillingZone(cfg *Config) error {
	if fc.BillingZone == "" {
		return nil
	}
	probe := Config{BillingZone: fc.BillingZone}
	if _, err := probe.Location(); err != nil {
		return err
	}
	cfg.BillingZone = fc.BillingZone
	return nil
}

func (fc FileConfig) applyCore(cfg *Config) error {
	if fc.Interval != "" {
		d, err := time.ParseDuration(fc.Interval)
		if err != nil {
			return fmt.Errorf("interval: %w", err)
		}
		cfg.IntervalSeconds = int(d.Seconds())
		if cfg.IntervalSeconds < 1 {
			cfg.IntervalSeconds = 1
		}
	}
	if fc.IdleThreshold != "" {
		d, err := time.ParseDuration(fc.IdleThreshold)
		if err != nil {
			return fmt.Errorf("idle_threshold: %w", err)
		}
		cfg.IdleThresholdSec = int(d.Seconds())
		if cfg.IdleThresholdSec < 1 {
			cfg.IdleThresholdSec = 1
		}
	}
	if fc.AgentCPUThreshold != 0 {
		cfg.AgentCPUThresh = fc.AgentCPUThreshold
	}
	if fc.AgentCPUThresholdIdle != 0 {
		cfg.AgentCPUThreshIdle = fc.AgentCPUThresholdIdle
	}
	if fc.AgentBusyRiseTicks != 0 {
		cfg.AgentBusyRiseTicks = fc.AgentBusyRiseTicks
	}
	if fc.AgentBusyFallTicks != 0 {
		cfg.AgentBusyFallTicks = fc.AgentBusyFallTicks
	}
	if fc.SocketPath != "" {
		p, err := expandHome(fc.SocketPath)
		if err != nil {
			return fmt.Errorf("socket_path: %w", err)
		}
		cfg.SocketPath = p
	}
	if fc.DBPath != "" {
		p, err := expandHome(fc.DBPath)
		if err != nil {
			return fmt.Errorf("db_path: %w", err)
		}
		cfg.DBPath = p
	}
	if fc.PIDPath != "" {
		p, err := expandHome(fc.PIDPath)
		if err != nil {
			return fmt.Errorf("pid_path: %w", err)
		}
		cfg.PIDPath = p
	}
	if fc.TranscriptTracking != nil {
		cfg.TranscriptTracking = *fc.TranscriptTracking
	}
	if fc.TranscriptGrace != "" {
		d, err := time.ParseDuration(fc.TranscriptGrace)
		if err != nil {
			return fmt.Errorf("transcript_grace: %w", err)
		}
		if d <= 0 {
			return fmt.Errorf("transcript_grace: must be positive, got %q", fc.TranscriptGrace)
		}
		cfg.TranscriptGraceSec = int(d.Seconds())
	}
	// Either key replaces the discovered roots; the list wins if both are set.
	if fc.TranscriptRoot != "" {
		p, err := expandHome(fc.TranscriptRoot)
		if err != nil {
			return fmt.Errorf("transcript_root: %w", err)
		}
		cfg.TranscriptRoots = []string{p}
	}
	if len(fc.TranscriptRoots) > 0 {
		roots := make([]string, 0, len(fc.TranscriptRoots))
		for _, r := range fc.TranscriptRoots {
			p, err := expandHome(r)
			if err != nil {
				return fmt.Errorf("transcript_roots: %w", err)
			}
			roots = append(roots, p)
		}
		cfg.TranscriptRoots = roots
	}
	switch fc.OpencodeDB {
	case "":
	case "off":
		cfg.OpencodeDB = ""
	default:
		p, err := expandHome(fc.OpencodeDB)
		if err != nil {
			return fmt.Errorf("opencode_db: %w", err)
		}
		cfg.OpencodeDB = p
	}
	switch fc.CodexRoot {
	case "":
	case "off":
		cfg.CodexRoot = ""
	default:
		p, err := expandHome(fc.CodexRoot)
		if err != nil {
			return fmt.Errorf("codex_root: %w", err)
		}
		cfg.CodexRoot = p
	}
	return nil
}

// defaultTranscriptRoots discovers every Claude Code config dir's projects/.
func defaultTranscriptRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return discoverTranscriptRoots(home, os.Getenv("CLAUDE_CONFIG_DIR"))
}

// discoverTranscriptRoots returns $CLAUDE_CONFIG_DIR/projects (when set) then
// ~/.claude/projects and every ~/.claude-*/projects, keeping only dirs that
// exist. Rian runs several config dirs at once (claude, claude-work,
// claude-j, each a CLAUDE_CONFIG_DIR alias); reading only ~/.claude left the
// others billed solely by CPU, losing their model-wait time. Discovery runs at
// daemon start, so a new config dir needs `atl restart`.
func discoverTranscriptRoots(home, configDir string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(dir string) {
		p := filepath.Join(dir, "projects")
		if seen[p] {
			return
		}
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	if configDir != "" {
		add(filepath.Clean(configDir))
	}
	add(filepath.Join(home, ".claude"))
	matches, _ := filepath.Glob(filepath.Join(home, ".claude-*"))
	sort.Strings(matches)
	for _, m := range matches {
		add(m)
	}
	return out
}

// expandHome resolves a leading "~" to the current user's home directory.
// Returns an error if UserHomeDir fails — silently leaving the literal "~"
// in the path would cause the daemon to create state directories named "~"
// relative to its CWD, which is hard to debug.
func expandHome(p string) (string, error) {
	if len(p) > 0 && p[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %q: %w", p, err)
		}
		return filepath.Join(home, p[1:]), nil
	}
	return p, nil
}

// DefaultConfigYAML returns a commented example config matching the current
// in-binary defaults. Used by `config init`.
func DefaultConfigYAML() string {
	return `# Antitimely daemon configuration.
# Any line can be commented out to use the default.

# Polling interval. Lower = more accurate but more CPU. Go duration syntax.
interval: 5s

# How long the user must be inactive (no keyboard/mouse) before focus signals
# stop being counted. Agent signals (background processes burning CPU) keep
# counting regardless of user idle.
idle_threshold: 2m

# CPU "busy bar" for agent processes when the user is ACTIVE (centiseconds of
# CPU per poll). A process must stay at/above this for agent_busy_rise_ticks
# polls before its time counts. ~15 ≈ 3% of one core; low enough that an LLM
# agent thinking/streaming counts, high enough to ignore an idle prompt (~2cs).
agent_cpu_threshold: 15

# CPU busy bar when the user has been IDLE past idle_threshold. Higher so that
# only genuine heavy compute counts once you've stepped away — idle dev servers
# and idle agents fall below it and stop billing.
agent_cpu_threshold_idle: 100

# Consecutive above-bar polls before a process is counted as working (~rise*interval seconds).
agent_busy_rise_ticks: 2

# Consecutive below-bar polls before a working process stops counting (hysteresis).
agent_busy_fall_ticks: 3

# Override paths (defaults shown). Useful if you want state in a non-default
# location. Leave commented to use the defaults under ~/.antitimely/.
# socket_path: ~/.antitimely/antitimely.sock
# db_path:     ~/.antitimely/db.sqlite
# pid_path:    ~/.antitimely/antitimely.pid

# Opt in to remote project and time sync by setting both fields.
# sync_endpoint: https://sync.example.com
# sync_token_file: ~/.antitimely/device.json
# How often this device uploads its company time (15s to 1h). The server can
# also ask for an immediate flush when an invoice is generated.
# sync_interval: 5m

# Time zone that groups invoice days and defines the overnight window
# (21:00-07:00). Every timestamp is stored as UTC, so the two machines may sit
# in different zones. Any IANA name, e.g. Europe/Madrid or America/Toronto.
# billing_zone: Europe/Madrid

# Count Claude Code work (incl. remote-driven and planning sessions) by watching
# session transcripts. Captures work that produces no local CPU/focus. Transcript
# activity overrides pause; counting continues until <grace> after the last turn.
# transcript_tracking: true
# transcript_grace: 10m          # a session counts this long after its last turn
# transcript_roots: [~/.claude/projects, ~/.claude-work/projects]  # default: ~/.claude*/projects
# opencode_db: ~/.local/share/opencode/opencode.db   # "off" disables opencode session tracking
# codex_root: ~/.codex/sessions                       # "off" disables Codex session tracking
`
}
