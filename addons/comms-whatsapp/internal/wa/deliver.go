package wa

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	yardlogs "github.com/shipyard-auto/shipyard/internal/logs"
)

// Event is what an inbound message looks like on the wire to fairway: the
// comms Message envelope, schema v1 (addons/comms/internal/comms/envelope.go).
// It is re-declared here because addons must not import each other's
// internals; the JSON shape is the contract. WhatsApp specifics ride in
// Metadata so the envelope version does not change.
type Event struct {
	SchemaVersion int               `json:"schema_version"`
	ID            string            `json:"id"`
	TraceID       string            `json:"trace_id"`
	Channel       string            `json:"channel"`
	Direction     string            `json:"direction"`
	From          EventAddress      `json:"from"`
	To            []EventAddress    `json:"to"`
	Body          string            `json:"body"`
	Metadata      map[string]string `json:"metadata"`
	Timestamp     time.Time         `json:"ts"`
}

// EventAddress is comms.Address.
type EventAddress struct {
	Channel string `json:"channel"`
	Raw     string `json:"raw"`
	Display string `json:"display,omitempty"`
}

// EventChannel is the channel id inbound events carry.
const EventChannel = "whatsapp"

// Delivery tuning.
const (
	DeliveryQueueSize = 256
	DeliveryTimeout   = 15 * time.Second
)

// DefaultBackoff is the wait before each retry of a failed delivery.
var DefaultBackoff = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}

type deliveryJob struct {
	path    string
	body    []byte // marshalled payload
	traceID string
	chatJID string // for logs only
	account string // for logs and per-account counters
}

// EventsPath is fairway's publish endpoint (loopback only).
const EventsPath = "/_shipyard/v1/events"

// EventTopic is the topic received messages are published under.
const EventTopic = "whatsapp.message"

// PublishedEvent is the envelope fairway's events API accepts. Scope
// declares what a subscriber must hold to receive it: reading this chat.
type PublishedEvent struct {
	ID    string `json:"id"`
	Topic string `json:"topic"`
	Scope string `json:"scope"`
	// ScopeAny are alternatives to Scope (fairway delivers to clients
	// holding either): the default account's events carry both the flat
	// and the account-qualified form.
	ScopeAny   []string  `json:"scope_any,omitempty"`
	Source     string    `json:"source"`
	OccurredAt time.Time `json:"occurred_at"`
	Data       Event     `json:"data"`
}

// ReadScope is the scope a client needs to receive a chat's messages.
func ReadScope(chatJID string) string { return "whatsapp.read:" + chatJID }

// MetaAccount is the Metadata key carrying the account a message belongs
// to (absent on a single-account server).
const MetaAccount = "account"

// Deliverer posts events to fairway from one background worker, so the
// WhatsApp event loop never waits on HTTP. A full queue drops the event
// (logged); watched chats still have the message in the archive.
type Deliverer struct {
	Client  *http.Client
	Addr    func() string // fairway "host:port", resolved per delivery
	Log     *slog.Logger
	Backoff []time.Duration
	Sleep   func(ctx context.Context, d time.Duration) error
	// IsDefault says whether an account is the installation's default,
	// whose events also carry the flat scope. Nil treats every account as
	// the default.
	IsDefault func(account string) bool

	queue     chan deliveryJob
	delivered atomic.Int64
	failed    atomic.Int64
	mu        sync.Mutex
	byAccount map[string]*[2]int64 // delivered, failed
}

// NewDeliverer returns a Deliverer with production defaults.
func NewDeliverer(addr func() string, log *slog.Logger) *Deliverer {
	return &Deliverer{
		Client:  &http.Client{Timeout: DeliveryTimeout},
		Addr:    addr,
		Log:     log,
		Backoff: DefaultBackoff,
		Sleep:   SleepCtx,
		queue:   make(chan deliveryJob, DeliveryQueueSize),
	}
}

// Enqueue schedules ev for path without blocking. It reports false when
// the queue is full and the event was dropped.
func (d *Deliverer) Enqueue(path string, ev Event) bool {
	body, err := json.Marshal(ev)
	if err != nil {
		return false
	}
	return d.enqueue(deliveryJob{path: path, body: body, traceID: ev.TraceID, chatJID: ev.Metadata["chat_jid"],
		account: ev.Metadata[MetaAccount]})
}

func (d *Deliverer) isDefault(account string) bool {
	return d.IsDefault == nil || d.IsDefault(account)
}

// Publish sends ev to fairway's events API as a whatsapp.message event
// scoped to its chat, so only clients allowed to read that chat get it.
// The event id derives from the account and the message id: a redelivered
// message keeps its id and subscribers deduplicate it, while the copy of a
// group message seen by two accounts is one event per account.
func (d *Deliverer) Publish(ev Event) bool {
	chat, account := ev.Metadata["chat_jid"], ev.Metadata[MetaAccount]
	scope, alt := eventScopes(ReadScopeName, account, d.isDefault(account), chat)
	id := "evt_wa_" + ev.ID
	if account != "" {
		id = "evt_wa_" + account + "_" + ev.ID
	}
	body, err := json.Marshal(PublishedEvent{
		ID: id, Topic: EventTopic, Scope: scope, ScopeAny: alt, Source: "comms-whatsapp",
		OccurredAt: ev.Timestamp, Data: ev,
	})
	if err != nil {
		return false
	}
	return d.enqueue(deliveryJob{path: EventsPath, body: body, traceID: ev.TraceID, chatJID: chat, account: account})
}

// PublishMembers sends a membership change as a whatsapp.group.members
// event scoped to its group's membership: whatsapp.read does not receive
// it. The envelope id is the event id, so retries dedupe; it leaves the
// account out, so the same change seen by two accounts dedupes too.
func (d *Deliverer) PublishMembers(ev MemberEvent) bool {
	scope, alt := eventScopes(MembersScopeName, ev.Account, d.isDefault(ev.Account), ev.ChatJID)
	return d.publishData(ev.ID, MembersEventTopic, scope, alt, ev.Timestamp, ev, ev.ChatJID, ev.Account)
}

// PublishSelf sends a change of the account's own participation as a
// whatsapp.group.self event scoped JoinScope(<group>).
func (d *Deliverer) PublishSelf(ev SelfEvent) bool {
	scope, alt := eventScopes(JoinScopeName, ev.Account, d.isDefault(ev.Account), ev.ChatJID)
	return d.publishData(ev.ID, SelfEventTopic, scope, alt, ev.Timestamp, ev, ev.ChatJID, ev.Account)
}

func (d *Deliverer) publishData(id, topic, scope string, alt []string, at time.Time, data any, chat, account string) bool {
	body, err := json.Marshal(struct {
		ID         string    `json:"id"`
		Topic      string    `json:"topic"`
		Scope      string    `json:"scope"`
		ScopeAny   []string  `json:"scope_any,omitempty"`
		Source     string    `json:"source"`
		OccurredAt time.Time `json:"occurred_at"`
		Data       any       `json:"data"`
	}{id, topic, scope, alt, "comms-whatsapp", at, data})
	if err != nil {
		return false
	}
	return d.enqueue(deliveryJob{path: EventsPath, body: body, traceID: newTraceID(), chatJID: chat, account: account})
}

func (d *Deliverer) enqueue(job deliveryJob) bool {
	select {
	case d.queue <- job:
		return true
	default:
		d.count(job.account, false)
		d.Log.Error(yardlogs.EventWADeliveryFailed, slog.String(yardlogs.KeyMessage, "delivery queue full; event dropped"),
			slog.String(yardlogs.KeyChatJID, job.chatJID), slog.String(yardlogs.KeyRouteTarget, job.path),
			slog.String(yardlogs.KeyAccount, job.account))
		return false
	}
}

func (d *Deliverer) count(account string, ok bool) {
	if ok {
		d.delivered.Add(1)
	} else {
		d.failed.Add(1)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.byAccount == nil {
		d.byAccount = map[string]*[2]int64{}
	}
	c := d.byAccount[account]
	if c == nil {
		c = &[2]int64{}
		d.byAccount[account] = c
	}
	if ok {
		c[0]++
	} else {
		c[1]++
	}
}

// Counts returns how many events were delivered and how many failed
// (dropped or out of retries) since start.
func (d *Deliverer) Counts() (delivered, failed int64) {
	return d.delivered.Load(), d.failed.Load()
}

// CountsFor is Counts for one account's events.
func (d *Deliverer) CountsFor(account string) (delivered, failed int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c := d.byAccount[account]; c != nil {
		return c[0], c[1]
	}
	return 0, 0
}

// Run drains the queue until ctx is done. Events still queued at shutdown
// are dropped: they were in memory only by design.
func (d *Deliverer) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-d.queue:
			if err := d.deliver(ctx, job); err != nil {
				d.count(job.account, false)
				d.Log.Error(yardlogs.EventWADeliveryFailed, slog.String(yardlogs.KeyMessage, "event not delivered to fairway"),
					slog.String(yardlogs.KeyChatJID, job.chatJID), slog.String(yardlogs.KeyRouteTarget, job.path),
					slog.String(yardlogs.KeyTraceID, job.traceID), slog.String(yardlogs.KeyAccount, job.account),
					slog.String(yardlogs.KeyError, err.Error()))
				continue
			}
			d.count(job.account, true)
		}
	}
}

// errPermanent marks a failure that retrying cannot fix (a 4xx: wrong
// path, auth, bad payload).
type errPermanent struct{ error }

func (d *Deliverer) deliver(ctx context.Context, job deliveryJob) error {
	body := job.body
	var lastErr error
	for attempt := 0; ; attempt++ {
		lastErr = d.post(ctx, job, body)
		var perm errPermanent
		if lastErr == nil || errors.As(lastErr, &perm) || attempt >= len(d.Backoff) {
			return lastErr
		}
		if err := d.Sleep(ctx, d.Backoff[attempt]); err != nil {
			return fmt.Errorf("%w (shutting down)", lastErr)
		}
	}
}

func (d *Deliverer) post(ctx context.Context, job deliveryJob, body []byte) error {
	url := "http://" + d.Addr() + job.path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return errPermanent{err}
	}
	req.Header.Set("Content-Type", "application/json")
	// Fairway adopts this id, so the delivery, the crew run it triggers and
	// any reply share one trace in `shipyard logs show --trace`.
	req.Header.Set("X-Trace-Id", job.traceID)
	resp, err := d.Client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return fmt.Errorf("fairway answered %d", resp.StatusCode)
	default:
		return errPermanent{fmt.Errorf("fairway answered %d for %s (check the route with 'shipyard fairway route list')", resp.StatusCode, job.path)}
	}
}

// FairwayAddr resolves where events go: the configured override, else
// bind/port from fairway's own routes.json, else 127.0.0.1:9876. fairwayDir
// is $SHIPYARD_HOME/fairway.
func FairwayAddr(override, fairwayDir string) string {
	if override != "" {
		return override
	}
	host, port := "127.0.0.1", 9876
	if raw, err := os.ReadFile(filepath.Join(fairwayDir, "routes.json")); err == nil {
		var f struct {
			Port int    `json:"port"`
			Bind string `json:"bind"`
		}
		if json.Unmarshal(raw, &f) == nil {
			if f.Port > 0 {
				port = f.Port
			}
			// A wildcard bind is reachable on loopback.
			if f.Bind != "" && f.Bind != "0.0.0.0" && f.Bind != "::" {
				host = f.Bind
			}
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func newTraceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
