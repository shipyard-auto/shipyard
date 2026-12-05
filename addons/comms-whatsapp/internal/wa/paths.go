// Package wa is the domain layer of shipyard-comms-whatsapp: on-disk
// layout, configuration, daemon status, the linked-device session and the
// event handling that feeds the local archive.
package wa

import (
	"fmt"
	"os"
	"path/filepath"
)

// Paths is the on-disk layout of one account under
// ~/.shipyard/comms/whatsapp/ (see Account.Paths). The first group of
// fields belongs to the account; the rest is shared by the installation.
type Paths struct {
	// Account is the id these paths belong to ("" for PathsAt, which is
	// the layout of the root account).
	Account string
	Dir     string // the account's directory, 0700 (the root for the root account)
	Config  string // config.json — the account's policy and settings
	Session string // session.db — whatsmeow keys and device state
	Archive string // archive.db — archived messages of watched chats
	RunDir  string // run/, 0700
	Status  string // run/status.json — the account's state, written by the daemon
	Lock    string // run/wa.lock — held by whichever process owns the session

	// Home is the addon root, shared by every account.
	Home string
	// HomeRun is <home>/run, where the daemon's socket and lock live.
	HomeRun string
	// DaemonLock is held by the daemon process for its whole life, so two
	// daemons never run side by side (each account also has its Lock).
	DaemonLock string
	// InstallConfig is <home>/config.json: the root account's config, whose
	// api_addr and fairway_addr apply to the whole installation.
	InstallConfig string
	Socket        string // <home>/run/wa.sock — the daemon's control socket
	// APIToken is the query API's shared secret with fairway (0600), and
	// APIRoutes the directory of generated fairway route definitions.
	APIToken  string
	APIRoutes string
	// Uploads holds API uploads in progress (0700); emptied at start.
	Uploads string
	// MembersKey is the secret member hashes are keyed with (0600). Losing
	// it makes new hashes unlinkable to old ones.
	MembersKey string
	// FairwayDir is the sibling fairway addon's state, read (never
	// written) to find where to deliver inbound events.
	FairwayDir string
}

// Home returns the whatsapp addon root: $SHIPYARD_HOME/comms/whatsapp when
// SHIPYARD_HOME is set, otherwise ~/.shipyard/comms/whatsapp. Mirrors
// comms.CommsHome; duplicated because addons must not import each other's
// internals.
func Home() (string, error) {
	if h := os.Getenv("SHIPYARD_HOME"); h != "" {
		return filepath.Join(h, "comms", "whatsapp"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("whatsapp: resolve home dir: %w", err)
	}
	return filepath.Join(h, ".shipyard", "comms", "whatsapp"), nil
}

// PathsAt returns the layout rooted at dir.
func PathsAt(dir string) Paths {
	run := filepath.Join(dir, "run")
	return Paths{
		Dir:           dir,
		Config:        filepath.Join(dir, "config.json"),
		Session:       filepath.Join(dir, "session.db"),
		Archive:       filepath.Join(dir, "archive.db"),
		RunDir:        run,
		Status:        filepath.Join(run, "status.json"),
		Lock:          filepath.Join(run, "wa.lock"),
		Home:          dir,
		HomeRun:       run,
		DaemonLock:    filepath.Join(run, "daemon.lock"),
		InstallConfig: filepath.Join(dir, "config.json"),
		Socket:        filepath.Join(run, "wa.sock"),
		APIToken:      filepath.Join(dir, "api.token"),
		APIRoutes:     filepath.Join(dir, "api-routes"),
		Uploads:       filepath.Join(dir, "uploads"),
		MembersKey:    filepath.Join(dir, "members.key"),
		// dir is <shipyard home>/comms/whatsapp.
		FairwayDir: filepath.Join(filepath.Dir(filepath.Dir(dir)), "fairway"),
	}
}

// DefaultPaths resolves Home and returns its layout.
func DefaultPaths() (Paths, error) {
	dir, err := Home()
	if err != nil {
		return Paths{}, err
	}
	return PathsAt(dir), nil
}

// Ensure creates the root, the account and their run directories with
// mode 0700. Message content lives here, so the directories are never
// group/world readable.
func (p Paths) Ensure() error {
	for _, d := range []string{p.Home, p.HomeRun, p.Dir, p.RunDir} {
		if d == "" {
			continue
		}
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("whatsapp: create %s: %w", d, err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return fmt.Errorf("whatsapp: chmod %s: %w", d, err)
		}
	}
	return nil
}
