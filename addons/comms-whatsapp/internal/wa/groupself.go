package wa

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa/archive"
	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

// This account's own participation in groups: joining (by link, by being
// added, or by a pending request being approved), leaving and being
// removed. Every change updates the catalog and, when the catalog's state
// actually changed, is published once as whatsapp.group.self.

// SelfEventTopic is the topic changes of the account's own participation
// are published under, scoped JoinScope(<group jid>).
const SelfEventTopic = "whatsapp.group.self"

// Actions of a SelfEvent.
const (
	SelfJoined      = "joined"
	SelfLeft        = "left"
	SelfRemoved     = "removed"
	SelfRequestSent = "request_sent"
)

// SelfEvent is the whatsapp.group.self envelope, schema v1. Via is null
// when WhatsApp does not say how the account got in (and always for left
// and removed).
type SelfEvent struct {
	SchemaVersion int       `json:"schema_version"`
	ID            string    `json:"id"`
	Timestamp     time.Time `json:"ts"`
	ChatJID       string    `json:"chat_jid"`
	ChatName      string    `json:"chat_name"`
	Action        string    `json:"action"` // joined|left|removed|request_sent
	Via           *string   `json:"via"`    // invite_link|added|null
}

// SelfEvents records and publishes changes of the account's participation.
type SelfEvents struct {
	Archive *archive.Store
	// Publish sends one event to fairway; nil disables publishing (the
	// catalog is still updated).
	Publish func(SelfEvent) bool
	Log     *slog.Logger
}

// Joined records that the account participates in a group. via is
// ViaInviteLink, ViaAdded or "" (unknown).
func (s *SelfEvents) Joined(ctx context.Context, chatJID, name, via string, at time.Time) {
	changed, err := s.Archive.MarkJoined(ctx, chatJID, name)
	if err != nil {
		s.archiveError(chatJID, err)
		return
	}
	if changed {
		s.emit(ctx, SelfJoined, chatJID, name, via, at)
	}
}

// Left records that the account no longer participates in a group (it
// left, or an admin removed it). Watching and member tracking stop.
func (s *SelfEvents) Left(ctx context.Context, chatJID string, removed bool, at time.Time) (archive.LeftGroup, error) {
	name := ""
	if c, err := s.Archive.GetChat(ctx, chatJID); err == nil {
		name = c.Name
	}
	lg, err := s.Archive.MarkLeft(ctx, chatJID, at)
	if err != nil {
		s.archiveError(chatJID, err)
		return lg, err
	}
	if lg.Changed {
		action := SelfLeft
		if removed {
			action = SelfRemoved
		}
		s.emit(ctx, action, chatJID, name, "", at)
	}
	return lg, nil
}

// RequestSent records a join request waiting for an admin's approval.
func (s *SelfEvents) RequestSent(ctx context.Context, chatJID, name string, at time.Time) {
	s.emit(ctx, SelfRequestSent, chatJID, name, ViaInviteLink, at)
}

func (s *SelfEvents) emit(ctx context.Context, action, chatJID, name, via string, at time.Time) {
	if name == "" {
		name = chatJID
		if c, err := s.Archive.GetChat(ctx, chatJID); err == nil {
			name = c.Name
		}
	}
	at = at.UTC().Truncate(time.Second)
	ev := SelfEvent{SchemaVersion: 1, ID: selfEventID(chatJID, action, at), Timestamp: at, ChatJID: chatJID,
		ChatName: name, Action: action}
	if via != "" {
		ev.Via = &via
	}
	s.Log.Info(yardlogs.EventWAGroupSelf, slog.String(yardlogs.KeyMessage, "own group participation: "+action),
		slog.String(yardlogs.KeyChatJID, chatJID), slog.String(yardlogs.KeyState, action))
	if s.Publish != nil {
		s.Publish(ev)
	}
}

func (s *SelfEvents) archiveError(chatJID string, err error) {
	s.Log.Error(yardlogs.EventWAArchiveError, slog.String(yardlogs.KeyMessage, "recording own group participation failed"),
		slog.String(yardlogs.KeyChatJID, chatJID), slog.String(yardlogs.KeyError, err.Error()))
}

// selfEventID is stable for one change: a retried delivery keeps it.
func selfEventID(chat, action string, at time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{chat, action, fmt.Sprint(at.Unix())}, "\x00")))
	return "evt_wa_gs_" + hex.EncodeToString(sum[:12])
}
