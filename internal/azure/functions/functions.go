// Package functions runs Azure Functions: function apps of the resource catalog
// whose code is Python. A package that was deployed runs in the isolated
// interpreter of the simulator, without files, environment, processes or network
// of the host.
//
// Only the configured local owner may deploy and call. There are no function
// keys, host keys or publishing credentials: a function that needs a key is
// refused.
package functions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/queue"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// ResourceType is the type of a function app in the resource catalog.
const ResourceType = "Microsoft.Web/sites"

// Config names the owner, the resource catalog and the interpreter.
type Config struct {
	dataplane.Config
	Catalog *arm.Engine
	// Account is the storage account whose queues the functions use.
	Account string
	// Python starts the interpreter when it is first needed.
	Python func(context.Context) (*pythonruntime.Runtime, error)
}

// Engine holds the function apps.
type Engine struct {
	db     *sql.DB
	cfg    Config
	queues *queue.Local
	// deploying is held while a package is read, one at a time.
	deploying chan struct{}
	waiting   atomic.Int32
}

// New creates the tables and serves the operations of the resource catalog for
// function apps. The tables of the resource catalog and of Queue Storage must
// exist.
func New(db *sql.DB, cfg Config) (*Engine, error) {
	common, err := cfg.Ready(db)
	if err != nil {
		return nil, err
	}
	if cfg.Config = common; cfg.Resource == nil || cfg.Catalog == nil || cfg.Python == nil || cfg.Account == "" {
		return nil, errors.New("Azure Functions needs the resource catalog, a storage account and an interpreter")
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	e := &Engine{db: db, cfg: cfg, queues: queue.NewLocal(cfg.Now), deploying: make(chan struct{}, 1)}
	return e, e.manage()
}

// failure is an answer other than success of the two hosts of an app.
type failure struct {
	status  int
	message string
}

func (f *failure) Error() string { return f.message }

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

// ready reads an app and, if its code or settings changed, its functions first.
func (e *Engine) ready(ctx context.Context, name string) (*app, error) {
	for range 3 {
		var a *app
		err := e.within(ctx, func(tx *sql.Tx) error {
			key, document, err := e.cfg.Resource(tx, name)
			if errors.Is(err, sql.ErrNoRows) {
				return errNoApp
			}
			if err == nil {
				a, err = load(tx, key, document)
			}
			return err
		})
		if err != nil || !a.stale || a.code == nil {
			return a, err
		}
		if err := e.refresh(ctx, a, false); err != nil && !errors.Is(err, errChanged) {
			return nil, err
		}
	}
	return nil, &failure{409, "The app is being changed by other requests."}
}

// refresh reads the functions of an app again. What is wrong with them is kept,
// as Azure keeps an app whose host cannot start.
func (e *Engine) refresh(ctx context.Context, a *app, background bool) error {
	found, err := e.index(ctx, a, a.manifest, a.code, background)
	var bad *invalid
	if err != nil && !errors.As(err, &bad) {
		return err
	}
	problem := ""
	if bad != nil {
		found, problem = nil, bad.why
	}
	return e.within(ctx, func(tx *sql.Tx) error { return a.indexed(tx, e.now(), found, problem) })
}

// index finds the functions of a package: those of its function.json files, or
// those that function_app.py declares when it runs.
func (e *Engine) index(ctx context.Context, a *app, declared []*function, code []byte, background bool) ([]*function, error) {
	if len(declared) == 0 {
		var given struct {
			Functions []struct {
				Name, Entry string
				Bindings    []map[string]any
			}
		}
		out, err := e.python(ctx, a, code, map[string]any{"index": true}, 0, background)
		if err != nil {
			return nil, err
		}
		if out.failed != "" {
			return nil, wrong("%s could not be loaded: %s", mainModule, out.failed)
		}
		if json.Unmarshal(out.payload, &given) != nil {
			return nil, wrong("%s declares a function that the simulator cannot read.", mainModule)
		}
		for _, one := range given.Functions {
			f := &function{Name: one.Name, Module: "function_app", Entry: one.Entry, Script: mainModule, Bindings: one.Bindings}
			if err := f.check(); err != nil {
				return nil, err
			}
			declared = append(declared, f)
		}
	}
	return e.usable(a, declared)
}

func (e *Engine) now() time.Time { return e.cfg.Now().UTC() }
