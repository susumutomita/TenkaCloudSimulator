package profiler

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

type Config struct {
	Project, Owner string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

type Engine struct {
	db     *sql.DB
	config Config
}

var projectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

func New(db *sql.DB, cfg Config) (*Engine, error) {
	if db == nil || !projectID.MatchString(cfg.Project) || cfg.Owner == "" || len(cfg.Owner) > 256 || cfg.Subject == nil {
		return nil, errors.New("Cloud Profiler requires a database, project, owner and authenticated subject")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Only an online session may lack its profile, and only until the agent
	// uploads it: content and start_time are always set together.
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS gcp_profiler_projects(project TEXT PRIMARY KEY, owner TEXT NOT NULL);
	CREATE TABLE IF NOT EXISTS gcp_profiler_profiles(
		sequence INTEGER PRIMARY KEY AUTOINCREMENT,
		project TEXT NOT NULL REFERENCES gcp_profiler_projects(project),
		id TEXT NOT NULL UNIQUE, created INTEGER NOT NULL,
		online INTEGER NOT NULL CHECK(online IN (0,1)),
		type TEXT NOT NULL, deployment TEXT NOT NULL, duration TEXT NOT NULL, labels TEXT NOT NULL,
		start_time TEXT, content BLOB,
		CHECK((content IS NULL)=(start_time IS NULL)), CHECK(online=1 OR content IS NOT NULL));
	CREATE INDEX IF NOT EXISTS gcp_profiler_by_start ON gcp_profiler_profiles(project,start_time,sequence);
	CREATE INDEX IF NOT EXISTS gcp_profiler_by_deployment ON gcp_profiler_profiles(project,deployment,type,created);`); err != nil {
		return nil, err
	}
	if _, err = tx.Exec("INSERT INTO gcp_profiler_projects(project,owner) VALUES(?,?) ON CONFLICT(project) DO NOTHING", cfg.Project, cfg.Owner); err != nil {
		return nil, err
	}
	var owner string
	if err = tx.QueryRow("SELECT owner FROM gcp_profiler_projects WHERE project=?", cfg.Project).Scan(&owner); err != nil {
		return nil, err
	}
	if owner != cfg.Owner {
		return nil, errors.New("Cloud Profiler stored project owner differs from configuration")
	}
	return &Engine{db: db, config: cfg}, tx.Commit()
}

// transact runs work after removing what has expired, so no method can see an
// expired profile or an abandoned session.
func (e *Engine) transact(ctx context.Context, now time.Time, work func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "DELETE FROM gcp_profiler_profiles WHERE project=? AND (created<=? OR content IS NULL AND created<=?)",
		e.config.Project, now.Add(-retention).UnixMilli(), now.Add(-uploadWindow).UnixMilli()); err != nil {
		return err
	}
	if err = work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// checkCapacity follows every write of a transaction, which is rolled back
// when the project then holds too much.
func (e *Engine) checkCapacity(ctx context.Context, tx *sql.Tx) error {
	var count, size int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*), coalesce(sum(length(content)),0) FROM gcp_profiler_profiles WHERE project=?", e.config.Project).Scan(&count, &size); err != nil {
		return err
	}
	if count > maxProfiles || size > maxStored {
		return exhausted()
	}
	return nil
}

// startTime is the collection time recorded in the profile. A profile without
// one, like those of the Python agent, started when its resource was created.
func startTime(recorded int64, created time.Time) string {
	if recorded > 0 {
		created = time.Unix(0, recorded)
	}
	return created.UTC().Format(stampLayout)
}

// insert stores a new profile. An online session has no start yet.
func (e *Engine) insert(ctx context.Context, tx *sql.Tx, p *profile, online bool, now time.Time) error {
	deployment, err := p.Deployment.key()
	if err != nil {
		return err
	}
	labels, err := json.Marshal(p.Labels)
	if err != nil {
		return err
	}
	var start, content any
	if !online {
		start, content = p.Start, []byte(p.Content)
	}
	id := rand.Text()
	p.Name = e.name(id)
	if _, err = tx.ExecContext(ctx, `INSERT INTO gcp_profiler_profiles(project,id,created,online,type,deployment,duration,labels,start_time,content)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, e.config.Project, id, now.UnixMilli(), online, p.Type, deployment, p.Duration, string(labels), start, content); err != nil {
		return err
	}
	return e.checkCapacity(ctx, tx)
}

func (e *Engine) name(id string) string {
	return "projects/" + e.config.Project + "/profiles/" + id
}

// nextSession chooses the requested type that this deployment has waited for
// longest. When none is due it answers ABORTED with the remaining time.
func (e *Engine) nextSession(ctx context.Context, tx *sql.Tx, deployment string, types []string, now time.Time) (string, error) {
	chosen, oldest := "", now.UnixMilli()+1
	for _, t := range types {
		var last int64
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(created),0) FROM gcp_profiler_profiles WHERE project=? AND deployment=? AND type=? AND online=1",
			e.config.Project, deployment, t).Scan(&last); err != nil {
			return "", err
		}
		if last < oldest {
			chosen, oldest = t, last
		}
	}
	if wait := time.UnixMilli(oldest).Add(sessionGap).Sub(now); wait > 0 {
		return "", aborted((wait + time.Millisecond - 1).Truncate(time.Millisecond))
	}
	return chosen, nil
}

type storedProfile struct {
	profile
	online  bool
	created time.Time
}

func (e *Engine) find(ctx context.Context, tx *sql.Tx, id string) (storedProfile, error) {
	var p storedProfile
	var deployment string
	var created int64
	err := tx.QueryRowContext(ctx, "SELECT online,type,deployment,duration,created FROM gcp_profiler_profiles WHERE project=? AND id=?", e.config.Project, id).
		Scan(&p.online, &p.Type, &deployment, &p.Duration, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return p, &apiError{404, "NOT_FOUND", "Profile not found.", nil}
	}
	if err != nil {
		return p, err
	}
	p.Name, p.created = e.name(id), time.UnixMilli(created)
	return p, json.Unmarshal([]byte(deployment), &p.Deployment)
}

type listResponse struct {
	Profiles []profile `json:"profiles"`
	Next     string    `json:"nextPageToken,omitempty"`
}

// page reads the profiles after p, newest start first. It ends early when the
// profiles together reach the byte limit of one response.
func (e *Engine) page(ctx context.Context, tx *sql.Tx, p position) (listResponse, error) {
	result := listResponse{Profiles: []profile{}}
	rows, err := tx.QueryContext(ctx, `SELECT sequence,id,type,deployment,duration,labels,start_time,content FROM gcp_profiler_profiles
		WHERE project=? AND start_time IS NOT NULL AND (start_time,sequence)<(?,?) ORDER BY start_time DESC, sequence DESC LIMIT ?`,
		e.config.Project, p.Start, p.Sequence, p.PageSize+1)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		var item profile
		var sequence int64
		var id, deployment, labels string
		if err = rows.Scan(&sequence, &id, &item.Type, &deployment, &item.Duration, &labels, &item.Start, (*[]byte)(&item.Content)); err != nil {
			return result, err
		}
		size += len(item.Content)
		if len(result.Profiles) == p.PageSize || len(result.Profiles) > 0 && size > maxPage {
			result.Next, err = p.token()
			return result, err
		}
		item.Name = e.name(id)
		if err = errors.Join(json.Unmarshal([]byte(deployment), &item.Deployment), json.Unmarshal([]byte(labels), &item.Labels)); err != nil {
			return result, err
		}
		result.Profiles = append(result.Profiles, item)
		p.Start, p.Sequence = item.Start, sequence
	}
	return result, rows.Err()
}
