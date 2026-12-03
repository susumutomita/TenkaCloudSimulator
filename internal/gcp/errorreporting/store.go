package errorreporting

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"time"
)

type Config struct {
	Project, Owner string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}
type Engine struct {
	db      *sql.DB
	cfg     Config
	pageKey [32]byte
}

func New(db *sql.DB, cfg Config) (*Engine, error) {
	if db == nil || !projectID.MatchString(cfg.Project) || !scalar(cfg.Owner, 256, true) || cfg.Subject == nil {
		return nil, errors.New("Error Reporting requires a configured project owner and authenticated subject")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	e := &Engine{db: db, cfg: cfg}
	if _, err := rand.Read(e.pageKey[:]); err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS gcp_error_projects(
		project TEXT PRIMARY KEY, owner TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 0);
		CREATE TABLE IF NOT EXISTS gcp_error_groups(
		project TEXT NOT NULL REFERENCES gcp_error_projects(project), id TEXT NOT NULL,
		status TEXT NOT NULL, tracking TEXT NOT NULL, PRIMARY KEY(project,id));
		CREATE TABLE IF NOT EXISTS gcp_error_source_logs(
		project TEXT NOT NULL REFERENCES gcp_error_projects(project), insert_id TEXT NOT NULL,
		stamp TEXT NOT NULL, document TEXT NOT NULL, PRIMARY KEY(project,insert_id));
		CREATE INDEX IF NOT EXISTS gcp_error_log_time ON gcp_error_source_logs(project,stamp,insert_id);
		CREATE TABLE IF NOT EXISTS gcp_error_occurrences(
		project TEXT NOT NULL, log_id TEXT NOT NULL, group_id TEXT NOT NULL,
		PRIMARY KEY(project,log_id),
		FOREIGN KEY(project,log_id) REFERENCES gcp_error_source_logs(project,insert_id),
		FOREIGN KEY(project,group_id) REFERENCES gcp_error_groups(project,id));`)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec("INSERT INTO gcp_error_projects(project,owner) VALUES(?,?) ON CONFLICT(project) DO NOTHING", cfg.Project, cfg.Owner); err != nil {
		return nil, err
	}
	var owner string
	if err = tx.QueryRow("SELECT owner FROM gcp_error_projects WHERE project=?", cfg.Project).Scan(&owner); err != nil {
		return nil, err
	}
	if owner != cfg.Owner {
		return nil, errors.New("Error Reporting stored project owner does not match configuration")
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return e, nil
}
func (e *Engine) authorize(ctx context.Context, tx *sql.Tx) (int64, error) {
	who, ok := e.cfg.Subject(ctx)
	if !ok || who != e.cfg.Owner {
		return 0, forbidden()
	}
	var owner string
	var rev int64
	if err := tx.QueryRowContext(ctx, "SELECT owner,revision FROM gcp_error_projects WHERE project=?", e.cfg.Project).Scan(&owner, &rev); err != nil {
		return 0, err
	}
	if who != owner {
		return 0, forbidden()
	}
	return rev, nil
}
func (e *Engine) bump(ctx context.Context, tx *sql.Tx) error {
	var rev int64
	if err := tx.QueryRowContext(ctx, "UPDATE gcp_error_projects SET revision=revision+1 WHERE project=? RETURNING revision", e.cfg.Project).Scan(&rev); err != nil {
		return err
	}
	var stored int64
	if err := tx.QueryRowContext(ctx, "SELECT revision FROM gcp_error_projects WHERE project=?", e.cfg.Project).Scan(&stored); err != nil {
		return err
	}
	if stored != rev {
		return errors.New("Error Reporting revision did not advance")
	}
	return nil
}
func (e *Engine) prune(ctx context.Context, tx *sql.Tx, now time.Time) error {
	cut := now.Add(-retention).UTC().Format(stampLayout)
	p := e.cfg.Project
	var expired int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM gcp_error_source_logs WHERE project=? AND stamp<?", p, cut).Scan(&expired); err != nil {
		return err
	}
	if expired == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM gcp_error_occurrences WHERE project=? AND log_id IN
		(SELECT insert_id FROM gcp_error_source_logs WHERE project=? AND stamp<?)`, p, p, cut)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM gcp_error_source_logs WHERE project=? AND stamp<?", p, cut)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != expired {
		return errors.New("Error Reporting retention did not remove all expired source logs")
	}
	if err := e.bump(ctx, tx); err != nil {
		return err
	}
	var remains bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM gcp_error_source_logs WHERE project=? AND stamp<?)", p, cut).Scan(&remains); err != nil {
		return err
	}
	if remains {
		return errors.New("Error Reporting retained an expired source log")
	}
	return nil
}
func (e *Engine) get(ctx context.Context, tx *sql.Tx, id string) (group, error) {
	g := group{Name: "projects/" + e.cfg.Project + "/groups/" + id, ID: id}
	var tracking string
	err := tx.QueryRowContext(ctx, "SELECT status,tracking FROM gcp_error_groups WHERE project=? AND id=?", e.cfg.Project, id).Scan(&g.Status, &tracking)
	if errors.Is(err, sql.ErrNoRows) {
		return group{}, absent()
	}
	if err != nil {
		return group{}, err
	}
	if err = json.Unmarshal([]byte(tracking), &g.Issues); err != nil {
		return group{}, err
	}
	return g, nil
}

type reportedLog struct {
	Name     string         `json:"logName"`
	InsertID string         `json:"insertId"`
	Time     string         `json:"timestamp"`
	Received string         `json:"receiveTimestamp"`
	Severity string         `json:"severity"`
	Resource map[string]any `json:"resource"`
	Payload  struct {
		Type string `json:"@type"`
		event
	} `json:"jsonPayload"`
}

func (e *Engine) logName() string {
	return "projects/" + e.cfg.Project + "/logs/clouderrorreporting.googleapis.com%2Freported_errors"
}
func (e *Engine) report(ctx context.Context, tx *sql.Tx, ev event, now time.Time) error {
	p, id := e.cfg.Project, ev.groupingKey()
	var logs, groups, exists int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM gcp_error_source_logs WHERE project=?),
		(SELECT COUNT(*) FROM gcp_error_groups WHERE project=?),EXISTS(SELECT 1 FROM gcp_error_groups WHERE project=? AND id=?)`, p, p, p, id).Scan(&logs, &groups, &exists); err != nil {
		return err
	}
	if logs >= maxLogs || (exists == 0 && groups >= maxGroups) {
		return exhausted()
	}
	var status, tracking string
	if err := tx.QueryRowContext(ctx, `INSERT INTO gcp_error_groups(project,id,status,tracking) VALUES(?,?,'OPEN','[]')
		ON CONFLICT(project,id) DO UPDATE SET status=CASE status WHEN 'RESOLVED' THEN 'OPEN' ELSE status END
		RETURNING status,tracking`, p, id).Scan(&status, &tracking); err != nil {
		return err
	}
	entry := reportedLog{Name: e.logName(), InsertID: rand.Text(), Time: ev.Time, Received: now.UTC().Format(stampLayout), Severity: "ERROR", Resource: map[string]any{"type": "global", "labels": map[string]string{"project_id": p}}}
	entry.Payload.Type = "type.googleapis.com/google.devtools.clouderrorreporting.v1beta1.ReportedErrorEvent"
	entry.Payload.event = ev
	wire, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO gcp_error_source_logs(project,insert_id,stamp,document) VALUES(?,?,?,?)", p, entry.InsertID, ev.Time, string(wire)); err != nil {
		return err
	}
	want := 0
	if status != "MUTED" {
		want = 1
		if _, err = tx.ExecContext(ctx, "INSERT INTO gcp_error_occurrences(project,log_id,group_id) VALUES(?,?,?)", p, entry.InsertID, id); err != nil {
			return err
		}
	}
	if err = e.bump(ctx, tx); err != nil {
		return err
	}
	var actual string
	var linked int
	err = tx.QueryRowContext(ctx, `SELECT l.document,(SELECT COUNT(*) FROM gcp_error_occurrences o WHERE o.project=l.project AND o.log_id=l.insert_id AND o.group_id=g.id)
		FROM gcp_error_source_logs l JOIN gcp_error_groups g ON g.project=l.project WHERE l.project=? AND l.insert_id=? AND l.stamp=? AND g.id=? AND g.status=? AND g.tracking=?`, p, entry.InsertID, ev.Time, id, status, tracking).Scan(&actual, &linked)
	if err != nil {
		return err
	}
	if actual != string(wire) || linked != want {
		return errors.New("Error Reporting transaction receipt mismatch")
	}
	return nil
}
func (e *Engine) update(ctx context.Context, tx *sql.Tx, g group) (group, error) {
	if g.Issues == nil {
		g.Issues = []issue{}
	}
	b, err := json.Marshal(g.Issues)
	if err != nil {
		return group{}, err
	}
	res, err := tx.ExecContext(ctx, "UPDATE gcp_error_groups SET status=?,tracking=? WHERE project=? AND id=?", g.Status, string(b), e.cfg.Project, g.ID)
	if err != nil {
		return group{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return group{}, err
	}
	if n == 0 {
		if _, err = e.get(ctx, tx, g.ID); err != nil {
			return group{}, err
		}
		return group{}, errors.New("group update ignored")
	}
	if err = e.bump(ctx, tx); err != nil {
		return group{}, err
	}
	actual, err := e.get(ctx, tx, g.ID)
	if err != nil {
		return group{}, err
	}
	check, _ := json.Marshal(actual.Issues)
	if actual.Status != g.Status || string(check) != string(b) {
		return group{}, errors.New("group update receipt mismatch")
	}
	return actual, nil
}

// Clearing events preserves every source log and group. Only RESOLVED groups
// reopen. Hash the bounded ordered rows as a stream so clear need not retain
// a second copy of up to 1,024 log documents in memory.
func (e *Engine) retainedState(ctx context.Context, tx *sql.Tx, reopen bool) ([sha256.Size]byte, error) {
	var result [sha256.Size]byte
	rows, err := tx.QueryContext(ctx, `SELECT kind,id,payload FROM (
		SELECT 0 AS kind,insert_id AS id,json_array(stamp,document) AS payload
			FROM gcp_error_source_logs WHERE project=?
		UNION ALL
		SELECT 1,id,json_array(CASE WHEN ? AND status='RESOLVED' THEN 'OPEN' ELSE status END,tracking)
			FROM gcp_error_groups WHERE project=?
	) ORDER BY kind,id`, e.cfg.Project, reopen, e.cfg.Project)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	hash := sha256.New()
	for rows.Next() {
		var kind int
		var id, payload string
		if err := rows.Scan(&kind, &id, &payload); err != nil {
			return result, err
		}
		hash.Write([]byte{byte(kind)})
		io.WriteString(hash, id)
		hash.Write([]byte{0})
		io.WriteString(hash, payload)
		hash.Write([]byte{0})
	}
	copy(result[:], hash.Sum(nil))
	return result, rows.Err()
}

func (e *Engine) clear(ctx context.Context, tx *sql.Tx) error {
	p := e.cfg.Project
	expected, err := e.retainedState(ctx, tx, true)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM gcp_error_occurrences WHERE project=?", p); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE gcp_error_groups SET status='OPEN' WHERE project=? AND status='RESOLVED'", p); err != nil {
		return err
	}
	if err := e.bump(ctx, tx); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM gcp_error_occurrences WHERE project=?)+
		(SELECT COUNT(*) FROM gcp_error_groups WHERE project=? AND status='RESOLVED')`, p, p).Scan(&rows); err != nil {
		return err
	}
	if rows != 0 {
		return errors.New("Error Reporting deletion incomplete")
	}
	actual, err := e.retainedState(ctx, tx, false)
	if err != nil {
		return err
	}
	if actual != expected {
		return errors.New("Error Reporting deletion changed a retained log or group")
	}
	return nil
}
