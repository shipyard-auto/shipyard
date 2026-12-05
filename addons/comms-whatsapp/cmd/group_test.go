package main

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const testInvite = "AbCdEfGhIjKlMnOpQrStUv"

var invitedGroup = types.NewJID("120363000000000101", types.GroupServer)

// stubGroups knows one invite, to a group that lets the account in.
type stubGroups struct{ joins int }

func (s *stubGroups) Connected() bool { return true }
func (s *stubGroups) InviteInfo(_ context.Context, code string) (*types.GroupInfo, error) {
	if code != testInvite {
		return nil, whatsmeow.ErrInviteLinkInvalid
	}
	return &types.GroupInfo{JID: invitedGroup, GroupName: types.GroupName{Name: "Ofertas do Zé"}, ParticipantCount: 812}, nil
}
func (s *stubGroups) JoinWithLink(context.Context, string) (types.JID, bool, error) {
	s.joins++
	return invitedGroup, false, nil
}
func (s *stubGroups) Leave(context.Context, types.JID) error { return nil }

func TestGroupJoinPreviewLeaveCLI(t *testing.T) {
	daemonFixture(t)
	link := "https://chat.whatsapp.com/" + testInvite

	out, _, err := cliIn(t, "", "group", "preview", link)
	if err != nil || !strings.Contains(out, "Ofertas do Zé") || !strings.Contains(out, "812") || !regexp.MustCompile(`Already a member:\s+no`).MatchString(out) {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	// Joining is opt-in: refused (exit 3) until allow-joins.
	_, _, err = cliIn(t, "", "group", "join", link)
	if exitCode(err) != ExitRefused || !strings.Contains(err.Error(), "joins_disabled") {
		t.Fatalf("join without opt-in: %v", err)
	}
	if _, _, err := cliIn(t, "", "config", "set", "allow-joins", "true"); err != nil {
		t.Fatal(err)
	}
	out, _, err = cliIn(t, "", "group", "join", link, "--json")
	var res struct{ State, JID string }
	if err != nil || json.Unmarshal([]byte(out), &res) != nil || res.State != "joined" || res.JID != invitedGroup.String() {
		t.Fatalf("join: %v\n%s", err, out)
	}
	// Watchable right away, and listed.
	if _, _, err := cliIn(t, "", "watch", invitedGroup.String(), "--ttl", "7d"); err != nil {
		t.Fatalf("watch after join: %v", err)
	}
	out, _, _ = cliIn(t, "", "group", "join", testInvite)
	if !strings.Contains(out, "Already a member") {
		t.Fatalf("second join:\n%s", out)
	}
	out, _, _ = cliIn(t, "", "limits")
	if !strings.Contains(out, "1 used, 2 left") || !strings.Contains(out, "joining groups is on") || !strings.Contains(out, "next in") {
		t.Fatalf("limits after join:\n%s", out)
	}
	out, _, err = cliIn(t, "", "group", "leave", "Ofertas do Zé")
	if err != nil || !strings.Contains(out, "Left Ofertas do Zé") || !strings.Contains(out, "Watching and member tracking stopped") {
		t.Fatalf("leave: %v\n%s", err, out)
	}
	out, _, _ = cliIn(t, "", "chats", "--json", "--search", "zé")
	if !strings.Contains(out, `"left_at"`) {
		t.Fatalf("chats after leave:\n%s", out)
	}
	if _, _, err := cliIn(t, "", "group", "join", "not-a-link"); exitCode(err) != ExitRefused || !strings.Contains(err.Error(), "invite_invalid") {
		t.Fatalf("bad link: %v", err)
	}
	if _, _, err := cliIn(t, "", "group", "dance", "x"); err == nil || !strings.Contains(err.Error(), "group join") {
		t.Fatalf("usage: %v", err)
	}
}

func TestLimitsSetJoins(t *testing.T) {
	daemonFixture(t)
	out, _, err := cliIn(t, "", "limits", "set", "joins", "5/1d")
	if err != nil || !strings.Contains(out, "joins limit is now 5 per day") {
		t.Fatalf("set joins: %q %v", out, err)
	}
	out, _, err = cliIn(t, "", "limits", "set", "join-interval", "30m")
	if err != nil || !strings.Contains(out, "at least 30m apart") {
		t.Fatalf("set interval: %q %v", out, err)
	}
	if _, _, err := cliIn(t, "", "limits", "set", "join-interval", "5s"); err == nil {
		t.Fatal("interval under 1m accepted")
	}
	out, _, _ = cliIn(t, "", "limits", "--json")
	if !strings.Contains(out, `"joins"`) || !strings.Contains(out, `"join_interval": "30m"`) || !strings.Contains(out, `"allow_joins": false`) {
		t.Fatalf("json:\n%s", out)
	}
	out, _, _ = cliIn(t, "", "limits", "reset")
	if !strings.Contains(out, "3 per day") || !strings.Contains(out, "at least 10m") {
		t.Fatalf("reset:\n%s", out)
	}
}
