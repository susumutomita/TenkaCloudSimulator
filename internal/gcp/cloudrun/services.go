package cloudrun

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

func (e *Engine) createService(q *rest.Request) (any, error) {
	id := q.Query.Get("serviceId")
	if id == "" {
		return nil, rest.Invalid("serviceId is required. The simulator makes up no names of services.")
	}
	if !validID("services", id) {
		return nil, rest.Invalid("serviceId has fewer than 50 lowercase letters, digits and hyphens, begins with a letter and does not end with a hyphen.")
	}
	var given service
	if err := q.Decode("Service", unknownMember, &given); err != nil {
		return nil, err
	}
	return e.addService(q, q.IDs[0], id, &given)
}

func (e *Engine) addService(q *rest.Request, location, id string, given *service) (any, error) {
	if err := given.settle(id); err != nil {
		return nil, err
	}
	free := func(tx *sql.Tx) error {
		if _, err := e.loadService(tx, location, id); err == nil {
			return rest.Exists("Resource '%s' already exists.", e.name(location, "services", id))
		} else if !isNotFound(err) {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM gcp_run_services WHERE project=?", e.config.Project).Scan(&count); err != nil {
			return err
		}
		if count >= maxServices {
			return rest.Exhausted("The simulator holds at most %d services.", maxServices)
		}
		return nil
	}
	if err := e.region.Transact(q.Context, free); err != nil {
		return nil, err
	}
	now := rest.Stamp(q.Now)
	given.Name, given.UID, given.Creator, given.CreateTime = e.name(location, "services", id), uid(), e.config.Owner, now
	given.LatestReadyRevision, given.LatestCreatedRevision, given.DeleteTime, given.Reconciling = "", "", "", false
	given.Generation = 1
	made, err := e.deploy(q, location, id, given, nil)
	if err != nil {
		return nil, err
	}
	return e.commit(q, location, id, given, made, free)
}

func uid() string {
	return strings.Join([]string{regional.Hex(8), regional.Hex(4), "4" + regional.Hex(3), "a" + regional.Hex(3), regional.Hex(12)}, "-")
}

func (e *Engine) patchService(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	allow, force, err := flags(q)
	if err != nil {
		return nil, err
	}
	var given, before service
	if err := q.Decode("Service", unknownMember, &given); err != nil {
		return nil, err
	}
	var latest stored
	err = e.region.Transact(q.Context, func(tx *sql.Tx) error {
		if before, err = e.loadService(tx, location, id); err != nil {
			return err
		}
		if err := checkETag(given.ETag, before.ETag); err != nil {
			return err
		}
		latest, err = e.loadRevision(tx, location, id, short(before.LatestCreatedRevision))
		return err
	})
	if isNotFound(err) && allow {
		return e.addService(q, location, id, &given)
	}
	if err != nil {
		return nil, err
	}
	// Without a mask, the message is all of the service that a caller can set.
	fields := q.Query.Get("updateMask")
	if fields == "" || fields == "*" {
		fields = strings.Join(serviceFields, ",")
	}
	var after service
	if err := rest.Merge(fields, serviceFields, &before, &given, &after); err != nil {
		return nil, err
	}
	if err := after.settle(id); err != nil {
		return nil, err
	}
	after.Generation++
	var made *deployment
	if force || !reflect.DeepEqual(plain(after.Template), plain(before.Template)) {
		if made, err = e.deploy(q, location, id, &after, &latest); err != nil {
			return nil, err
		}
	}
	return e.commit(q, location, id, &after, made, func(tx *sql.Tx) error {
		now, err := e.loadService(tx, location, id)
		if err != nil {
			return err
		}
		return checkETag(before.ETag, now.ETag)
	})
}

func flags(q *rest.Request) (allow, force bool, err error) {
	for name, into := range map[string]*bool{"allowMissing": &allow, "forceNewRevision": &force} {
		switch text := q.Query.Get(name); text {
		case "", "false":
		case "true":
			*into = true
		default:
			return false, false, rest.Invalid("%s must be true or false.", name)
		}
	}
	return allow, force, nil
}

// plain is a template as it is stored, so that two are compared by what they say.
func plain(t template) (all map[string]any) {
	raw, _ := json.Marshal(t) // It holds texts and numbers only.
	_ = json.Unmarshal(raw, &all)
	return all
}

// short is the ID at the end of the name of a resource.
func short(name string) string { return name[strings.LastIndexByte(name, '/')+1:] }

// deployment is a revision that is not stored yet, with its archive.
type deployment struct {
	stored
	archive []byte
	problem string // why it does not serve
}

// deploy makes a revision from the template of s and starts its program once.
// latest is the last revision, nil for a new service. Nothing is stored yet.
func (e *Engine) deploy(q *rest.Request, location, id string, s *service, latest *stored) (*deployment, error) {
	t := &s.Template
	c := &t.Containers[0]
	d := &deployment{}
	if from := &c.SourceCode.CloudStorageSource; from.Bucket != "" || from.Object != "" {
		if latest != nil && latest.source != "" && latest.Containers[0].SourceCode.CloudStorageSource == *from {
			// The revision has a copy, whatever became of the object.
			d.source = latest.source
			if err := e.region.DB.QueryRowContext(q.Context, "SELECT archive FROM gcp_run_sources WHERE project=? AND digest=?", e.config.Project, d.source).Scan(&d.archive); err != nil {
				return nil, err
			}
		} else {
			archive, generation, err := container.Fetch(q.Context, e.region.DB, e.config.Environment, e.config.Project, container.Object{Bucket: from.Bucket, Name: from.Object, Generation: int64(from.Generation)})
			if err != nil {
				return nil, err
			}
			d.archive, from.Generation = archive, jsonwire.Int64(generation)
		}
	}
	if d.id = t.Revision; d.id == "" {
		d.id = fmt.Sprintf("%s-%05d-%s", id, s.Generation, letters(3))
	}
	now, full := rest.Stamp(q.Now), e.name(location, "services", id)
	d.revision = revision{Name: full + "/revisions/" + d.id, UID: uid(), Generation: 1, ObservedGeneration: 1, Labels: t.Labels, Annotations: t.Annotations, CreateTime: now, UpdateTime: now,
		LaunchStage: s.LaunchStage, Service: full, Scaling: t.Scaling, Timeout: t.Timeout, Containers: slices.Clone(t.Containers), Concurrency: t.Concurrency, Client: t.Client, ClientVersion: t.ClientVersion, Creator: e.config.Owner, ETag: etag()}
	run, err := newInstance(&d.revision, id, d.id, d.archive)
	if err != nil {
		return nil, err
	}
	d.problem, err = e.start(q.Context, run)
	if err != nil {
		return nil, err
	}
	ready := condition{Type: "Ready", State: succeeded, LastTransitionTime: now}
	if d.ready = d.problem == ""; !d.ready {
		ready = condition{Type: "Ready", State: failed, Message: d.problem, LastTransitionTime: now, Severity: "ERROR", RevisionReason: "HEALTH_CHECK_CONTAINER_ERROR"}
	}
	d.Conditions = []condition{ready, {Type: "ContainerHealthy", State: ready.State, Message: ready.Message, LastTransitionTime: now, Severity: ready.Severity, RevisionReason: ready.RevisionReason}}
	return d, nil
}

func letters(n int) string {
	text := []byte(regional.Hex(n))
	for i, c := range text {
		if c < 'a' {
			text[i] = c - '0' + 'g'
		}
	}
	return string(text)
}

// commit stores a service with the revision that was made for it, if any, and
// the operation that reports the change. current checks that the change still
// fits what is stored.
func (e *Engine) commit(q *rest.Request, location, id string, s *service, made *deployment, current func(*sql.Tx) error) (any, error) {
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		if err := current(tx); err != nil {
			return err
		}
		if made != nil {
			if _, err := e.loadRevision(tx, location, id, made.id); err == nil {
				return rest.Exists("The revision %s exists already with another configuration. Leave template.revision out, or give another one.", made.id)
			} else if !isNotFound(err) {
				return err
			}
			var err error
			if made.source, err = e.keep(tx, made.archive); err != nil {
				return err
			}
			if err := e.addRevision(tx, location, id, &made.stored); err != nil {
				return err
			}
			s.LatestCreatedRevision = made.Name
			if made.ready {
				s.LatestReadyRevision = made.Name
			}
		}
		if err := e.settleTraffic(tx, location, id, s, rest.Stamp(q.Now)); err != nil {
			return err
		}
		if err := e.saveService(tx, location, id, s, q.Now); err != nil {
			return err
		}
		if err := e.retire(tx, location, id, s); err != nil {
			return err
		}
		if err := e.settleStore(tx); err != nil {
			return err
		}
		var problem *rest.Error
		if made != nil && !made.ready {
			problem = &rest.Error{Status: "FAILED_PRECONDITION", Message: s.TerminalCondition.Message}
		}
		var err error
		reply, err = e.report(tx, location, serviceKind, s, problem)
		return err
	})
	return reply, err
}

// report records a done operation, whose metadata is the resource itself.
func (e *Engine) report(tx *sql.Tx, location, kind string, resource any, problem *rest.Error) (json.RawMessage, error) {
	message, err := regional.Message(kind, resource)
	if err != nil {
		return nil, err
	}
	o := &regional.Operation{Metadata: message, Response: message, Error: problem}
	return e.region.Save(tx, location, o)
}

// settleTraffic checks the revisions of the traffic and writes what follows from
// them: the addresses and the conditions.
func (e *Engine) settleTraffic(tx *sql.Tx, location, id string, s *service, now string) error {
	s.TrafficStatuses = nil
	for i, t := range s.Traffic {
		if t.Type == toRevision {
			r, err := e.loadRevision(tx, location, id, t.Revision)
			if isNotFound(err) {
				return rest.Invalid("traffic[%d]: the service has no revision %s.", i, t.Revision)
			}
			if err != nil {
				return err
			}
			if !r.ready {
				return rest.FailedPrecondition("traffic[%d]: the revision %s is not ready and cannot serve traffic.", i, t.Revision)
			}
		}
		status := targetStatus{Type: t.Type, Revision: t.Revision, Percent: t.Percent, Tag: t.Tag}
		if t.Tag != "" {
			status.URI = "https://" + e.host(location, id, t.Tag)
		}
		s.TrafficStatuses = append(s.TrafficStatuses, status)
	}
	s.URI, s.URLs = "", nil
	if !s.DefaultURIDisabled {
		s.URI = "https://" + e.host(location, id, "")
		s.URLs = []string{s.URI}
	}
	latest, err := e.loadRevision(tx, location, id, short(s.LatestCreatedRevision))
	if err != nil {
		return err
	}
	ready := condition{Type: "Ready", State: succeeded, LastTransitionTime: now}
	if !latest.ready {
		ready = latest.Conditions[0]
		ready.LastTransitionTime, ready.Reason, ready.RevisionReason = now, "REVISION_FAILED", ""
		ready.Message = fmt.Sprintf("Revision '%s' is not ready and cannot serve traffic. %s", latest.id, ready.Message)
	}
	if old := s.TerminalCondition; old != nil && old.State == ready.State && old.Message == ready.Message {
		ready.LastTransitionTime = old.LastTransitionTime
	}
	configured, routed := ready, ready
	configured.Type, routed.Type = "ConfigurationsReady", "RoutesReady"
	s.TerminalCondition, s.Conditions, s.ObservedGeneration = &ready, []condition{routed, configured}, s.Generation
	return nil
}

// addressable are the revisions that a request can reach.
func (s *service) addressable() map[string]bool {
	all := map[string]bool{}
	for _, t := range s.Traffic {
		if t.Type == toRevision {
			all[t.Revision] = true
		} else {
			all[short(s.LatestReadyRevision)] = true
		}
	}
	return all
}

// retire deletes the oldest revisions beyond the limit that no request can reach.
func (e *Engine) retire(tx *sql.Tx, location, id string, s *service) error {
	all, err := e.loadRevisions(tx, location, id, "1")
	if err != nil {
		return err
	}
	reached, surplus := s.addressable(), len(all)-maxRevisions
	for _, r := range slices.Backward(all) {
		if surplus <= 0 {
			break
		}
		if !reached[r.id] && r.Name != s.LatestReadyRevision && r.Name != s.LatestCreatedRevision {
			if err := e.dropRevision(tx, location, id, r.id); err != nil {
				return err
			}
			surplus--
		}
	}
	return nil
}

func (e *Engine) getService(q *rest.Request) (any, error) {
	var s service
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		s, err = e.loadService(tx, q.IDs[0], q.IDs[1])
		return err
	})
	return s, err
}

func (e *Engine) listServices(q *rest.Request) (any, error) {
	return listBodies(e, q, "services", 100, "SELECT id, body FROM gcp_run_services WHERE project=? AND location=? ORDER BY id", e.config.Project, q.IDs[0])
}

type keyed struct {
	key  string
	body json.RawMessage
}

// listBodies replies with stored messages. The first column of the query is the key that orders them.
func listBodies(e *Engine, q *rest.Request, member string, most int, query string, args ...any) (any, error) {
	rows, err := e.region.DB.QueryContext(q.Context, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []keyed{}
	for rows.Next() {
		var one keyed
		var body string
		if err := rows.Scan(&one.key, &body); err != nil {
			return nil, err
		}
		one.body = json.RawMessage(body)
		all = append(all, one)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page, next, err := rest.Page(q, member, most, all, func(one keyed) string { return one.key })
	reply, bodies := map[string]any{}, []json.RawMessage{}
	for _, one := range page {
		bodies = append(bodies, one.body)
	}
	if len(bodies) > 0 {
		reply[member] = bodies
	}
	if next != "" {
		reply["nextPageToken"] = next
	}
	return reply, err
}

func (e *Engine) deleteService(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		s, err := e.loadService(tx, location, id)
		if err != nil {
			return err
		}
		if err := checkETag(q.Query.Get("etag"), s.ETag); err != nil {
			return err
		}
		for _, table := range []string{"gcp_run_services WHERE id=?", "gcp_run_revisions WHERE service=?"} {
			if _, err := tx.Exec("DELETE FROM "+table+" AND project=? AND location=?", id, e.config.Project, location); err != nil {
				return err
			}
		}
		if err := e.settleStore(tx); err != nil {
			return err
		}
		s.DeleteTime = rest.Stamp(q.Now)
		reply, err = e.report(tx, location, serviceKind, s, nil)
		return err
	})
	return reply, err
}

func (e *Engine) listRevisions(q *rest.Request) (any, error) {
	if _, err := e.getService(q); err != nil {
		return nil, err
	}
	return listBodies(e, q, "revisions", 100, "SELECT printf('%019d', 9223372036854775807-seq), body FROM gcp_run_revisions WHERE project=? AND location=? AND service=? ORDER BY seq DESC", e.config.Project, q.IDs[0], q.IDs[1])
}

func (e *Engine) getRevision(q *rest.Request) (any, error) {
	var r stored
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		r, err = e.loadRevision(tx, q.IDs[0], q.IDs[1], q.IDs[2])
		return err
	})
	return r.revision, err
}

// deleteRevision follows the documented conditions: the revision can receive no
// traffic, and is neither the only nor the latest one.
func (e *Engine) deleteRevision(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		r, err := e.loadRevision(tx, location, id, q.IDs[2])
		if err != nil {
			return err
		}
		if err := checkETag(q.Query.Get("etag"), r.ETag); err != nil {
			return err
		}
		s, err := e.loadService(tx, location, id)
		if err != nil {
			return err
		}
		switch {
		case r.Name == s.LatestCreatedRevision:
			return rest.FailedPrecondition("The latest revision of a service cannot be deleted.")
		case r.Name == s.LatestReadyRevision || s.addressable()[r.id]:
			return rest.FailedPrecondition("The revision can receive traffic, so it cannot be deleted.")
		}
		if err := e.dropRevision(tx, location, id, r.id); err != nil {
			return err
		}
		if err := e.settleStore(tx); err != nil {
			return err
		}
		r.DeleteTime = rest.Stamp(q.Now)
		reply, err = e.report(tx, location, revisionKind, r.revision, nil)
		return err
	})
	return reply, err
}
