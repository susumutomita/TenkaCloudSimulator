package cloudrun

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxServices  = 20
	maxRevisions = 20 // of a service
	// maxStored is for all that a project keeps of Cloud Run, with the archives.
	maxStored = 32 << 20
)

// The message types of the API.
const (
	serviceKind   = "google.cloud.run.v2.Service"
	revisionKind  = "google.cloud.run.v2.Revision"
	jobKind       = "google.cloud.run.v2.Job"
	executionKind = "google.cloud.run.v2.Execution"
)

func (e *Engine) name(location, collection, id string) string {
	return e.region.Resource(location, collection, id)
}

// keep stores an archive once, whatever number of revisions uses it.
func (e *Engine) keep(tx *sql.Tx, archive []byte) (string, error) {
	if archive == nil {
		return "", nil
	}
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	_, err := tx.Exec("INSERT INTO gcp_run_sources(project,digest,archive) VALUES(?,?,?) ON CONFLICT(project,digest) DO NOTHING", e.config.Project, digest, archive)
	return digest, err
}

// settleStore ends a change that added or removed something: it drops the
// archives that no revision uses and refuses more than the project may keep.
func (e *Engine) settleStore(tx *sql.Tx) error {
	if _, err := tx.Exec("DELETE FROM gcp_run_sources WHERE project=?1 AND digest NOT IN (SELECT source FROM gcp_run_revisions WHERE project=?1)", e.config.Project); err != nil {
		return err
	}
	var stored int64
	if err := tx.QueryRow(`SELECT (SELECT TOTAL(length(archive)) FROM gcp_run_sources WHERE project=?1)
 + (SELECT TOTAL(length(CAST(body AS BLOB))) FROM gcp_run_services WHERE project=?1) + (SELECT TOTAL(length(CAST(body AS BLOB))) FROM gcp_run_revisions WHERE project=?1)
 + (SELECT TOTAL(length(CAST(body AS BLOB))) FROM gcp_run_jobs WHERE project=?1) + (SELECT TOTAL(length(CAST(body AS BLOB))) FROM gcp_run_executions WHERE project=?1)`, e.config.Project).Scan(&stored); err != nil {
		return err
	}
	if stored > maxStored {
		return rest.Exhausted("The simulator keeps at most %d bytes of services, revisions, jobs and executions with their source. Delete some of them.", maxStored)
	}
	return nil
}

func (e *Engine) loadService(tx *sql.Tx, location, id string) (service, error) {
	var s service
	var body string
	err := tx.QueryRow("SELECT body FROM gcp_run_services WHERE project=? AND location=? AND id=?", e.config.Project, location, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return s, rest.NotFound("Resource '%s' was not found.", e.name(location, "services", id))
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal([]byte(body), &s)
}

func isNotFound(err error) bool {
	var refusal *rest.Error
	return errors.As(err, &refusal) && refusal.Code == 404
}

// saveService writes a service that changed at a time.
func (e *Engine) saveService(tx *sql.Tx, location, id string, s *service, now time.Time) error {
	s.UpdateTime, s.LastModifier, s.ETag = rest.Stamp(now), e.config.Owner, etag()
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO gcp_run_services(project,location,id,body) VALUES(?,?,?,?) ON CONFLICT(project,location,id) DO UPDATE SET body=excluded.body", e.config.Project, location, id, string(body))
	return err
}

func etag() string { return "\"" + regional.Hex(24) + "\"" }

// checkETag refuses a change of another version than the one that the caller read.
func checkETag(given, stored string) error {
	if given != "" && given != stored {
		return &rest.Error{Code: 409, Status: "ABORTED", Message: "The etag is not the one of the current version of the resource. Read it again."}
	}
	return nil
}

// stored is a revision with what is not in its message.
type stored struct {
	revision
	id     string
	ready  bool
	source string
}

// loadRevisions reads revisions of a service, the newest first.
func (e *Engine) loadRevisions(tx *sql.Tx, location, service, where string, args ...any) ([]stored, error) {
	rows, err := tx.Query("SELECT id, ready, source, body FROM gcp_run_revisions WHERE project=? AND location=? AND service=? AND "+where+" ORDER BY seq DESC", append([]any{e.config.Project, location, service}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []stored{}
	for rows.Next() {
		var r stored
		var body string
		if err := rows.Scan(&r.id, &r.ready, &r.source, &body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(body), &r.revision); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	return all, rows.Err()
}

func (e *Engine) loadRevision(tx *sql.Tx, location, service, id string) (stored, error) {
	found, err := e.loadRevisions(tx, location, service, "id=?", id)
	if err == nil && len(found) == 0 {
		err = rest.NotFound("Resource '%s/revisions/%s' was not found.", e.name(location, "services", service), id)
	}
	if err != nil {
		return stored{}, err
	}
	return found[0], nil
}

func (e *Engine) addRevision(tx *sql.Tx, location, service string, r *stored) error {
	body, err := json.Marshal(r.revision)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO gcp_run_revisions(project,location,service,id,ready,source,body) VALUES(?,?,?,?,?,?,?)", e.config.Project, location, service, r.id, r.ready, r.source, string(body))
	return err
}

func (e *Engine) dropRevision(tx *sql.Tx, location, service, id string) error {
	_, err := tx.Exec("DELETE FROM gcp_run_revisions WHERE project=? AND location=? AND service=? AND id=?", e.config.Project, location, service, id)
	return err
}

// load reads the program of a revision.
func (e *Engine) load(tx *sql.Tx, location, service string, r *stored) (*instance, error) {
	var archive []byte
	if r.source != "" {
		if err := tx.QueryRow("SELECT archive FROM gcp_run_sources WHERE project=? AND digest=?", e.config.Project, r.source).Scan(&archive); err != nil {
			return nil, err
		}
	}
	return newInstance(&r.revision, service, r.id, archive)
}

// instance is the program of a revision, ready to run.
type instance struct {
	program     container.Program
	archive     []byte // nil without source of its own
	environment map[string]string
	port        int
	limit       time.Duration
}
