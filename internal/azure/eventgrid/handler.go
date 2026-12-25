package eventgrid

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// The types whose names the paths of this API have.
const (
	TopicType     = "Microsoft.EventGrid/topics"
	NamespaceType = "Microsoft.EventGrid/namespaces"
)

const (
	minWait     = 10
	maxWait     = 120
	defaultWait = 60
	maxWaiting  = 16
	maxReceive  = 100
	maxTokens   = 1000
	// The namespace limit is documented; that of a topic is the documented
	// maximum of a batch.
	maxTopicEvents     = 5000
	maxNamespaceEvents = 1000

	topicVersion     = "2018-01-01"
	namespaceVersion = "2024-06-01"
)

// Config is what the host gives the service.
type Config struct {
	dataplane.Config
	// Find returns the key and the document of the resource of a type that has
	// the name, or sql.ErrNoRows.
	Find func(tx *sql.Tx, resourceType, name string) (string, map[string]any, error)
	// Bus sends a message to the queue or topic with the key. The outcome is
	// empty, or the name of a documented delivery outcome.
	Bus func(ctx context.Context, key string, header http.Header, body []byte) (outcome string, err error)
	// Storage answers a request to the Queue Storage ("azure-queue") or Blob
	// Storage ("azure") of the simulator as the configured owner, and returns
	// the status.
	Storage func(service string, r *http.Request) int
}

// Handler serves the events of every topic and namespace of the environment.
type Handler struct {
	db      *sql.DB
	cfg     Config
	stop    context.Context
	waiting chan struct{}

	mu   sync.Mutex
	wake chan struct{} // closed when an event may have become available
}

// New creates the table. The channel of stop closes when the process begins to
// stop, which ends waiting receivers.
func New(db *sql.DB, cfg Config, stop context.Context) (*Handler, error) {
	common, err := cfg.Ready(db)
	if err != nil {
		return nil, err
	}
	cfg.Config = common
	if cfg.Find == nil || cfg.Bus == nil || cfg.Storage == nil {
		return nil, errors.New("Event Grid needs the resource catalog and its destinations")
	}
	if stop == nil {
		stop = context.Background()
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	return &Handler{db: db, cfg: cfg, stop: stop, waiting: make(chan struct{}, maxWaiting), wake: make(chan struct{})}, nil
}

// changed wakes the waiting receivers and the deliveries.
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

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	result, err := h.serve(w, r)
	status := http.StatusOK
	if err != nil {
		var f *fault
		if !errors.As(err, &f) {
			f = refuse(500, "InternalServerError", "The simulator could not read or write its state.").(*fault)
		}
		status, result = f.status, map[string]any{"error": map[string]any{"code": f.code, "message": f.message}}
	}
	if result == nil {
		w.WriteHeader(status)
		return
	}
	data, err := encode(result)
	if err != nil {
		status, data = 500, []byte(`{"error":{"code":"InternalServerError","message":"The simulator could not write the response."}}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

var errPath = refuse(404, "NotFound", "The path is not one of the simulator: /topics/{topic}/api/events, or /namespaces/{namespace}/topics/{topic} with an operation such as :publish.")

// serve returns the body of a successful response, or nil when it has none.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request) (any, error) {
	switch h.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return nil, refuse(401, "Unauthorized", "A valid simulator access token is required.")
	case http.StatusForbidden:
		return nil, refuse(403, "Forbidden", "Only the configured Azure owner of the simulator can use Event Grid.")
	}
	for _, name := range []string{"Authorization", "Aeg-Sas-Key", "Aeg-Sas-Token"} {
		if len(r.Header.Values(name)) > 0 {
			return nil, refuse(401, "Unauthorized", "The simulator has no access keys and does not verify shared access signatures or Microsoft Entra tokens, so it refuses the header %s. Send the simulator access token only.", strings.ToLower(name))
		}
	}
	var parts []string
	for _, part := range strings.Split(strings.Trim(r.URL.EscapedPath(), "/"), "/") {
		value, err := url.PathUnescape(part)
		if err != nil || value == "" || len(value) > 256 || strings.Contains(value, "/") {
			return nil, errPath
		}
		parts = append(parts, value)
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("The query is not valid.")
	}
	at := func(i int, name string) bool { return len(parts) > i && strings.EqualFold(parts[i], name) }
	method := func() error {
		if r.Method != http.MethodPost {
			return refuse(405, "MethodNotAllowed", "The method %s is not available here.", r.Method)
		}
		return nil
	}
	if len(parts) == 4 && at(0, "topics") && at(2, "api") && at(3, "events") {
		if err := errors.Join(method(), checkQuery(query, topicVersion)); err != nil {
			return nil, first(err)
		}
		return nil, h.accept(r, func(tx *sql.Tx) (string, map[string]any, error) {
			return h.resource(tx, TopicType, parts[1])
		}, maxTopicEvents)
	}
	if len(parts) != 4 && len(parts) != 6 || !at(0, "namespaces") || !at(2, "topics") || len(parts) == 6 && !at(4, "eventsubscriptions") {
		return nil, errPath
	}
	last := len(parts) - 1
	name, operation, _ := strings.Cut(parts[last], ":")
	if parts[last] = name; name == "" {
		return nil, errPath
	}
	topic := func(tx *sql.Tx) (string, map[string]any, error) {
		key, _, err := h.resource(tx, NamespaceType, parts[1])
		if err != nil {
			return "", nil, err
		}
		return child(tx, key+"/topics/"+strings.ToLower(parts[3]), "topic", parts[3])
	}
	if len(parts) == 4 {
		if operation != "publish" {
			return nil, errPath
		}
		if err := errors.Join(method(), checkQuery(query, namespaceVersion)); err != nil {
			return nil, first(err)
		}
		return map[string]any{}, h.accept(r, topic, maxNamespaceEvents)
	}
	find := func(tx *sql.Tx) (subscription, error) {
		key, _, err := topic(tx)
		if err != nil {
			return subscription{}, err
		}
		key += "/eventsubscriptions/" + strings.ToLower(name)
		_, document, err := child(tx, key, "event subscription", name)
		if err != nil {
			return subscription{}, err
		}
		return newSubscription(arm.Stored{Key: key, Type: strings.ToLower(NamespaceType) + "/topics/eventsubscriptions", Document: document})
	}
	if operation == "receive" {
		if err := errors.Join(method(), checkQuery(query, namespaceVersion, "maxEvents", "maxWaitTime")); err != nil {
			return nil, first(err)
		}
		return h.receive(w, r, find, query)
	}
	how, extra := settlement{}, ""
	switch operation {
	case "acknowledge", "reject": // a rejected event has no place to go
	case "renewLock":
		how = settlement{keep: true, until: func(s subscription, now time.Time) time.Time { return now.Add(s.lock) }}
	case "release":
		extra = "releaseDelayInSeconds"
		delay := 0
		if text := query.Get(extra); text != "" {
			switch text {
			case "0", "10", "60", "600", "3600":
				delay, _ = strconv.Atoi(text)
			default:
				return nil, invalid("releaseDelayInSeconds must be 0, 10, 60, 600 or 3600.")
			}
		}
		how.until = func(_ subscription, now time.Time) time.Time { return now.Add(time.Duration(delay) * time.Second) }
	default:
		return nil, errPath
	}
	if err := errors.Join(method(), checkQuery(query, namespaceVersion, extra)); err != nil {
		return nil, first(err)
	}
	return h.settle(r, find, how)
}

// first keeps one refusal of a joined error.
func first(err error) error {
	var f *fault
	if errors.As(err, &f) {
		return f
	}
	return err
}

func checkQuery(query url.Values, version string, allowed ...string) error {
	for name, values := range query {
		known := name == "api-version"
		for _, other := range allowed {
			known = known || other != "" && name == other
		}
		if !known || len(values) != 1 {
			return invalid("The query parameter '%.64s' is not known here or appears more than once.", name)
		}
	}
	if query.Get("api-version") != version {
		return invalid("The query parameter api-version must be %s.", version)
	}
	return nil
}

// resource finds a topic or namespace whose network settings let a caller in.
func (h *Handler) resource(tx *sql.Tx, resourceType, name string) (string, map[string]any, error) {
	kind := strings.TrimSuffix(resourceType[strings.LastIndex(resourceType, "/")+1:], "s")
	key, document, err := h.cfg.Find(tx, resourceType, name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, refuse(404, "NotFound", "The %s '%.64s' does not exist.", kind, name)
	}
	if err != nil {
		return "", nil, err
	}
	rules, _ := object(document, "properties")["inboundIpRules"].([]any)
	switch private, _ := dataplane.Network(document); {
	case private:
		return "", nil, refuse(403, "Forbidden", "The %s does not allow public network access (publicNetworkAccess). The simulator has no private endpoint, so nothing reaches it.", kind)
	case len(rules) > 0:
		return "", nil, refuse(403, "Forbidden", "The %s lets in only the addresses of its inboundIpRules, and a caller of the simulator has none of them.", kind)
	}
	return key, document, nil
}

func child(tx *sql.Tx, key, kind, name string) (string, map[string]any, error) {
	r, err := arm.Read(tx, key)
	if errors.Is(err, sql.ErrNoRows) {
		err = refuse(404, "NotFound", "The %s '%.64s' does not exist.", kind, name)
	}
	return key, r.Document, err
}

func body(r *http.Request, limit int64) ([]byte, error) {
	data, err := dataplane.Body(r, limit)
	switch {
	case errors.Is(err, dataplane.ErrTooLarge):
		return nil, refuse(413, "PayloadTooLarge", "The request is larger than %d bytes.", limit)
	case err != nil:
		return nil, invalid("The request body could not be read.")
	}
	return data, nil
}

// accept reads and publishes the events of a request.
func (h *Handler) accept(r *http.Request, find func(*sql.Tx) (string, map[string]any, error), limit int) error {
	data, err := body(r, maxEvent)
	if err != nil {
		return err
	}
	return h.publish(r.Context(), find, func(id string, topic map[string]any) ([]event, error) {
		cloud := object(topic, "properties")["inputSchema"] != "EventGridSchema"
		return publication(r, data, id, cloud, limit)
	})
}

func integer(query url.Values, name string, otherwise, low, high int) (int, error) {
	text := query.Get(name)
	if text == "" {
		return otherwise, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < low || n > high {
		return 0, invalid("%s must be a number between %d and %d.", name, low, high)
	}
	return n, nil
}

// receive returns the first events, or none when no event arrives in time.
func (h *Handler) receive(w http.ResponseWriter, r *http.Request, find func(*sql.Tx) (subscription, error), query url.Values) (any, error) {
	limit, err := integer(query, "maxEvents", 1, 1, maxReceive)
	if err != nil {
		return nil, err
	}
	seconds, err := integer(query, "maxWaitTime", defaultWait, minWait, maxWait)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	// The server ends a response after half a minute unless told otherwise.
	if err := http.NewResponseController(w).SetWriteDeadline(deadline.Add(30 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, err
	}
	held := false
	defer func() {
		if held {
			<-h.waiting
		}
	}()
	for {
		wake := h.signal()
		var events []received
		var next time.Time
		if err := h.within(ctx, func(tx *sql.Tx) error {
			s, err := find(tx)
			if err == nil {
				events, next, err = take(tx, s, limit, h.now())
			}
			return err
		}); err != nil {
			return nil, err
		}
		left := time.Until(deadline)
		if len(events) > 0 || left <= 0 {
			return map[string]any{"value": append([]received{}, events...)}, nil
		}
		if !held {
			select {
			case h.waiting <- struct{}{}:
				held = true
			default:
				return nil, refuse(429, "TooManyRequests", "The simulator lets %d receivers wait at a time. Try again.", maxWaiting)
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
			deadline = time.Time{}
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		timer.Stop()
	}
}

// settle serves the operations on lock tokens.
func (h *Handler) settle(r *http.Request, find func(*sql.Tx) (subscription, error), how settlement) (any, error) {
	data, err := body(r, 256<<10)
	if err != nil {
		return nil, err
	}
	var request struct {
		LockTokens []string `json:"lockTokens"`
	}
	if dataplane.Object(data, &request) != nil || len(request.LockTokens) == 0 || len(request.LockTokens) > maxTokens {
		return nil, invalid("The body must be a JSON object with the member lockTokens, an array of 1 to %d lock tokens.", maxTokens)
	}
	var out settled
	err = h.within(r.Context(), func(tx *sql.Tx) error {
		s, err := find(tx)
		if err == nil {
			out, err = finish(tx, s, request.LockTokens, how, h.now())
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	h.changed()
	return out, nil
}
