package wa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa/archive"
	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

// Exit codes of `serve`. Distinct codes let the service manager's logs
// say why the daemon stopped without parsing text.
const (
	ExitOK             = 0
	ExitAlreadyRunning = 10
	ExitNotPaired      = 20
	ExitRuntime        = 30
	ExitLoggedOut      = 40
)

// ExitError carries a serve exit code.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }
func (e *ExitError) Unwrap() error { return e.Err }

var errNoDevice = errors.New("no paired device: run 'shipyard-comms-whatsapp pair' first")

// PruneInterval is how often the daemon applies archive TTLs.
const PruneInterval = time.Hour

// ServeOptions configures Serve.
type ServeOptions struct {
	// Home is the addon root (accounts.json, the shared socket and API).
	Home string
	Log  *slog.Logger
}

// Serve runs the daemon until ctx is cancelled: every account of the
// installation, the control socket and the query API. An account that
// fails is retried on its own; Serve only returns early when another
// daemon already runs. It returns nil on a clean shutdown and *ExitError
// otherwise.
func Serve(ctx context.Context, opts ServeOptions) error {
	log := opts.Log
	home := PathsAt(opts.Home)
	if err := home.Ensure(); err != nil {
		return &ExitError{Code: ExitRuntime, Err: err}
	}
	lock, err := acquireFileLock(home.DaemonLock)
	if err != nil {
		if errors.Is(err, ErrSessionBusy) {
			return &ExitError{Code: ExitAlreadyRunning, Err: errors.New("another daemon is already running for this installation")}
		}
		return &ExitError{Code: ExitRuntime, Err: err}
	}
	defer lock.Release()
	// A daemon from before accounts holds only the root account's lock,
	// not the daemon lock: refuse rather than take its socket away.
	if socketAnswers(home.Socket) {
		return &ExitError{Code: ExitAlreadyRunning, Err: errors.New("another daemon is answering on " + home.Socket)}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	installCfg := NewConfigCache(home.InstallConfig)
	sup := &Supervisor{Home: opts.Home, Log: log, PID: os.Getpid()}
	deliverer := NewDeliverer(func() string {
		cfg, _ := installCfg.Get()
		return FairwayAddr(cfg.FairwayAddr, home.FairwayDir)
	}, log)
	deliverer.IsDefault = sup.IsDefault
	go deliverer.Run(ctx)
	sup.Deps = AccountDeps{Deliverer: deliverer, Token: func() (string, error) { return ReadAPIToken(home.APIToken) }}
	// Without its key, membership tracking stays off; everything else runs.
	if key, err := EnsureMembersKey(home.MembersKey); err != nil {
		log.Error(yardlogs.EventWAArchiveError, slog.String(yardlogs.KeyMessage, "member events disabled"), slog.String(yardlogs.KeyError, err.Error()))
	} else {
		h := NewMemberHasher(key)
		sup.Deps.Hasher = &h
	}

	// The control socket is the only way to send: every message passes
	// through its account's Outbox policy, whoever asks.
	ln, err := ListenRPC(home.Socket)
	if err != nil {
		return &ExitError{Code: ExitRuntime, Err: err}
	}
	defer func() { _ = os.Remove(home.Socket) }()

	// The query API is optional; failing to bind it is logged, not fatal:
	// receiving and sending keep working.
	var stopAPI func()
	if cfg, _ := installCfg.Get(); cfg.APIAddr != "" {
		// Without an upload area the API still serves everything else.
		if sup.Deps.Uploads, err = NewUploadStore(home.Uploads); err != nil {
			log.Error(yardlogs.EventWAAPIError, slog.String(yardlogs.KeyMessage, "uploads disabled"), slog.String(yardlogs.KeyError, err.Error()))
		}
		mux := &APIMux{Accounts: sup, Token: sup.Deps.Token, Log: log}
		if stop, err := ServeAPI(ctx, cfg.APIAddr, mux.Handler()); err != nil {
			log.Error(yardlogs.EventWAAPIError, slog.String(yardlogs.KeyMessage, "query API not started"), slog.String(yardlogs.KeyError, err.Error()))
		} else {
			sup.SetAPI(cfg.APIAddr)
			stopAPI = stop
		}
	}

	log.Info(yardlogs.EventWADaemonStarted, slog.String(yardlogs.KeyMessage, "whatsapp daemon starting"))
	rpc := &RPCMux{Accounts: sup, Log: log}
	rpcDone := make(chan struct{})
	go func() {
		defer close(rpcDone)
		rpc.Serve(ctx, ln)
	}()
	supDone := make(chan struct{})
	go func() {
		defer close(supDone)
		sup.Loop(ctx)
	}()

	prune := time.NewTicker(PruneInterval)
	defer prune.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Info(yardlogs.EventWADaemonStopped, slog.String(yardlogs.KeyMessage, "whatsapp daemon stopping"))
			if stopAPI != nil {
				stopAPI()
			}
			<-rpcDone
			<-supDone
			return nil
		case <-prune.C:
			if sup.Deps.Uploads != nil {
				sup.Deps.Uploads.Sweep()
			}
		}
	}
}

// socketAnswers reports whether something accepts connections at path.
func socketAnswers(path string) bool {
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// RunAccount connects one account and serves it until ctx ends or the
// session can no longer continue; the error says why it stopped.
func RunAccount(ctx context.Context, rt *accountRT, deps AccountDeps) error {
	p, log, tracker := rt.paths, rt.log, rt.tracker
	lock, err := AcquireLock(p)
	if err != nil {
		return err
	}
	defer lock.Release()
	if _, err := os.Stat(p.Session); errors.Is(err, os.ErrNotExist) {
		return errNoDevice
	}
	// Config edits made by the CLI (routes, pause, limits) apply live.
	cfgCache := NewConfigCache(p.Config)
	cfg, err := cfgCache.Get()
	if err != nil {
		return err
	}
	arch, err := archive.Open(ctx, p.Archive)
	if err != nil {
		return err
	}
	defer func() { _ = arch.Close() }()
	sess, err := OpenSession(ctx, p, cfg.DeviceName, SlogLogger{L: log})
	if err != nil {
		return err
	}
	defer sess.Close()
	if !sess.Paired() {
		return errNoDevice
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	account := rt.acct.ID
	// Downloads queued before the last stop died with that process.
	if _, err := arch.FailPendingMedia(ctx, "interrupted by a daemon restart"); err != nil {
		log.Error(yardlogs.EventWAArchiveError, slog.String(yardlogs.KeyMessage, "cannot reset pending media"), slog.String(yardlogs.KeyError, err.Error()))
	}
	downloader := NewDownloader(arch, sess.Fetcher(), log)
	go downloader.Run(ctx)
	var members *MemberEvents
	var inviteRef func(string) string
	if deps.Hasher != nil {
		members = &MemberEvents{Account: account, Archive: arch, Dir: sess.Directory(), Hasher: *deps.Hasher, Log: log}
		inviteRef = InviteRefWith(*deps.Hasher)
	}
	self := &SelfEvents{Account: account, Archive: arch, Log: log}
	var deliver func(string, Event) bool
	var publish func(Event) bool
	if d := deps.Deliverer; d != nil {
		deliver, publish = d.Enqueue, d.Publish
		self.Publish = d.PublishSelf
		if members != nil {
			members.Publish = d.PublishMembers
		}
	}
	membership := &Membership{Archive: arch, Client: sess.Groups(), Config: cfgCache.Get, Self: self, InviteRef: inviteRef, Log: log}
	groups := &GroupInfoCache{Fetch: sess.Client.GetGroupInfo, Own: sess.Directory().Own, Log: log}
	h := &Handler{
		Account:   account,
		Archive:   arch,
		Dir:       sess.Directory(),
		Tracker:   tracker,
		Log:       log,
		OnFatal:   func(err error) { cancel(err) },
		Routes:    func() Routes { cfg, _ := cfgCache.Get(); return cfg.Routes },
		Deliver:   deliver,
		Publishes: func() PublishSelection { cfg, _ := cfgCache.Get(); return cfg.Publish },
		Publish:   publish,
		Media:     func() MediaConfig { cfg, _ := cfgCache.Get(); return cfg.Media },
		Download:  downloader.Enqueue,
		Members:   members,
		Self:      self,
	}
	sess.Client.AddEventHandler(func(evt any) {
		// A bug handling one event must not take the daemon (and every
		// other account) down: log it and keep going.
		defer func() {
			if r := recover(); r != nil {
				log.Error(yardlogs.EventWARPCError, slog.String(yardlogs.KeyMessage, "event handler panicked"),
					slog.String(yardlogs.KeyError, fmt.Sprint(r)))
			}
		}()
		h.Handle(ctx, evt)
	})

	tracker.SetState(StateConnecting, "")
	if err := sess.Client.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	ownPN := func() types.JID { pn, _ := sess.Directory().Own(); return pn }
	outbox := &Outbox{
		Archive: arch,
		Sender:  sess.Sender(),
		Config:  cfgCache.Get,
		Self:    ownPN,
		Log:     log,
		Now:     time.Now,
		Sleep:   SleepCtx,
	}
	rt.setLive(&accountLive{
		Archive: arch,
		Self:    ownPN,
		RPC:     &RPCServer{Account: account, Outbox: outbox, Tracker: tracker, Log: log, Groups: groups, Membership: membership},
		API: &APIServer{Account: account, Archive: arch, Token: deps.Token, Self: ownPN, Log: log, Outbox: outbox,
			Uploads: deps.Uploads, Groups: groups, Membership: membership},
	})
	defer rt.setLive(nil)

	prune := func() {
		cfg, _ := cfgCache.Get()
		n, err := arch.Prune(ctx, cfg.DefaultTTLDuration())
		if err != nil {
			h.archiveError("", err)
			return
		}
		if n > 0 {
			log.Info(yardlogs.EventWAPruned, slog.String(yardlogs.KeyMessage, "expired messages pruned"), slog.Int64(yardlogs.KeyCount, n))
		}
		if n, err := arch.PruneGroupEvents(ctx, cfg.MembersTTLDuration()); err != nil {
			h.archiveError("", err)
		} else if n > 0 {
			log.Info(yardlogs.EventWAPruned, slog.String(yardlogs.KeyMessage, "expired member events pruned"), slog.Int64(yardlogs.KeyCount, n))
		}
		// Files left behind by a crash between a delete and its file
		// removal, or by an interrupted download.
		if n, err := arch.SweepMedia(ctx, MediaSweepGrace); err != nil {
			h.archiveError("", err)
		} else if n > 0 {
			log.Info(yardlogs.EventWAPruned, slog.String(yardlogs.KeyMessage, "orphan media files removed"), slog.Int(yardlogs.KeyCount, n))
		}
	}
	prune()
	pruneTick := time.NewTicker(PruneInterval)
	defer pruneTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-pruneTick.C:
			prune()
		}
	}
}
