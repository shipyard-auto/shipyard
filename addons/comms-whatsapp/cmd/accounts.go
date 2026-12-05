package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"text/tabwriter"
	"time"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa"
)

// ── accounts ─────────────────────────────────────────────────────────────

func runAccounts(ctx context.Context, e env, args []string) error {
	fs := newFlags("accounts", e)
	asJSON := fs.Bool("json", false, "emit JSON (list)")
	label := fs.String("label", "", "display label (add)")
	purge := fs.Bool("purge", false, "also unlink the device and delete the account's session, archive and files (remove)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	usage := fmt.Errorf("usage: accounts [list] | add <id> [--label L] | default <id> | rename <id> <new-id> | label <id> <label> | remove <id> [--purge] (see '%s help accounts')", progName())
	sub := "list"
	if len(pos) > 0 {
		sub, pos = pos[0], pos[1:]
	}
	home := e.paths.Home
	switch {
	case sub == "list" && len(pos) == 0:
		return listAccounts(ctx, e, *asJSON)
	case sub == "add" && len(pos) == 1:
		reg, err := wa.UpdateRegistry(home, func(r *wa.Registry) error {
			_, err := r.Add(pos[0], *label, time.Now())
			return err
		})
		if err != nil {
			return err
		}
		a, _ := reg.Find(pos[0])
		if err := a.Paths(home).Ensure(); err != nil {
			return err
		}
		notifyDaemon(ctx, e)
		fmt.Fprintf(e.stdout, "Account %s added. Pair it with:\n  %s pair --account %s   (or --phone <number> for a code)\n", a.ID, progName(), a.ID)
		return nil
	case sub == "default" && len(pos) == 1:
		if _, err := wa.UpdateRegistry(home, func(r *wa.Registry) error { return r.SetDefault(pos[0]) }); err != nil {
			return err
		}
		notifyDaemon(ctx, e)
		fmt.Fprintf(e.stdout, "%s is now the default account: commands and API calls without an account act on it.\n", pos[0])
		fmt.Fprintln(e.stdout, "Clients granted scopes without an account (e.g. whatsapp.read:<chat>) now reach this account instead.")
		return nil
	case sub == "rename" && len(pos) == 2:
		if _, err := wa.UpdateRegistry(home, func(r *wa.Registry) error { return r.Rename(pos[0], pos[1]) }); err != nil {
			return err
		}
		notifyDaemon(ctx, e)
		fmt.Fprintf(e.stdout, "Account %s is now %s. Update scopes, channels and scripts that name it.\n", pos[0], pos[1])
		return nil
	case sub == "label" && len(pos) == 2:
		if _, err := wa.UpdateRegistry(home, func(r *wa.Registry) error { return r.SetLabel(pos[0], pos[1]) }); err != nil {
			return err
		}
		fmt.Fprintf(e.stdout, "%s: label set.\n", pos[0])
		return nil
	case sub == "remove" && len(pos) == 1:
		return removeAccount(ctx, e, pos[0], *purge)
	default:
		return usage
	}
}

func listAccounts(_ context.Context, e env, asJSON bool) error {
	now := time.Now()
	states, _, err := wa.ReadAccountStates(e.paths.Home, now)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(e.stdout, states)
	}
	if len(states) == 0 {
		fmt.Fprintf(e.stdout, "No accounts. Add one with '%s accounts add <id>'.\n", progName())
		return nil
	}
	printAccounts(e.stdout, states, now)
	return nil
}

func printAccounts(w io.Writer, states []wa.AccountState, now time.Time) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	defer func() { _ = tw.Flush() }()
	fmt.Fprintln(tw, "ID\tLABEL\tPHONE\tSTATE\tLAST MESSAGE")
	for _, st := range states {
		id := st.ID
		if st.Default {
			id += " *"
		}
		phone := "-"
		if st.Phone != "" {
			phone = "+" + st.Phone
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", id, dash(st.Label), phone, accountStateText(st, now), ago(st.LastMessageAt, now))
	}
	fmt.Fprintln(tw, "(* default)")
}

func accountStateText(st wa.AccountState, now time.Time) string {
	switch {
	case !st.Paired:
		return "not paired"
	case !st.Running:
		return "daemon not running"
	case st.State == wa.StateConnected:
		return fmt.Sprintf("connected for %s", now.Sub(st.Since).Round(time.Second))
	default:
		s := string(st.State)
		if st.Detail != "" {
			s += " (" + st.Detail + ")"
		}
		return s
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func ago(t, now time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return now.Sub(t).Round(time.Minute).String() + " ago"
}

// removeAccount unregisters an account. The daemon lets go of it first;
// with purge the device is also unlinked (best effort) and the account's
// files deleted.
func removeAccount(ctx context.Context, e env, id string, purge bool) error {
	reg, err := wa.LoadRegistry(e.paths.Home)
	if err != nil {
		return err
	}
	a, ok := reg.Find(id)
	if !ok {
		return fmt.Errorf("%w %q", wa.ErrUnknownAccount, id)
	}
	if id == reg.Default && len(reg.Accounts) > 1 {
		return fmt.Errorf("%q is the default account: choose another one first ('accounts default <id>')", id)
	}
	ae := e
	ae.account, ae.paths = a.ID, a.Paths(e.paths.Home)
	if _, err := holdAccount(ctx, ae); err != nil {
		return err
	}
	unlinked := false
	if purge {
		if _, err := os.Stat(ae.paths.Session); err == nil {
			cfg, _ := loadConfig(ae)
			log, done := logger(false)
			err := wa.Logout(ctx, wa.LogoutOptions{Paths: ae.paths, Config: cfg, Log: log})
			done()
			if err != nil {
				fmt.Fprintf(e.stderr, "Could not unlink the device (%v); remove it under Linked devices on the phone.\n", err)
			} else {
				unlinked = true
			}
		}
	}
	if _, err := wa.UpdateRegistry(e.paths.Home, func(r *wa.Registry) error {
		_, err := r.Remove(id)
		return err
	}); err != nil {
		notifyDaemon(ctx, e)
		return err
	}
	notifyDaemon(ctx, e)
	if !purge {
		fmt.Fprintf(e.stdout, "Account %s removed. Its files stay in %s (add it again with the same id to reuse them, or rerun with --purge).\n", id, ae.paths.Dir)
		return nil
	}
	if err := purgeAccountFiles(a, ae.paths); err != nil {
		return err
	}
	msg := "Account %s removed and its files deleted."
	if unlinked {
		msg = "Account %s removed, device unlinked and its files deleted."
	}
	fmt.Fprintf(e.stdout, msg+"\n", id)
	return nil
}

// purgeAccountFiles deletes an account's session, archive, media and
// status. An account in its own directory loses the whole directory; the
// root account keeps config.json, which also holds the installation's
// api_addr and fairway_addr.
func purgeAccountFiles(a wa.Account, p wa.Paths) error {
	if a.Dir != "" {
		return os.RemoveAll(p.Dir)
	}
	var errs []error
	for _, base := range []string{p.Session, p.Archive} {
		for _, f := range []string{base, base + "-wal", base + "-shm"} {
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	for _, f := range []string{filepath.Join(p.Dir, "media"), p.Status} {
		if err := os.RemoveAll(f); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
