package wa

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/shipyard-auto/shipyard/addons/comms-whatsapp/internal/wa/archive"
	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

// APIAccountsPath lists the installation's accounts (POST, like the rest).
const APIAccountsPath = "/v1/accounts"

// accountPaths are the endpoints that act on one account.
var accountPaths = []string{APIMessagesPath, APIChatsPath, APISendPath, APILimitsPath, APIMediaPath, APIUploadPath,
	APIGroupInfoPath, APIGroupEventsPath, APIGroupInvitePath, APIGroupJoinPath, APIGroupLeavePath}

// APIMux serves the query API for every account: it authenticates the
// request (fairway token, forwarded client identity), picks the account
// named in the body ("account", default: the default account) and hands
// the request to that account's APIServer. With "account": "*", the read
// endpoints that list (chats, messages, group events) answer for every
// account the client may see.
type APIMux struct {
	Accounts accountSource
	Token    func() (string, error)
	Log      *slog.Logger
}

// Handler returns the HTTP handler.
func (m *APIMux) Handler() http.Handler {
	mux := http.NewServeMux()
	for _, path := range accountPaths {
		maxBody := apiMaxBody
		if path == APISendPath || path == APIUploadPath {
			maxBody = apiMaxMediaBody
		}
		mux.HandleFunc(path, m.guard(maxBody, func(w http.ResponseWriter, r *http.Request, c apiCaller, body []byte) {
			m.route(w, r, c, body, path)
		}))
	}
	mux.HandleFunc(APIAccountsPath, m.guard(apiMaxBody, m.accounts))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		apiError(w, http.StatusNotFound, "not_found", "unknown endpoint; use POST "+
			strings.Join(append(append([]string{}, accountPaths...), APIAccountsPath), ", "))
	})
	return mux
}

// guard checks method, the fairway token and the forwarded identity.
func (m *APIMux) guard(maxBody int, next apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			apiError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST with a JSON body")
			return
		}
		want, err := m.Token()
		if err != nil || want == "" {
			apiError(w, http.StatusServiceUnavailable, "unavailable", "API token missing; run 'api enable'")
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			m.denied(r, "", "bad api token")
			apiError(w, http.StatusUnauthorized, "unauthorized", "invalid API token: requests must come through the fairway route")
			return
		}
		c := apiCaller{ID: r.Header.Get(headerClientID)}
		for _, sc := range strings.Split(r.Header.Get(headerClientScopes), ",") {
			if sc = strings.TrimSpace(sc); sc != "" {
				c.Scopes = append(c.Scopes, sc)
			}
		}
		if c.ID == "" {
			m.denied(r, "", "no client identity")
			apiError(w, http.StatusForbidden, "forbidden", "no client identity: the fairway route must use --auth signed")
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, int64(maxBody)+1))
		if err != nil || len(body) > maxBody {
			apiError(w, http.StatusBadRequest, "invalid", "unreadable or oversized body")
			return
		}
		next(w, r, c, body)
	}
}

func (m *APIMux) denied(r *http.Request, client, why string) {
	if m.Log != nil {
		m.Log.Warn(yardlogs.EventWAAPIDenied, slog.String(yardlogs.KeyMessage, why),
			slog.String(yardlogs.KeyClientID, client), slog.String(yardlogs.KeyHTTPPath, r.URL.Path))
	}
}

// requestAccount reads "account" from a JSON body; an unreadable body is
// left to the endpoint to reject.
func requestAccount(body []byte) string {
	var p accountParam
	if len(body) > 0 {
		_ = json.Unmarshal(body, &p)
	}
	return strings.TrimSpace(p.Account)
}

func (m *APIMux) route(w http.ResponseWriter, r *http.Request, c apiCaller, body []byte, path string) {
	id := requestAccount(body)
	if id == AllAccounts {
		switch path {
		case APIChatsPath:
			m.allChats(w, r, c, body)
		case APIMessagesPath:
			m.allMessages(w, r, c, body)
		case APIGroupEventsPath:
			m.allGroupEvents(w, r, c, body)
		default:
			apiError(w, http.StatusBadRequest, "invalid", fmt.Sprintf("%s acts on one account: name it in \"account\"", path))
		}
		return
	}
	v, err := m.Accounts.view(id)
	if err != nil {
		// Whether an account exists, and its state, is only told to
		// clients holding some scope that reaches it.
		if !m.reaches(c, id) {
			apiError(w, http.StatusForbidden, "forbidden", "this client holds no scope on that account")
			return
		}
		writeAccountError(w, err)
		return
	}
	c.Account, c.IsDefault = v.ID, v.IsDefault
	v.Live.API.endpoint(path)(w, r, c, body)
}

// accountScopeNames are the scopes that act on one account's data.
var accountScopeNames = []string{ReadScopeName, SendScopeName, MembersScopeName, JoinScopeName}

// reaches reports whether the caller holds any account scope on id ("" =
// the default account), so errors about it may name it.
func (m *APIMux) reaches(c apiCaller, id string) bool {
	isDefault := id == ""
	for _, v := range m.Accounts.views() {
		if v.IsDefault && (id == "" || v.ID == id) {
			id, isDefault = v.ID, true
		}
	}
	for _, name := range accountScopeNames {
		if GrantsAnyOn(c.Scopes, name, id, isDefault) {
			return true
		}
	}
	return false
}

func writeAccountError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUnknownAccount):
		apiError(w, http.StatusNotFound, string(CodeUnknownAccount), err.Error())
	case errors.Is(err, ErrAccountNotConnected):
		apiError(w, http.StatusServiceUnavailable, string(CodeNotConnected), err.Error())
	default:
		apiError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

// liveFor lists the connected accounts on which the client holds scopeName,
// each with the caller narrowed to it.
func (m *APIMux) liveFor(c apiCaller, scopeName string) []struct {
	api    *APIServer
	caller apiCaller
} {
	var out []struct {
		api    *APIServer
		caller apiCaller
	}
	for _, v := range m.Accounts.views() {
		if v.Live == nil || !GrantsAnyOn(c.Scopes, scopeName, v.ID, v.IsDefault) {
			continue
		}
		cc := c
		cc.Account, cc.IsDefault = v.ID, v.IsDefault
		out = append(out, struct {
			api    *APIServer
			caller apiCaller
		}{v.Live.API, cc})
	}
	return out
}

func (m *APIMux) allChats(w http.ResponseWriter, r *http.Request, c apiCaller, body []byte) {
	var req ChatsRequest
	if err := decodeBody(body, &req); err != nil {
		apiError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	switch archive.ChatKind(req.Kind) {
	case "", archive.KindDM, archive.KindGroup, archive.KindSelf:
	default:
		apiError(w, http.StatusBadRequest, "invalid", "kind must be dm, group or self")
		return
	}
	resp := ChatsResponse{Chats: []AccountChat{}}
	for _, a := range m.liveFor(c, ReadScopeName) {
		chats, err := a.api.listChats(r.Context(), a.caller, req)
		if err != nil {
			apiError(w, http.StatusInternalServerError, "internal", "archive read failed")
			return
		}
		resp.Chats = append(resp.Chats, chats...)
	}
	apiJSON(w, http.StatusOK, resp)
}

// Cursors of an all-accounts query hold one position per account, so a
// page never mixes up two accounts' sequences: "m1:" + JSON, URL-safe
// base64.
const multiCursorPrefix = "m1:"

func encodeMultiCursor(pos map[string]int64) string {
	raw, _ := json.Marshal(pos)
	return base64.RawURLEncoding.EncodeToString(append([]byte(multiCursorPrefix), raw...))
}

func decodeMultiCursor(s string) (map[string]int64, error) {
	pos := map[string]int64{}
	if s == "" {
		return pos, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	rest, ok := strings.CutPrefix(string(raw), multiCursorPrefix)
	if err != nil || !ok || json.Unmarshal([]byte(rest), &pos) != nil {
		return nil, errors.New(`invalid cursor: pass back next_cursor of a previous "account": "*" query`)
	}
	return pos, nil
}

// pageParams validates limit, cursor and since of a listing request.
func pageParams(limitIn int, after, sinceIn string) (int, map[string]int64, time.Time, error) {
	limit := limitIn
	switch {
	case limit == 0:
		limit = APIDefaultLimit
	case limit < 0 || limit > APIMaxLimit:
		return 0, nil, time.Time{}, fmt.Errorf("limit must be 1-%d", APIMaxLimit)
	}
	pos, err := decodeMultiCursor(after)
	if err != nil {
		return 0, nil, time.Time{}, err
	}
	since, err := parseSince(sinceIn, time.Now())
	if err != nil {
		return 0, nil, time.Time{}, err
	}
	return limit, pos, since, nil
}

// chatFilter is the chat of an all-accounts query: a JID, since a name
// could mean different chats on different accounts.
func chatFilter(chat string) (string, error) {
	if chat != "" && !strings.Contains(chat, "@") {
		return "", errors.New(`with "account": "*", chat must be a JID (names are resolved per account)`)
	}
	return chat, nil
}

// multiPage fills one page account after account (registration order):
// each account resumes at its own position, and the page fills from the
// first account with something left. has_more is true while any account
// has rows left.
func multiPage[T any](ctx context.Context, accounts []string, pos map[string]int64, limit int,
	scan func(ctx context.Context, i int, after int64, limit int) (scanPage[T], error)) ([]T, map[string]int64, bool, error) {
	items := []T{}
	more := false
	for i, id := range accounts {
		left := limit - len(items)
		if left == 0 {
			more = true
			break
		}
		page, err := scan(ctx, i, pos[id], left)
		if err != nil {
			return nil, nil, false, err
		}
		items = append(items, page.items...)
		if page.cursor > 0 {
			pos[id] = page.cursor
		}
		more = more || page.hasMore
	}
	return items, pos, more, nil
}

func (m *APIMux) allMessages(w http.ResponseWriter, r *http.Request, c apiCaller, body []byte) {
	var req MessagesRequest
	if err := decodeBody(body, &req); err != nil {
		apiError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	limit, pos, since, err := pageParams(req.Limit, req.After, req.Since)
	if err == nil {
		req.Chat, err = chatFilter(req.Chat)
	}
	if err != nil {
		apiError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	live := m.liveFor(c, ReadScopeName)
	ids := make([]string, len(live))
	for i, a := range live {
		ids[i] = a.caller.Account
	}
	items, pos, more, err := multiPage(r.Context(), ids, pos, limit,
		func(ctx context.Context, i int, after int64, n int) (scanPage[Event], error) {
			return live[i].api.scanFeed(ctx, live[i].caller, archive.FeedQuery{After: after, Since: since, Chat: req.Chat}, n)
		})
	if err != nil {
		apiError(w, http.StatusInternalServerError, "internal", "archive read failed")
		return
	}
	apiJSON(w, http.StatusOK, MessagesResponse{Messages: items, NextCursor: encodeMultiCursor(pos), HasMore: more})
}

func (m *APIMux) allGroupEvents(w http.ResponseWriter, r *http.Request, c apiCaller, body []byte) {
	var req GroupEventsRequest
	if err := decodeBody(body, &req); err != nil {
		apiError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	limit, pos, since, err := pageParams(req.Limit, req.After, req.Since)
	if err == nil {
		req.Chat, err = chatFilter(req.Chat)
	}
	if err != nil {
		apiError(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	live := m.liveFor(c, MembersScopeName)
	ids := make([]string, len(live))
	for i, a := range live {
		ids[i] = a.caller.Account
	}
	items, pos, more, err := multiPage(r.Context(), ids, pos, limit,
		func(ctx context.Context, i int, after int64, n int) (scanPage[MemberEvent], error) {
			return live[i].api.scanGroupEvents(ctx, live[i].caller, archive.GroupEventQuery{After: after, Since: since, Chat: req.Chat}, n)
		})
	if err != nil {
		apiError(w, http.StatusInternalServerError, "internal", "archive read failed")
		return
	}
	apiJSON(w, http.StatusOK, GroupEventsResponse{Events: items, NextCursor: encodeMultiCursor(pos), HasMore: more})
}

// AccountsResponse is the body of POST /v1/accounts.
type AccountsResponse struct {
	Accounts []AccountState `json:"accounts"`
}

// accounts lists the accounts. With whatsapp.accounts: every account,
// full phone numbers. Otherwise: the accounts the client holds some
// whatsapp grant on, phone masked to its last 4 digits.
func (m *APIMux) accounts(w http.ResponseWriter, _ *http.Request, c apiCaller, _ []byte) {
	full := GrantsAnyOn(c.Scopes, AccountsScopeName, "", true)
	resp := AccountsResponse{Accounts: []AccountState{}}
	for _, st := range m.Accounts.States() {
		if !full {
			visible := false
			for _, name := range []string{ReadScopeName, SendScopeName, MembersScopeName, JoinScopeName} {
				if GrantsAnyOn(c.Scopes, name, st.ID, st.Default) {
					visible = true
					break
				}
			}
			if !visible {
				continue
			}
			st.Phone = MaskedPhone(st.Phone)
		}
		resp.Accounts = append(resp.Accounts, st)
	}
	apiJSON(w, http.StatusOK, resp)
}
