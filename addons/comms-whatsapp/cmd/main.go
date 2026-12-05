// shipyard-comms-whatsapp links this machine to the user's WhatsApp as a
// companion device ("Linked devices") and keeps a local, TTL-bound archive
// of the chats the user chooses to watch.
//
// Unlike shipyard-comms (stateless, one operation per run), WhatsApp needs
// a persistent connection, so this addon has a daemon (`serve`) that runs
// under `shipyard service`. The other subcommands work with the daemon
// running or stopped: they read and write the same SQLite files.
//
// Subcommands:
//
//	--version | -v        print the version
//	--account <id>        (global) act on this account instead of the default
//	accounts …            list, add, remove, rename the paired numbers
//	pair [--phone N]      link a device (QR code, or 8-char code by phone number)
//	serve                 run the daemon (what the service manager runs)
//	status [--json]       pairing, daemon and archive summary
//	chats                 list known chats
//	watch <chat>          start archiving a chat
//	unwatch <chat>        stop archiving a chat and delete its history
//	history <chat>        print archived messages
//	send <chat> --text T  send a message through the daemon's policy
//	allow|deny <chat>     edit the send allowlist
//	group info <group>    member counts of a group (cached, paced)
//	members track <group> record join/leave/promote/demote events
//	pause|resume          stop or restart all sending
//	tool <name>           crew exec tool (JSON stdin → envelope stdout)
//	tools install         write wa_* tool definitions for crew
//	logout [--local]      unlink the device and delete the local keys
//	config [set K V]      show or change settings
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/app"
	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "shipyard-comms-whatsapp:", err)
		var exit *wa.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.Code)
		}
		os.Exit(1)
	}
}

// env bundles what every subcommand needs; tests build one against a
// temp directory.
type env struct {
	// paths is the layout of the account the command acts on (--account,
	// else the default account); account is its id, and accountErr why it
	// could not be resolved (reported by commands that need an account).
	paths      wa.Paths
	account    string
	accountErr error
	// explicitAccount is the --account flag as given ("" when absent).
	explicitAccount string
	stdin           io.Reader
	stdout          io.Writer
	stderr          io.Writer
}

// needAccount fails a command that acts on an account when --account
// named none that exists.
func (e env) needAccount() error { return e.accountErr }

// forAccount returns e acting on account id ("" keeps e as it is).
func (e env) forAccount(id string) (env, error) {
	if id == "" {
		return e, e.accountErr
	}
	reg, err := wa.LoadRegistry(e.paths.Home)
	if err != nil {
		return e, err
	}
	a, err := reg.Resolve(id)
	if err != nil {
		return e, err
	}
	e.account, e.paths, e.accountErr, e.explicitAccount = a.ID, a.Paths(e.paths.Home), nil, id
	return e, nil
}

// splitAccountFlag removes the global --account flag from args.
func splitAccountFlag(args []string) (rest []string, account string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return append(rest, args[i:]...), account, nil
		case a == "--account" || a == "-account":
			if i+1 >= len(args) {
				return nil, "", errors.New("--account needs an account id")
			}
			account = args[i+1]
			i++
		case strings.HasPrefix(a, "--account=") || strings.HasPrefix(a, "-account="):
			_, account, _ = strings.Cut(a, "=")
		default:
			rest = append(rest, a)
		}
	}
	return rest, account, nil
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-v" || args[0] == "version") {
		fmt.Fprintln(stdout, app.Version)
		return nil
	}
	args, account, err := splitAccountFlag(args)
	if err != nil {
		return err
	}
	home, err := wa.Home()
	if err != nil {
		return err
	}
	e := env{explicitAccount: account, stdin: stdin, stdout: stdout, stderr: stderr}
	reg, err := wa.LoadRegistry(home)
	if err != nil {
		return err
	}
	if a, err := reg.Resolve(account); err != nil {
		// Commands that act on an account report it; the rest (help,
		// accounts, serve, api) do not need one.
		e.accountErr, e.paths = err, wa.PathsAt(home)
	} else {
		e.account, e.paths = a.ID, a.Paths(home)
	}
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		args = []string{"help"}
	}
	if err := dispatch(ctx, e, args); !errors.Is(err, errHelpShown) {
		return err
	}
	return nil
}

func dispatch(ctx context.Context, e env, args []string) error {
	rest := args[1:]
	switch args[0] {
	case "help", "serve", "accounts", "api", "tools":
	default:
		if err := e.needAccount(); err != nil {
			return err
		}
	}
	switch args[0] {
	case "help":
		return runHelp(ctx, e, rest)
	case "accounts":
		return runAccounts(ctx, e, rest)
	case "pair":
		return runPair(ctx, e, rest)
	case "serve":
		return runServe(ctx, e, rest)
	case "status":
		return runStatus(ctx, e, rest)
	case "chats":
		return runChats(ctx, e, rest)
	case "watch":
		return runWatch(ctx, e, rest)
	case "unwatch":
		return runUnwatch(ctx, e, rest)
	case "history":
		return runHistory(ctx, e, rest)
	case "send":
		return runSend(ctx, e, rest)
	case "allow":
		return runAllow(ctx, e, rest, true)
	case "deny":
		return runAllow(ctx, e, rest, false)
	case "pause":
		return runPause(ctx, e, rest, true)
	case "resume":
		return runPause(ctx, e, rest, false)
	case "route":
		return runRoute(ctx, e, rest)
	case "publish":
		return runPublish(ctx, e, rest)
	case "group":
		return runGroup(ctx, e, rest)
	case "members":
		return runMembers(ctx, e, rest)
	case "limits":
		return runLimits(ctx, e, rest)
	case "api":
		return runAPI(ctx, e, rest)
	case "sent":
		return runSent(ctx, e, rest)
	case "tool":
		return runTool(ctx, e, rest)
	case "tools":
		return runToolsInstall(ctx, e, rest)
	case "logout":
		return runLogout(ctx, e, rest)
	case "config":
		return runConfig(ctx, e, rest)
	default:
		return fmt.Errorf("unknown command %q; run '%s help' for the list", args[0], progName())
	}
}
