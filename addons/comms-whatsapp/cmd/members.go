package main

import (
	"context"
	"errors"
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa"
	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa/archive"
)

// ── group ────────────────────────────────────────────────────────────────

func runGroup(ctx context.Context, e env, args []string) error {
	fs := newFlags("group", e)
	asJSON := fs.Bool("json", false, "emit JSON")
	refresh := fs.Bool("refresh", false, "info/preview: ask WhatsApp again instead of using the cache (still paced: once a minute per group or invite)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	usage := fmt.Errorf("usage: group info <group> | group preview <link|code> | group join <link|code> | group leave <group> [--json] (see '%s help group')", progName())
	if len(pos) != 2 {
		return usage
	}
	switch pos[0] {
	case "info":
		return groupInfo(ctx, e, pos[1], *refresh, *asJSON)
	case "preview":
		var info wa.InviteInfo
		if err := groupCall(ctx, e, "group_invite_info", wa.InviteParams{Invite: pos[1], Refresh: *refresh}, &info); err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(e.stdout, info)
		}
		tw := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintf(tw, "Group:\t%s\n", info.Name)
		fmt.Fprintf(tw, "JID:\t%s\n", info.JID)
		fmt.Fprintf(tw, "Participants:\t%d\n", info.Participants)
		fmt.Fprintf(tw, "Needs admin approval:\t%s\n", yesNo(info.ApprovalRequired))
		fmt.Fprintf(tw, "Only admins post:\t%s\n", yesNo(info.Announce))
		if info.Community {
			fmt.Fprintf(tw, "Community:\tyes (cannot be joined; join one of its groups by its own link)\n")
		}
		fmt.Fprintf(tw, "Already a member:\t%s\n", yesNo(info.AlreadyMember))
		return tw.Flush()
	case "join":
		var res wa.JoinResult
		if err := groupCall(ctx, e, "group_join", wa.InviteParams{Invite: pos[1]}, &res); err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(e.stdout, res)
		}
		switch res.State {
		case wa.JoinStateJoined:
			fmt.Fprintf(e.stdout, "Joined %s (%s, %d participants).\n", res.Name, res.JID, res.Participants)
			fmt.Fprintf(e.stdout, "Archive it with '%s watch %s --ttl 7d'.\n", progName(), res.JID)
		case wa.JoinStatePending:
			fmt.Fprintf(e.stdout, "Asked to join %s (%s): an admin must approve the request.\n", res.Name, res.JID)
			fmt.Fprintf(e.stdout, "Approval shows up as %s action \"joined\" and in 'chats'; WhatsApp does not report rejections.\n", wa.SelfEventTopic)
		default:
			fmt.Fprintf(e.stdout, "Already a member of %s (%s); nothing was sent.\n", res.Name, res.JID)
		}
		return nil
	case "leave":
		var res wa.LeaveResult
		if err := groupCall(ctx, e, "group_leave", wa.LeaveParams{Chat: pos[1]}, &res); err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(e.stdout, res)
		}
		if res.State == wa.LeaveStateAlreadyLeft {
			fmt.Fprintf(e.stdout, "Not a member of %s (%s); nothing was sent.\n", res.Name, res.JID)
			return nil
		}
		fmt.Fprintf(e.stdout, "Left %s (%s).\n", res.Name, res.JID)
		if res.StoppedWatch || res.StoppedTracking {
			fmt.Fprintln(e.stdout, "Watching and member tracking stopped; what was archived expires with its TTL.")
		}
		return nil
	default:
		return usage
	}
}

// groupCall runs a group RPC; policy refusals exit with ExitRefused, like
// send.
func groupCall(ctx context.Context, e env, method string, params, out any) error {
	err := wa.CallRPC(ctx, e.paths.Socket, method, params, out)
	var re *wa.RPCError
	if errors.As(err, &re) {
		if se := re.SendError(); se != nil {
			return &wa.ExitError{Code: ExitRefused, Err: errors.New(refusalMessage(se))}
		}
	}
	return err
}

func groupInfo(ctx context.Context, e env, group string, refresh, asJSON bool) error {
	var info wa.GroupInfo
	if err := wa.CallRPC(ctx, e.paths.Socket, "group_info", wa.GroupInfoParams{Chat: group, Refresh: refresh}, &info); err != nil {
		var re *wa.RPCError
		if errors.As(err, &re) && re.Data != nil && re.Data.Code == wa.CodeRateLimited {
			return fmt.Errorf("%s (group info is fetched at most once a minute per group)", re.Message)
		}
		return err
	}
	if asJSON {
		return writeJSON(e.stdout, info)
	}
	tw := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Group:\t%s\n", info.Name)
	fmt.Fprintf(tw, "JID:\t%s\n", info.JID)
	fmt.Fprintf(tw, "Participants:\t%d\n", info.Participants)
	fmt.Fprintf(tw, "Admins:\t%d\n", info.Admins)
	fmt.Fprintf(tw, "You are admin:\t%s\n", yesNo(info.SelfIsAdmin))
	age := ""
	if info.Cached {
		age = fmt.Sprintf(" (cached, %s old)", time.Since(info.FetchedAt).Round(time.Second))
	}
	fmt.Fprintf(tw, "Fetched at:\t%s%s\n", info.FetchedAt.Local().Format(time.DateTime), age)
	return tw.Flush()
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// ── members ──────────────────────────────────────────────────────────────

func runMembers(ctx context.Context, e env, args []string) error {
	fs := newFlags("members", e)
	asJSON := fs.Bool("json", false, "emit JSON (list)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	usage := fmt.Errorf("usage: members list [--json] | members track <group> | members untrack <group> (see '%s help members')", progName())
	if len(pos) == 0 {
		return usage
	}
	arch, err := openArchive(ctx, e)
	if err != nil {
		return err
	}
	defer func() { _ = arch.Close() }()
	switch {
	case pos[0] == "list" && len(pos) == 1:
		groups, err := arch.ListTrackedGroups(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeJSON(e.stdout, struct {
				Groups []archive.TrackedGroup `json:"groups"`
			}{groups})
		}
		if len(groups) == 0 {
			fmt.Fprintf(e.stdout, "No group's members are tracked. Start with '%s members track <group>'.\n", progName())
			return nil
		}
		tw := tabwriter.NewWriter(e.stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "GROUP\tJID\tEVENTS")
		for _, g := range groups {
			fmt.Fprintf(tw, "%s\t%s\t%d\n", g.Name, g.JID, g.Events)
		}
		return tw.Flush()
	case (pos[0] == "track" || pos[0] == "untrack") && len(pos) == 2:
		chat, err := resolveChat(ctx, arch, pos[1])
		if err != nil {
			return err
		}
		if chat.Kind != archive.KindGroup {
			return fmt.Errorf("%s is not a group: only groups have members to track", chat.Name)
		}
		on := pos[0] == "track"
		was, err := arch.MembersTracked(ctx, chat.JID)
		if err != nil {
			return err
		}
		if was == on {
			fmt.Fprintf(e.stdout, "%s: members already %s.\n", chat.Name, map[bool]string{true: "tracked", false: "untracked"}[on])
			return nil
		}
		n, err := arch.SetMembersTracked(ctx, chat.JID, on)
		if err != nil {
			return err
		}
		if on {
			cfg, err := loadConfig(e)
			if err != nil {
				return err
			}
			fmt.Fprintf(e.stdout, "Tracking members of %s (applies live): joins, leaves, promotions and demotions are kept %s\n",
				chat.Name, cfg.MembersTTL)
			fmt.Fprintf(e.stdout, "and published to fairway as %s (scope %s).\n", wa.MembersEventTopic, wa.MembersScope(chat.JID))
			return nil
		}
		fmt.Fprintf(e.stdout, "Stopped tracking members of %s; %d stored events deleted.\n", chat.Name, n)
		return nil
	default:
		return usage
	}
}
