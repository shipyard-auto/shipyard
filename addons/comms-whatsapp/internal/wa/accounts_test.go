package wa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa/archive"
	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

// ── registry and layout ──────────────────────────────────────────────────

func TestRegistryImplicitAddDefaultRemove(t *testing.T) {
	home := t.TempDir()
	r, err := LoadRegistry(home)
	if err != nil || r.Default != DefaultAccountID || len(r.Accounts) != 1 || r.Accounts[0].Dir != "" {
		t.Fatalf("implicit registry=%+v err=%v", r, err)
	}
	// The implicit account is the root layout, unchanged.
	root := r.Accounts[0].Paths(home)
	legacy := PathsAt(home)
	legacy.Account = DefaultAccountID
	if root != legacy {
		t.Fatalf("root account paths moved:\n%+v\n%+v", root, legacy)
	}

	r, err = UpdateRegistry(home, func(r *Registry) error {
		if _, err := r.Add("n2", "Número 2", time.Now()); err != nil {
			return err
		}
		return r.Rename(DefaultAccountID, "principal")
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Default != "principal" || len(r.Accounts) != 2 {
		t.Fatalf("registry=%+v", r)
	}
	n2, _ := r.Find("n2")
	p := n2.Paths(home)
	if p.Session != filepath.Join(home, "accounts", "n2", "session.db") || p.Socket != legacy.Socket ||
		p.MembersKey != legacy.MembersKey || p.APIToken != legacy.APIToken || p.InstallConfig != legacy.Config ||
		p.Lock == legacy.Lock || p.Status == legacy.Status {
		t.Fatalf("n2 paths=%+v", p)
	}
	if _, err := r.Add("n2", "", time.Now()); err == nil {
		t.Fatal("duplicate id accepted")
	}
	for _, bad := range []string{"N2", "2n", "a/b", "a*", "", "abcdefghijklmnopq"} {
		if err := ValidateAccountID(bad); err == nil {
			t.Errorf("id %q accepted", bad)
		}
	}
	if _, err := r.Remove("principal"); err == nil {
		t.Fatal("removed the default while another account exists")
	}
	if err := r.SetDefault("n2"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Remove("principal"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve(""); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve("principal"); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("resolve removed account err=%v", err)
	}
	if err := SaveRegistry(home, r); err != nil {
		t.Fatal(err)
	}
	again, err := LoadRegistry(home)
	if err != nil || again.Default != "n2" || len(again.Accounts) != 1 {
		t.Fatalf("reloaded=%+v err=%v", again, err)
	}
}

// ── scopes ───────────────────────────────────────────────────────────────

func TestGrantsOnAccounts(t *testing.T) {
	const g = "120363000000000010@g.us"
	cases := []struct {
		scope     string
		account   string
		isDefault bool
		want      bool
	}{
		{"whatsapp.read", "principal", true, true},
		{"whatsapp.read", "n2", false, false}, // flat grants stay on the default
		{"whatsapp.read:*", "n2", false, false},
		{"whatsapp.read:" + g, "principal", true, true},
		{"whatsapp.read:" + g, "n2", false, false},
		{"whatsapp.read:n2/" + g, "n2", false, true},
		{"whatsapp.read:n2/*", "n2", false, true},
		{"whatsapp.read:n2/*", "principal", true, false},
		{"whatsapp.read:*/120363*", "n2", false, true},
		{"whatsapp.read:principal/*", "principal", true, true},
		{"whatsapp.send:n2/*", "n2", false, false}, // other action
	}
	for _, c := range cases {
		if got := GrantsOn([]string{c.scope}, ReadScopeName, c.account, c.isDefault, g); got != c.want {
			t.Errorf("GrantsOn(%q, %s default=%v)=%v want %v", c.scope, c.account, c.isDefault, got, c.want)
		}
	}
	if !coversAll([]string{"whatsapp.join:n2/*"}, JoinScopeName, "n2", false) ||
		coversAll([]string{"whatsapp.join"}, JoinScopeName, "n2", false) ||
		!coversAll([]string{"whatsapp.join"}, JoinScopeName, "principal", true) ||
		coversAll([]string{"whatsapp.join:n2/120*"}, JoinScopeName, "n2", false) {
		t.Fatal("coversAll per account")
	}
	if !GrantsAnyOn([]string{"whatsapp.send:n2/" + g}, SendScopeName, "n2", false) ||
		GrantsAnyOn([]string{"whatsapp.send:n2/" + g}, SendScopeName, "principal", true) ||
		GrantsAnyOn([]string{"whatsapp.send"}, SendScopeName, "n2", false) {
		t.Fatal("GrantsAnyOn per account")
	}
}

// Published events name their account, and the default account's keep the
// flat scope so clients granted before accounts still receive them.
func TestPublishedEventsCarryAccountAndScopes(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev map[string]any
		_ = json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	d := NewDeliverer(func() string { return strings.TrimPrefix(srv.URL, "http://") }, slog.New(yardlogs.NopHandler()))
	d.IsDefault = func(a string) bool { return a == "principal" }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)

	msg := func(account string) Event {
		return Event{ID: "MSG1", Metadata: map[string]string{"chat_jid": promoA, MetaAccount: account}}
	}
	d.Publish(msg("principal"))
	d.Publish(msg("n2"))
	d.PublishMembers(MemberEvent{ID: "evt_wa_gm_x", Account: "n2", ChatJID: promoA})
	d.PublishMembers(MemberEvent{ID: "evt_wa_gm_x", Account: "principal", ChatJID: promoA})
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d events", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	byKey := map[string]map[string]any{}
	for _, ev := range got {
		data := ev["data"].(map[string]any)
		acct, _ := data["account"].(string)
		if md, ok := data["metadata"].(map[string]any); ok {
			acct = md["account"].(string)
		}
		byKey[ev["topic"].(string)+"/"+acct] = ev
	}
	def := byKey["whatsapp.message/principal"]
	if def["scope"] != "whatsapp.read:"+promoA || fmt.Sprint(def["scope_any"]) != "[whatsapp.read:principal/"+promoA+"]" {
		t.Fatalf("default account event=%v", def)
	}
	other := byKey["whatsapp.message/n2"]
	if other["scope"] != "whatsapp.read:n2/"+promoA || other["scope_any"] != nil || other["id"] == def["id"] {
		t.Fatalf("n2 event=%v (default id %v)", other, def["id"])
	}
	m1, m2 := byKey["whatsapp.group.members/n2"], byKey["whatsapp.group.members/principal"]
	if m1["id"] != m2["id"] || m1["scope"] != "whatsapp.members:n2/"+promoA {
		t.Fatalf("member events n2=%v principal=%v", m1, m2)
	}
	if dl, _ := d.CountsFor("n2"); dl != 2 {
		t.Fatalf("n2 delivered=%d", dl)
	}
}

// ── API mux ──────────────────────────────────────────────────────────────

// fakeAccounts is an accountSource over fixed views.
type fakeAccounts struct {
	def   string
	list  []accountView
	state map[string]AccountState
}

func (f *fakeAccounts) view(id string) (accountView, error) {
	if id == "" {
		id = f.def
	}
	for _, v := range f.list {
		if v.ID == id {
			if v.Live == nil {
				return v, fmt.Errorf("%w: %s", ErrAccountNotConnected, id)
			}
			return v, nil
		}
	}
	return accountView{}, fmt.Errorf("%w %q", ErrUnknownAccount, id)
}
func (f *fakeAccounts) views() []accountView { return f.list }
func (f *fakeAccounts) States() []AccountState {
	var out []AccountState
	for _, v := range f.list {
		st := f.state[v.ID]
		st.ID, st.Default = v.ID, v.ID == f.def
		out = append(out, st)
	}
	return out
}
func (f *fakeAccounts) Reload()                       {}
func (f *fakeAccounts) Stop(string) error             { return nil }
func (f *fakeAccounts) status(string) (Status, error) { return Status{}, nil }

type multiFixture struct {
	arch map[string]*archive.Store
	srv  *httptest.Server
	f    *apiFixture // for call()
}

// newMultiFixture serves two accounts, principal (default) and n2, both
// in group promoA; principal also has promoB, n2 has promoC. "off" is
// registered but not connected.
func newMultiFixture(t *testing.T) *multiFixture {
	t.Helper()
	ctx := context.Background()
	m := &multiFixture{arch: map[string]*archive.Store{}}
	src := &fakeAccounts{def: "principal", state: map[string]AccountState{
		"principal": {Phone: "5511911112222"}, "n2": {Phone: "5511933334444"}, "off": {Phone: "5511955556666"}}}
	for _, acc := range []struct {
		id    string
		chats []string
	}{{"principal", []string{promoA, promoB}}, {"n2", []string{promoA, promoC}}} {
		arch, err := archive.Open(ctx, filepath.Join(t.TempDir(), "archive.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = arch.Close() })
		for _, c := range acc.chats {
			mustDo(t, arch.UpsertChat(ctx, c, "Grupo "+c[16:18], archive.KindGroup))
			mustDo(t, arch.Watch(ctx, c, 0))
		}
		m.arch[acc.id] = arch
		api := &APIServer{Account: acc.id, Archive: arch, Self: func() types.JID { return ownPN }, Log: slog.New(yardlogs.NopHandler())}
		src.list = append(src.list, accountView{ID: acc.id, IsDefault: acc.id == "principal", Live: &accountLive{Archive: arch, API: api}})
	}
	src.list = append(src.list, accountView{ID: "off"})
	mux := &APIMux{Accounts: src, Token: func() (string, error) { return testAPIToken, nil }, Log: slog.New(yardlogs.NopHandler())}
	m.srv = httptest.NewServer(mux.Handler())
	t.Cleanup(m.srv.Close)
	m.f = &apiFixture{srv: m.srv}
	return m
}

func (m *multiFixture) add(t *testing.T, account, chat, id string, ts time.Time) {
	t.Helper()
	if _, err := m.arch[account].InsertMessage(context.Background(), archive.Message{
		ChatJID: chat, ID: id, SenderJID: viniJID.String(), Timestamp: ts, Kind: "text", Text: id,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAPIMuxRoutesByAccountAndScope(t *testing.T) {
	m := newMultiFixture(t)
	now := time.Now()
	m.add(t, "principal", promoA, "P1", now)
	m.add(t, "n2", promoA, "N1", now)

	var resp MessagesResponse
	// No account: the default. A flat grant reaches it.
	if code := m.f.call(t, APIMessagesPath, "c", "whatsapp.read", map[string]any{}, &resp); code != 200 || ids(resp.Messages) != "P1" {
		t.Fatalf("default: %d %s", code, ids(resp.Messages))
	}
	if resp.Messages[0].Metadata[MetaAccount] != "principal" {
		t.Fatalf("metadata=%v", resp.Messages[0].Metadata)
	}
	// The same flat grant reaches nothing on n2.
	resp = MessagesResponse{}
	if code := m.f.call(t, APIMessagesPath, "c", "whatsapp.read", map[string]any{"account": "n2"}, &resp); code != 200 || len(resp.Messages) != 0 {
		t.Fatalf("flat grant on n2: %d %s", code, ids(resp.Messages))
	}
	// A qualified grant does.
	resp = MessagesResponse{}
	if code := m.f.call(t, APIMessagesPath, "c", "whatsapp.read:n2/*", map[string]any{"account": "n2"}, &resp); code != 200 || ids(resp.Messages) != "N1" {
		t.Fatalf("qualified: %d %s", code, ids(resp.Messages))
	}
	// Naming a chat on another account: refused with the qualified hint.
	var e apiErrorBody
	if code := m.f.call(t, APIMessagesPath, "c", "whatsapp.read:"+promoA, map[string]any{"account": "n2", "chat": promoA}, &e); code != 403 ||
		!strings.Contains(e.Error.Message, "whatsapp.read:n2/") {
		t.Fatalf("cross-account chat: %d %v", code, e)
	}
	if code := m.f.call(t, APIMessagesPath, "c", "whatsapp.read:*/*", map[string]any{"account": "nope"}, &e); code != 404 || e.Error.Code != "unknown_account" {
		t.Fatalf("unknown account: %d %v", code, e)
	}
	if code := m.f.call(t, APIMessagesPath, "c", "whatsapp.read:off/*", map[string]any{"account": "off"}, &e); code != 503 || e.Error.Code != "not_connected" {
		t.Fatalf("offline account: %d %v", code, e)
	}
	// A client without any scope on an account learns nothing about it:
	// neither that it exists nor its state.
	for _, acct := range []string{"nope", "off"} {
		if code := m.f.call(t, APIMessagesPath, "c", "whatsapp.read", map[string]any{"account": acct}, &e); code != 403 ||
			strings.Contains(e.Error.Message, acct) {
			t.Fatalf("%s via a flat scope: %d %v", acct, code, e)
		}
	}
	if code := m.f.call(t, APISendPath, "c", "whatsapp.send", map[string]any{"account": "*"}, &e); code != 400 {
		t.Fatalf("send to *: %d %v", code, e)
	}
}

func TestAPIMuxAllAccounts(t *testing.T) {
	m := newMultiFixture(t)
	scopes := "whatsapp.read:*/*"

	var chats ChatsResponse
	if code := m.f.call(t, APIChatsPath, "c", scopes, map[string]any{"account": "*"}, &chats); code != 200 {
		t.Fatalf("chats %d", code)
	}
	var got []string
	for _, c := range chats.Chats {
		got = append(got, c.Account+"/"+c.JID[16:18])
	}
	// promoA appears once per account.
	if strings.Join(got, ",") != "principal/10,principal/20,n2/10,n2/30" {
		t.Fatalf("chats=%v", got)
	}
	// Only the accounts the client holds grants on.
	chats = ChatsResponse{}
	m.f.call(t, APIChatsPath, "c", "whatsapp.read:n2/*", map[string]any{"account": "*"}, &chats)
	if len(chats.Chats) != 2 || chats.Chats[0].Account != "n2" {
		t.Fatalf("n2-only chats=%+v", chats.Chats)
	}

	// Messages page through both accounts with one composite cursor.
	base := time.Now().Add(-time.Hour)
	for i := range 3 {
		m.add(t, "principal", promoA, fmt.Sprintf("P%d", i), base.Add(time.Duration(i)*time.Minute))
		m.add(t, "n2", promoC, fmt.Sprintf("N%d", i), base.Add(time.Duration(i)*time.Minute))
	}
	var seen []string
	after := ""
	for range 10 {
		var page MessagesResponse
		if code := m.f.call(t, APIMessagesPath, "c", scopes, map[string]any{"account": "*", "limit": 2, "after": after}, &page); code != 200 {
			t.Fatalf("messages %d", code)
		}
		for _, ev := range page.Messages {
			seen = append(seen, ev.Metadata[MetaAccount]+"/"+ev.ID)
		}
		after = page.NextCursor
		if !page.HasMore {
			break
		}
	}
	if strings.Join(seen, ",") != "principal/P0,principal/P1,principal/P2,n2/N0,n2/N1,n2/N2" {
		t.Fatalf("seen=%v", seen)
	}
	// Nothing new: the cursor holds.
	var empty MessagesResponse
	m.f.call(t, APIMessagesPath, "c", scopes, map[string]any{"account": "*", "after": after}, &empty)
	if len(empty.Messages) != 0 || empty.HasMore {
		t.Fatalf("after the end: %+v", empty)
	}
	// A single-account cursor is not accepted for "*".
	var e apiErrorBody
	if code := m.f.call(t, APIMessagesPath, "c", scopes, map[string]any{"account": "*", "after": encodeCursor(3)}, &e); code != 400 {
		t.Fatalf("foreign cursor: %d %v", code, e)
	}
}

func TestAPIAccountsMasksPhones(t *testing.T) {
	m := newMultiFixture(t)
	var resp AccountsResponse
	if code := m.f.call(t, APIAccountsPath, "c", "whatsapp.accounts", map[string]any{}, &resp); code != 200 || len(resp.Accounts) != 3 ||
		resp.Accounts[0].Phone != "5511911112222" || !resp.Accounts[0].Default {
		t.Fatalf("full: %d %+v", code, resp)
	}
	resp = AccountsResponse{}
	m.f.call(t, APIAccountsPath, "c", "whatsapp.read:n2/*", map[string]any{}, &resp)
	if len(resp.Accounts) != 1 || resp.Accounts[0].ID != "n2" || resp.Accounts[0].Phone != "…4444" {
		t.Fatalf("masked: %+v", resp.Accounts)
	}
}

// ── supervisor ───────────────────────────────────────────────────────────

// fakeRun stands in for RunAccount: each account blocks until stopped,
// or fails as its script says.
type fakeRun struct {
	mu      sync.Mutex
	starts  map[string]int
	failure map[string]error // returned on the next start, once
	panics  map[string]bool
}

func (f *fakeRun) run(ctx context.Context, rt *accountRT, _ AccountDeps) error {
	f.mu.Lock()
	f.starts[rt.acct.ID]++
	err := f.failure[rt.acct.ID]
	delete(f.failure, rt.acct.ID)
	p := f.panics[rt.acct.ID]
	delete(f.panics, rt.acct.ID)
	f.mu.Unlock()
	if p {
		panic("boom")
	}
	if err != nil {
		return err
	}
	rt.setLive(&accountLive{})
	rt.tracker.SetState(StateConnected, "")
	<-ctx.Done()
	return context.Cause(ctx)
}

func (f *fakeRun) count(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts[id]
}

func newSupervisorFixture(t *testing.T, ids ...string) (*Supervisor, *fakeRun, context.CancelFunc) {
	t.Helper()
	home := t.TempDir()
	if _, err := UpdateRegistry(home, func(r *Registry) error {
		for _, id := range ids[1:] {
			if _, err := r.Add(id, "", time.Now()); err != nil {
				return err
			}
		}
		return r.Rename(DefaultAccountID, ids[0])
	}); err != nil {
		t.Fatal(err)
	}
	reg, _ := LoadRegistry(home)
	for _, a := range reg.Accounts {
		p := a.Paths(home)
		mustDo(t, p.Ensure())
		mustDo(t, os.WriteFile(p.Session, []byte("x"), 0o600))
	}
	f := &fakeRun{starts: map[string]int{}, failure: map[string]error{}, panics: map[string]bool{}}
	s := &Supervisor{Home: home, Log: slog.New(yardlogs.NopHandler()), Run: f.run, PID: os.Getpid()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Loop(ctx); close(done) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return s, f, stop
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func stateOf(s *Supervisor, id string) AccountState {
	for _, st := range s.States() {
		if st.ID == id {
			return st
		}
	}
	return AccountState{}
}

func connected(s *Supervisor, id string) bool {
	v, err := s.view(id)
	return err == nil && v.Live != nil
}

// A logout of one account and a panic in another leave the third
// connected; the logged-out one waits for a new pairing.
func TestSupervisorIsolatesAccountFailures(t *testing.T) {
	s, f, _ := newSupervisorFixture(t, "principal", "n2", "n3")
	f.mu.Lock()
	f.failure["n2"] = ErrLoggedOut
	f.panics["n3"] = true
	f.mu.Unlock()
	waitUntil(t, "principal connected", func() bool { return connected(s, "principal") })
	waitUntil(t, "n2 logged out", func() bool { return stateOf(s, "n2").State == StateLoggedOut })
	waitUntil(t, "n3 failed", func() bool {
		st := stateOf(s, "n3")
		return st.State == StateDisconnected && strings.Contains(st.Detail, "panic")
	})
	if !connected(s, "principal") || f.count("principal") != 1 {
		t.Fatalf("principal disturbed: starts=%d", f.count("principal"))
	}
	if !s.IsDefault("principal") || s.IsDefault("n2") {
		t.Fatal("default")
	}
	// A new pairing (session.db rewritten) brings n2 back.
	time.Sleep(10 * time.Millisecond)
	rt, _, _ := s.lookup("n2")
	mustDo(t, os.WriteFile(rt.paths.Session, []byte("new"), 0o600))
	future := time.Now().Add(time.Second)
	mustDo(t, os.Chtimes(rt.paths.Session, future, future))
	s.Reload()
	waitUntil(t, "n2 back", func() bool { return connected(s, "n2") })
	if f.count("principal") != 1 {
		t.Fatal("principal restarted")
	}
}

func TestSupervisorStopReloadAndRemove(t *testing.T) {
	s, f, stop := newSupervisorFixture(t, "principal", "n2")
	waitUntil(t, "both connected", func() bool { return connected(s, "principal") && connected(s, "n2") })
	if err := s.Stop("n2"); err != nil {
		t.Fatal(err)
	}
	if connected(s, "n2") || !connected(s, "principal") {
		t.Fatal("stop touched the wrong account")
	}
	if st := stateOf(s, "n2"); st.State != StateStopped || st.Detail != "stopped on request" {
		t.Fatalf("n2=%+v", st)
	}
	s.Reconcile(context.Background()) // held: stays down
	time.Sleep(20 * time.Millisecond)
	if connected(s, "n2") {
		t.Fatal("held account restarted before reload")
	}
	s.Reload()
	waitUntil(t, "n2 restarted", func() bool { return connected(s, "n2") && f.count("n2") == 2 })

	// Removing n2 from accounts.json stops it and only it.
	if _, err := UpdateRegistry(s.Home, func(r *Registry) error { _, err := r.Remove("n2"); return err }); err != nil {
		t.Fatal(err)
	}
	s.Reload()
	waitUntil(t, "n2 gone", func() bool { _, err := s.view("n2"); return errors.Is(err, ErrUnknownAccount) })
	if !connected(s, "principal") || f.count("principal") != 1 {
		t.Fatal("principal disturbed by the removal")
	}
	stop()
	if st, _, _ := ReadStatus(PathsAt(s.Home).Status); st.State != StateStopped || st.AccountID != "principal" {
		t.Fatalf("final root status=%+v", st)
	}
}
