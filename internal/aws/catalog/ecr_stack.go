package catalog

import (
	"database/sql"
	"errors"
	"strconv"
	"sync"
)

var stackECRBinding = sync.OnceValues(func() (*binding, error) { return bind(ecr) })

// StackRepository is one validated CreateRepository request of a stack.
type StackRepository struct {
	request *request
	state   row
}

// PrepareStackRepository reads what a stack declares with the input shape and the
// checks of CreateRepository.
func PrepareStackRepository(region, account string, input map[string]any) (*StackRepository, error) {
	b, err := stackECRBinding()
	if err != nil {
		return nil, err
	}
	q, err := stackRequest(b, "CreateRepository", region, account, input)
	if err != nil {
		return nil, err
	}
	r, _, err := q.prepareCreate(0)
	return &StackRepository{request: q, state: r}, err
}

func (d *StackRepository) ARN() string  { return d.state.ARN }
func (d *StackRepository) Name() string { return d.state.Name }
func (d *StackRepository) URI() string  { return dataText(d.state.Document["repositoryUri"]) }

func (d *StackRepository) Authorize(authorize func(string, string) error) error {
	err := authorize("ecr:CreateRepository", d.ARN())
	if err == nil && len(d.state.Tags) > 0 {
		err = authorize("ecr:TagResource", d.ARN())
	}
	return err
}

func (d *StackRepository) Sequence() string { return strconv.FormatInt(d.state.Seq, 10) }

func (d *StackRepository) Create(tx *sql.Tx) error {
	return insertNewResource(tx, d.request.resource(), &d.state, nil)
}

// StackRepositoryDeletion identifies the incarnation created by this stack.
type StackRepositoryDeletion struct {
	Region, Name, Account, Sequence string
	EmptyOnDelete                   bool
}

func (d StackRepositoryDeletion) target(q querier) (*row, error) {
	r, err := find(q, ecrModel, d.Region, "repository", "", d.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // Already removed by an API call.
	}
	if err != nil {
		return nil, err
	}
	// The ARN is reused if a caller deletes and recreates the same name.
	if strconv.FormatInt(r.Seq, 10) != d.Sequence {
		return nil, errors.New("the repository has been replaced outside the stack")
	}
	return &r, ecrRepositoryEmpty(q, r.ARN, d.Name, d.Account, d.EmptyOnDelete)
}

// Check runs before a stack stops its VM. Delete repeats it under the write lock.
func (d StackRepositoryDeletion) Check(db *sql.DB) error {
	_, err := d.target(db)
	return err
}

func (d StackRepositoryDeletion) Delete(tx *sql.Tx) error {
	r, err := d.target(tx)
	if err != nil || r == nil {
		return err
	}
	return deleteRow(tx, *r)
}

// RepositoryNotEmpty reports whether images keep a repository from its deletion.
func RepositoryNotEmpty(err error) bool {
	var f *fault
	return errors.As(err, &f) && f.code == "RepositoryNotEmptyException"
}
