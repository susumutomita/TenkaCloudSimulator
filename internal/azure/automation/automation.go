// Package automation runs Azure Automation: the text of Python runbooks, their
// jobs, and the schedules that start them. The accounts, runbooks and schedules
// are resources of the resource catalog, which also checks who calls.
//
// A runbook runs in the isolated interpreter of the simulator, without files,
// environment, processes or network of the host. It gets no credentials and no
// identity.
package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// Config names the resource catalog and the interpreter.
type Config struct {
	Catalog *arm.Engine
	// Python starts the interpreter when it is first needed.
	Python func(context.Context) (*pythonruntime.Runtime, error)
	Now    func() time.Time
}

// Engine holds the runbooks and jobs.
type Engine struct {
	db   *sql.DB
	cfg  Config
	wake chan struct{}
	// current is the job that runs, so that a request can stop it.
	current atomic.Pointer[running]
}

type running struct {
	seq  int64
	stop context.CancelFunc
}

// New creates the tables and serves the operations of the resource catalog for
// automation accounts. The tables of the resource catalog must exist.
func New(db *sql.DB, cfg Config) (*Engine, error) {
	if db == nil || cfg.Catalog == nil || cfg.Python == nil {
		return nil, errors.New("Azure Automation needs a database, the resource catalog and an interpreter")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	e := &Engine{db: db, cfg: cfg, wake: make(chan struct{}, 1)}
	return e, e.manage()
}

// within runs a part of the work in one transaction.
func (e *Engine) within(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (e *Engine) now() time.Time { return e.cfg.Now().UTC() }

func moment(milliseconds int64) string {
	return time.UnixMilli(milliseconds).UTC().Format("2006-01-02T15:04:05.000Z")
}

// encode never fails: it gets texts, lists and maps of them.
func encode(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// member reads a text below an object, such as "runbook", "name".
func member(object map[string]any, path ...string) string {
	for _, name := range path[:len(path)-1] {
		object, _ = object[name].(map[string]any)
	}
	text, _ := object[path[len(path)-1]].(string)
	return text
}
