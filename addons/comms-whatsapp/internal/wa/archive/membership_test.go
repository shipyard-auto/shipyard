package archive

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestMembershipTransitions(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "archive.db"))
	must(t, err)
	defer func() { _ = s.Close() }()
	const g = "120363000000000101@g.us"
	at := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)

	if m, _ := s.IsMember(ctx, g); m {
		t.Fatal("unknown group reported as joined")
	}
	if lg, err := s.MarkLeft(ctx, g, at); err != nil || lg.Changed {
		t.Fatalf("leaving an unknown group = %+v, %v", lg, err)
	}
	if changed, err := s.MarkJoined(ctx, g, "Ofertas"); err != nil || !changed {
		t.Fatalf("first join changed=%v err=%v", changed, err)
	}
	if changed, _ := s.MarkJoined(ctx, g, "Ofertas do Zé"); changed {
		t.Fatal("repeated join reported a change")
	}
	c, _ := s.GetChat(ctx, g)
	if c.Name != "Ofertas do Zé" || c.Kind != KindGroup {
		t.Fatalf("chat = %+v", c)
	}
	must(t, s.Watch(ctx, g, time.Hour))
	if lg, err := s.MarkLeft(ctx, g, at); err != nil || !lg.Changed || !lg.StoppedWatch || lg.StoppedTracking {
		t.Fatalf("leave = %+v, %v", lg, err)
	}
	if lg, _ := s.MarkLeft(ctx, g, at.Add(time.Hour)); lg.Changed {
		t.Fatal("repeated leave reported a change")
	}
	c, _ = s.GetChat(ctx, g)
	if !c.LeftAt.Equal(at) || c.Watched || c.TTL != time.Hour {
		t.Fatalf("left chat = %+v (ttl must stay so history expires on schedule)", c)
	}
	if changed, _ := s.MarkJoined(ctx, g, ""); !changed {
		t.Fatal("rejoin not reported")
	}
	if c, _ = s.GetChat(ctx, g); !c.LeftAt.IsZero() || c.Name != "Ofertas do Zé" {
		t.Fatalf("rejoined chat = %+v", c)
	}
	// Contacts are never "members".
	must(t, s.UpsertChat(ctx, "5511@s.whatsapp.net", "Mãe", KindDM))
	if lg, _ := s.MarkLeft(ctx, "5511@s.whatsapp.net", at); lg.Changed {
		t.Fatal("a contact was marked left")
	}
}

func TestJoinLogCountsAndPrunes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	s, err := Open(ctx, filepath.Join(t.TempDir(), "archive.db"))
	must(t, err)
	defer func() { _ = s.Close() }()
	s.WithClock(func() time.Time { return now })
	for i, st := range []string{JoinJoined, JoinFailed, JoinPending} {
		must(t, s.RecordJoin(ctx, Join{Timestamp: now.Add(time.Duration(i-3) * time.Hour), ChatJID: "g@g.us", State: st, Client: "pm"}))
	}
	must(t, s.RecordJoin(ctx, Join{Timestamp: now.Add(-40 * 24 * time.Hour), ChatJID: "old@g.us", State: JoinJoined}))
	since := now.Add(-24 * time.Hour)
	if n, _ := s.CountJoins(ctx, since, JoinJoined, JoinPending); n != 2 {
		t.Fatalf("counted joins = %d", n)
	}
	if n, _ := s.CountJoins(ctx, since); n != 3 {
		t.Fatalf("all joins = %d", n)
	}
	if ts, ok, _ := s.OldestJoinSince(ctx, since, JoinJoined, JoinPending); !ok || !ts.Equal(now.Add(-3*time.Hour)) {
		t.Fatalf("oldest = %v %v", ts, ok)
	}
	if j, ok, _ := s.LastJoin(ctx, ""); !ok || j.State != JoinPending || j.Client != "pm" {
		t.Fatalf("last = %+v", j)
	}
	if _, ok, _ := s.LastJoin(ctx, "none@g.us"); ok {
		t.Fatal("last join of an unknown chat")
	}
	_, err = s.Prune(ctx, time.Hour)
	must(t, err)
	if n, _ := s.CountJoins(ctx, time.Time{}); n != 3 {
		t.Fatalf("after prune = %d (the 40-day-old row should be gone)", n)
	}
}

func TestReconcileGroups(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	s, err := Open(ctx, filepath.Join(t.TempDir(), "archive.db"))
	must(t, err)
	defer func() { _ = s.Close() }()
	for _, g := range []string{"a@g.us", "b@g.us", "c@g.us"} {
		must(t, s.UpsertChat(ctx, g, g, KindGroup))
	}
	must(t, s.Watch(ctx, "b@g.us", 0))
	_, err = s.MarkLeft(ctx, "c@g.us", at)
	must(t, err)
	n, err := s.ReconcileGroups(ctx, map[string]bool{"a@g.us": true, "c@g.us": true}, at)
	if err != nil || n != 1 {
		t.Fatalf("reconcile = %d, %v", n, err)
	}
	for g, member := range map[string]bool{"a@g.us": true, "b@g.us": false, "c@g.us": true} {
		if m, _ := s.IsMember(ctx, g); m != member {
			t.Fatalf("%s member=%v", g, m)
		}
	}
	if w, _ := s.IsWatched(ctx, "b@g.us"); !w {
		t.Fatal("reconcile must not stop watching")
	}
}
