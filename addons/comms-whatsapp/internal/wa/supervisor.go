package wa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa/archive"
	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

// The daemon runs every paired account of the installation side by side.
// Each account connects, fails and reconnects on its own: a logout, a ban
// or a crash of one leaves the others connected. The supervisor re-reads
// accounts.json on a short tick and on 'reload' (sent by the CLI after
// pairing, adding or removing an account), starting what is new and
// stopping what is gone.

// Supervisor timing.
const (
	ReconcileInterval = 5 * time.Second
	retryBase         = 15 * time.Second
	retryMax          = 10 * time.Minute
	// stableRun is how long an account must stay up for its failure count
	// to reset.
	stableRun = 10 * time.Minute
)

// ErrAccountNotConnected is returned when an account exists but is not
// running (not paired, logged out, waiting to retry, stopped).
var ErrAccountNotConnected = errors.New("account not connected")

// accountLive is what an account offers while it is connected.
type accountLive struct {
	Archive *archive.Store
	Self    func() types.JID
	RPC     *RPCServer
	API     *APIServer
}

// accountRT is one account's runtime: always present for a registered
// account (its status keeps being reported), live only while connected.
type accountRT struct {
	acct    Account
	paths   Paths
	tracker *Tracker
	log     *slog.Logger

	mu        sync.Mutex
	isDefault bool
	live      *accountLive
	running   bool
	cancel    context.CancelCauseFunc
	done      chan struct{}
	held      bool // stopped on request; restarts on the next reload
	failures  int
	retryAt   time.Time
	// waitSession: the last run ended because the session is gone or
	// unusable (logged out, never paired); retry only once session.db
	// changes (a new pairing).
	waitSession  bool
	sessionStamp time.Time
	startedAt    time.Time
}

func (rt *accountRT) setLive(l *accountLive) {
	rt.mu.Lock()
	rt.live = l
	rt.mu.Unlock()
}

func (rt *accountRT) snapshot() (live *accountLive, isDefault bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.live, rt.isDefault
}

func sessionStamp(p Paths) (time.Time, bool) {
	info, err := os.Stat(p.Session)
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// AccountDeps are the installation-wide pieces every account shares.
type AccountDeps struct {
	Deliverer *Deliverer
	// Hasher keys member hashes; nil disables member events (its key file
	// could not be read).
	Hasher *MemberHasher
	// Uploads and Token serve the query API; either may be nil.
	Uploads *UploadStore
	Token   func() (string, error)
}

// Supervisor starts, watches and stops the accounts of one installation.
type Supervisor struct {
	Home string
	Log  *slog.Logger
	Deps AccountDeps
	// Run runs one account until ctx ends or the account fails. Nil means
	// RunAccount; tests replace it.
	Run func(ctx context.Context, rt *accountRT, deps AccountDeps) error
	Now func() time.Time
	PID int

	mu       sync.Mutex
	reg      Registry
	accounts map[string]*accountRT
	apiAddr  string
	wake     chan struct{}
}

func (s *Supervisor) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Loop reconciles on every tick and wake-up, and heartbeats every
// account's status, until ctx ends; then it stops every account and waits
// for them.
func (s *Supervisor) Loop(ctx context.Context) {
	s.mu.Lock()
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	wake := s.wake
	s.mu.Unlock()
	tick := time.NewTicker(ReconcileInterval)
	defer tick.Stop()
	beat := time.NewTicker(HeartbeatInterval)
	defer beat.Stop()
	s.Reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			s.stopAll()
			return
		case <-tick.C:
			s.Reconcile(ctx)
		case <-wake:
			s.Reconcile(ctx)
		case <-beat.C:
			s.heartbeat()
		}
	}
}

// Reload clears stops requested through the socket and reconciles soon.
func (s *Supervisor) Reload() {
	s.mu.Lock()
	for _, rt := range s.accounts {
		rt.mu.Lock()
		rt.held = false
		rt.retryAt = time.Time{}
		rt.mu.Unlock()
	}
	wake := s.wake
	s.mu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// Stop disconnects one account and keeps it down until the next Reload,
// so the CLI can pair, log out or remove it without the daemon competing
// for its session. It waits for the account to stop.
func (s *Supervisor) Stop(id string) error {
	rt, _, err := s.lookup(id)
	if err != nil {
		return err
	}
	rt.mu.Lock()
	rt.held = true
	cancel, done := rt.cancel, rt.done
	rt.mu.Unlock()
	if cancel != nil {
		cancel(errStopRequested)
		<-done
	}
	return nil
}

var errStopRequested = errors.New("stopped on request")

// SetAPI records where the query API listens, on every account's status.
func (s *Supervisor) SetAPI(addr string) {
	s.mu.Lock()
	s.apiAddr = addr
	rts := s.list()
	s.mu.Unlock()
	for _, rt := range rts {
		rt.tracker.SetAPI(addr)
	}
}

// Reconcile aligns the running accounts with accounts.json.
func (s *Supervisor) Reconcile(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	reg, err := LoadRegistry(s.Home)
	if err != nil {
		s.Log.Error(yardlogs.EventWAStatusError, slog.String(yardlogs.KeyMessage, "cannot read accounts.json; keeping the accounts as they are"),
			slog.String(yardlogs.KeyError, err.Error()))
		return
	}
	s.mu.Lock()
	if s.accounts == nil {
		s.accounts = map[string]*accountRT{}
	}
	s.reg = reg
	var gone []*accountRT
	for id, rt := range s.accounts {
		a, ok := reg.Find(id)
		if !ok || a.Dir != rt.acct.Dir {
			gone = append(gone, rt)
			delete(s.accounts, id)
		}
	}
	var start []*accountRT
	now := s.now()
	for _, a := range reg.Accounts {
		rt := s.accounts[a.ID]
		if rt == nil {
			p := a.Paths(s.Home)
			if err := p.Ensure(); err != nil {
				s.Log.Error(yardlogs.EventWAStatusError, slog.String(yardlogs.KeyMessage, "cannot create account directory"),
					slog.String(yardlogs.KeyAccount, a.ID), slog.String(yardlogs.KeyError, err.Error()))
			}
			rt = &accountRT{acct: a, paths: p, log: s.Log.With(slog.String(yardlogs.KeyAccount, a.ID)),
				tracker: NewTracker(p.Status, s.PID, s.Now)}
			rt.tracker.SetAccountID(a.ID)
			rt.tracker.SetAPI(s.apiAddr)
			s.accounts[a.ID] = rt
		}
		rt.mu.Lock()
		// rt.acct stays as created (its id and dir never change for a
		// runtime); labels are read from the registry.
		rt.isDefault = a.ID == reg.Default
		if s.shouldStart(rt, now) {
			start = append(start, rt)
		}
		rt.mu.Unlock()
	}
	s.mu.Unlock()

	for _, rt := range gone {
		s.stopRT(rt, errStopRequested)
		rt.tracker.SetState(StateStopped, "account removed")
	}
	for _, rt := range start {
		s.start(ctx, rt)
	}
}

// shouldStart decides with rt.mu held.
func (s *Supervisor) shouldStart(rt *accountRT, now time.Time) bool {
	if rt.running || rt.held {
		return false
	}
	stamp, paired := sessionStamp(rt.paths)
	if !paired {
		if st := rt.tracker.Snapshot().State; st != StateNotPaired && st != StateLoggedOut {
			rt.tracker.SetState(StateNotPaired, "pair it with 'pair --account "+rt.acct.ID+"'")
		}
		return false
	}
	if rt.waitSession {
		if stamp.Equal(rt.sessionStamp) {
			return false
		}
		rt.waitSession, rt.failures, rt.retryAt = false, 0, time.Time{}
	}
	return !now.Before(rt.retryAt)
}

func (s *Supervisor) start(ctx context.Context, rt *accountRT) {
	rctx, cancel := context.WithCancelCause(ctx)
	rt.mu.Lock()
	if rt.running {
		rt.mu.Unlock()
		cancel(nil)
		return
	}
	rt.running, rt.cancel, rt.done, rt.startedAt = true, cancel, make(chan struct{}), s.now()
	done := rt.done
	rt.mu.Unlock()
	run := s.Run
	if run == nil {
		run = RunAccount
	}
	rt.log.Info(yardlogs.EventWAAccountStarted, slog.String(yardlogs.KeyMessage, "account starting"))
	go func() {
		defer close(done)
		err := safeRun(func() error { return run(rctx, rt, s.Deps) })
		cause := context.Cause(rctx)
		cancel(nil)
		s.finished(ctx, rt, err, cause)
	}()
}

// safeRun turns a panic in one account into an error, so it cannot take
// the other accounts down with it.
func safeRun(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return f()
}

// finished records why an account stopped and when to try again.
func (s *Supervisor) finished(parent context.Context, rt *accountRT, err, cause error) {
	rt.setLive(nil)
	now := s.now()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.running, rt.cancel = false, nil
	if now.Sub(rt.startedAt) >= stableRun {
		rt.failures = 0
	}
	if err == nil && cause != nil && !errors.Is(cause, context.Canceled) {
		err = cause
	}
	state, detail := StateStopped, ""
	retry := func() {
		d := retryBase << min(rt.failures, 6)
		if d > retryMax {
			d = retryMax
		}
		rt.failures++
		rt.retryAt = now.Add(d)
		detail = fmt.Sprintf("%s; retrying at %s", detail, rt.retryAt.Local().Format("15:04:05"))
	}
	switch {
	case parent.Err() != nil:
		// the daemon is shutting down
	case errors.Is(err, errStopRequested) || errors.Is(cause, errStopRequested):
		detail = "stopped on request"
	case errors.Is(err, ErrLoggedOut):
		state, detail = StateLoggedOut, err.Error()
		rt.waitSession = true
	case errors.Is(err, errNoDevice):
		state, detail = StateNotPaired, "pair it with 'pair --account "+rt.acct.ID+"'"
		rt.waitSession = true
	case errors.Is(err, ErrStreamReplaced):
		state, detail = StateStreamReplace, err.Error()
		retry()
	case errors.Is(err, ErrSessionBusy):
		state, detail = StateDisconnected, "session in use by another process (a pair or logout in progress?)"
		retry()
	case err != nil:
		state, detail = StateDisconnected, err.Error()
		retry()
	default:
		state, detail = StateDisconnected, "connection ended"
		retry()
	}
	if rt.waitSession {
		rt.sessionStamp, _ = sessionStamp(rt.paths)
	}
	rt.tracker.SetState(state, detail)
	attrs := []any{slog.String(yardlogs.KeyMessage, "account stopped"), slog.String(yardlogs.KeyState, string(state))}
	if err != nil {
		attrs = append(attrs, slog.String(yardlogs.KeyError, err.Error()))
	}
	if state == StateStopped {
		rt.log.Info(yardlogs.EventWAAccountStopped, attrs...)
	} else {
		rt.log.Warn(yardlogs.EventWAAccountStopped, attrs...)
	}
}

func (s *Supervisor) stopRT(rt *accountRT, cause error) {
	rt.mu.Lock()
	cancel, done := rt.cancel, rt.done
	rt.mu.Unlock()
	if cancel != nil {
		cancel(cause)
		<-done
	}
}

func (s *Supervisor) stopAll() {
	s.mu.Lock()
	rts := s.list()
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, rt := range rts {
		wg.Go(func() { s.stopRT(rt, nil) })
	}
	wg.Wait()
	for _, rt := range rts {
		rt.tracker.SetState(StateStopped, "")
	}
}

func (s *Supervisor) heartbeat() {
	s.mu.Lock()
	rts := s.list()
	s.mu.Unlock()
	for _, rt := range rts {
		if s.Deps.Deliverer != nil {
			rt.tracker.SetDeliveries(s.Deps.Deliverer.CountsFor(rt.acct.ID))
		}
		if err := rt.tracker.Heartbeat(); err != nil {
			rt.log.Error(yardlogs.EventWAStatusError, slog.String(yardlogs.KeyMessage, "cannot write status file"),
				slog.String(yardlogs.KeyError, err.Error()))
		}
	}
}

// list returns the runtimes in registration order; s.mu held.
func (s *Supervisor) list() []*accountRT {
	out := make([]*accountRT, 0, len(s.accounts))
	for _, a := range s.reg.Accounts {
		if rt := s.accounts[a.ID]; rt != nil {
			out = append(out, rt)
		}
	}
	return out
}

func (s *Supervisor) lookup(id string) (*accountRT, Registry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.reg.Resolve(id)
	if err != nil {
		return nil, s.reg, err
	}
	rt := s.accounts[a.ID]
	if rt == nil {
		return nil, s.reg, fmt.Errorf("%w %q", ErrUnknownAccount, a.ID)
	}
	return rt, s.reg, nil
}

// IsDefault reports whether id is the default account.
func (s *Supervisor) IsDefault(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return id == s.reg.Default
}

// view resolves an account for a request ("" = the default).
func (s *Supervisor) view(id string) (accountView, error) {
	rt, _, err := s.lookup(id)
	if err != nil {
		return accountView{}, err
	}
	live, def := rt.snapshot()
	v := accountView{ID: rt.acct.ID, IsDefault: def, Live: live}
	if live == nil {
		st := rt.tracker.Snapshot()
		return v, fmt.Errorf("%w: %s is %s", ErrAccountNotConnected, rt.acct.ID, st.State)
	}
	return v, nil
}

// views lists every registered account, live or not.
func (s *Supervisor) views() []accountView {
	s.mu.Lock()
	rts := s.list()
	s.mu.Unlock()
	out := make([]accountView, 0, len(rts))
	for _, rt := range rts {
		live, def := rt.snapshot()
		out = append(out, accountView{ID: rt.acct.ID, IsDefault: def, Live: live})
	}
	return out
}

// States reports every account with its live status.
func (s *Supervisor) States() []AccountState {
	s.mu.Lock()
	rts, reg := s.list(), s.reg
	s.mu.Unlock()
	out := make([]AccountState, 0, len(rts))
	for _, rt := range rts {
		_, paired := sessionStamp(rt.paths)
		rt.mu.Lock()
		retry := rt.retryAt
		rt.mu.Unlock()
		st := rt.tracker.Snapshot()
		acct := rt.acct
		if a, ok := reg.Find(acct.ID); ok {
			acct = a
		}
		out = append(out, accountStateOf(acct, reg.Default, paired, &st, true, retry))
	}
	return out
}

// AccountState is one account as `accounts` and GET /v1/accounts show it.
type AccountState struct {
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Default  bool   `json:"default"`
	Paired   bool   `json:"paired"`
	Phone    string `json:"phone,omitempty"` // digits only
	PushName string `json:"push_name,omitempty"`
	// Running says whether the daemon is up; State is the account's own
	// connection state (meaningful while Running).
	Running        bool      `json:"running"`
	State          State     `json:"state,omitempty"`
	Since          time.Time `json:"since,omitzero"`
	ConnectedSince time.Time `json:"connected_since,omitzero"`
	Detail         string    `json:"detail,omitempty"`
	LastMessageAt  time.Time `json:"last_message_at,omitzero"`
	RetryAt        time.Time `json:"retry_at,omitzero"`
}

func accountStateOf(a Account, def string, paired bool, st *Status, running bool, retry time.Time) AccountState {
	out := AccountState{ID: a.ID, Label: a.Label, Default: a.ID == def, Paired: paired}
	if st == nil {
		return out
	}
	out.Phone, out.PushName, out.Running = st.Account, st.PushName, running
	if running {
		out.State, out.Since, out.Detail, out.LastMessageAt = st.State, st.Since, st.Detail, st.LastMessageAt
		if st.State == StateConnected {
			out.ConnectedSince = st.Since
		}
		if !retry.IsZero() && st.State != StateConnected {
			out.RetryAt = retry
		}
	} else {
		out.State, out.Detail, out.LastMessageAt = st.State, st.Detail, st.LastMessageAt
	}
	return out
}

// MaskedPhone keeps the last 4 digits of a phone number.
func MaskedPhone(p string) string {
	if len(p) <= 4 {
		return p
	}
	return "…" + p[len(p)-4:]
}

// ReadAccountStates builds the account list from the files alone, for the
// CLI when the daemon may be down: accounts.json, each status.json and
// whether each session.db exists.
func ReadAccountStates(home string, now time.Time) ([]AccountState, Registry, error) {
	reg, err := LoadRegistry(home)
	if err != nil {
		return nil, reg, err
	}
	out := make([]AccountState, 0, len(reg.Accounts))
	for _, a := range reg.Accounts {
		p := a.Paths(home)
		_, paired := sessionStamp(p)
		st, ok, err := ReadStatus(p.Status)
		if err != nil {
			return nil, reg, err
		}
		if !ok {
			out = append(out, accountStateOf(a, reg.Default, paired, nil, false, time.Time{}))
			continue
		}
		out = append(out, accountStateOf(a, reg.Default, paired, &st, st.Running(now), time.Time{}))
	}
	return out, reg, nil
}
