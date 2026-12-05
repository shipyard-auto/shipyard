package wa

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

// selfHarness is a Handler with SelfEvents capturing what it publishes.
func selfHarness(t *testing.T) (*harness, *[]SelfEvent) {
	t.Helper()
	hs := newHarness(t)
	var got []SelfEvent
	hs.h.Self = &SelfEvents{Archive: hs.arch, Log: hs.h.Log, Publish: func(ev SelfEvent) bool { got = append(got, ev); return true }}
	return hs, &got
}

// A group joined from the phone (or the account added by an admin) is in
// the catalog at once, not on its first message or the next reconnect.
func TestJoinedGroupEventUpsertsCatalog(t *testing.T) {
	hs, got := selfHarness(t)
	ctx := context.Background()
	admin := shopLID
	hs.h.Handle(ctx, &events.JoinedGroup{Sender: &admin, GroupInfo: types.GroupInfo{JID: openGroup, GroupName: types.GroupName{Name: "Ofertas do Zé"}}})
	c, err := hs.arch.GetChat(ctx, openGroup.String())
	if err != nil || c.Name != "Ofertas do Zé" || c.Kind != "group" || !c.LeftAt.IsZero() {
		t.Fatalf("catalog = %+v, %v", c, err)
	}
	if len(*got) != 1 || (*got)[0].Action != SelfJoined || (*got)[0].Via == nil || *(*got)[0].Via != ViaAdded {
		t.Fatalf("events = %+v", *got)
	}
	// Redelivery (reconnect) is not a second event.
	hs.h.Handle(ctx, &events.JoinedGroup{Sender: &admin, GroupInfo: types.GroupInfo{JID: openGroup, GroupName: types.GroupName{Name: "Ofertas do Zé"}}})
	if len(*got) != 1 {
		t.Fatalf("redelivered join published again: %+v", *got)
	}
}

func TestOwnRemovalAndLeaveFromThePhone(t *testing.T) {
	hs, got := selfHarness(t)
	ctx := context.Background()
	hs.watch(t, family, "Família", "group")
	admin := momLID
	// An admin removes the account (by LID): removed, watch stops.
	hs.h.Handle(ctx, &events.GroupInfo{JID: family, Sender: &admin, Leave: []types.JID{ownLID}, Timestamp: ts})
	c, _ := hs.arch.GetChat(ctx, family.String())
	if c.LeftAt.IsZero() || c.Watched {
		t.Fatalf("after removal: %+v", c)
	}
	if len(*got) != 1 || (*got)[0].Action != SelfRemoved || (*got)[0].Via != nil || (*got)[0].ChatName != "Família" {
		t.Fatalf("events = %+v", *got)
	}
	// Re-added, then leaving from the phone (sender is the account's PN).
	hs.h.Handle(ctx, &events.GroupInfo{JID: family, Sender: &admin, Join: []types.JID{ownPN}, Timestamp: ts.Add(time.Minute)})
	self := ownPN
	hs.h.Handle(ctx, &events.GroupInfo{JID: family, Sender: &self, Leave: []types.JID{ownPN}, Timestamp: ts.Add(2 * time.Minute)})
	var actions []string
	for _, e := range *got {
		actions = append(actions, e.Action)
	}
	if len(actions) != 3 || actions[1] != SelfJoined || actions[2] != SelfLeft {
		t.Fatalf("actions = %v", actions)
	}
	// Someone else leaving is not about the account.
	hs.h.Handle(ctx, &events.GroupInfo{JID: family, Leave: []types.JID{momPN}, Timestamp: ts.Add(3 * time.Minute)})
	if len(*got) != 3 {
		t.Fatalf("another member's leave published: %+v", *got)
	}
}

// On connect, WhatsApp's list of joined groups corrects the catalog
// silently: no events, and watched groups keep their watch.
func TestRefreshCatalogReconcilesParticipation(t *testing.T) {
	hs, got := selfHarness(t)
	ctx := context.Background()
	stale := types.NewJID("120363000000000999", types.GroupServer)
	hs.watch(t, stale, "Grupo Antigo", "group")
	_, err := hs.arch.MarkLeft(ctx, family.String(), ts) // not in the catalog yet: no-op
	mustDo(t, err)
	mustDo(t, hs.arch.UpsertChat(ctx, family.String(), "Família", "group"))
	_, err = hs.arch.MarkLeft(ctx, family.String(), ts)
	mustDo(t, err)

	hs.h.RefreshCatalog(ctx) // fake directory: joined to Família only
	f, _ := hs.arch.GetChat(ctx, family.String())
	s, _ := hs.arch.GetChat(ctx, stale.String())
	if !f.LeftAt.IsZero() || s.LeftAt.IsZero() || !s.Watched {
		t.Fatalf("family=%+v stale=%+v", f, s)
	}
	if len(*got) != 0 {
		t.Fatalf("reconcile published events: %+v", *got)
	}
}

func TestSelfEventIDIsStable(t *testing.T) {
	a := selfEventID("", openGroup.String(), SelfJoined, ts)
	if a != selfEventID("", openGroup.String(), SelfJoined, ts) || a == selfEventID("", openGroup.String(), SelfLeft, ts) {
		t.Fatal("event ids must be stable per change and differ across changes")
	}
}

func TestRPCGroupJoinPreviewLeave(t *testing.T) {
	h := newOutbox(t)
	jh := newJoinHarness(t)
	sock := startRPCWith(t, &RPCServer{Outbox: h.ob, Tracker: NewTracker("", 1, nil), Log: h.ob.Log, Membership: jh.m})
	ctx := context.Background()

	var info InviteInfo
	if err := CallRPC(ctx, sock, "group_invite_info", InviteParams{Invite: codeApproval}, &info); err != nil || !info.ApprovalRequired {
		t.Fatalf("preview = %+v, %v", info, err)
	}
	var res JoinResult
	if err := CallRPC(ctx, sock, "group_join", InviteParams{Invite: codeOpen}, &res); err != nil || res.State != JoinStateJoined {
		t.Fatalf("join = %+v, %v", res, err)
	}
	err := CallRPC(ctx, sock, "group_join", InviteParams{Invite: codeApproval}, &res)
	var re *RPCError
	if !errors.As(err, &re) || re.SendError() == nil || re.SendError().Code != CodeRateLimited || re.Data.RetryAfterSeconds != 600 {
		t.Fatalf("paced join over rpc: %#v", err)
	}
	err = CallRPC(ctx, sock, "group_join", InviteParams{Invite: codeCommunity}, &res)
	if !errors.As(err, &re) || re.Data == nil || re.Data.Code != CodeNotAGroup || re.Code != -32023 {
		t.Fatalf("community over rpc: %#v", err)
	}
	var lr LeaveResult
	if err := CallRPC(ctx, sock, "group_leave", LeaveParams{Chat: openGroup.String()}, &lr); err != nil || lr.State != LeaveStateLeft {
		t.Fatalf("leave = %+v, %v", lr, err)
	}
	if err := CallRPC(ctx, sock, "group_join", map[string]any{"invite": 5}, &res); !errors.As(err, &re) || re.Data.Code != CodeInvalid {
		t.Fatalf("bad params: %v", err)
	}
}

func TestAPIJoinScopes(t *testing.T) {
	jh := newJoinHarness(t)
	ctx := context.Background()
	_, err := jh.arch.MarkJoined(ctx, promoA, "Fonte A")
	mustDo(t, err)
	api := &APIServer{
		Archive: jh.arch, Token: func() (string, error) { return testAPIToken, nil },
		Self: func() types.JID { return ownPN }, Log: slog.New(yardlogs.NopHandler()), Membership: jh.m,
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	f := &apiFixture{arch: jh.arch, srv: srv}

	// Joining needs whatsapp.join for every group: a grant for one group,
	// or read access, is not enough.
	for _, scopes := range []string{"whatsapp.read:*", "whatsapp.join:" + promoA, "whatsapp.members"} {
		if st := f.call(t, APIGroupInvitePath, "pm", scopes, InviteRequest{Invite: codeOpen}, nil); st != http.StatusForbidden {
			t.Fatalf("invite with %q: %d", scopes, st)
		}
		if st := f.call(t, APIGroupJoinPath, "pm", scopes, InviteRequest{Invite: codeOpen}, nil); st != http.StatusForbidden {
			t.Fatalf("join with %q: %d", scopes, st)
		}
	}
	var info InviteInfo
	if st := f.call(t, APIGroupInvitePath, "pm", "whatsapp.join", InviteRequest{Invite: "https://chat.whatsapp.com/" + codeOpen}, &info); st != 200 || info.JID != openGroup.String() {
		t.Fatalf("invite = %d %+v", st, info)
	}
	var res JoinResult
	if st := f.call(t, APIGroupJoinPath, "pm", "whatsapp.join:*", InviteRequest{Invite: codeOpen}, &res); st != 200 || res.State != JoinStateJoined {
		t.Fatalf("join = %d %+v", st, res)
	}
	// The join is attributed to the client.
	if last, ok, _ := jh.arch.LastJoin(ctx, openGroup.String()); !ok || last.Client != "pm" {
		t.Fatalf("join log = %+v", last)
	}
	// Joining grants no read access to the group.
	if st := f.call(t, APIMessagesPath, "pm", "whatsapp.join", MessagesRequest{Chat: openGroup.String()}, nil); st != http.StatusForbidden {
		t.Fatalf("read after join: %d", st)
	}
	var e apiErrorBody
	if st := f.call(t, APIGroupJoinPath, "pm", "whatsapp.join", InviteRequest{Invite: codeRevoked}, &e); st != http.StatusGone || e.Error.Code != "invite_revoked" {
		t.Fatalf("revoked = %d %+v", st, e)
	}
	if st := f.call(t, APIGroupJoinPath, "pm", "whatsapp.join", InviteRequest{Invite: "nope"}, &e); st != http.StatusBadRequest || e.Error.Code != "invite_invalid" {
		t.Fatalf("invalid = %d %+v", st, e)
	}
	jh.now = jh.now.Add(time.Minute)
	if st := f.call(t, APIGroupJoinPath, "pm", "whatsapp.join", InviteRequest{Invite: codeApproval}, &e); st != http.StatusTooManyRequests || e.Error.RetryAfterSeconds != 540 {
		t.Fatalf("paced = %d %+v", st, e)
	}
	jh.cfg.AllowJoins = false
	if st := f.call(t, APIGroupJoinPath, "pm", "whatsapp.join", InviteRequest{Invite: codeApproval}, &e); st != http.StatusForbidden || e.Error.Code != "joins_disabled" {
		t.Fatalf("disabled = %d %+v", st, e)
	}

	// Leaving is per group: whatsapp.join:<jid>.
	if st := f.call(t, APIGroupLeavePath, "pm", "whatsapp.join:"+promoA, LeaveAPIRequest{Chat: openGroup.String()}, nil); st != http.StatusForbidden {
		t.Fatalf("leave another group: %d", st)
	}
	var lr LeaveResult
	if st := f.call(t, APIGroupLeavePath, "pm", "whatsapp.join:"+promoA, LeaveAPIRequest{Chat: "Fonte A"}, &lr); st != 200 || lr.State != LeaveStateLeft || lr.JID != promoA {
		t.Fatalf("leave = %d %+v", st, lr)
	}
	if st := f.call(t, APIGroupLeavePath, "pm", "whatsapp.join", LeaveAPIRequest{Chat: openGroup.String()}, &lr); st != 200 || lr.State != LeaveStateLeft {
		t.Fatalf("leave with bare scope = %d %+v", st, lr)
	}
}
