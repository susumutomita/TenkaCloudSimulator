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

// DeleteStackRepository deletes the repository of a stack, with its images only
// when the stack said so. A call of the API may have deleted it before.
func DeleteStackRepository(tx *sql.Tx, region, name, account, sequence string, empty bool) error {
	r, err := find(tx, ecrModel, region, "repository", "", name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// The ARN is reused if a caller deletes and recreates the same name.
	if strconv.FormatInt(r.Seq, 10) != sequence {
		return errors.New("the repository has been replaced outside the stack")
	}
	if err = ecrRepositoryEmpty(tx, r.ARN, name, account, empty); err != nil {
		return err
	}
	return deleteRow(tx, r)
}

// RepositoryNotEmpty reports whether images keep a repository from its deletion.
func RepositoryNotEmpty(err error) bool {
	var f *fault
	return errors.As(err, &f) && f.code == "RepositoryNotEmptyException"
}
