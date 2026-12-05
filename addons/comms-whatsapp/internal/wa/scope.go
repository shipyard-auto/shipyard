package wa

import (
	"strings"

	"github.com/shipyard-auto/shipyard/internal/signing"
)

// ReadScopeName is the scope that lets a client read chats through the
// query API and receive whatsapp.message events: "whatsapp.read:<chat jid>"
// for one chat, "whatsapp.read:120363*@g.us" for a pattern, plain
// "whatsapp.read" or "whatsapp.read:*" for every chat.
const ReadScopeName = "whatsapp.read"

// SendScopeName lets a client send through the query API, with the same
// resource forms: "whatsapp.send:<chat jid>", a glob, or every chat. It
// adds to the owner's per-chat allowlist and limits; it never bypasses them.
const SendScopeName = "whatsapp.send"

// AccountsScopeName lets a client list the accounts with their full phone
// numbers (GET /v1/accounts). Without it the list shows only the accounts
// the client holds some grant on, phone masked.
const AccountsScopeName = "whatsapp.accounts"

// Scopes and accounts. A chat resource names its account:
// "whatsapp.read:<account>/<chat>", with globs per segment
// ("whatsapp.read:n2/*", "whatsapp.read:*/120363*@g.us"). The older flat
// form, without an account ("whatsapp.read:<chat>", "whatsapp.read:*",
// plain "whatsapp.read"), still works and covers the default account only,
// so a client granted before accounts existed reaches no number the
// operator did not grant it.

// ChatScope is the scope naming one chat of an account, the form events
// and error messages use. An empty account gives the flat form.
func ChatScope(name, account, chat string) string {
	if account == "" {
		return name + ":" + chat
	}
	return name + ":" + account + "/" + chat
}

// eventScopes returns what a subscriber must hold to receive an event
// about chat: the scope fairway checks, and alternatives. For the default
// account the flat form comes first, so a fairway that predates
// alternatives keeps serving clients granted before accounts existed.
func eventScopes(name, account string, isDefault bool, chat string) (string, []string) {
	switch {
	case account == "":
		return ChatScope(name, "", chat), nil
	case isDefault:
		return ChatScope(name, "", chat), []string{ChatScope(name, account, chat)}
	default:
		return ChatScope(name, account, chat), nil
	}
}

// GrantsOn reports whether scopes grant scopeName on chat of account.
// isDefault says whether account is the installation's default, the only
// one flat grants reach. An empty account (single-account callers, tests)
// counts as the default.
func GrantsOn(scopes []string, scopeName, account string, isDefault bool, chat string) bool {
	if account != "" && signing.Grants(scopes, ChatScope(scopeName, account, chat)) {
		return true
	}
	return (isDefault || account == "") && signing.Grants(scopes, ChatScope(scopeName, "", chat))
}

// GrantsAnyOn reports whether scopes grant scopeName on at least one chat
// of account: the gate of account-wide operations (uploads, joining).
func GrantsAnyOn(scopes []string, scopeName, account string, isDefault bool) bool {
	for _, g := range scopes {
		name, res, has := strings.Cut(strings.TrimSpace(g), ":")
		if !signing.Glob(name, scopeName) {
			continue
		}
		if a, _, hier := strings.Cut(res, "/"); has && hier {
			if account != "" && signing.Glob(a, account) {
				return true
			}
			continue
		}
		if isDefault || account == "" {
			return true
		}
	}
	return false
}

// coversAll reports whether scopes grant scopeName on every chat of
// account, so "no such chat" can be told apart from "not yours" only for
// such clients.
func coversAll(scopes []string, scopeName, account string, isDefault bool) bool {
	for _, g := range scopes {
		name, res, has := strings.Cut(strings.TrimSpace(g), ":")
		if !signing.Glob(name, scopeName) {
			continue
		}
		if a, c, hier := strings.Cut(res, "/"); has && hier {
			if account != "" && signing.Glob(a, account) && c == "*" {
				return true
			}
			continue
		}
		if (isDefault || account == "") && (!has || res == "*") {
			return true
		}
	}
	return false
}
