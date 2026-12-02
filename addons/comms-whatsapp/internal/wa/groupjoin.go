package wa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa/archive"
	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

// Joining and leaving groups by invite link. Joining is visible to the
// group and, done in bursts, is a pattern WhatsApp penalizes, so like
// sending it lives behind the daemon's policy: an opt-in (allow_joins), a
// limit (limits.joins), a minimum interval (join_interval), pause and the
// connection, checked before the join request goes out. Invites are
// credentials — whoever has the link gets in — so they are never stored
// or logged in full.

// JoinScopeName lets an API client inspect invites and join groups
// ("whatsapp.join", no resource: the group is not known before joining)
// and leave them ("whatsapp.join:<group jid>", a glob, or no resource).
// It grants no access to messages or membership.
const JoinScopeName = "whatsapp.join"

// JoinScope is the scope a client needs to leave one group, and the scope
// of its whatsapp.group.self events.
func JoinScope(chatJID string) string { return JoinScopeName + ":" + chatJID }

// Join refusals, in addition to paused, not_connected, rate_limited,
// invalid and unknown_chat.
const (
	CodeJoinsDisabled SendCode = "joins_disabled"
	CodeInviteInvalid SendCode = "invite_invalid"
	CodeInviteRevoked SendCode = "invite_revoked"
	CodeNotAGroup     SendCode = "not_a_group"
	CodeJoinFailed    SendCode = "join_failed"
	CodeLeaveFailed   SendCode = "leave_failed"
	// CodeFetchFailed: WhatsApp did not answer an invite lookup.
	CodeFetchFailed SendCode = "fetch_failed"
)

// Join and leave outcomes.
const (
	JoinStateJoined        = "joined"
	JoinStatePending       = "pending"
	JoinStateAlreadyMember = "already_member"
	LeaveStateLeft         = "left"
	LeaveStateAlreadyLeft  = "already_left"
)

// Invite lookup pacing, and how long a pending request is remembered: a
// second join within it answers pending without asking WhatsApp again.
const (
	InviteTTL         = 10 * time.Minute
	InviteMinInterval = time.Minute
	PendingMemory     = 24 * time.Hour
	groupOpTimeout    = 30 * time.Second
)

// GroupClient is the WhatsApp side of joining and leaving. An interface so
// the policy can be tested without WhatsApp.
type GroupClient interface {
	Connected() bool
	// InviteInfo resolves an invite code without joining.
	InviteInfo(ctx context.Context, code string) (*types.GroupInfo, error)
	// JoinWithLink joins by invite code. pending is true when the group
	// requires an admin's approval and the request is waiting for it.
	JoinWithLink(ctx context.Context, code string) (jid types.JID, pending bool, err error)
	Leave(ctx context.Context, jid types.JID) error
}

// InviteInfo describes the group behind an invite. Members are never
// listed: counts only, like group info.
type InviteInfo struct {
	JID              string    `json:"jid"`
	Name             string    `json:"name"`
	Participants     int       `json:"participants"`
	ApprovalRequired bool      `json:"approval_required"`
	Announce         bool      `json:"announce"`  // only admins post
	Community        bool      `json:"community"` // a community (parent group): cannot be joined here
	AlreadyMember    bool      `json:"already_member"`
	FetchedAt        time.Time `json:"fetched_at"`
	Cached           bool      `json:"cached"`
}

// JoinRequest is one join by invite link or code.
type JoinRequest struct {
	Invite string `json:"invite"`
	// Client is the API client behind the request (set by the API from
	// fairway's identity, never read from the socket).
	Client string `json:"-"`
}

// JoinResult is the outcome of a join.
type JoinResult struct {
	State            string `json:"state"` // joined|pending|already_member
	JID              string `json:"jid"`
	Name             string `json:"name"`
	Participants     int    `json:"participants"`
	ApprovalRequired bool   `json:"approval_required"`
}

// LeaveRequest names the group to leave: JID, name or phone, like group
// info.
type LeaveRequest struct {
	Chat   string `json:"chat"`
	Client string `json:"-"`
}

// LeaveResult is the outcome of a leave.
type LeaveResult struct {
	State           string `json:"state"` // left|already_left
	JID             string `json:"jid"`
	Name            string `json:"name"`
	StoppedWatch    bool   `json:"stopped_watch"`
	StoppedTracking bool   `json:"stopped_tracking"`
}

// Membership joins and leaves groups under the daemon's policy.
type Membership struct {
	Archive *archive.Store
	Client  GroupClient
	// Config is re-read on every call, so 'config set allow-joins',
	// 'limits set joins' and 'pause' apply without a restart.
	Config func() (Config, error)
	Self   *SelfEvents
	// InviteRef identifies an invite in logs without revealing it; nil
	// logs a short prefix only.
	InviteRef func(code string) string
	Log       *slog.Logger
	Now       func() time.Time

	mu sync.Mutex // serializes joins and leaves: limits are check-then-act

	invMu   sync.Mutex
	invites map[string]*inviteEntry
}

type inviteEntry struct {
	mu          sync.Mutex
	info        *InviteInfo
	err         error // refusal of the last lookup, served within the min interval
	lastAttempt time.Time
}

var inviteCodeRe = regexp.MustCompile(`^[A-Za-z0-9]{16,32}$`)

// ParseInvite extracts the code from "https://chat.whatsapp.com/<code>"
// (scheme optional, query ignored) or a bare code.
func ParseInvite(s string) (string, error) {
	t := strings.TrimSpace(s)
	low := strings.ToLower(t)
	for _, p := range []string{"https://", "http://"} {
		if strings.HasPrefix(low, p) {
			t, low = t[len(p):], low[len(p):]
		}
	}
	if strings.HasPrefix(low, "www.") {
		t, low = t[4:], low[4:]
	}
	if strings.HasPrefix(low, "chat.whatsapp.com/") {
		t, low = t[len("chat.whatsapp.com/"):], low[len("chat.whatsapp.com/"):]
		if strings.HasPrefix(low, "invite/") {
			t = t[len("invite/"):]
		}
	}
	if i := strings.IndexAny(t, "?#"); i >= 0 {
		t = t[:i]
	}
	t = strings.TrimSuffix(t, "/")
	if !inviteCodeRe.MatchString(t) {
		return "", refuse(CodeInviteInvalid, "not a WhatsApp group invite: want https://chat.whatsapp.com/<code> or the code itself")
	}
	return t, nil
}

func (m *Membership) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Membership) inviteRef(code string) string {
	if m.InviteRef != nil {
		return m.InviteRef(code)
	}
	return code[:4] + "…"
}

// Preview resolves an invite without joining. It is a read: neither
// allow_joins nor pause applies, but lookups are cached and paced.
func (m *Membership) Preview(ctx context.Context, invite string, refresh bool) (InviteInfo, error) {
	code, err := ParseInvite(invite)
	if err != nil {
		return InviteInfo{}, err
	}
	info, err := m.inviteInfo(ctx, code, refresh)
	if err != nil {
		m.Log.Warn(yardlogs.EventWAGroupInvite, slog.String(yardlogs.KeyMessage, "invite lookup refused or failed"),
			slog.String(yardlogs.KeyInvite, m.inviteRef(code)), slog.String(yardlogs.KeyErrorKind, errCode(err)),
			slog.String(yardlogs.KeyError, err.Error()))
		return info, err
	}
	if info.AlreadyMember, err = m.Archive.IsMember(ctx, info.JID); err != nil {
		return info, err
	}
	m.Log.Info(yardlogs.EventWAGroupInvite, slog.String(yardlogs.KeyMessage, "invite looked up"),
		slog.String(yardlogs.KeyInvite, m.inviteRef(code)), slog.String(yardlogs.KeyChatJID, info.JID),
		slog.Int(yardlogs.KeyCount, info.Participants))
	return info, nil
}

// inviteInfo serves a lookup from the cache when younger than InviteTTL;
// WhatsApp is asked at most once per InviteMinInterval per code, and a
// refusal (invalid, revoked) is served again within that interval.
func (m *Membership) inviteInfo(ctx context.Context, code string, refresh bool) (InviteInfo, error) {
	m.invMu.Lock()
	if m.invites == nil {
		m.invites = map[string]*inviteEntry{}
	}
	e, ok := m.invites[code]
	if !ok {
		e = &inviteEntry{}
		m.invites[code] = e
	}
	m.invMu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	now := m.now()
	paced := !e.lastAttempt.IsZero() && now.Sub(e.lastAttempt) < InviteMinInterval
	if e.info != nil && (paced || (!refresh && now.Sub(e.info.FetchedAt) < InviteTTL)) {
		out := *e.info
		out.Cached = true
		return out, nil
	}
	if paced {
		if e.err != nil {
			return InviteInfo{}, e.err
		}
		se := refuse(CodeRateLimited, "this invite was looked up %s ago; try again shortly", now.Sub(e.lastAttempt).Round(time.Second))
		se.RetryAfter = InviteMinInterval - now.Sub(e.lastAttempt)
		return InviteInfo{}, se
	}
	if !m.Client.Connected() {
		return InviteInfo{}, refuse(CodeNotConnected, "the daemon is not connected to WhatsApp right now")
	}
	e.lastAttempt = now
	fctx, cancel := context.WithTimeout(ctx, groupOpTimeout)
	defer cancel()
	raw, err := m.Client.InviteInfo(fctx, code)
	if err != nil {
		e.info = nil
		switch {
		case errors.Is(err, whatsmeow.ErrInviteLinkRevoked):
			e.err = refuse(CodeInviteRevoked, "this invite link was revoked")
		case errors.Is(err, whatsmeow.ErrInviteLinkInvalid):
			e.err = refuse(CodeInviteInvalid, "this invite link is not valid (malformed, expired or no such group)")
		default:
			e.err = nil
			return InviteInfo{}, refuse(CodeFetchFailed, "WhatsApp did not answer the invite lookup: %v", err)
		}
		return InviteInfo{}, e.err
	}
	info := InviteInfo{
		JID: raw.JID.ToNonAD().String(), Name: raw.Name, Participants: max(raw.ParticipantCount, len(raw.Participants)),
		ApprovalRequired: raw.IsJoinApprovalRequired, Announce: raw.IsAnnounce, Community: raw.IsParent,
		FetchedAt: now.UTC(),
	}
	e.info, e.err = &info, nil
	return info, nil
}

// Join joins a group by invite under the policy. pending and
// already_member are successes; refusals are *SendError.
func (m *Membership) Join(ctx context.Context, req JoinRequest) (JoinResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, err := m.join(ctx, req)
	ref := "?"
	if code, perr := ParseInvite(req.Invite); perr == nil {
		ref = m.inviteRef(code)
	}
	if err != nil {
		m.Log.Warn(yardlogs.EventWAGroupJoin, slog.String(yardlogs.KeyMessage, "group join refused or failed"),
			slog.String(yardlogs.KeyInvite, ref), slog.String(yardlogs.KeyChatJID, res.JID),
			slog.String(yardlogs.KeyClientID, req.Client), slog.String(yardlogs.KeyCaller, caller(req.Client)),
			slog.String(yardlogs.KeyErrorKind, errCode(err)), slog.String(yardlogs.KeyError, err.Error()))
		return res, err
	}
	m.Log.Info(yardlogs.EventWAGroupJoin, slog.String(yardlogs.KeyMessage, "group join: "+res.State),
		slog.String(yardlogs.KeyInvite, ref), slog.String(yardlogs.KeyChatJID, res.JID),
		slog.String(yardlogs.KeyClientID, req.Client), slog.String(yardlogs.KeyCaller, caller(req.Client)),
		slog.String(yardlogs.KeyState, res.State))
	return res, nil
}

func (m *Membership) join(ctx context.Context, req JoinRequest) (JoinResult, error) {
	code, err := ParseInvite(req.Invite)
	if err != nil {
		return JoinResult{}, err
	}
	cfg, err := m.Config()
	if err != nil {
		return JoinResult{}, err
	}
	switch {
	case !cfg.AllowJoins:
		return JoinResult{}, refuse(CodeJoinsDisabled, "joining groups is off ('config set allow-joins true' to enable)")
	case cfg.Paused:
		return JoinResult{}, refuse(CodePaused, "the account is paused: no joins, leaves or sends ('resume' to lift)")
	case !m.Client.Connected():
		return JoinResult{}, refuse(CodeNotConnected, "the daemon is not connected to WhatsApp right now")
	}
	info, err := m.inviteInfo(ctx, code, false)
	if err != nil {
		return JoinResult{}, err
	}
	res := JoinResult{JID: info.JID, Name: info.Name, Participants: info.Participants, ApprovalRequired: info.ApprovalRequired}
	if info.Community {
		return res, refuse(CodeNotAGroup, "%s is a community, not a group; join one of its groups by that group's own link", info.Name)
	}
	member, err := m.Archive.IsMember(ctx, info.JID)
	if err != nil {
		return res, err
	}
	if member {
		res.State = JoinStateAlreadyMember
		return res, nil
	}
	now := m.now()
	if last, ok, err := m.Archive.LastJoin(ctx, info.JID); err != nil {
		return res, err
	} else if ok && last.State == archive.JoinPending && now.Sub(last.Timestamp) < PendingMemory {
		res.State = JoinStatePending
		return res, nil
	}
	if se, err := m.joinAllowed(ctx, cfg, now); err != nil || se != nil {
		if err != nil {
			return res, err
		}
		return res, se
	}

	jctx, cancel := context.WithTimeout(ctx, groupOpTimeout)
	defer cancel()
	jid, pending, err := m.Client.JoinWithLink(jctx, code)
	bg := context.WithoutCancel(ctx)
	if err != nil {
		m.record(bg, archive.Join{Timestamp: now, ChatJID: info.JID, State: archive.JoinFailed, Client: req.Client})
		m.forgetInvite(code)
		switch {
		case errors.Is(err, whatsmeow.ErrInviteLinkRevoked):
			return res, refuse(CodeInviteRevoked, "this invite link was revoked")
		case errors.Is(err, whatsmeow.ErrInviteLinkInvalid):
			return res, refuse(CodeInviteInvalid, "this invite link is not valid (malformed, expired or no such group)")
		}
		return res, refuse(CodeJoinFailed, "WhatsApp refused the join: %v", err)
	}
	// The request went out: from here on failures are logged, not
	// returned, so the caller never repeats a join that happened.
	if !jid.IsEmpty() {
		res.JID = jid.ToNonAD().String()
	}
	res.State, res.ApprovalRequired = JoinStateJoined, res.ApprovalRequired || pending
	state := archive.JoinJoined
	if pending {
		res.State, state = JoinStatePending, archive.JoinPending
	}
	m.record(bg, archive.Join{Timestamp: now, ChatJID: res.JID, State: state, Client: req.Client})
	if pending {
		m.Self.RequestSent(bg, res.JID, res.Name, now)
	} else {
		m.Self.Joined(bg, res.JID, res.Name, ViaInviteLink, now)
	}
	return res, nil
}

// joinAllowed applies limits.joins (joined and pending requests in the
// window) and join_interval (since the last request of any outcome).
func (m *Membership) joinAllowed(ctx context.Context, cfg Config, now time.Time) (*SendError, error) {
	rate := cfg.ParsedLimits().Joins
	u, err := joinUsage(ctx, m.Archive, rate, now)
	if err != nil {
		return nil, err
	}
	if u.Remaining == 0 {
		se := refuse(CodeRateLimited, "%d group joins in the last %s (limit: %s); next slot at %s",
			u.Used, FormatDuration(rate.Window), rate.Human(), u.NextFreeAt.Local().Format("15:04:05"))
		se.RetryAfter = time.Duration(u.RetryAfterSeconds) * time.Second
		return se, nil
	}
	interval := cfg.JoinIntervalDuration()
	last, ok, err := m.Archive.LastJoin(ctx, "")
	if err != nil {
		return nil, err
	}
	if ok {
		if wait := last.Timestamp.Add(interval).Sub(now); wait > 0 {
			se := refuse(CodeRateLimited, "the last join request was %s ago; joins are spaced at least %s apart",
				now.Sub(last.Timestamp).Round(time.Second), FormatDuration(interval))
			se.RetryAfter = wait
			return se, nil
		}
	}
	return nil, nil
}

// Leave leaves a group. Pause applies (the account does not act while
// paused), allow_joins and the join limits do not.
func (m *Membership) Leave(ctx context.Context, req LeaveRequest) (LeaveResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, err := m.leave(ctx, req)
	if err != nil {
		m.Log.Warn(yardlogs.EventWAGroupLeave, slog.String(yardlogs.KeyMessage, "group leave refused or failed"),
			slog.String(yardlogs.KeyChatJID, res.JID), slog.String(yardlogs.KeyClientID, req.Client),
			slog.String(yardlogs.KeyCaller, caller(req.Client)), slog.String(yardlogs.KeyErrorKind, errCode(err)),
			slog.String(yardlogs.KeyError, err.Error()))
		return res, err
	}
	m.Log.Info(yardlogs.EventWAGroupLeave, slog.String(yardlogs.KeyMessage, "group leave: "+res.State),
		slog.String(yardlogs.KeyChatJID, res.JID), slog.String(yardlogs.KeyClientID, req.Client),
		slog.String(yardlogs.KeyCaller, caller(req.Client)), slog.String(yardlogs.KeyState, res.State))
	return res, nil
}

func (m *Membership) leave(ctx context.Context, req LeaveRequest) (LeaveResult, error) {
	chat, err := ResolveChat(ctx, m.Archive, req.Chat)
	var amb *archive.AmbiguousError
	switch {
	case errors.As(err, &amb):
		return LeaveResult{}, refuse(CodeInvalid, "%v", amb)
	case errors.Is(err, archive.ErrNotFound):
		return LeaveResult{}, refuse(CodeUnknownChat, "%q is not in the catalog (see 'chats --search')", req.Chat)
	case err != nil:
		return LeaveResult{}, err
	}
	res := LeaveResult{JID: chat.JID, Name: chat.Name}
	if chat.Kind != archive.KindGroup {
		return res, refuse(CodeNotAGroup, "%s is not a group", chat.Name)
	}
	cfg, err := m.Config()
	if err != nil {
		return res, err
	}
	if cfg.Paused {
		return res, refuse(CodePaused, "the account is paused: no joins, leaves or sends ('resume' to lift)")
	}
	if !chat.LeftAt.IsZero() {
		res.State = LeaveStateAlreadyLeft
		return res, nil
	}
	if !m.Client.Connected() {
		return res, refuse(CodeNotConnected, "the daemon is not connected to WhatsApp right now")
	}
	jid, err := types.ParseJID(chat.JID)
	if err != nil {
		return res, refuse(CodeInvalid, "chat %q is not a group JID", chat.JID)
	}
	lctx, cancel := context.WithTimeout(ctx, groupOpTimeout)
	defer cancel()
	res.State = LeaveStateLeft
	if err := m.Client.Leave(lctx, jid); err != nil {
		if !errors.Is(err, whatsmeow.ErrIQForbidden) && !errors.Is(err, whatsmeow.ErrIQNotFound) {
			return res, refuse(CodeLeaveFailed, "WhatsApp refused to leave: %v", err)
		}
		// WhatsApp says the account is not in the group: the catalog was
		// stale. Record that and answer like a repeated leave.
		res.State = LeaveStateAlreadyLeft
	}
	lg, err := m.Self.Left(context.WithoutCancel(ctx), chat.JID, false, m.now())
	if err == nil {
		res.StoppedWatch, res.StoppedTracking = lg.StoppedWatch, lg.StoppedTracking
	}
	return res, nil
}

func (m *Membership) record(ctx context.Context, j archive.Join) {
	if err := m.Archive.RecordJoin(ctx, j); err != nil {
		m.Log.Error(yardlogs.EventWAArchiveError, slog.String(yardlogs.KeyMessage, "recording a join request failed"),
			slog.String(yardlogs.KeyChatJID, j.ChatJID), slog.String(yardlogs.KeyError, err.Error()))
	}
}

func (m *Membership) forgetInvite(code string) {
	m.invMu.Lock()
	delete(m.invites, code)
	m.invMu.Unlock()
}

func caller(client string) string {
	if client == "" {
		return "cli"
	}
	return "api"
}

func errCode(err error) string {
	var se *SendError
	if errors.As(err, &se) {
		return string(se.Code)
	}
	return "internal"
}

// InviteRefWith returns an InviteRef that logs the first 4 characters and
// a keyed hash, so two log lines about one invite can be matched without
// the invite being recoverable.
func InviteRefWith(h MemberHasher) func(string) string {
	return func(code string) string { return code[:4] + "…" + h.Hash("invite\x00" + code)[:8] }
}

// clientGroups adapts *whatsmeow.Client to GroupClient.
type clientGroups struct{ cli *whatsmeow.Client }

// Groups returns the whatsmeow-backed GroupClient for this session.
func (s *Session) Groups() GroupClient { return clientGroups{cli: s.Client} }

func (c clientGroups) Connected() bool { return c.cli.IsConnected() && c.cli.IsLoggedIn() }

func (c clientGroups) InviteInfo(ctx context.Context, code string) (*types.GroupInfo, error) {
	return c.cli.GetGroupInfoFromLink(ctx, code)
}

// JoinWithLink sends the join itself instead of calling whatsmeow's
// JoinGroupWithLink, which returns the group's JID both when the account
// joined and when the request waits for approval: the answer's node says
// which, and only here can it be read.
func (c clientGroups) JoinWithLink(ctx context.Context, code string) (types.JID, bool, error) {
	//nolint:staticcheck // SA1019: no public API exposes the join answer's node
	resp, err := c.cli.DangerousInternals().SendGroupIQ(ctx, "set", types.GroupServerJID, waBinary.Node{
		Tag: "invite", Attrs: waBinary.Attrs{"code": code},
	})
	switch {
	case errors.Is(err, whatsmeow.ErrIQGone):
		return types.EmptyJID, false, fmt.Errorf("%w: %w", whatsmeow.ErrInviteLinkRevoked, err)
	case errors.Is(err, whatsmeow.ErrIQNotAcceptable):
		return types.EmptyJID, false, fmt.Errorf("%w: %w", whatsmeow.ErrInviteLinkInvalid, err)
	case err != nil:
		return types.EmptyJID, false, err
	}
	if n, ok := resp.GetOptionalChildByTag("membership_approval_request"); ok {
		return n.AttrGetter().JID("jid"), true, nil
	}
	if n, ok := resp.GetOptionalChildByTag("group"); ok {
		return n.AttrGetter().JID("jid"), false, nil
	}
	return types.EmptyJID, false, errors.New("unexpected answer to the join request (no group in it)")
}

func (c clientGroups) Leave(ctx context.Context, jid types.JID) error {
	return c.cli.LeaveGroup(ctx, jid)
}
