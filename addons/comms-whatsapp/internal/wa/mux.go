package wa

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"
)

// The control socket and the query API are shared by every account. A
// request names its account with "account" in its params or body; without
// it, it goes to the default account, so clients written before accounts
// keep working unchanged.

// CodeUnknownAccount refuses a request naming an account that does not
// exist.
const CodeUnknownAccount SendCode = "unknown_account"

// AllAccounts, as a request's account, asks a read endpoint for every
// account the client may see.
const AllAccounts = "*"

// accountView is one account as the muxes see it.
type accountView struct {
	ID        string
	IsDefault bool
	Live      *accountLive // nil while not connected
}

// accountSource resolves accounts for the muxes: the Supervisor in the
// daemon, a single fixed account in tests.
type accountSource interface {
	view(id string) (accountView, error)
	views() []accountView
	States() []AccountState
	Reload()
	Stop(id string) error
	status(id string) (Status, error)
}

func (s *Supervisor) status(id string) (Status, error) {
	rt, _, err := s.lookup(id)
	if err != nil {
		return Status{}, err
	}
	return rt.tracker.Snapshot(), nil
}

// singleAccount serves one fixed account: RPCServer.Serve and
// APIServer.Handler, used on their own (tests, tools).
type singleAccount struct {
	rpc *RPCServer
	api *APIServer
}

func (s singleAccount) live() *accountLive {
	l := &accountLive{RPC: s.rpc, API: s.api}
	if s.api != nil {
		l.Archive, l.Self = s.api.Archive, s.api.Self
	}
	return l
}

func (s singleAccount) id() string {
	if s.rpc != nil {
		return s.rpc.Account
	}
	return s.api.Account
}

func (s singleAccount) view(id string) (accountView, error) {
	// An unnamed server answers for whatever account the caller names.
	if id != "" && s.id() != "" && id != s.id() {
		return accountView{}, fmt.Errorf("%w %q", ErrUnknownAccount, id)
	}
	return accountView{ID: s.id(), IsDefault: true, Live: s.live()}, nil
}

func (s singleAccount) views() []accountView {
	return []accountView{{ID: s.id(), IsDefault: true, Live: s.live()}}
}

func (s singleAccount) States() []AccountState {
	st := AccountState{ID: s.id(), Default: true, Paired: true, Running: true}
	if s.rpc != nil && s.rpc.Tracker != nil {
		snap := s.rpc.Tracker.Snapshot()
		st = accountStateOf(Account{ID: s.id()}, s.id(), true, &snap, true, time.Time{})
	}
	return []AccountState{st}
}

func (s singleAccount) Reload()           {}
func (s singleAccount) Stop(string) error { return errors.New("stopping an account needs the daemon") }
func (s singleAccount) status(id string) (Status, error) {
	if _, err := s.view(id); err != nil {
		return Status{}, err
	}
	if s.rpc == nil || s.rpc.Tracker == nil {
		return Status{}, nil
	}
	return s.rpc.Tracker.Snapshot(), nil
}

// RPCMux serves the control socket for every account: account-wide
// methods (accounts, reload, account_stop) here, the rest on the named
// account's RPCServer.
type RPCMux struct {
	Accounts accountSource
	Log      *slog.Logger
}

// Serve accepts connections until ctx is done, then closes ln and every
// open connection (an idle client must not hold shutdown hostage) and
// waits for the handlers. A send in progress finishes even if its client
// hangs up — requests run on the server's ctx, not the connection's — so a
// message is never left sent but unrecorded because a caller went away.
func (m *RPCMux) Serve(ctx context.Context, ln net.Listener) {
	var wg sync.WaitGroup
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			break
		}
		wg.Go(func() { m.handleConn(ctx, conn) })
	}
	wg.Wait()
}

func (m *RPCMux) handleConn(ctx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), rpcMaxLine)
	enc := json.NewEncoder(conn)
	for sc.Scan() {
		var req rpcRequest
		resp := rpcResponse{JSONRPC: "2.0"}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			resp.Error = &RPCError{Code: rpcParseError, Message: "parse error: " + err.Error()}
		} else {
			resp.ID = req.ID
			resp.Result, resp.Error = m.dispatch(ctx, req)
		}
		if err := enc.Encode(resp); err != nil {
			return
		}
	}
}

type accountParam struct {
	Account string `json:"account"`
}

func (m *RPCMux) dispatch(ctx context.Context, req rpcRequest) (any, *RPCError) {
	var p accountParam
	if len(req.Params) > 0 {
		// Each method validates its own params; an unreadable account just
		// stays empty here and fails there.
		_ = json.Unmarshal(req.Params, &p)
	}
	switch req.Method {
	case "accounts":
		return m.Accounts.States(), nil
	case "reload":
		m.Accounts.Reload()
		return map[string]bool{"ok": true}, nil
	case "account_stop":
		if p.Account == "" {
			return nil, invalidParams(errors.New("account is required"))
		}
		if err := m.Accounts.Stop(p.Account); err != nil {
			return nil, accountError(err)
		}
		return map[string]any{"ok": true, "account": p.Account}, nil
	case "status":
		st, err := m.Accounts.status(p.Account)
		if err != nil {
			return nil, accountError(err)
		}
		return st, nil
	}
	v, err := m.Accounts.view(p.Account)
	if err != nil {
		return nil, accountError(err)
	}
	res, rerr := v.Live.RPC.dispatch(ctx, req)
	if rerr != nil {
		return nil, rerr
	}
	return withAccount(res, v.ID), nil
}

func invalidParams(err error) *RPCError {
	return &RPCError{Code: sendCodeNumbers[CodeInvalid], Message: "invalid params: " + err.Error(), Data: &rpcErrData{Code: CodeInvalid}}
}

// accountError maps an account lookup failure to its refusal.
func accountError(err error) *RPCError {
	switch {
	case errors.Is(err, ErrUnknownAccount):
		return &RPCError{Code: sendCodeNumbers[CodeUnknownAccount], Message: err.Error(), Data: &rpcErrData{Code: CodeUnknownAccount}}
	case errors.Is(err, ErrAccountNotConnected):
		return &RPCError{Code: sendCodeNumbers[CodeNotConnected], Message: err.Error(), Data: &rpcErrData{Code: CodeNotConnected}}
	}
	return &RPCError{Code: rpcInternal, Message: err.Error()}
}

// withAccount adds "account": id to a JSON object result. Results that are
// not objects, and single-account servers (id ""), are left as they are.
func withAccount(res any, id string) any {
	if id == "" || res == nil {
		return res
	}
	raw, err := json.Marshal(res)
	if err != nil || len(raw) == 0 || raw[0] != '{' {
		return res
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return res
	}
	obj["account"], _ = json.Marshal(id)
	return obj
}

// CallAccountRPC is CallRPC with the account added to params ("" = the
// daemon's default account).
func CallAccountRPC(ctx context.Context, path, account, method string, params, out any) error {
	if account != "" {
		params = withAccount(paramsObject(params), account)
	}
	return CallRPC(ctx, path, method, params, out)
}

func paramsObject(params any) any {
	if params == nil {
		return map[string]any{}
	}
	return params
}
