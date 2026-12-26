package queue

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Account is a storage account in a transaction of the ARM catalog, which
// creates and deletes the accounts besides the one of the configuration. The
// catalog and the Queue service show the same queues.
type Account struct {
	tx   *sql.Tx
	name string
}

// Queue is what the ARM catalog shows of a queue.
type Queue struct {
	Name     string
	Messages int64
}

func OpenAccount(tx *sql.Tx, name string) Account { return Account{tx, name} }

// scoped is the stored name of a queue of an account other than the one of
// the configuration. A queue name has no "/", so the names cannot meet.
func scoped(account, name string) string { return account + "/" + name }

func (a Account) stored(name string) (string, error) {
	if len(name) > 63 || !queueName.MatchString(name) || strings.Contains(name, "--") {
		return "", problem(400, "InvalidResourceName")
	}
	return scoped(a.name, name), nil
}

// Queue returns a queue and whether there is one.
func (a Account) Queue(name string) (Queue, bool, error) {
	stored, err := a.stored(name)
	if err != nil {
		return Queue{}, false, err
	}
	err = queueExists(a.tx, stored)
	var missing *apiError
	if errors.As(err, &missing) {
		return Queue{}, false, nil
	}
	if err != nil {
		return Queue{}, false, err
	}
	q := Queue{Name: name}
	err = a.tx.QueryRow("SELECT count(*) FROM azure_queue_messages WHERE queue=? AND expires>?", stored, time.Now().Unix()).Scan(&q.Messages)
	return q, true, err
}

// Queues lists names in their order.
func (a Account) Queues(prefix, after string, limit int) ([]string, error) {
	start := len(a.name) + 1
	rows, err := a.tx.Query("SELECT substr(name,?) FROM azure_queues WHERE substr(name,1,?)=? AND name>? AND substr(name,?,length(?))=? ORDER BY name LIMIT ?",
		start+1, start, scoped(a.name, ""), scoped(a.name, after), start+1, prefix, prefix, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// PutQueue creates a queue if there is none.
func (a Account) PutQueue(name string) error {
	stored, err := a.stored(name)
	if err == nil {
		_, err = createQueue(a.tx, stored)
	}
	return err
}

// DeleteQueue removes a queue with its messages.
func (a Account) DeleteQueue(name string) error {
	stored, err := a.stored(name)
	if err != nil {
		return err
	}
	return deleteQueue(a.tx, stored)
}

// Delete removes every queue of the account with its messages.
func (a Account) Delete() error {
	return checkedDelete(a.tx, "azure_queues", "substr(name,1,?)=?", len(a.name)+1, scoped(a.name, ""))
}
