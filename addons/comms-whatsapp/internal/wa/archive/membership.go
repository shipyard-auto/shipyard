package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// This account's own participation in groups. A group in the catalog
// with left_at NULL is one the account participates in; left_at set means
// it left or was removed. Transitions are reported to the caller, which
// publishes an event only when the state actually changed, so one change
// seen twice (the join call and WhatsApp's notification) is one event.

// Join request outcomes, as recorded in the joins table.
const (
	JoinJoined  = "joined"
	JoinPending = "pending"
	JoinFailed  = "failed"
)

// Join is one join request that reached WhatsApp.
type Join struct {
	Timestamp time.Time
	ChatJID   string // empty when the request failed before WhatsApp named the group
	State     string
	Client    string
}

// IsMember reports whether jid is a group of the catalog that this account
// participates in.
func (s *Store) IsMember(ctx context.Context, jid string) (bool, error) {
	var left sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT left_at FROM chats WHERE jid = ? AND kind = 'group'`, jid).Scan(&left)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("archive: %w", err)
	}
	return !left.Valid, nil
}

// MarkJoined records that the account participates in group jid: the
// group is added to the catalog (or renamed, and its left_at cleared).
// changed is false when the catalog already had it as participating.
func (s *Store) MarkJoined(ctx context.Context, jid, name string) (changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("archive: mark joined %s: %w", jid, err)
	}
	defer func() { _ = tx.Rollback() }()
	var left sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT left_at FROM chats WHERE jid = ?`, jid).Scan(&left)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		changed = true
	case err != nil:
		return false, fmt.Errorf("archive: mark joined %s: %w", jid, err)
	default:
		changed = left.Valid
	}
	if name == "" {
		name = jid
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chats (jid, name, kind, updated_at) VALUES (?, ?, 'group', ?)
		ON CONFLICT (jid) DO UPDATE SET
			name = CASE WHEN excluded.name = excluded.jid THEN chats.name ELSE excluded.name END,
			kind = 'group', left_at = NULL, updated_at = excluded.updated_at`,
		jid, name, s.now().Unix()); err != nil {
		return false, fmt.Errorf("archive: mark joined %s: %w", jid, err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("archive: mark joined %s: %w", jid, err)
	}
	return changed, nil
}

// LeftGroup is what MarkLeft changed.
type LeftGroup struct {
	Changed         bool // false: already left, or not in the catalog
	StoppedWatch    bool
	StoppedTracking bool
}

// MarkLeft records that the account no longer participates in group jid.
// Watching and member tracking stop (nothing more can arrive); what was
// archived stays and expires with its TTL. A group missing from the
// catalog is left alone: there is nothing to update.
func (s *Store) MarkLeft(ctx context.Context, jid string, at time.Time) (LeftGroup, error) {
	var out LeftGroup
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("archive: mark left %s: %w", jid, err)
	}
	defer func() { _ = tx.Rollback() }()
	var left sql.NullInt64
	var watched, tracked int
	err = tx.QueryRowContext(ctx, `SELECT left_at, watched, members_tracked FROM chats WHERE jid = ? AND kind = 'group'`, jid).
		Scan(&left, &watched, &tracked)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && left.Valid) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("archive: mark left %s: %w", jid, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chats SET left_at = ?, watched = 0, members_tracked = 0, updated_at = ? WHERE jid = ?`,
		at.Unix(), s.now().Unix(), jid); err != nil {
		return out, fmt.Errorf("archive: mark left %s: %w", jid, err)
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("archive: mark left %s: %w", jid, err)
	}
	return LeftGroup{Changed: true, StoppedWatch: watched == 1, StoppedTracking: tracked == 1}, nil
}

// ReconcileGroups aligns the catalog with WhatsApp's list of joined
// groups (taken on connect): listed groups participate, other groups
// still marked as participating get left_at = at. It only sets the flag —
// watch and tracking are not touched, since a short or failed list must
// never silently stop archiving. Returns how many groups were marked left.
func (s *Store) ReconcileGroups(ctx context.Context, joined map[string]bool, at time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT jid, left_at IS NOT NULL FROM chats WHERE kind = 'group'`)
	if err != nil {
		return 0, fmt.Errorf("archive: reconcile groups: %w", err)
	}
	var toLeave, toJoin []string
	for rows.Next() {
		var jid string
		var left bool
		if err := rows.Scan(&jid, &left); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("archive: reconcile groups: %w", err)
		}
		switch {
		case joined[jid] && left:
			toJoin = append(toJoin, jid)
		case !joined[jid] && !left:
			toLeave = append(toLeave, jid)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("archive: reconcile groups: %w", err)
	}
	for _, jid := range toJoin {
		if _, err := s.db.ExecContext(ctx, `UPDATE chats SET left_at = NULL WHERE jid = ?`, jid); err != nil {
			return 0, fmt.Errorf("archive: reconcile groups: %w", err)
		}
	}
	for _, jid := range toLeave {
		if _, err := s.db.ExecContext(ctx, `UPDATE chats SET left_at = ? WHERE jid = ? AND left_at IS NULL`, at.Unix(), jid); err != nil {
			return 0, fmt.Errorf("archive: reconcile groups: %w", err)
		}
	}
	return len(toLeave), nil
}

// RecordJoin appends a join request to the log.
func (s *Store) RecordJoin(ctx context.Context, j Join) error {
	var client any
	if j.Client != "" {
		client = j.Client
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO joins (ts, chat_jid, state, client) VALUES (?, ?, ?, ?)`,
		j.Timestamp.Unix(), j.ChatJID, j.State, client); err != nil {
		return fmt.Errorf("archive: record join: %w", err)
	}
	return nil
}

// CountJoins counts join requests since a time, in the given states (all
// when none are given).
func (s *Store) CountJoins(ctx context.Context, since time.Time, states ...string) (int, error) {
	q, args := `SELECT COUNT(*) FROM joins WHERE ts >= ?`, []any{since.Unix()}
	q, args = withStates(q, args, states)
	var n int
	if err := s.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("archive: count joins: %w", err)
	}
	return n, nil
}

// OldestJoinSince is the earliest join request since a time in the given
// states; ok is false when there is none.
func (s *Store) OldestJoinSince(ctx context.Context, since time.Time, states ...string) (time.Time, bool, error) {
	q, args := `SELECT MIN(ts) FROM joins WHERE ts >= ?`, []any{since.Unix()}
	q, args = withStates(q, args, states)
	var ts sql.NullInt64
	if err := s.db.QueryRowContext(ctx, q, args...).Scan(&ts); err != nil {
		return time.Time{}, false, fmt.Errorf("archive: oldest join: %w", err)
	}
	if !ts.Valid {
		return time.Time{}, false, nil
	}
	return time.Unix(ts.Int64, 0).UTC(), true, nil
}

// LastJoin is the latest join request, of one chat or (chatJID "") of
// any; ok is false when there is none.
func (s *Store) LastJoin(ctx context.Context, chatJID string) (Join, bool, error) {
	q, args := `SELECT ts, chat_jid, state, COALESCE(client, '') FROM joins`, []any{}
	if chatJID != "" {
		q += ` WHERE chat_jid = ?`
		args = append(args, chatJID)
	}
	q += ` ORDER BY ts DESC, seq DESC LIMIT 1`
	var j Join
	var ts int64
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&ts, &j.ChatJID, &j.State, &j.Client)
	if errors.Is(err, sql.ErrNoRows) {
		return Join{}, false, nil
	}
	if err != nil {
		return Join{}, false, fmt.Errorf("archive: last join: %w", err)
	}
	j.Timestamp = time.Unix(ts, 0).UTC()
	return j, true, nil
}

func withStates(q string, args []any, states []string) (string, []any) {
	if len(states) == 0 {
		return q, args
	}
	q += ` AND state IN (`
	for i, st := range states {
		if i > 0 {
			q += `, `
		}
		q += `?`
		args = append(args, st)
	}
	return q + `)`, args
}
