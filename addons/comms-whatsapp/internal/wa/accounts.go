package wa

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Accounts: one installation holds several paired numbers. Each account has
// its own directory (session, archive, config, status, lock); the
// installation shares the control socket, the query API, fairway delivery
// and the member-hash key. accounts.json at the addon root lists them.
//
// The number paired before accounts existed keeps living at the root
// (Dir ""), so an upgrade moves no file and needs no new pairing: an
// installation without accounts.json is one implicit account, "default",
// at the root.

// DefaultAccountID names the implicit account of an installation without
// accounts.json.
const DefaultAccountID = "default"

// MaxAccounts bounds the accounts of one installation: each one is a live
// WhatsApp connection with its own keys and SQLite files.
const MaxAccounts = 10

// RegistryVersion is the on-disk schema of accounts.json.
const RegistryVersion = 1

var accountIDRe = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)

// ValidateAccountID checks an id: lower-case letter, then up to 15 letters
// or digits. Ids appear in scopes ("whatsapp.read:<id>/<chat>"), so they
// never contain '/', ':' or '*'.
func ValidateAccountID(id string) error {
	if !accountIDRe.MatchString(id) {
		return fmt.Errorf("account id %q: use a lower-case letter followed by up to 15 letters or digits (e.g. principal, n2)", id)
	}
	return nil
}

// Account is one paired (or to-be-paired) number.
type Account struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	// Dir is the account's directory relative to the addon root; "" is the
	// root itself (the number that predates accounts).
	Dir       string    `json:"dir"`
	CreatedAt time.Time `json:"created_at,omitzero"`
}

// Registry is accounts.json.
type Registry struct {
	Version  int       `json:"version"`
	Default  string    `json:"default"`
	Accounts []Account `json:"accounts"`
}

// ErrUnknownAccount is returned for an id that is not registered.
var ErrUnknownAccount = errors.New("unknown account")

func implicitRegistry() Registry {
	return Registry{Version: RegistryVersion, Default: DefaultAccountID,
		Accounts: []Account{{ID: DefaultAccountID}}}
}

// RegistryPath is accounts.json under the addon root.
func RegistryPath(home string) string { return filepath.Join(home, "accounts.json") }

// LoadRegistry reads accounts.json; a missing file is the implicit
// single-account installation.
func LoadRegistry(home string) (Registry, error) {
	raw, err := os.ReadFile(RegistryPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return implicitRegistry(), nil
	}
	if err != nil {
		return Registry{}, fmt.Errorf("accounts: read: %w", err)
	}
	var r Registry
	if err := json.Unmarshal(raw, &r); err != nil {
		return Registry{}, fmt.Errorf("accounts: parse %s: %w", RegistryPath(home), err)
	}
	if err := r.Validate(); err != nil {
		return Registry{}, err
	}
	return r, nil
}

// SaveRegistry validates r and writes it atomically (0600).
func SaveRegistry(home string, r Registry) error {
	r.Version = RegistryVersion
	if err := r.Validate(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("accounts: marshal: %w", err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	return writeFileAtomic(RegistryPath(home), append(raw, '\n'))
}

// Validate checks ids, directories and the default.
func (r Registry) Validate() error {
	if r.Version != RegistryVersion {
		return fmt.Errorf("accounts: unsupported version %d (expected %d)", r.Version, RegistryVersion)
	}
	if len(r.Accounts) > MaxAccounts {
		return fmt.Errorf("accounts: at most %d accounts per installation", MaxAccounts)
	}
	ids, dirs := map[string]bool{}, map[string]bool{}
	for _, a := range r.Accounts {
		if err := ValidateAccountID(a.ID); err != nil {
			return fmt.Errorf("accounts: %w", err)
		}
		if ids[a.ID] {
			return fmt.Errorf("accounts: duplicate id %q", a.ID)
		}
		ids[a.ID] = true
		if a.Dir != "" && (filepath.IsAbs(a.Dir) || strings.Contains(a.Dir, "..")) {
			return fmt.Errorf("accounts: %s: dir %q must be relative, inside the addon directory", a.ID, a.Dir)
		}
		if dirs[a.Dir] {
			return fmt.Errorf("accounts: two accounts share the directory %q", a.Dir)
		}
		dirs[a.Dir] = true
		if len(a.Label) > 60 {
			return fmt.Errorf("accounts: %s: label longer than 60 characters", a.ID)
		}
	}
	if len(r.Accounts) > 0 && !ids[r.Default] {
		return fmt.Errorf("accounts: default %q is not a registered account", r.Default)
	}
	if len(r.Accounts) == 0 && r.Default != "" {
		return errors.New("accounts: a default is set but there are no accounts")
	}
	return nil
}

// Find returns the account with id.
func (r Registry) Find(id string) (Account, bool) {
	for _, a := range r.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// Resolve returns the account named id, or the default for "".
func (r Registry) Resolve(id string) (Account, error) {
	if id == "" {
		id = r.Default
	}
	if a, ok := r.Find(id); ok {
		return a, nil
	}
	if len(r.Accounts) == 0 {
		return Account{}, fmt.Errorf("%w: no accounts are configured (add one with 'accounts add <id>')", ErrUnknownAccount)
	}
	return Account{}, fmt.Errorf("%w %q (known: %s)", ErrUnknownAccount, id, strings.Join(r.IDs(), ", "))
}

// IDs lists the account ids in registration order.
func (r Registry) IDs() []string {
	out := make([]string, 0, len(r.Accounts))
	for _, a := range r.Accounts {
		out = append(out, a.ID)
	}
	return out
}

// Add registers a new account with its own directory, accounts/<id>.
func (r *Registry) Add(id, label string, now time.Time) (Account, error) {
	if err := ValidateAccountID(id); err != nil {
		return Account{}, err
	}
	if _, ok := r.Find(id); ok {
		return Account{}, fmt.Errorf("account %q already exists", id)
	}
	if len(r.Accounts) >= MaxAccounts {
		return Account{}, fmt.Errorf("at most %d accounts per installation", MaxAccounts)
	}
	a := Account{ID: id, Label: label, Dir: filepath.Join("accounts", id), CreatedAt: now.UTC()}
	r.Accounts = append(r.Accounts, a)
	if r.Default == "" {
		r.Default = id
	}
	return a, nil
}

// Remove unregisters id. The default can only go when it is the last one.
func (r *Registry) Remove(id string) (Account, error) {
	a, ok := r.Find(id)
	if !ok {
		return Account{}, fmt.Errorf("%w %q", ErrUnknownAccount, id)
	}
	if id == r.Default && len(r.Accounts) > 1 {
		return Account{}, fmt.Errorf("%q is the default account: choose another one first ('accounts default <id>')", id)
	}
	r.Accounts = slices.DeleteFunc(r.Accounts, func(x Account) bool { return x.ID == id })
	if id == r.Default {
		r.Default = ""
	}
	return a, nil
}

// SetDefault makes id the account used when none is named.
func (r *Registry) SetDefault(id string) error {
	if _, ok := r.Find(id); !ok {
		return fmt.Errorf("%w %q", ErrUnknownAccount, id)
	}
	r.Default = id
	return nil
}

// Rename changes an account's id; its directory stays where it is.
func (r *Registry) Rename(from, to string) error {
	if err := ValidateAccountID(to); err != nil {
		return err
	}
	if _, ok := r.Find(to); ok {
		return fmt.Errorf("account %q already exists", to)
	}
	for i := range r.Accounts {
		if r.Accounts[i].ID == from {
			r.Accounts[i].ID = to
			if r.Default == from {
				r.Default = to
			}
			return nil
		}
	}
	return fmt.Errorf("%w %q", ErrUnknownAccount, from)
}

// SetLabel changes an account's display label.
func (r *Registry) SetLabel(id, label string) error {
	for i := range r.Accounts {
		if r.Accounts[i].ID == id {
			r.Accounts[i].Label = label
			return nil
		}
	}
	return fmt.Errorf("%w %q", ErrUnknownAccount, id)
}

// UpdateRegistry applies fn to accounts.json under an exclusive lock, so
// two CLI invocations never lose each other's change.
func UpdateRegistry(home string, fn func(*Registry) error) (Registry, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return Registry{}, fmt.Errorf("accounts: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(home, ".accounts.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return Registry{}, fmt.Errorf("accounts: lock: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return Registry{}, fmt.Errorf("accounts: lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	r, err := LoadRegistry(home)
	if err != nil {
		return Registry{}, err
	}
	if err := fn(&r); err != nil {
		return Registry{}, err
	}
	if err := SaveRegistry(home, r); err != nil {
		return Registry{}, err
	}
	return r, nil
}

// Paths returns the on-disk layout of account a under the addon root.
func (a Account) Paths(home string) Paths {
	p := PathsAt(home)
	p.Account = a.ID
	if a.Dir == "" {
		return p
	}
	dir := filepath.Join(home, a.Dir)
	run := filepath.Join(dir, "run")
	p.Dir = dir
	p.Config = filepath.Join(dir, "config.json")
	p.Session = filepath.Join(dir, "session.db")
	p.Archive = filepath.Join(dir, "archive.db")
	p.RunDir = run
	p.Status = filepath.Join(run, "status.json")
	p.Lock = filepath.Join(run, "wa.lock")
	return p
}
