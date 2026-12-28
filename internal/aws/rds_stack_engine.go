package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// stackEngine is the DB instance of a stack as its virtual machine sees it. The
// machine asks for the settings, starts PostgreSQL with them and reports the
// version that runs. From then on it gets no settings, so the password is not
// readable from the metadata address while the exercise runs.
type stackEngine struct {
	db      *sql.DB
	network *EC2NetworkStore
	record  StackRecord
	guest   EC2PrivateSource
	done    chan struct{} // closed when the engine was reported or cannot be
	err     error         // why it cannot, once done is closed
	mu      sync.Mutex
}

const (
	stackEnginePath = "/_simulator/database"
	// After the machine is ready. With the start of the machine it stays within
	// cfnMutationWriteBudget, so that a synchronous CreateStack can still answer.
	stackEngineTimeout = 2 * time.Minute
)

var errStackEngine = errors.New("the virtual machine reported no database engine: its image has no PostgreSQL, or PostgreSQL did not start; build the bundle again with test/battle/image/build_bundle.py")

// newStackEngine returns nil for a stack without a DB instance.
func newStackEngine(db *sql.DB, network *EC2NetworkStore, record StackRecord, guest EC2PrivateSource) *stackEngine {
	if record.database() == nil {
		return nil
	}
	return &stackEngine{db: db, network: network, record: record, guest: guest, done: make(chan struct{})}
}

// wait returns when the engine accepts connections. machine ends with the
// metadata service of the machine, which nothing can report to any more.
func (e *stackEngine) wait(ctx, machine context.Context) error {
	if e == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, stackEngineTimeout)
	defer cancel()
	select {
	case <-e.done:
		return e.err
	case <-machine.Done():
		return errors.Join(errStackEngine, machine.Err())
	case <-ctx.Done():
		return errors.Join(errStackEngine, ctx.Err())
	}
}

// serve answers a request of the machine that has a valid metadata token.
func (e *stackEngine) serve(w http.ResponseWriter, r *http.Request) {
	if e == nil {
		http.NotFound(w, r)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case <-e.done:
		http.NotFound(w, r)
		return
	default:
	}
	var err error
	switch r.Method {
	case http.MethodGet:
		var settings string
		if settings, err = e.settings(r.Context()); err == nil {
			_, _ = w.Write([]byte(settings))
			return
		}
		if r.Context().Err() != nil {
			// The machine gave up on this request only; it asks again.
			return
		}
		// The machine would only ask the same again.
		e.err = fmt.Errorf("the settings of the database engine: %w", err)
		close(e.done)
	case http.MethodPut:
		var report struct{ Version string }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&report) != nil {
			http.Error(w, "invalid report", http.StatusBadRequest)
			return
		}
		if err = e.report(r.Context(), report.Version); err == nil {
			close(e.done)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	slog.Error("The database engine of a stack could not be set up", "stack", e.record.Name, "method", r.Method, "error", err)
	http.Error(w, "database unavailable", http.StatusInternalServerError)
}

func (e *stackEngine) settings(ctx context.Context) (string, error) {
	resource := e.record.database()
	placement, err := e.placement(ctx)
	if err != nil {
		return "", err
	}
	_, engine, err := stackDBInput(resource.Properties)
	if err != nil {
		return "", err
	}
	open, err := stackDBReach(ctx, e.network, e.record, placement, e.guest)
	if err != nil {
		return "", err
	}
	return instanceJSON(struct {
		Address, Endpoint            string
		Port                         int
		Reachable                    bool
		Database, Username, Password string
	}{placement.Address, placement.Endpoint, placement.Port, open, engine.Database, engine.Username, engine.Password})
}

func (e *stackEngine) placement(ctx context.Context) (catalog.StackDBPlacement, error) {
	tx, err := e.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return catalog.StackDBPlacement{}, err
	}
	defer func() { _ = tx.Rollback() }()
	placement, available, err := catalog.StackDBInstancePlacement(tx, e.record.Region, e.record.database().PhysicalID, e.record.ID)
	if err == nil && available {
		err = fmt.Errorf("DB instance %s already has an engine", e.record.database().PhysicalID)
	}
	return placement, err
}

func (e *stackEngine) report(ctx context.Context, version string) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = catalog.StackDBInstanceAvailable(ctx, tx, e.record.Region, e.record.database().PhysicalID, e.record.ID, version, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}
