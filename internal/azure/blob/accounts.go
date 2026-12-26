package blob

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"time"
)

// Account is a storage account in a transaction of the ARM catalog, which
// creates and deletes the accounts besides the one of the configuration. The
// catalog and the Blob service show the same containers.
type Account struct {
	tx *sql.Tx
	s  *Service
}

// Container is what the ARM catalog shows of a container.
type Container struct {
	Name, ETag string
	Modified   time.Time
	Metadata   map[string]string
}

// OpenAccount names an account. The caller has checked who may use it.
func OpenAccount(tx *sql.Tx, cfg Config) Account {
	return Account{tx, &Service{config: cfg}}
}

// Exists reports whether the owner has the account.
func (a Account) Exists() (bool, error) {
	var count int
	err := a.tx.QueryRow("SELECT count(*) FROM azure_blob_accounts WHERE environment=? AND account=? AND owner=?", a.s.config.Environment, a.s.config.Account, a.s.config.Owner).Scan(&count)
	return count == 1, err
}

// Create adds the account. The name of any account of the environment is taken.
func (a Account) Create() error {
	if !accountName.MatchString(a.s.config.Account) {
		return fail(400, "AccountNameInvalid", "A storage account name has 3 to 24 lower-case letters and digits.")
	}
	var taken, count int
	if err := a.tx.QueryRow("SELECT count(*), coalesce(sum(environment=? AND account=?),0) FROM azure_blob_accounts", a.s.config.Environment, a.s.config.Account).Scan(&count, &taken); err != nil {
		return err
	}
	if taken > 0 {
		return fail(409, "StorageAccountAlreadyTaken", "The storage account name is already taken.")
	}
	if count >= maxAccounts {
		return fail(409, "SimulatorQuotaExceeded", "Local storage account budget exceeded.")
	}
	// The key signs listing markers of this account; no client ever gets it.
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	result, err := a.tx.Exec("INSERT INTO azure_blob_accounts VALUES(?,?,?,?)", a.s.config.Environment, a.s.config.Account, a.s.config.Owner, key)
	if err != nil {
		return err
	}
	return affected(result, 1)
}

// Delete removes the account with its containers and blobs.
func (a Account) Delete() error {
	for _, table := range []string{"azure_blob_objects", "azure_blob_containers"} {
		if _, err := a.tx.Exec("DELETE FROM "+table+" WHERE environment=? AND account=?", a.s.config.Environment, a.s.config.Account); err != nil {
			return err
		}
	}
	result, err := a.tx.Exec("DELETE FROM azure_blob_accounts WHERE environment=? AND account=? AND owner=?", a.s.config.Environment, a.s.config.Account, a.s.config.Owner)
	if err != nil {
		return err
	}
	return affected(result, 1)
}

func shown(e entity) (Container, error) {
	modified, err := http.ParseTime(e.Modified)
	return Container{e.Name, e.ETag, modified, e.Metadata}, err
}

// Container returns a container and whether there is one.
func (a Account) Container(name string) (Container, bool, error) {
	if !validContainer(name) {
		return Container{}, false, fail(400, "InvalidResourceName", "The container name is not valid.")
	}
	e, err := a.s.parent(a.tx, name)
	var missing *failure
	if errors.As(err, &missing) && missing.Status == 404 {
		return Container{}, false, nil
	}
	if err != nil {
		return Container{}, false, err
	}
	c, err := shown(e)
	return c, true, err
}

// Containers lists containers in the order of their names.
func (a Account) Containers(ctx context.Context, prefix, after string, limit int) ([]Container, error) {
	list, err := a.s.page(ctx, a.tx, ListContainers, "", listOptions{Prefix: prefix, Limit: limit, Metadata: true}, after)
	if err != nil {
		return nil, err
	}
	out := make([]Container, len(list.Items))
	for i, e := range list.Items {
		if out[i], err = shown(e); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// PutContainer creates a container, or replaces the metadata of one if meta
// is not nil.
func (a Account) PutContainer(name string, meta map[string]string) error {
	old, found, err := a.Container(name)
	if err != nil {
		return err
	}
	if !found {
		_, err = a.s.change(a.tx, CreateContainer, name, meta)
		return err
	}
	if meta == nil {
		return nil
	}
	_, raw, err := metadata(meta)
	if err != nil {
		return err
	}
	_, before, err := metadata(old.Metadata)
	if err != nil {
		return err
	}
	if err = a.s.budget(a.tx, 0, int64(len(raw)), int64(len(before))); err != nil {
		return err
	}
	result, err := a.tx.Exec("UPDATE azure_blob_containers SET metadata=?, etag=?, modified=? WHERE environment=? AND account=? AND name=?",
		raw, newTag(), time.Now().UTC().Format(http.TimeFormat), a.s.config.Environment, a.s.config.Account, name)
	if err != nil {
		return err
	}
	return affected(result, 1)
}

// DeleteContainer removes a container with its blobs.
func (a Account) DeleteContainer(name string) error {
	_, err := a.s.change(a.tx, DeleteContainer, name, nil)
	return err
}

// forAccount serves another account of the owner. Every operation reads the
// owner again in its transaction; this only finds the account and its key.
// A caller who is not the owner does not learn whether the account exists.
func (s *Service) forAccount(ctx context.Context, account string) (*Service, error) {
	missing := fail(404, "ResourceNotFound", "Configured synthetic account not found.")
	if !s.config.Others || !accountName.MatchString(account) {
		return nil, missing
	}
	if actor, ok := ActorFromContext(ctx); !ok || actor.Subject != s.config.Owner {
		return nil, fail(403, "AuthorizationPermissionMismatch", "The actor is not authorized for this operation.")
	}
	var key []byte
	err := s.db.QueryRowContext(ctx, "SELECT cursor_key FROM azure_blob_accounts WHERE environment=? AND account=? AND owner=?", s.config.Environment, account, s.config.Owner).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errInternal
	}
	own := s.config
	own.Account = account
	return &Service{db: s.db, config: own, authorize: s.authorize, cursorKey: key}, nil
}
