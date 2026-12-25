package webpubsub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// ResourceType is the type whose resources have hubs.
const ResourceType = "Microsoft.SignalRService/webPubSub"

const (
	version   = "2024-12-01"
	maxPage   = 200 // documented
	lookEvery = 2 * time.Second

	// The kinds of requests that the network rules of a resource name.
	clientConnection = "ClientConnection"
	restAPI          = "RESTAPI"
)

// Config names the owner, and how a resource is found in the resource catalog.
type Config = dataplane.Config

// Handler serves the REST API and the WebSocket clients of every resource.
type Handler struct {
	hubs
	db   *sql.DB
	cfg  Config
	base string
}

// New prepares the service below base, the external prefix of its paths.
func New(db *sql.DB, cfg Config, base string) (*Handler, error) {
	cfg, err := cfg.Ready(db)
	if err != nil {
		return nil, err
	}
	if cfg.Resource == nil {
		return nil, errors.New("Web PubSub needs the resource catalog")
	}
	return &Handler{hubs: hubs{connections: map[*connection]struct{}{}, groups: map[groupKey]*group{}}, db: db, cfg: cfg, base: base}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, result, err := h.serve(w, r)
	if err != nil {
		var f *fault
		if !errors.As(err, &f) {
			f = refuse(500, "InternalServerError", "The simulator could not read its state.").(*fault)
		}
		status, result = f.status, map[string]any{"code": f.code, "message": f.message}
		w.Header().Set("x-ms-error-code", f.code)
	}
	if status == 0 { // a WebSocket connection, which has ended
		return
	}
	if result != nil {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	if result != nil {
		_, _ = w.Write(encode(result))
	}
}

var errPath = refuse(404, "NotFound", "The path is not one of the simulator: /{resource}/api/hubs/{hub}/… or /{resource}/client/hubs/{hub}.")

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) (int, any, error) {
	switch h.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return 0, nil, refuse(401, "Unauthorized", "A valid simulator access token is required.")
	case http.StatusForbidden:
		return 0, nil, refuse(403, "Forbidden", "Only the configured Azure owner of the simulator can use Web PubSub.")
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, nil, invalid("The query is not valid.")
	}
	if len(r.Header.Values("Authorization")) > 0 || query.Has("access_token") {
		return 0, nil, refuse(401, "Unauthorized", "The simulator has no access keys and does not verify client access tokens or Microsoft Entra tokens, so it refuses them. Send the simulator access token only.")
	}
	var parts []string
	for _, part := range strings.Split(strings.Trim(r.URL.EscapedPath(), "/"), "/") {
		value, err := url.PathUnescape(part)
		if err != nil || value == "" || len(value) > 4*maxGroupName || !utf8.ValidString(value) {
			return 0, nil, errPath
		}
		if strings.Contains(value, "/") {
			return 0, nil, invalid("A path cannot name a group or a user with a slash.")
		}
		parts = append(parts, value)
	}
	if len(parts) < 2 {
		return 0, nil, errPath
	}
	switch name, rest := parts[0], parts[2:]; parts[1] {
	case "client":
		hub := query.Get("hub")
		if len(rest) == 2 && rest[0] == "hubs" && !query.Has("hub") {
			hub = rest[1]
		} else if len(rest) != 0 {
			return 0, nil, errPath
		}
		return 0, nil, h.connect(w, r, name, hub, query)
	case "clients":
		return 0, nil, refuse(501, "NotImplemented", "The simulator has no MQTT and Socket.IO clients.")
	}
	for _, other := range routes {
		if variables, ok := match(other.Path, parts); ok {
			return h.call(r, variables, query)
		}
	}
	return 0, nil, errPath
}

// match compares a path with a template and returns the values of its names.
func match(template string, parts []string) (map[string]string, bool) {
	names := strings.Split(strings.TrimPrefix(template, "/"), "/")
	if len(names) != len(parts) {
		return nil, false
	}
	variables := map[string]string{}
	for i, name := range names {
		if inner, variable := strings.CutPrefix(name, "{"); variable {
			// ":send" is never the name of a connection, a user or a group here.
			if strings.HasPrefix(parts[i], ":") {
				return nil, false
			}
			variables[strings.TrimSuffix(inner, "}")] = parts[i]
		} else if name != parts[i] {
			return nil, false
		}
	}
	variables[""] = template
	return variables, true
}

// call is one request of the REST API.
type call struct {
	h         *Handler
	r         *http.Request
	at        space
	variables map[string]string
	query     url.Values
}

func (h *Handler) call(r *http.Request, variables map[string]string, query url.Values) (int, any, error) {
	var found *route
	for i := range routes {
		if routes[i].Path == variables[""] && routes[i].Method == r.Method {
			found = &routes[i]
		}
	}
	if found == nil {
		return 0, nil, refuse(405, "MethodNotAllowed", "The method %s is not available here.", r.Method)
	}
	for name, values := range query {
		many := name == "excluded" || name == "role" || name == "group"
		if !slices.Contains(found.Query, name) || len(values) != 1 && !many {
			return 0, nil, invalid("The query parameter '%.64s' is not known here or appears more than once.", name)
		}
	}
	if query.Get("api-version") != version {
		return 0, nil, invalid("The query parameter api-version must be %s.", version)
	}
	if group, ok := variables["group"]; ok {
		if err := checkGroup(group); err != nil {
			return 0, nil, err
		}
	}
	hub, some := variables["hub"]
	if some && !hubName.MatchString(hub) {
		return 0, nil, errHub
	}
	at, err := h.space(r.Context(), variables["resource"], hub, restAPI)
	if err != nil {
		return 0, nil, err
	}
	return found.run(&call{h, r, at, variables, query})
}

var (
	// The pattern of a hub name in the specification 2024-01-01.
	hubName = regexp.MustCompile("^[A-Za-z][A-Za-z0-9_`,.[\\]]{0,127}$")
	errHub  = invalid("The name of a hub has 1 to 128 letters, digits and underscores, and starts with a letter.")
)

// space finds the resource and checks that it takes requests of the kind. A hub
// needs no creation.
func (h *Handler) space(ctx context.Context, name, hub, kind string) (space, error) {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return space{}, err
	}
	defer func() { _ = tx.Rollback() }()
	key, _, err := h.cfg.Resource(tx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return space{}, refuse(404, "NotFound", "The Web PubSub resource '%.64s' does not exist.", name)
	} else if err != nil {
		return space{}, err
	}
	at, closed, err := current(tx, key, kind)
	if err == nil {
		err = closed
	}
	at.hub = hub
	return at, err
}

// current returns the identity of the resource with the key, and why it refuses
// requests of the kind, if it does.
func current(tx *sql.Tx, key, kind string) (at space, closed, err error) {
	r, err := arm.Read(tx, key)
	if err != nil {
		return space{}, nil, err
	}
	stamp, err := arm.Stamp(tx, key)
	return space{key: key, seq: stamp[2]}, refusal(r.Document, kind), err
}

// refusal applies the settings of a resource to a kind of request. All requests
// come over the public network, and no address rule can name a local caller.
func refusal(document map[string]any, kind string) error {
	properties, _ := document["properties"].(map[string]any)
	if stopped, _ := properties["resourceStopped"].(string); strings.EqualFold(stopped, "true") {
		return refuse(503, "ServiceUnavailable", "The Web PubSub resource is stopped.")
	}
	if private, _ := dataplane.Network(document); private {
		return refuse(403, "Forbidden", "The Web PubSub resource does not allow public network access (publicNetworkAccess). The simulator has no private endpoint, so nothing reaches it.")
	}
	rules, _ := properties["networkACLs"].(map[string]any)
	public, _ := rules["publicNetwork"].(map[string]any)
	names := func(list string) bool {
		kinds, _ := public[list].([]any)
		return slices.ContainsFunc(kinds, func(value any) bool {
			text, _ := value.(string)
			return strings.EqualFold(text, kind)
		})
	}
	action, _ := rules["defaultAction"].(string)
	if names("deny") || !names("allow") && strings.EqualFold(action, "Deny") {
		return refuse(403, "Forbidden", "The network rules of the Web PubSub resource (networkACLs) deny %s requests from the public network.", kind)
	}
	return nil
}

// Run ends the connections of resources that were deleted, stopped or closed to
// clients, and all connections when ctx ends.
func (h *Handler) Run(ctx context.Context) {
	tick := time.NewTicker(lookEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			h.goodbye(time.Second)
			return
		case <-tick.C:
			if err := h.sweep(ctx); err != nil && ctx.Err() == nil {
				slog.Error("Web PubSub could not look for deleted resources", "error", err)
			}
		}
	}
}

func (h *Handler) sweep(ctx context.Context) error {
	served := map[space]bool{}
	h.mu.Lock()
	for c := range h.connections {
		served[space{key: c.space.key, seq: c.space.seq}] = true
	}
	h.mu.Unlock()
	for at := range served {
		tx, err := h.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		now, closed, err := current(tx, at.key, clientConnection)
		_ = tx.Rollback()
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && closed == nil && now == at {
			continue
		}
		h.mu.Lock()
		for c := range h.connections {
			if c.space.key == at.key && c.space.seq == at.seq {
				h.end(c, 1001, "The Web PubSub resource was deleted, stopped or closed to clients.", true)
			}
		}
		h.mu.Unlock()
	}
	return nil
}

// targets matches the connections that the path names: one, those of a user,
// those of a group, or all.
func (c *call) targets(k *connection) bool {
	if id, ok := c.variables["connectionId"]; ok {
		return k.id == id
	}
	if user, ok := c.variables["userId"]; ok {
		return k.user == user
	}
	if group, ok := c.variables["group"]; ok {
		return k.groups[group] != nil
	}
	return true
}

// others matches the targets that the query does not exclude.
func (c *call) others() func(*connection) bool {
	excluded := map[string]bool{}
	for _, id := range c.query["excluded"] {
		excluded[id] = true
	}
	return func(k *connection) bool { return c.targets(k) && !excluded[k.id] }
}

func (c *call) integer(name string, otherwise, low, high int) (int, error) {
	if !c.query.Has(name) {
		return otherwise, nil
	}
	n, err := strconv.Atoi(c.query.Get(name))
	if err != nil || n < low || n > high {
		return 0, invalid("%s must be a number between %d and %d.", name, low, high)
	}
	return n, nil
}

func (c *call) body() ([]byte, error) {
	data, err := dataplane.Body(c.r, maxMessage)
	switch {
	case errors.Is(err, dataplane.ErrTooLarge):
		return nil, refuse(413, "PayloadTooLarge", "The request is larger than %d bytes.", maxMessage)
	case err != nil:
		return nil, invalid("The request body could not be read.")
	}
	return data, nil
}

func health(*call) (int, any, error) { return 200, nil, nil }

func generateToken(*call) (int, any, error) {
	return 0, nil, refuse(501, "NotImplemented", "The simulator issues no client access tokens. A client connects with the simulator access token of the configured Azure owner.")
}

func send(c *call) (int, any, error) {
	selects, err := compileFilter(c.query.Get("filter"))
	if err != nil {
		return 0, nil, err
	}
	seconds, err := c.integer("messageTtlSeconds", 0, 0, 300)
	if err != nil {
		return 0, nil, err
	}
	data, err := c.body()
	if err != nil {
		return 0, nil, err
	}
	m := message{data: data, group: c.variables["group"]}
	if seconds > 0 {
		m.until = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	media, parameters, err := mime.ParseMediaType(c.r.Header.Get("Content-Type"))
	if charset := parameters["charset"]; err != nil || charset != "" && !strings.EqualFold(charset, "utf-8") {
		return 0, nil, invalid("The Content-Type must be application/json, text/plain or application/octet-stream, in UTF-8.")
	}
	switch media {
	case "application/json":
		// A client gets the value as a member of an object, one level deeper.
		if m.dataType = jsonData; !utf8.Valid(data) || !json.Valid(data) || !json.Valid(slices.Concat([]byte("["), data, []byte("]"))) {
			return 0, nil, invalid("The body is not JSON.")
		}
	case "text/plain":
		if m.dataType = textData; !utf8.Valid(data) {
			return 0, nil, invalid("The body is not UTF-8.")
		}
	case "application/octet-stream":
		m.dataType = binaryData
	default:
		return 0, nil, refuse(415, "UnsupportedMediaType", "The Content-Type must be application/json, text/plain or application/octet-stream.")
	}
	matches := c.others()
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	c.h.deliver(c.h.selected(c.at, func(k *connection) bool { return matches(k) && selects(k) }), m)
	return 202, nil, nil
}

func closeConnections(c *call) (int, any, error) {
	reason := c.query.Get("reason")
	if len(reason) > 1024 || !utf8.ValidString(reason) {
		return 0, nil, invalid("reason has at most 1024 bytes.")
	}
	if reason == "" {
		reason = "ClosedByAppServer"
	}
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	for _, k := range c.h.selected(c.at, c.others()) {
		c.h.end(k, 1000, reason, false)
	}
	return 204, nil, nil
}

func exists(c *call) (int, any, error) {
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	if len(c.h.selected(c.at, c.targets)) == 0 {
		return 0, nil, refuse(404, "NotFound", "No connection matches.")
	}
	return 200, nil, nil
}

// membership reads the body of :addToGroups and :removeFromGroups.
func (c *call) membership() ([]string, filter, error) {
	data, err := c.body()
	if err != nil {
		return nil, nil, err
	}
	var q struct {
		Groups []string `json:"groups"`
		Filter string   `json:"filter"`
	}
	if dataplane.Object(data, &q) != nil || len(q.Groups) == 0 || len(q.Groups) > maxGroups {
		return nil, nil, invalid("The body must be a JSON object with groups, an array of 1 to %d names, and optionally filter.", maxGroups)
	}
	for _, name := range q.Groups {
		if err := checkGroup(name); err != nil {
			return nil, nil, err
		}
	}
	selects, err := compileFilter(q.Filter)
	return q.Groups, selects, err
}

func addFiltered(c *call) (int, any, error) {
	groups, selects, err := c.membership()
	if err != nil {
		return 0, nil, err
	}
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	return 200, nil, c.h.join(c.h.selected(c.at, selects), c.at, groups)
}

func removeFiltered(c *call) (int, any, error) {
	groups, selects, err := c.membership()
	if err != nil {
		return 0, nil, err
	}
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	for _, k := range c.h.selected(c.at, selects) {
		for _, name := range groups {
			c.h.leave(k, name)
		}
	}
	return 200, nil, nil
}

func addToGroup(c *call) (int, any, error) {
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	to := c.h.selected(c.at, c.targets)
	if len(to) == 0 {
		return 0, nil, refuse(404, "NotFound", "No connection matches.")
	}
	return 200, nil, c.h.join(to, c.at, []string{c.variables["group"]})
}

// removeFromGroup takes the targets out of the group of the path, or out of
// every group when it has none.
func removeFromGroup(c *call) (int, any, error) {
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	only, one := c.variables["group"]
	for _, k := range c.h.selected(c.at, c.targets) {
		for name := range k.groups {
			if !one || name == only {
				c.h.leave(k, name)
			}
		}
	}
	return 204, nil, nil
}

type member struct {
	ConnectionID string `json:"connectionId"`
	UserID       string `json:"userId"`
}

func list(c *call) (int, any, error) {
	size, err := c.integer("maxpagesize", maxPage, 1, maxPage)
	if err != nil {
		return 0, nil, err
	}
	top, err := c.integer("top", 1<<31-1, 1, 1<<31-1)
	if err != nil {
		return 0, nil, err
	}
	after := c.query.Get("continuationToken")
	members := []member{}
	c.h.mu.Lock()
	for _, k := range c.h.selected(c.at, c.targets) {
		if k.id > after {
			members = append(members, member{k.id, k.user})
		}
	}
	c.h.mu.Unlock()
	slices.SortFunc(members, func(a, b member) int { return strings.Compare(a.ConnectionID, b.ConnectionID) })
	members = members[:min(len(members), top)]
	if len(members) <= size {
		return 200, map[string]any{"value": members}, nil
	}
	members = members[:size]
	next := url.Values{"api-version": {version}, "maxpagesize": {strconv.Itoa(size)}, "top": {strconv.Itoa(top - size)}, "continuationToken": {members[size-1].ConnectionID}}
	scheme := "http"
	if c.r.TLS != nil {
		scheme = "https"
	}
	return 200, map[string]any{"value": members, "nextLink": scheme + "://" + c.r.Host + c.h.base + c.r.URL.EscapedPath() + "?" + next.Encode()}, nil
}

// permission serves the three operations on the permissions of a connection.
func permission(c *call) (int, any, error) {
	action, target := c.variables["permission"], c.query.Get("targetName")
	if action != joinLeave && action != sendTo {
		return 0, nil, invalid("The permission must be %s or %s.", sendTo, joinLeave)
	}
	if c.query.Has("targetName") {
		if err := checkGroup(target); err != nil {
			return 0, nil, err
		}
	}
	c.h.mu.Lock()
	defer c.h.mu.Unlock()
	to := c.h.selected(c.at, c.targets)
	switch {
	case c.r.Method == http.MethodDelete:
		for _, k := range to {
			for g := range k.grants {
				// Without a group the permission ends for every group.
				if g.action == action && (target == "" || g.group == target) {
					delete(k.grants, g)
				}
			}
		}
		return 204, nil, nil
	case len(to) == 0:
		return 0, nil, refuse(404, "NotFound", "No connection matches.")
	case c.r.Method == http.MethodHead:
		if !to[0].may(action, target) {
			return 0, nil, refuse(404, "NotFound", "The connection has not the permission.")
		}
	case target != "" && len(to[0].grants) >= maxGrants && !to[0].may(action, target):
		return 0, nil, refuse(429, "TooManyRequests", "A connection has at most %d permissions. Leave out targetName to grant one for every group.", maxGrants)
	default:
		to[0].grants[grant{action, target}] = struct{}{}
	}
	return 200, nil, nil
}
