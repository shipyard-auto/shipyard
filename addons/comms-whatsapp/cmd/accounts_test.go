package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa"
)

func TestAccountsLifecycleCLI(t *testing.T) {
	root := setup(t)
	home := root.Home

	out, _, err := cli(t, "accounts")
	if err != nil || !strings.Contains(out, "default *") || !strings.Contains(out, "not paired") {
		t.Fatalf("implicit list: %v\n%s", err, out)
	}
	if out, _, err = cli(t, "accounts", "add", "n2", "--label", "Número 2"); err != nil || !strings.Contains(out, "pair --account n2") {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, "accounts", "n2", "run")); err != nil {
		t.Fatalf("account dir: %v", err)
	}
	if _, _, err := cli(t, "accounts", "rename", "default", "principal"); err != nil {
		t.Fatal(err)
	}
	out, _, _ = cli(t, "accounts", "--json")
	var states []wa.AccountState
	if err := json.Unmarshal([]byte(out), &states); err != nil || len(states) != 2 ||
		states[0].ID != "principal" || !states[0].Default || states[1].Label != "Número 2" {
		t.Fatalf("json list: %v %s", err, out)
	}
	// The renamed account still lives at the root.
	reg, _ := wa.LoadRegistry(home)
	if a, _ := reg.Find("principal"); a.Dir != "" {
		t.Fatalf("principal moved to %q", a.Dir)
	}

	if _, _, err := cli(t, "accounts", "remove", "principal"); err == nil {
		t.Fatal("removed the default while n2 exists")
	}
	if _, _, err := cli(t, "--account", "nope", "status"); !errors.Is(err, wa.ErrUnknownAccount) {
		t.Fatalf("unknown account err=%v", err)
	}
	if _, _, err := cli(t, "accounts", "default", "n2"); err != nil {
		t.Fatal(err)
	}
	if out, _, err = cli(t, "accounts", "remove", "principal", "--purge"); err != nil || !strings.Contains(out, "files deleted") {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	reg, _ = wa.LoadRegistry(home)
	if reg.Default != "n2" || len(reg.Accounts) != 1 {
		t.Fatalf("registry after remove=%+v", reg)
	}
}

// Sending policy is per account: pausing, allowlisting or changing limits
// on one leaves the other as it was, while api_addr is the installation's.
func TestAccountPolicyIsolationCLI(t *testing.T) {
	root := setup(t)
	seed(t, root)
	if _, _, err := cli(t, "accounts", "add", "n2"); err != nil {
		t.Fatal(err)
	}
	reg, _ := wa.LoadRegistry(root.Home)
	n2acct, _ := reg.Find("n2")
	n2 := n2acct.Paths(root.Home)
	seed(t, n2)

	for _, args := range [][]string{
		{"--account", "n2", "pause"},
		{"limits", "--account=n2", "set", "per-group", "2/1h"},
		{"--account", "n2", "config", "set", "allow-groups", "true"},
		{"--account", "n2", "allow", "Família"},
		{"config", "set", "api-addr", "127.0.0.1:9877", "--account", "n2"},
	} {
		if out, errOut, err := cli(t, args...); err != nil {
			t.Fatalf("%v: %v\n%s%s", args, err, out, errOut)
		}
	}
	def, _ := wa.LoadConfig(root.Config)
	other, _ := wa.LoadConfig(n2.Config)
	if def.Paused || !other.Paused {
		t.Fatalf("pause leaked: default=%v n2=%v", def.Paused, other.Paused)
	}
	if def.Limits.PerGroup == "2/1h" || other.Limits.PerGroup != "2/1h" {
		t.Fatalf("limits leaked: default=%s n2=%s", def.Limits.PerGroup, other.Limits.PerGroup)
	}
	if def.APIAddr != "127.0.0.1:9877" || other.APIAddr != "" {
		t.Fatalf("api-addr must land in the root config: default=%q n2=%q", def.APIAddr, other.APIAddr)
	}
	out, _, _ := cli(t, "chats", "--json")
	var chats []map[string]any
	_ = json.Unmarshal([]byte(out), &chats)
	for _, c := range chats {
		if c["name"] == "Família" && c["send_allowed"] == true {
			t.Fatalf("allowlist leaked to the default account: %v", c)
		}
	}
	out, _, _ = cli(t, "--account", "n2", "chats", "--json")
	if !strings.Contains(out, `"send_allowed": true`) {
		t.Fatalf("n2 allowlist missing:\n%s", out)
	}
	// status without --account shows both accounts.
	out, _, err := cli(t, "status")
	if err != nil || !strings.Contains(out, "── default · default") || !strings.Contains(out, "── n2") || !strings.Contains(out, "PAUSED") {
		t.Fatalf("status: %v\n%s", err, out)
	}
}
