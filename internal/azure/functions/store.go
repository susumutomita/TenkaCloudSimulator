package functions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// The bounds of what is kept. A row counts with rowBytes besides its content.
const (
	maxCodeBytes   = 16 << 20 // of all apps
	maxDeployments = 10       // of one app
	maxRuns        = 100      // of one app
	maxRunBytes    = 16 << 20 // of all apps
	maxLog         = 32 << 10
	rowBytes       = 256
)

// An app has its row from its creation on. Its generation changes with its code
// and its settings, so that work which began before a change cannot be stored
// after it. stale says that the functions must be read again, and problem why
// there are none. Every row hangs on the site in the resource catalog.
const schema = `CREATE TABLE IF NOT EXISTS azure_function_apps(
 app TEXT PRIMARY KEY REFERENCES azure_arm_resources(key) ON DELETE CASCADE, generation INTEGER NOT NULL DEFAULT 1,
 settings TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(settings)), config TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(config)),
 host TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(host)), manifest TEXT NOT NULL DEFAULT 'null' CHECK(json_valid(manifest)),
 code BLOB, stale INTEGER NOT NULL DEFAULT 0 CHECK(stale IN (0,1)), problem TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS azure_functions(
 app TEXT NOT NULL REFERENCES azure_function_apps(app) ON DELETE CASCADE, name TEXT NOT NULL COLLATE NOCASE,
 declared TEXT NOT NULL CHECK(json_valid(declared)), queue TEXT NOT NULL DEFAULT '', schedule TEXT NOT NULL DEFAULT '',
 last INTEGER NOT NULL DEFAULT 0, next INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(app,name));
CREATE TABLE IF NOT EXISTS azure_function_deployments(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, app TEXT NOT NULL REFERENCES azure_function_apps(app) ON DELETE CASCADE,
 id TEXT NOT NULL UNIQUE, started INTEGER NOT NULL, ended INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS azure_function_deployments_app ON azure_function_deployments(app,seq);
CREATE TABLE IF NOT EXISTS azure_function_runs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, app TEXT NOT NULL REFERENCES azure_function_apps(app) ON DELETE CASCADE,
 name TEXT NOT NULL COLLATE NOCASE, id TEXT NOT NULL UNIQUE, started INTEGER NOT NULL, log TEXT NOT NULL, size INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS azure_function_runs_app ON azure_function_runs(app,name,seq);`

// app is a function app as a request finds it.
type app struct {
	key, name  string
	generation int64
	settings   map[string]string
	hostFile   host
	manifest   []*function
	code       []byte
	stale      bool
	problem    string
	functions  []*function
	stopped    bool
	private    bool
}

func (a *app) host() string { return strings.ToLower(a.name) }

// access reads from the document of an app whether it is stopped and whether it
// is closed for every caller of the simulator.
func access(document map[string]any) (stopped, private bool) {
	properties, _ := document["properties"].(map[string]any)
	enabled, set := properties["enabled"].(bool)
	private, _ = dataplane.Network(document)
	return properties["state"] == "Stopped" || set && !enabled, private
}

const appColumns = "SELECT generation,settings,host,manifest,code,stale,problem FROM azure_function_apps WHERE app=?"

// load reads an app of the resource catalog with its functions.
func load(tx *sql.Tx, key string, document map[string]any) (*app, error) {
	a := &app{key: key}
	a.name, _ = document["name"].(string)
	a.stopped, a.private = access(document)
	var settings, hostFile, manifest string
	if err := tx.QueryRow(appColumns, key).Scan(&a.generation, &settings, &hostFile, &manifest, &a.code, &a.stale, &a.problem); err != nil {
		return nil, err
	}
	if err := errors.Join(json.Unmarshal([]byte(settings), &a.settings), json.Unmarshal([]byte(hostFile), &a.hostFile), json.Unmarshal([]byte(manifest), &a.manifest)); err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT declared FROM azure_functions WHERE app=? ORDER BY name", key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var declared string
		f := &function{}
		if err := rows.Scan(&declared); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(declared), f); err != nil {
			return nil, err
		}
		a.functions = append(a.functions, f)
	}
	return a, rows.Err()
}

func (a *app) function(name string) *function {
	at := slices.IndexFunc(a.functions, func(f *function) bool { return strings.EqualFold(f.Name, name) })
	if at < 0 {
		return nil
	}
	return a.functions[at]
}

// errChanged says that the code or the settings of an app changed meanwhile.
var errChanged = errors.New("the app was changed by another request")

// indexed stores the functions of an app that a run or a look into function.json
// found, or the reason that there are none. A timer whose schedule is the same
// keeps its times.
func (a *app) indexed(tx *sql.Tx, now time.Time, functions []*function, problem string) error {
	changed, err := tx.Exec("UPDATE azure_function_apps SET stale=0,problem=? WHERE app=? AND generation=?", problem, a.key, a.generation)
	if err != nil {
		return err
	}
	if n, err := changed.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, errChanged)
	}
	for _, f := range functions {
		if f.schedule == "" {
			continue
		}
		err := tx.QueryRow("SELECT last,next FROM azure_functions WHERE app=? AND name=? AND schedule=?", a.key, f.Name, f.schedule).Scan(&f.last, &f.next)
		if errors.Is(err, sql.ErrNoRows) {
			s, _ := parseSchedule(f.schedule)
			if next := s.next(now); !next.IsZero() {
				f.next = next.UnixMilli()
			}
			err = nil
		}
		if err != nil {
			return err
		}
		if start, _ := f.trigger()["runOnStartup"].(bool); start {
			f.next = now.UnixMilli()
		}
	}
	if _, err := tx.Exec("DELETE FROM azure_functions WHERE app=?", a.key); err != nil {
		return err
	}
	for _, f := range functions {
		if _, err := tx.Exec("INSERT INTO azure_functions(app,name,declared,queue,schedule,last,next) VALUES(?,?,?,?,?,?,?)",
			a.key, f.Name, encode(f), f.queue, f.schedule, f.last, f.next); err != nil {
			return err
		}
	}
	return nil
}

// deploy stores a package that was read and whose functions were found.
func (a *app) deploy(tx *sql.Tx, b *bundle, functions []*function, d deployment) error {
	var stored int64
	if err := tx.QueryRow("SELECT coalesce(sum(length(code)),0) FROM azure_function_apps WHERE app<>?", a.key).Scan(&stored); err != nil {
		return err
	}
	if stored+int64(len(b.code)) > maxCodeBytes {
		return &failure{507, "The simulator keeps at most 16 MiB of code for all function apps."}
	}
	changed, err := tx.Exec("UPDATE azure_function_apps SET generation=generation+1,host=?,manifest=?,code=? WHERE app=? AND generation=?",
		encode(b.host), encode(b.functions), b.code, a.key, a.generation)
	if err != nil {
		return err
	}
	if n, err := changed.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, errChanged)
	}
	a.generation++
	if err := a.indexed(tx, time.UnixMilli(d.Ended), functions, ""); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO azure_function_deployments(app,id,started,ended) VALUES(?,?,?,?)", a.key, d.ID, d.Started, d.Ended); err != nil {
		return err
	}
	_, err = tx.Exec("DELETE FROM azure_function_deployments WHERE app=?1 AND seq NOT IN (SELECT seq FROM azure_function_deployments WHERE app=?1 ORDER BY seq DESC LIMIT ?2)", a.key, maxDeployments)
	return err
}

// deployment is a package that an app got. The last one is active.
type deployment struct {
	ID             string
	Started, Ended int64 // milliseconds
	Active         bool
}

func deployments(tx *sql.Tx, key string) ([]deployment, error) {
	rows, err := tx.Query("SELECT id,started,ended FROM azure_function_deployments WHERE app=? ORDER BY seq DESC", key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []deployment{}
	for rows.Next() {
		d := deployment{Active: len(out) == 0}
		if err := rows.Scan(&d.ID, &d.Started, &d.Ended); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// run is the record of one run of a function with its log.
type run struct {
	Name, ID string
	Started  int64
	Log      string
	Size     int64
}

// record keeps a run. The oldest runs of the app, and then those of all apps,
// make room for it. An app that was deleted meanwhile keeps none.
func record(tx *sql.Tx, key string, r run) error {
	size := rowBytes + len(r.Log)
	if _, err := tx.Exec("INSERT INTO azure_function_runs(app,name,id,started,log,size) SELECT app,?,?,?,?,? FROM azure_function_apps WHERE app=?", r.Name, r.ID, r.Started, r.Log, size, key); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM azure_function_runs WHERE app=?1 AND seq NOT IN (SELECT seq FROM azure_function_runs WHERE app=?1 ORDER BY seq DESC LIMIT ?2)", key, maxRuns); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM azure_function_runs WHERE seq<=(SELECT max(seq) FROM (SELECT seq,sum(size) OVER (ORDER BY seq DESC) AS total FROM azure_function_runs) WHERE total>?)", maxRunBytes)
	return err
}

// encode never fails: it gets texts, numbers, lists and maps of them.
func encode(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}
