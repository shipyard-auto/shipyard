package wa

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseDurationAndTTL(t *testing.T) {
	ok := map[string]time.Duration{"14d": 14 * 24 * time.Hour, "36h": 36 * time.Hour, "90m": 90 * time.Minute, " 1d ": 24 * time.Hour}
	for in, want := range ok {
		if got, err := ParseDuration(in); err != nil || got != want {
			t.Errorf("ParseDuration(%q)=%v,%v want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "d", "-1d", "1.5d", "abc", "-2h"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q) want error", in)
		}
	}
	for _, in := range []string{"30m", "91d"} {
		if _, err := ParseTTL(in); err == nil {
			t.Errorf("ParseTTL(%q) want range error", in)
		}
	}
	if got := FormatDuration(48 * time.Hour); got != "2d" {
		t.Errorf("FormatDuration=%q", got)
	}
	if got := FormatDuration(3 * time.Hour); got != "3h" {
		t.Errorf("FormatDuration=%q", got)
	}
}

func TestConfigRoundTripAndDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	c, err := LoadConfig(path)
	if err != nil || !reflect.DeepEqual(c, DefaultConfig()) {
		t.Fatalf("missing file: %+v %v", c, err)
	}
	if err := c.Set("default-ttl", "7d"); err != nil {
		t.Fatal(err)
	}
	if err := c.Set("device-name", "Servidor"); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(path, c); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm=%o", info.Mode().Perm())
	}
	got, err := LoadConfig(path)
	if err != nil || got.DefaultTTL != "7d" || got.DeviceName != "Servidor" || got.DefaultTTLDuration() != 7*24*time.Hour {
		t.Fatalf("loaded=%+v %v", got, err)
	}
	for _, kv := range [][2]string{{"default-ttl", "200d"}, {"device-name", ""}, {"color", "blue"}} {
		c := DefaultConfig()
		if err := c.Set(kv[0], kv[1]); err == nil {
			t.Errorf("Set(%q,%q) want error", kv[0], kv[1])
		}
	}
	if err := os.WriteFile(path, []byte(`{"version":2,"device_name":"x","default_ttl":"1d"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("want version error")
	}
}

func TestTrackerPersistsAndRunningDetection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	tr := NewTracker(path, os.Getpid(), func() time.Time { return now })
	tr.SetState(StateConnected, "")
	tr.SetAccount("5511900000000", "Leo")
	tr.MessageSeen(now.Add(-time.Minute))
	if err := tr.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	st, ok, err := ReadStatus(path)
	if err != nil || !ok {
		t.Fatalf("read: %v %v", ok, err)
	}
	if st.State != StateConnected || st.Account != "5511900000000" || st.LastMessageAt.IsZero() {
		t.Fatalf("status=%+v", st)
	}
	if !st.Running(now) {
		t.Fatal("own pid with fresh heartbeat should be running")
	}
	if st.Running(now.Add(3 * HeartbeatInterval)) {
		t.Fatal("stale heartbeat must not count as running")
	}
	st.State = StateStopped
	if st.Running(now) {
		t.Fatal("stopped must not count as running")
	}
	if _, ok, err := ReadStatus(filepath.Join(t.TempDir(), "none.json")); ok || err != nil {
		t.Fatalf("missing status: ok=%v err=%v", ok, err)
	}
}

func TestLockIsExclusive(t *testing.T) {
	p := PathsAt(filepath.Join(t.TempDir(), "wa"))
	l1, err := AcquireLock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(p); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("second lock: %v", err)
	}
	l1.Release()
	l2, err := AcquireLock(p)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	l2.Release()
	info, _ := os.Stat(p.Dir)
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("dir perm=%o", info.Mode().Perm())
	}
}

func TestBuildReportCreatesNothing(t *testing.T) {
	p := PathsAt(filepath.Join(t.TempDir(), "wa"))
	r, err := BuildReport(context.Background(), p, DefaultConfig(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if r.Paired || r.Running || r.Daemon != nil {
		t.Fatalf("report=%+v", r)
	}
	if _, err := os.Stat(p.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created %s", p.Dir)
	}
}

// Without a paired account the daemon stays up, reporting the account as
// not paired, so pairing later needs no restart. It never creates a
// session, and a second daemon refuses to start.
func TestServeWithoutPairingWaitsWithoutCreatingSession(t *testing.T) {
	home := shortHome(t)
	p := PathsAt(home)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ServeOptions{Home: home, Log: newHarness(t).h.Log}) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, ok, _ := ReadStatus(p.Status)
		if ok && st.State == StateNotPaired && st.AccountID == DefaultAccountID {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("serve returned early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never said not_paired: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(p.Session); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("serve created session.db")
	}
	var exit *ExitError
	if err := Serve(context.Background(), ServeOptions{Home: home, Log: newHarness(t).h.Log}); !errors.As(err, &exit) || exit.Code != ExitAlreadyRunning {
		t.Fatalf("second daemon err=%v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve=%v", err)
	}
	if st, _, _ := ReadStatus(p.Status); st.State != StateStopped {
		t.Fatalf("final state %s", st.State)
	}
}

func TestParseRateFormsAndHuman(t *testing.T) {
	ok := map[string]Rate{
		"6/10m":     {6, 10 * time.Minute},
		"20/h":      {20, time.Hour},
		"20/1h":     {20, time.Hour},
		"60/hour":   {60, time.Hour},
		"100/day":   {100, 24 * time.Hour},
		" 5 / 2h ":  {5, 2 * time.Hour},
		"3/minutes": {3, time.Minute},
	}
	for in, want := range ok {
		if got, err := ParseRate(in); err != nil || got != want {
			t.Errorf("ParseRate(%q)=%v,%v want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "6", "0/h", "-1/h", "6/30s", "6/2d", "x/h", "6/fortnight"} {
		if _, err := ParseRate(in); err == nil {
			t.Errorf("ParseRate(%q) want error", in)
		}
	}
	human := map[Rate]string{
		{6, 10 * time.Minute}: "6 per 10 minutes",
		{20, time.Hour}:       "20 per hour",
		{60, 2 * time.Hour}:   "60 per 2 hours",
		{100, 24 * time.Hour}: "100 per day",
		{1, time.Minute}:      "1 per minute",
	}
	for r, want := range human {
		if got := r.Human(); got != want {
			t.Errorf("%v.Human()=%q want %q", r, got, want)
		}
	}
}

func TestLimitDefaultsAndKeys(t *testing.T) {
	c := DefaultConfig()
	l := c.ParsedLimits()
	if l.PerChat != (Rate{6, 10 * time.Minute}) || l.PerGroup != (Rate{20, time.Hour}) || l.Global != (Rate{60, time.Hour}) || c.AllowGroups {
		t.Fatalf("defaults=%+v allow_groups=%v", l, c.AllowGroups)
	}
	if l.ForKind(true) != l.PerGroup || l.ForKind(false) != l.PerChat {
		t.Fatal("ForKind")
	}
	mustDo(t, c.Set("limit-per-group", "30/h"))
	mustDo(t, c.Set("allow-groups", "true"))
	if c.Limits.PerGroup != "30/h" || !c.AllowGroups {
		t.Fatalf("set: %+v", c)
	}
	if err := c.Set("limit-per-group", "lots"); err == nil {
		t.Fatal("bad rate accepted")
	}
	// An older config.json without per_group/allow_groups gets the defaults.
	path := filepath.Join(t.TempDir(), "config.json")
	mustDo(t, os.WriteFile(path, []byte(`{"version":1,"device_name":"S","default_ttl":"14d","limits":{"per_chat":"6/10m","global":"30/1h"},"max_chars":4096,"humanize":true}`), 0o600))
	old, err := LoadConfig(path)
	if err != nil || old.Limits.PerGroup != DefaultLimitPerGroup || old.Limits.Global != "30/1h" || old.AllowGroups {
		t.Fatalf("old file: %+v %v", old, err)
	}
}

func TestPublishEventsKeyAndSelection(t *testing.T) {
	c := DefaultConfig()
	if c.Publish.Enabled() {
		t.Fatal("publishing must default to off")
	}
	for value, want := range map[string]string{
		"true": "watched", "false": "", "watched": "watched", "*": "*", "off": "", "1": "watched",
	} {
		mustDo(t, c.Set("publish-events", value))
		if got := strings.Join(c.Publish, ","); got != want {
			t.Errorf("publish-events %s → %q, want %q", value, got, want)
		}
	}
	if err := c.Set("publish-events", "sim"); err == nil {
		t.Fatal("garbage accepted")
	}
	c.Publish = PublishSelection{"not-a-jid"}
	if err := c.Validate(); err == nil {
		t.Fatal("invalid selection item accepted")
	}

	sel := PublishSelection{}
	if !sel.Add("a@g.us") || sel.Add("a@g.us") || !sel.Add(PublishWatched) || !sel.Remove("a@g.us") || sel.Remove("a@g.us") {
		t.Fatalf("add/remove: %v", sel)
	}
	asked := false
	watched := func() bool { asked = true; return true }
	if !(PublishSelection{PublishAll}).Wants("x@g.us", nil) || !(PublishSelection{"x@g.us"}).Wants("x@g.us", nil) ||
		(PublishSelection{"y@g.us"}).Wants("x@g.us", watched) || asked {
		t.Fatal("Wants: explicit / all")
	}
	if !(PublishSelection{PublishWatched}).Wants("x@g.us", watched) || !asked {
		t.Fatal("Wants: watched")
	}
	if (PublishSelection{PublishWatched}).Wants("x@g.us", func() bool { return false }) {
		t.Fatal("Wants: unwatched")
	}
}

func TestLegacyPublishEventsMigrates(t *testing.T) {
	dir := t.TempDir()
	for raw, want := range map[string]string{
		`{"version":1,"device_name":"S","default_ttl":"14d","publish_events":true}`:                      "watched",
		`{"version":1,"device_name":"S","default_ttl":"14d","publish_events":false}`:                     "",
		`{"version":1,"device_name":"S","default_ttl":"14d"}`:                                            "",
		`{"version":1,"device_name":"S","default_ttl":"14d","publish_events":true,"publish":["a@g.us"]}`: "a@g.us",
	} {
		path := filepath.Join(dir, "config.json")
		mustDo(t, os.WriteFile(path, []byte(raw), 0o600))
		c, err := LoadConfig(path)
		if err != nil || strings.Join(c.Publish, ",") != want || c.LegacyPublishEvents != nil {
			t.Fatalf("%s → %v legacy=%v err=%v", raw, c.Publish, c.LegacyPublishEvents, err)
		}
		// Saving drops the old key for good.
		mustDo(t, SaveConfig(path, c))
		saved, _ := os.ReadFile(path)
		if strings.Contains(string(saved), "publish_events") {
			t.Fatalf("old key kept: %s", saved)
		}
	}
}

// shortHome is an addon root short enough for a unix socket path.
func shortHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "wa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
