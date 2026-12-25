package servicebus

import (
	"context"
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/busrule"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// ResourceType is the type whose names the paths of this API start with.
const ResourceType = "Microsoft.ServiceBus/namespaces"

const (
	maxWait     = time.Minute // the longest timeout that the examples of Azure use
	defaultWait = 5 * time.Second
	maxWaiting  = 16
	dueAtOnce   = 20
)

// Config names the owner, and how a namespace is found in the resource catalog.
type Config = dataplane.Config

// Handler serves the runtime API of every namespace of the environment.
type Handler struct {
	db      *sql.DB
	cfg     Config
	base    string
	stop    context.Context
	waiting chan struct{}

	mu   sync.Mutex
	wake chan struct{} // closed when a message may have become available
}

// New creates the tables. The base is the external path of the handler, and
// stop is done when the process begins to stop, which ends waiting receivers.
func New(db *sql.DB, cfg Config, base string, stop context.Context) (*Handler, error) {
	cfg, err := cfg.Ready(db)
	if err != nil {
		return nil, err
	}
	if cfg.Resource == nil {
		return nil, errors.New("Service Bus needs the resource catalog")
	}
	if stop == nil {
		stop = context.Background()
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	return &Handler{db: db, cfg: cfg, base: base, stop: stop, waiting: make(chan struct{}, maxWaiting), wake: make(chan struct{})}, nil
}

// changed wakes the waiting receivers.
func (h *Handler) changed() {
	h.mu.Lock()
	defer h.mu.Unlock()
	close(h.wake)
	h.wake = make(chan struct{})
}

func (h *Handler) signal() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.wake
}

// address is a parsed path.
type address struct {
	namespace, entity, subscription string
	dead                            bool
	rest                            []string // what follows "messages"
}

func (a address) String() string {
	text := a.namespace + "/" + a.entity
	if a.subscription != "" {
		text += "/subscriptions/" + a.subscription
	}
	return text
}

func parse(path string) (address, error) {
	var parts []string
	for _, part := range strings.Split(strings.Trim(path, "/"), "/") {
		value, err := url.PathUnescape(part)
		if err != nil || value == "" || len(value) > 512 || strings.Contains(value, "/") {
			return address{}, refuse(400, "The path is not valid.")
		}
		parts = append(parts, value)
	}
	at := func(i int) string {
		if i < len(parts) {
			return strings.ToLower(parts[i])
		}
		return ""
	}
	a := address{namespace: parts[0]}
	management := refuse(501, "The simulator serves the messages of a queue, topic or subscription here. Manage entities through Azure Resource Manager.")
	if len(parts) < 3 || strings.HasPrefix(parts[1], "$") {
		return a, management
	}
	a.entity = parts[1]
	i := 2
	if at(i) == "subscriptions" && len(parts) > 4 {
		a.subscription = parts[3]
		i = 4
	}
	switch at(i) {
	case "$transfer":
		return a, refuse(501, "The simulator has no transfer dead-letter queue, because it forwards no messages.")
	case "$deadletterqueue":
		a.dead = true
		i++
	}
	if at(i) != "messages" || len(parts) > i+3 {
		return a, management
	}
	a.rest = parts[i+1:]
	return a, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := h.serve(w, r); err != nil {
		respondFault(w, err)
	}
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) error {
	switch h.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return refuse(401, "A valid simulator access token is required.")
	case http.StatusForbidden:
		return refuse(403, "Only the configured Azure owner of the simulator can use Service Bus.")
	}
	for _, name := range []string{"Authorization", "ServiceBusAuthorization", "ServiceBusSupplementaryAuthorization"} {
		if len(r.Header.Values(name)) > 0 {
			return refuse(401, "The simulator does not verify shared access signatures or Microsoft Entra tokens, so it refuses the header %s. Send the simulator access token only.", name)
		}
	}
	a, err := parse(r.URL.EscapedPath())
	if err != nil {
		return err
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return refuse(400, "The query is not valid.")
	}
	wait := defaultWait
	for name, values := range query {
		if name != "timeout" && name != "api-version" || len(values) != 1 {
			return refuse(400, "The query parameters are timeout and api-version, each at most once.")
		}
		if name == "timeout" {
			if wait, err = waitTime(values[0]); err != nil {
				return err
			}
		}
	}
	body, err := dataplane.Body(r, maxRequest)
	if errors.Is(err, dataplane.ErrTooLarge) {
		return refuse(403, "The request is too large: a message or a batch has at most 256 KB.")
	}
	if err != nil {
		return refuse(400, "The request body could not be read.")
	}
	ctx := r.Context()
	switch {
	case len(a.rest) == 0 && r.Method == http.MethodPost:
		if a.dead || a.subscription != "" {
			return refuse(400, "Messages are sent to a queue or a topic.")
		}
		var messages []message
		if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == batchType {
			messages, err = batch(body)
		} else {
			var m message
			m, err = single(r, body)
			messages = []message{m}
		}
		if err == nil {
			err = h.send(ctx, func(tx *sql.Tx) (entity, error) {
				e, _, err := h.find(tx, a)
				return e, err
			}, messages)
		}
		return empty(w, http.StatusCreated, err)
	case len(a.rest) == 1 && strings.EqualFold(a.rest[0], "head") && (r.Method == http.MethodPost || r.Method == http.MethodDelete):
		lock := r.Method == http.MethodPost
		// The server ends a response after half a minute unless told otherwise.
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + 30*time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		d, err := h.receive(ctx, a, lock, wait)
		switch {
		case err != nil:
			return err
		case d == nil:
			w.WriteHeader(http.StatusNoContent)
		case lock:
			d.respond(w, http.StatusCreated, h.location(r, a, d))
		default:
			d.respond(w, http.StatusOK, "")
		}
		return nil
	case len(a.rest) == 2 && (r.Method == http.MethodPut || r.Method == http.MethodDelete || r.Method == http.MethodPost):
		return empty(w, http.StatusOK, h.finish(ctx, a, r.Method))
	}
	return refuse(405, "The method %s is not available here.", r.Method)
}

func empty(w http.ResponseWriter, status int, err error) error {
	if err == nil {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(status)
	}
	return err
}

func (h *Handler) location(r *http.Request, a address, d *delivery) string {
	scheme := "http://"
	if r.TLS != nil {
		scheme = "https://"
	}
	path := h.base + "/" + url.PathEscape(a.namespace) + "/" + url.PathEscape(a.entity)
	if a.subscription != "" {
		path += "/subscriptions/" + url.PathEscape(a.subscription)
	}
	if a.dead {
		path += "/$deadletterqueue"
	}
	return scheme + r.Host + path + "/messages/" + itoa(d.sequence) + "/" + d.token
}

// find returns the entity of an address, and for a subscription the key of
// its topic.
func (h *Handler) find(tx *sql.Tx, a address) (entity, string, error) {
	namespace, document, err := h.cfg.Resource(tx, a.namespace)
	if errors.Is(err, sql.ErrNoRows) {
		return entity{}, "", refuse(404, "No queue or topic is hosted at the requested address: the namespace %.64q does not exist.", a.namespace)
	}
	if err == nil {
		err = reachable(document)
	}
	if err != nil {
		return entity{}, "", err
	}
	kinds := []string{"/queues/", "/topics/"}
	if a.subscription != "" {
		kinds = kinds[1:]
	}
	for _, kind := range kinds {
		key := namespace + kind + strings.ToLower(a.entity)
		topic := ""
		if a.subscription != "" {
			topic = key
			key += "/subscriptions/" + strings.ToLower(a.subscription)
		}
		r, err := arm.Read(tx, key)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return entity{}, "", err
		}
		e := newEntity(r)
		return e, topic, e.usable()
	}
	return entity{}, "", refuse(410, "The queue, topic or subscription %.600q does not exist.", a.String())
}

// reachable refuses every request to a namespace without public access. Event
// Grid is no exception: it delivers without a managed identity.
func reachable(namespace map[string]any) error {
	if private, _ := dataplane.Network(namespace); private {
		return because("Forbidden", refuse(403, "The namespace does not allow public network access (publicNetworkAccess). The simulator has no private endpoint, so nothing reaches its messages."))
	}
	return nil
}

func (e entity) usable() error {
	if e.refused == "" {
		return nil
	}
	why := "Forbidden"
	if e.refused == "sessions" {
		why = "SessionQueueNotSupported"
	}
	return because(why, refuse(501, "The queue %s uses %s, which the simulator does not simulate.", e.name, e.refused))
}

// Deliver sends one message for Event Grid to the queue or topic with the key.
// The header is that of a request. The outcome is empty when the message is
// stored, and otherwise a name of the documented delivery outcomes.
func (h *Handler) Deliver(ctx context.Context, key string, header http.Header, body []byte) (string, error) {
	m, err := single(&http.Request{Header: header}, body)
	if err == nil {
		err = h.send(ctx, func(tx *sql.Tx) (entity, error) {
			r, err := arm.Read(tx, key)
			if errors.Is(err, sql.ErrNoRows) {
				return entity{}, refuse(410, "The queue or topic does not exist.")
			}
			if err != nil {
				return entity{}, err
			}
			// The path of a queue or topic is its name and one more part.
			namespace, err := arm.Read(tx, path.Dir(path.Dir(key)))
			if err == nil {
				err = reachable(namespace.Document)
			}
			if err != nil {
				return entity{}, err
			}
			e := newEntity(r)
			return e, e.usable()
		}, []message{m})
	}
	var f *fault
	switch {
	case !errors.As(err, &f):
		return "", err
	case f.why != "":
		return f.why, nil
	case f.status == 404 || f.status == 410:
		return "NotFound", nil
	}
	return "BadRequest", nil
}

// send stores messages in a queue, or in the subscriptions that select them.
func (h *Handler) send(ctx context.Context, locate func(*sql.Tx) (entity, error), messages []message) error {
	for attempt := 0; ; attempt++ {
		var p *plan
		var below []arm.Stored
		if err := h.within(ctx, func(tx *sql.Tx) error {
			target, err := locate(tx)
			if err != nil {
				return err
			}
			if !target.sends() {
				return because("Disabled", refuse(403, "The queue or topic %s is disabled for sending.", target.name))
			}
			p, below, err = readPlan(tx, target)
			return err
		}); err != nil {
			return err
		}
		if err := p.compile(below); err != nil {
			return err
		}
		now := h.now()
		budget := busrule.Budget(ruleWork)
		copies := make([][]copied, len(messages))
		for i := range messages {
			m := &messages[i]
			if m.Text[busrule.MessageID] == "" {
				m.Text[busrule.MessageID] = identifier(false)
			}
			if limit := p.target.ttl; limit < maxDuration && (m.TTL == 0 || m.TTL > limit) {
				m.TTL = limit
			}
			m.Enqueued = now
			if m.TTL > 0 {
				m.Expires = now.Add(m.TTL)
			}
			var err error
			if copies[i], err = p.route(*m, &budget, true); errors.Is(err, busrule.ErrTooMuchWork) {
				err = refuse(403, "The rules of the topic %s need too much work for this request.", p.target.name)
			}
			if err != nil {
				return err
			}
		}
		_, err := h.put(ctx, p, messages, copies, nil)
		if errors.Is(err, errChanged) && attempt < 3 {
			continue
		}
		if err == nil {
			h.changed()
		}
		return err
	}
}

// deliver moves the scheduled messages of a topic that are due into the
// subscriptions that select them. What the budget of the request does not
// cover is left for the next request.
func (h *Handler) deliver(ctx context.Context, topic string, budget *busrule.Budget) (left bool, err error) {
	for {
		var p *plan
		var below []arm.Stored
		var messages []message
		var sequences []int64
		if err := h.within(ctx, func(tx *sql.Tx) error {
			r, err := arm.Read(tx, topic)
			if errors.Is(err, sql.ErrNoRows) {
				return nil // deleted meanwhile
			}
			if err != nil {
				return err
			}
			if messages, sequences, err = due(tx, topic, h.now()); err != nil || len(messages) == 0 {
				return err
			}
			p, below, err = readPlan(tx, newEntity(r))
			return err
		}); err != nil || len(messages) == 0 {
			return false, err
		}
		if err := p.compile(below); err != nil {
			return false, err
		}
		copies := make([][]copied, 0, len(messages))
		for _, m := range messages {
			// A message that needs more than a whole budget would wait for ever.
			// For it alone, too much work is an error of the filter.
			routed, err := p.route(m, budget, *budget < ruleWork)
			if left = errors.Is(err, busrule.ErrTooMuchWork); left {
				break
			}
			if err != nil {
				return false, err
			}
			copies = append(copies, routed)
		}
		messages = messages[:len(copies)]
		stored, err := h.put(ctx, p, messages, copies, sequences)
		if errors.Is(err, errChanged) {
			continue
		}
		if err != nil || left || stored < len(messages) {
			return left, err
		}
	}
}

// due returns the first scheduled messages of a topic whose time has come.
func due(tx *sql.Tx, topic string, now time.Time) ([]message, []int64, error) {
	rows, err := tx.Query("SELECT sequence, scheduled, ttl, header, body FROM azure_service_bus_messages WHERE entity=? AND waiting=1 AND scheduled<=? ORDER BY scheduled, sequence LIMIT ?", topic, now.UnixMilli(), dueAtOnce)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var messages []message
	var sequences []int64
	for rows.Next() {
		var sequence, scheduled, ttl int64
		var header string
		m := message{}
		if err := rows.Scan(&sequence, &scheduled, &ttl, &header, &m.body); err != nil {
			return nil, nil, err
		}
		if m.Message, err = readHeader(header); err != nil {
			return nil, nil, err
		}
		m.Scheduled = time.UnixMilli(scheduled).UTC()
		m.Enqueued, m.TTL = m.Scheduled, milliseconds(ttl)
		if m.TTL > 0 {
			m.Expires = m.Enqueued.Add(m.TTL)
		}
		messages, sequences = append(messages, m), append(sequences, sequence)
	}
	return messages, sequences, rows.Err()
}

// receive returns the first message, or nil when none arrives in time.
func (h *Handler) receive(ctx context.Context, a address, lock bool, wait time.Duration) (*delivery, error) {
	deadline := time.Now().Add(wait)
	budget := busrule.Budget(ruleWork)
	held := false
	defer func() {
		if held {
			<-h.waiting
		}
	}()
	for {
		wake := h.signal()
		d, next, unfinished, err := h.look(ctx, a, lock, &budget)
		if d != nil || err != nil || unfinished {
			return d, err // the next request goes on with the scheduled messages
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, nil
		}
		if !held {
			select {
			case h.waiting <- struct{}{}:
				held = true
			default:
				return nil, refuse(403, "The simulator lets %d receivers wait at a time. Use timeout=0 or try again.", maxWaiting)
			}
		}
		if !next.IsZero() {
			left = max(min(left, next.Sub(h.now())), 10*time.Millisecond)
		}
		timer := time.NewTimer(left)
		select {
		case <-wake:
		case <-timer.C:
		case <-h.stop.Done():
			timer.Stop()
			return nil, nil
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		timer.Stop()
	}
}

// look takes the first message of an entity if there is one. Otherwise it
// returns the time when the next can become available, and whether the budget
// left scheduled messages of the topic that are due.
func (h *Handler) look(ctx context.Context, a address, lock bool, budget *busrule.Budget) (*delivery, time.Time, bool, error) {
	unfinished := false
	for delivered := false; ; delivered = true {
		var d *delivery
		var next time.Time
		var pending string
		err := h.within(ctx, func(tx *sql.Tx) error {
			now := h.now()
			e, topic, err := h.find(tx, a)
			switch {
			case err != nil:
				return err
			case e.topic:
				return refuse(400, "Messages are received from a queue or a subscription, not from the topic %s.", e.name)
			case !e.receives():
				return refuse(403, "The queue or subscription %s is disabled for receiving.", e.name)
			}
			var waiting sql.NullInt64
			if topic != "" && !a.dead {
				if err := tx.QueryRow("SELECT min(scheduled) FROM azure_service_bus_messages WHERE entity=? AND waiting=1", topic).Scan(&waiting); err != nil {
					return err
				}
				if waiting.Valid && waiting.Int64 <= now.UnixMilli() && !delivered {
					pending = topic
					return nil
				}
			}
			if err := errors.Join(open(tx, e.key, now), settle(tx, e, now)); err != nil {
				return err
			}
			d, next, err = take(tx, e, a.dead, lock, now)
			if at := time.UnixMilli(waiting.Int64); waiting.Valid && at.After(now) && (next.IsZero() || at.Before(next)) {
				next = at
			}
			return err
		})
		if err != nil || pending == "" {
			return d, next, unfinished, err
		}
		if unfinished, err = h.deliver(ctx, pending, budget); err != nil {
			return nil, time.Time{}, false, err
		}
	}
}

// finish completes (DELETE), abandons (PUT) or renews the lock of (POST) a
// message.
func (h *Handler) finish(ctx context.Context, a address, method string) error {
	err := h.within(ctx, func(tx *sql.Tx) error {
		now := h.now()
		e, _, err := h.find(tx, a)
		if err != nil {
			return err
		}
		if err := settle(tx, e, now); err != nil {
			return err
		}
		sequence, err := locate(tx, e, a.dead, a.rest[0], a.rest[1])
		if err != nil {
			return err
		}
		switch method {
		case http.MethodDelete:
			return one(tx.Exec("DELETE FROM azure_service_bus_messages WHERE entity=? AND sequence=?", e.key, sequence))
		case http.MethodPost:
			return one(tx.Exec("UPDATE azure_service_bus_messages SET locked=? WHERE entity=? AND sequence=?", now.Add(e.lock).UnixMilli(), e.key, sequence))
		}
		// An abandoned message is one whose lock ends now.
		if err := one(tx.Exec("UPDATE azure_service_bus_messages SET locked=? WHERE entity=? AND sequence=?", now.UnixMilli(), e.key, sequence)); err != nil {
			return err
		}
		return settle(tx, e, now)
	})
	if err == nil && method == http.MethodPut {
		h.changed()
	}
	return err
}

// Observe adds the live counts to a queue, topic or subscription resource.
func (h *Handler) Observe(ctx context.Context, key string, document map[string]any) error {
	properties, _ := document["properties"].(map[string]any)
	if properties == nil {
		return nil
	}
	topic := key
	if at := strings.LastIndex(key, "/subscriptions/"); strings.Contains(key, "/topics/") && at > strings.Index(key, "/topics/") {
		topic = key[:at]
	}
	if strings.Contains(topic, "/topics/") {
		// A list asks for every entity in turn, so each does only a little.
		budget := busrule.Budget(ruleWork / 100)
		if _, err := h.deliver(ctx, topic, &budget); err != nil {
			return err
		}
	}
	return h.within(ctx, func(tx *sql.Tx) error {
		now := h.now()
		r, err := arm.Read(tx, key)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // deleted meanwhile
		}
		if err != nil {
			return err
		}
		e := newEntity(r)
		if err := settle(tx, e, now); err != nil {
			return err
		}
		var active, dead, scheduled, bytes int64
		var accessed sql.NullInt64
		if err := tx.QueryRow(`SELECT count(*) FILTER (WHERE dead=0 AND waiting=0), count(*) FILTER (WHERE dead=1), count(*) FILTER (WHERE waiting=1), coalesce(sum(size),0),
 (SELECT accessed FROM azure_service_bus_entities WHERE key=?) FROM azure_service_bus_messages WHERE entity=?`, key, key).Scan(&active, &dead, &scheduled, &bytes, &accessed); err != nil {
			return err
		}
		properties["countDetails"] = map[string]any{"activeMessageCount": active, "deadLetterMessageCount": dead, "scheduledMessageCount": scheduled, "transferMessageCount": 0, "transferDeadLetterMessageCount": 0}
		if accessed.Valid {
			properties["accessedAt"] = time.UnixMilli(accessed.Int64).UTC().Format(time.RFC3339Nano)
		}
		if !e.topic {
			properties["messageCount"] = active + dead + scheduled
		} else {
			below, err := arm.Tree(tx, key)
			if err != nil {
				return err
			}
			count := 0
			for _, r := range below {
				if strings.HasSuffix(r.Type, "/subscriptions") {
					count++
				}
			}
			properties["subscriptionCount"] = count
			if err := tx.QueryRow("SELECT coalesce(sum(size),0) FROM azure_service_bus_messages WHERE entity=? OR entity>? AND entity<?", key, key+"/", key+"0").Scan(&bytes); err != nil {
				return err
			}
		}
		if topic == key {
			properties["sizeInBytes"] = bytes // a subscription has no size member
		}
		return nil
	})
}
