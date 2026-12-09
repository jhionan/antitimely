package cli

import (
	"fmt"
	"net/rpc"
	"os"
	"time"

	"github.com/rian/antitimely/internal/daemon"
	"github.com/rian/antitimely/internal/localrpc"
)

// DefaultSocketPath returns the daemon's configured local RPC endpoint.
func DefaultSocketPath() (string, error) {
	cfg, err := configuredDaemon()
	return cfg.SocketPath, err
}

func configuredDaemon() (daemon.Config, error) {
	cfg, err := daemon.DefaultConfig()
	if err != nil {
		return cfg, err
	}
	path, err := daemon.DefaultConfigFilePath()
	if err != nil {
		return cfg, err
	}
	fc, err := daemon.LoadFileConfig(path)
	if err == nil {
		// Match daemon startup, which retains applied settings if a later
		// field is invalid.
		_ = fc.ApplyTo(&cfg)
	}
	return cfg, nil
}

// Dial connects to the daemon's local net/rpc server.
func Dial(socketPath string) (*rpc.Client, error) {
	conn, err := localrpc.Dial(socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w (is `antitimely daemon` running?)", socketPath, err)
	}
	return rpc.NewClient(conn), nil
}

// billingLocation is the zone billing dates are read and shown in: the
// daemon's billing_zone setting, so every device agrees on where a day ends.
// An unloadable zone falls back to the machine's own with a warning.
func billingLocation() *time.Location {
	cfg, err := configuredDaemon()
	if err == nil {
		var loc *time.Location
		if loc, err = cfg.Location(); err == nil {
			return loc
		}
	}
	fmt.Fprintf(os.Stderr, "warning: billing zone unavailable (%v); using the machine's local time zone\n", err)
	return time.Local
}

// announceSyncWait tells the user why a generate or hours call may pause: with
// sync configured the daemon asks the other devices to upload first, which can
// take about a minute when one is asleep. Silent without a sync endpoint.
func announceSyncWait() {
	if cfg, err := configuredDaemon(); err == nil && cfg.Sync.Endpoint != "" {
		fmt.Fprintln(os.Stderr, "Asking other devices to sync...")
	}
}
