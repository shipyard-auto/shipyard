package wa

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa/archive"
	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

const (
	codeOpen      = "AbCdEfGhIjKlMnOpQrStUv" // a plain group
	codeApproval  = "ApPrOvAlReQuIrEd123456" // admin approval required
	codeCommunity = "CoMmUnItYpArEnT1234567"
	codeRevoked   = "ReVoKeDlInK12345678901"
	codeBogus     = "NoSuChGrOuP12345678901"
)

var (
	openGroup     = types.NewJID("120363000000000101", types.GroupServer)
	approvalGroup = types.NewJID("120363000000000102", types.GroupServer)
	communityJID  = types.NewJID("120363000000000103", types.GroupServer)
)

// fakeGroupClient plays WhatsApp for invites, joins and leaves.
type fakeGroupClient struct {
	connected  bool
	lookups    map[string]int
	joins      []string
	leaves     []types.JID
	joinErr    error
	leaveErr   error
	inviteErr  error
	approveNow bool // the approval group lets the account straight in
}

func newFakeGroupClient() *fakeGroupClient {
	return &fakeGroupClient{connected: true, lookups: map[string]int{}}
}

func (f *fakeGroupClient) Connected() bool { return f.connected }

func (f *fakeGroupClient) InviteInfo(_ context.Context, code string) (*types.GroupInfo, error) {
	f.lookups[code]++
	if f.inviteErr != nil {
		return nil, f.inviteErr
	}
	g := &types.GroupInfo{ParticipantCount: 812}
	switch code {
	case codeOpen:
		g.JID, g.Name = openGroup, "Ofertas do Zé"
	case codeApproval:
		g.JID, g.Name = approvalGroup, "Clube Fechado"
		g.IsJoinApprovalRequired = true
	case codeCommunity:
		g.JID, g.Name = communityJID, "Comunidade Ofertas"
		g.IsParent = true
	case codeRevoked:
		return nil, whatsmeow.ErrInviteLinkRevoked
	default:
		return nil, whatsmeow.ErrInviteLinkInvalid
	}
	return g, nil
}

func (f *fakeGroupClient) JoinWithLink(_ context.Context, code string) (types.JID, bool, error) {
	f.joins = append(f.joins, code)
	if f.joinErr != nil {
		return types.EmptyJID, false, f.joinErr
	}
	switch code {
	case codeOpen:
		return openGroup, false, nil
	case codeApproval:
		return approvalGroup, !f.approveNow, nil
	}
	return types.EmptyJID, false, whatsmeow.ErrInviteLinkInvalid
}

func (f *fakeGroupClient) Leave(_ context.Context, jid types.JID) error {
	f.leaves = append(f.leaves, jid)
	return f.leaveErr
}

type joinHarness struct {
	m      *Membership
	arch   *archive.Store
	client *fakeGroupClient
	cfg    Config
	now    time.Time
	events []SelfEvent
}

var t0Join = time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)

func newJoinHarness(t *testing.T) *joinHarness {
	t.Helper()
	arch, err := archive.Open(context.Background(), filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = arch.Close() })
	h := &joinHarness{arch: arch, client: newFakeGroupClient(), cfg: DefaultConfig(), now: t0Join}
	h.cfg.AllowJoins = true
	arch.WithClock(func() time.Time { return h.now })
	log := slog.New(yardlogs.NopHandler())
	h.m = &Membership{
		Archive: arch,
		Client:  h.client,
		Config:  func() (Config, error) { return h.cfg, nil },
		Self:    &SelfEvents{Archive: arch, Log: log, Publish: func(ev SelfEvent) bool { h.events = append(h.events, ev); return true }},
		Log:     log,
		Now:     func() time.Time { return h.now },
	}
	return h
}

func (h *joinHarness) join(invite string) (JoinResult, error) {
	return h.m.Join(context.Background(), JoinRequest{Invite: invite})
}

func (h *joinHarness) actions() []string {
	var out []string
	for _, e := range h.events {
		out = append(out, e.Action)
	}
	return out
}

func TestParseInvite(t *testing.T) {
	for _, in := range []string{
		codeOpen,
		"https://chat.whatsapp.com/" + codeOpen,
		"http://chat.whatsapp.com/" + codeOpen + "/",
		"HTTPS://CHAT.WHATSAPP.COM/" + codeOpen + "?mode=ac_t",
		"chat.whatsapp.com/invite/" + codeOpen,
		"  https://www.chat.whatsapp.com/" + codeOpen + "#x  ",
	} {
		if got, err := ParseInvite(in); err != nil || got != codeOpen {
			t.Fatalf("ParseInvite(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "hello", "https://example.com/" + codeOpen, "https://chat.whatsapp.com/abc",
		"https://whatsapp.com/channel/0029VaAbCdEfGhIjKlMnOp", codeOpen + "!"} {
		if _, err := ParseInvite(in); codeOf(err) != CodeInviteInvalid {
			t.Fatalf("ParseInvite(%q) err=%v", in, err)
		}
	}
}

func TestJoinDirectAddsGroupToCatalogAndPublishesOnce(t *testing.T) {
	h := newJoinHarness(t)
	ctx := context.Background()
	res, err := h.join("https://chat.whatsapp.com/" + codeOpen)
	if err != nil || res.State != JoinStateJoined || res.JID != openGroup.String() || res.Name != "Ofertas do Zé" ||
		res.Participants != 812 || res.ApprovalRequired {
		t.Fatalf("join = %+v, %v", res, err)
	}
	// Right after: in the catalog as a participating group, watchable.
	c, err := h.arch.GetChat(ctx, openGroup.String())
	if err != nil || c.Kind != archive.KindGroup || c.Name != "Ofertas do Zé" || !c.LeftAt.IsZero() {
		t.Fatalf("catalog = %+v, %v", c, err)
	}
	mustDo(t, h.arch.Watch(ctx, openGroup.String(), 7*24*time.Hour))

	// WhatsApp's own notification of the same join is not a second event.
	(&Handler{Archive: h.arch, Dir: newFakeDir(), Log: h.m.Log, Self: h.m.Self}).Handle(ctx,
		&events.JoinedGroup{Reason: "invite", GroupInfo: types.GroupInfo{JID: openGroup, GroupName: types.GroupName{Name: "Ofertas do Zé"}}})
	if got := h.actions(); len(got) != 1 || got[0] != SelfJoined {
		t.Fatalf("events = %v", got)
	}
	ev := h.events[0]
	if ev.SchemaVersion != 1 || ev.ChatJID != openGroup.String() || ev.Via == nil || *ev.Via != ViaInviteLink ||
		len(ev.ID) < 12 || ev.ID[:10] != "evt_wa_gs_" {
		t.Fatalf("event = %+v", ev)
	}

	// Idempotent: the same link again is already_member, sends nothing and
	// spends no limit.
	res, err = h.join(codeOpen)
	if err != nil || res.State != JoinStateAlreadyMember || len(h.client.joins) != 1 {
		t.Fatalf("second join = %+v, %v (joins %v)", res, err, h.client.joins)
	}
	if n, _ := h.arch.CountJoins(ctx, time.Time{}); n != 1 {
		t.Fatalf("join log rows = %d", n)
	}
}

func TestJoinPendingWhenApprovalRequired(t *testing.T) {
	h := newJoinHarness(t)
	ctx := context.Background()
	res, err := h.join(codeApproval)
	if err != nil || res.State != JoinStatePending || res.JID != approvalGroup.String() || !res.ApprovalRequired {
		t.Fatalf("join = %+v, %v", res, err)
	}
	if member, _ := h.arch.IsMember(ctx, approvalGroup.String()); member {
		t.Fatal("a pending request must not put the group in the catalog as joined")
	}
	if got := h.actions(); len(got) != 1 || got[0] != SelfRequestSent {
		t.Fatalf("events = %v", got)
	}
	// Asking again while pending sends nothing.
	h.now = h.now.Add(time.Hour)
	res, err = h.join(codeApproval)
	if err != nil || res.State != JoinStatePending || len(h.client.joins) != 1 {
		t.Fatalf("second join = %+v, %v (joins %v)", res, err, h.client.joins)
	}
	// An admin approves hours later: WhatsApp's notification completes it.
	(&Handler{Archive: h.arch, Dir: newFakeDir(), Log: h.m.Log, Self: h.m.Self}).Handle(ctx,
		&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: approvalGroup, GroupName: types.GroupName{Name: "Clube Fechado"}}})
	if got := h.actions(); len(got) != 2 || got[1] != SelfJoined {
		t.Fatalf("events after approval = %v", got)
	}
	if member, _ := h.arch.IsMember(ctx, approvalGroup.String()); !member {
		t.Fatal("approved group not in the catalog")
	}
	// The pending request counted against the limit; the join that
	// followed the approval did not add another.
	rep, err := BuildLimitsReport(ctx, h.arch, h.cfg, h.now, nil)
	if err != nil || rep.Joins.Used != 1 || rep.Joins.Remaining != 2 || !rep.AllowJoins {
		t.Fatalf("limits = %+v, %v", rep.Joins, err)
	}
}

func TestJoinApprovalGroupThatLetsInIsJoined(t *testing.T) {
	h := newJoinHarness(t)
	h.client.approveNow = true
	res, err := h.join(codeApproval)
	if err != nil || res.State != JoinStateJoined {
		t.Fatalf("join = %+v, %v", res, err)
	}
}

func TestJoinRefusalsBeforeWhatsApp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		invite string
		setup  func(h *joinHarness)
		code   SendCode
	}{
		{"malformed", "https://chat.whatsapp.com/oops", nil, CodeInviteInvalid},
		{"no such group", codeBogus, nil, CodeInviteInvalid},
		{"revoked", codeRevoked, nil, CodeInviteRevoked},
		{"community", codeCommunity, nil, CodeNotAGroup},
		{"opt-in off", codeOpen, func(h *joinHarness) { h.cfg.AllowJoins = false }, CodeJoinsDisabled},
		{"paused", codeOpen, func(h *joinHarness) { h.cfg.Paused = true }, CodePaused},
		{"disconnected", codeOpen, func(h *joinHarness) { h.client.connected = false }, CodeNotConnected},
		{"lookup failed", codeOpen, func(h *joinHarness) { h.client.inviteErr = errors.New("timeout") }, CodeFetchFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newJoinHarness(t)
			if tc.setup != nil {
				tc.setup(h)
			}
			_, err := h.join(tc.invite)
			if codeOf(err) != tc.code {
				t.Fatalf("err = %v, want %s", err, tc.code)
			}
			if len(h.client.joins) != 0 || len(h.events) != 0 {
				t.Fatalf("join request sent (%v) or event published (%v)", h.client.joins, h.events)
			}
			if n, _ := h.arch.CountJoins(context.Background(), time.Time{}); n != 0 {
				t.Fatalf("refusal recorded as a join (%d)", n)
			}
		})
	}
}

func TestJoinFailedByWhatsAppIsTypedAndPaced(t *testing.T) {
	h := newJoinHarness(t)
	h.client.joinErr = errors.New("server returned error 500: group is full")
	_, err := h.join(codeOpen)
	var se *SendError
	if !errors.As(err, &se) || se.Code != CodeJoinFailed || se.Msg == "" {
		t.Fatalf("err = %v", err)
	}
	// The failed request went out: it spaces the next one but does not
	// use up the daily limit.
	h.client.joinErr = nil
	h.now = h.now.Add(time.Minute)
	if _, err := h.join(codeOpen); codeOf(err) != CodeRateLimited {
		t.Fatalf("join right after a failure: %v", err)
	}
	rep, _ := BuildLimitsReport(context.Background(), h.arch, h.cfg, h.now, nil)
	if rep.Joins.Used != 0 || rep.NextJoinAt.IsZero() {
		t.Fatalf("limits after failure = %+v next=%v", rep.Joins, rep.NextJoinAt)
	}
	// Revoked at join time (after a cached lookup) maps to invite_revoked.
	h.now = h.now.Add(time.Hour)
	h.client.joinErr = whatsmeow.ErrInviteLinkRevoked
	if _, err := h.join(codeOpen); codeOf(err) != CodeInviteRevoked {
		t.Fatalf("revoked at join: %v", err)
	}
}

func TestJoinLimitAndInterval(t *testing.T) {
	h := newJoinHarness(t)
	ctx := context.Background()
	if _, err := h.join(codeOpen); err != nil {
		t.Fatal(err)
	}
	// Within join_interval (10m): refused with the wait.
	h.now = h.now.Add(4 * time.Minute)
	_, err := h.join(codeApproval)
	var se *SendError
	if !errors.As(err, &se) || se.Code != CodeRateLimited || se.RetryAfter != 6*time.Minute {
		t.Fatalf("interval refusal = %#v", err)
	}
	// already_member is answered even while paced: no request is needed.
	if res, err := h.join(codeOpen); err != nil || res.State != JoinStateAlreadyMember {
		t.Fatalf("already member while paced = %+v, %v", res, err)
	}
	// limits.joins (here 2/1d): the second request passes once spaced, a
	// third waits for the first to leave the window.
	h.cfg.Limits.Joins = "2/1d"
	h.now = h.now.Add(10 * time.Minute)
	if res, err := h.join(codeApproval); err != nil || res.State != JoinStatePending {
		t.Fatalf("second join = %+v, %v", res, err)
	}
	h.now = h.now.Add(time.Hour)
	_, err = h.arch.MarkLeft(ctx, openGroup.String(), h.now) // so the open group can be joined again
	mustDo(t, err)
	_, err = h.join(codeOpen)
	if !errors.As(err, &se) || se.Code != CodeRateLimited || se.RetryAfter != t0Join.Add(24*time.Hour).Sub(h.now) {
		t.Fatalf("limit refusal = %#v", err)
	}
	if len(h.client.joins) != 2 {
		t.Fatalf("join requests = %v", h.client.joins)
	}
	// Once the oldest leaves the window, joining works again.
	h.now = t0Join.Add(24*time.Hour + time.Second)
	if res, err := h.join(codeOpen); err != nil || res.State != JoinStateJoined {
		t.Fatalf("join after window = %+v, %v", res, err)
	}
}

func TestPreviewIsCachedPacedAndReportsMembership(t *testing.T) {
	h := newJoinHarness(t)
	ctx := context.Background()
	h.cfg.AllowJoins, h.cfg.Paused = false, true // preview is a read: neither applies
	info, err := h.m.Preview(ctx, "https://chat.whatsapp.com/"+codeApproval, false)
	if err != nil || info.JID != approvalGroup.String() || !info.ApprovalRequired || info.Participants != 812 ||
		info.AlreadyMember || info.Cached {
		t.Fatalf("preview = %+v, %v", info, err)
	}
	info, err = h.m.Preview(ctx, codeApproval, true) // refresh within the pace: cached
	if err != nil || !info.Cached || h.client.lookups[codeApproval] != 1 {
		t.Fatalf("paced refresh = %+v, %v (lookups %d)", info, err, h.client.lookups[codeApproval])
	}
	h.now = h.now.Add(2 * time.Minute)
	if _, err := h.m.Preview(ctx, codeApproval, true); err != nil || h.client.lookups[codeApproval] != 2 {
		t.Fatalf("refresh after pace: %v (lookups %d)", err, h.client.lookups[codeApproval])
	}
	// A refusal is served again within the pace, without asking WhatsApp.
	for range 3 {
		if _, err := h.m.Preview(ctx, codeRevoked, false); codeOf(err) != CodeInviteRevoked {
			t.Fatalf("revoked preview: %v", err)
		}
	}
	if h.client.lookups[codeRevoked] != 1 {
		t.Fatalf("revoked lookups = %d", h.client.lookups[codeRevoked])
	}
	info, _ = h.m.Preview(ctx, codeCommunity, false)
	if !info.Community {
		t.Fatalf("community preview = %+v", info)
	}
	// already_member comes from the catalog at answer time.
	_, err = h.arch.MarkJoined(ctx, approvalGroup.String(), "Clube Fechado")
	mustDo(t, err)
	if info, _ := h.m.Preview(ctx, codeApproval, false); !info.AlreadyMember {
		t.Fatalf("member preview = %+v", info)
	}
	h.client.connected = false
	h.now = h.now.Add(time.Hour)
	if _, err := h.m.Preview(ctx, codeOpen, false); codeOf(err) != CodeNotConnected {
		t.Fatalf("disconnected preview: %v", err)
	}
}

func TestLeaveStopsWatchAndTrackingAndIsIdempotent(t *testing.T) {
	h := newJoinHarness(t)
	ctx := context.Background()
	_, err := h.arch.MarkJoined(ctx, openGroup.String(), "Ofertas do Zé")
	mustDo(t, err)
	mustDo(t, h.arch.Watch(ctx, openGroup.String(), 0))
	_, err = h.arch.SetMembersTracked(ctx, openGroup.String(), true)
	mustDo(t, err)
	_, err = h.arch.InsertMessage(ctx, archive.Message{ChatJID: openGroup.String(), ID: "m1", SenderJID: "x", Timestamp: h.now, Kind: "text", Text: "oferta"})
	mustDo(t, err)

	h.cfg.AllowJoins = false // leaving never needs the opt-in
	res, err := h.m.Leave(ctx, LeaveRequest{Chat: "ofertas do ze"})
	if err != nil || res.State != LeaveStateLeft || res.JID != openGroup.String() || !res.StoppedWatch || !res.StoppedTracking {
		t.Fatalf("leave = %+v, %v", res, err)
	}
	c, _ := h.arch.GetChat(ctx, openGroup.String())
	if c.LeftAt.IsZero() || c.Watched || c.Messages != 1 {
		t.Fatalf("after leave: %+v (history must stay until its TTL)", c)
	}
	if tracked, _ := h.arch.MembersTracked(ctx, openGroup.String()); tracked {
		t.Fatal("tracking not stopped")
	}
	if got := h.actions(); len(got) != 1 || got[0] != SelfLeft {
		t.Fatalf("events = %v", got)
	}
	// WhatsApp's notification of the same leave adds nothing; a second
	// leave sends nothing.
	(&Handler{Archive: h.arch, Dir: newFakeDir(), Log: h.m.Log, Self: h.m.Self}).Handle(ctx,
		&events.GroupInfo{JID: openGroup, Sender: &ownLID, Leave: []types.JID{ownLID}})
	res, err = h.m.Leave(ctx, LeaveRequest{Chat: openGroup.String()})
	if err != nil || res.State != LeaveStateAlreadyLeft || len(h.client.leaves) != 1 || len(h.events) != 1 {
		t.Fatalf("second leave = %+v, %v (leaves %v, events %v)", res, err, h.client.leaves, h.actions())
	}
}

func TestLeaveRefusals(t *testing.T) {
	h := newJoinHarness(t)
	ctx := context.Background()
	_, err := h.arch.MarkJoined(ctx, openGroup.String(), "Ofertas do Zé")
	mustDo(t, err)
	mustDo(t, h.arch.UpsertChat(ctx, momPN.String(), "Mãe", archive.KindDM))

	if _, err := h.m.Leave(ctx, LeaveRequest{Chat: "Mãe"}); codeOf(err) != CodeNotAGroup {
		t.Fatalf("leave a contact: %v", err)
	}
	if _, err := h.m.Leave(ctx, LeaveRequest{Chat: "nobody"}); codeOf(err) != CodeUnknownChat {
		t.Fatalf("leave unknown: %v", err)
	}
	h.cfg.Paused = true
	if _, err := h.m.Leave(ctx, LeaveRequest{Chat: openGroup.String()}); codeOf(err) != CodePaused {
		t.Fatalf("leave paused: %v", err)
	}
	h.cfg.Paused = false
	h.client.connected = false
	if _, err := h.m.Leave(ctx, LeaveRequest{Chat: openGroup.String()}); codeOf(err) != CodeNotConnected {
		t.Fatalf("leave disconnected: %v", err)
	}
	h.client.connected = true
	h.client.leaveErr = errors.New("server returned error 500")
	if _, err := h.m.Leave(ctx, LeaveRequest{Chat: openGroup.String()}); codeOf(err) != CodeLeaveFailed {
		t.Fatalf("leave refused by WhatsApp: %v", err)
	}
	if member, _ := h.arch.IsMember(ctx, openGroup.String()); !member || len(h.events) != 0 {
		t.Fatal("a failed leave changed the catalog")
	}
	// WhatsApp says the account is not in it: the catalog was stale.
	h.client.leaveErr = whatsmeow.ErrIQForbidden
	res, err := h.m.Leave(ctx, LeaveRequest{Chat: openGroup.String()})
	if err != nil || res.State != LeaveStateAlreadyLeft {
		t.Fatalf("stale leave = %+v, %v", res, err)
	}
	if member, _ := h.arch.IsMember(ctx, openGroup.String()); member {
		t.Fatal("stale membership not corrected")
	}
}

func TestInviteRefHidesTheCode(t *testing.T) {
	ref := InviteRefWith(NewMemberHasher(make([]byte, 32)))(codeOpen)
	if len(ref) > 16 || ref[:4] != codeOpen[:4] || ref == codeOpen || ref != InviteRefWith(NewMemberHasher(make([]byte, 32)))(codeOpen) {
		t.Fatalf("ref = %q", ref)
	}
}
