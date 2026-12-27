// Package healthappointments models a single synthetic training day per
// Connect Health domain. It accepts a closed set of scheduling requests. No
// clinical service, speech processing, or external booking system is involved.
package healthappointments

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

var (
	ErrDenied   = errors.New("select the local operator account")
	ErrInvalid  = errors.New("invalid appointment practice request")
	ErrMissing  = errors.New("domain or practice not found")
	ErrConflict = errors.New("the schedule has changed or the requested action is unavailable")
	version     = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

const (
	none         = "none"
	historyLimit = 20
)

// One row is one training day. The two columns enforce one booking per
// visitor and the final CHECK prevents both visitors using the same slot.
const schema = `CREATE TABLE IF NOT EXISTS aws_health_appointment_practice (
 domain TEXT PRIMARY KEY NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 revision TEXT NOT NULL,
 first_slot TEXT NOT NULL CHECK(first_slot IN ('none','09:00','10:00','11:00')),
 second_slot TEXT NOT NULL CHECK(second_slot IN ('none','09:00','10:00','11:00')),
 interactions TEXT NOT NULL CHECK(length(interactions)<=4096),
 CHECK(first_slot='none' OR first_slot<>second_slot)
)`

type Store struct{ db *sql.DB }

func Open(db *sql.DB) (*Store, error) {
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	return &Store{db}, nil
}

func Operator(ctx context.Context) bool {
	actor, ok := provider.ActorFromContext(ctx)
	return ok && actor.CredentialRole == provider.CredentialOperator &&
		actor.CredentialIdentity == "simulator-admin" && actor.ExerciseIdentity == actor.CredentialIdentity
}

type Request struct {
	Operation, Region, DomainID, Fixture, Revision, Visitor, Action, Slot string
}

type domain struct {
	ID      string `json:"domainId"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

type appointment struct {
	Visitor string `json:"visitor"`
	Slot    string `json:"slot"`
}

type interaction struct {
	Visitor      string `json:"visitor"`
	Action       string `json:"action"`
	PreviousSlot string `json:"previousSlot"`
	Slot         string `json:"slot"`
	Outcome      string `json:"outcome"`
}

type schedule struct {
	Revision     string        `json:"revision"`
	Appointments []appointment `json:"appointments"`
	Interactions []interaction `json:"interactions"`
}

type day struct {
	slots    [2]string
	history  []interaction
	revision string
}

func (d *day) view() schedule {
	result := schedule{d.revision, []appointment{}, d.history}
	for i, visitor := range []string{"Visitor1", "Visitor2"} {
		if slot := d.slots[i]; slot != none {
			result.Appointments = append(result.Appointments, appointment{visitor, slot})
		}
	}
	return result
}

func (r Request) valid() bool {
	if r.Region != "us-east-1" && r.Region != "us-west-2" {
		return false
	}
	switch r.Operation {
	case "ListDomains":
		return r.DomainID == ""
	case "StartPractice":
		return r.Fixture == "TrainingDay"
	case "GetPractice":
		return true
	case "EndPractice":
		return version.MatchString(r.Revision)
	case "RecordInteraction":
		if !version.MatchString(r.Revision) || (r.Visitor != "Visitor1" && r.Visitor != "Visitor2") {
			return false
		}
		switch r.Action {
		case "Book", "Reschedule":
			return r.Slot == "09:00" || r.Slot == "10:00" || r.Slot == "11:00"
		case "Lookup", "RequestInterpreter", "Cancel":
			return r.Slot == none
		}
	}
	return false
}

// record only runs after the request's fixed vocabulary has been checked.
// A request needing special assistance records a local handoff decision.
// It never dispatches a message or changes the visitor's appointment.
func (d *day) record(r Request) error {
	i := 0
	if r.Visitor == "Visitor2" {
		i = 1
	}
	current := d.slots[i]
	item := interaction{Visitor: r.Visitor, Action: r.Action, PreviousSlot: current, Slot: current}
	switch r.Action {
	case "Lookup":
		item.Outcome = "Found"
		if current == none {
			item.Outcome = "NotBooked"
		}
	case "RequestInterpreter":
		item.Outcome = "NeedsStaff"
	case "Book", "Reschedule":
		if (r.Action == "Book") != (current == none) || current == r.Slot || d.slots[1-i] == r.Slot {
			return ErrConflict
		}
		item.Slot, item.Outcome = r.Slot, "Booked"
		if r.Action == "Reschedule" {
			item.Outcome = "Rescheduled"
		}
	case "Cancel":
		if current == none {
			return ErrConflict
		}
		item.Slot, item.Outcome = none, "Cancelled"
	default:
		return ErrInvalid
	}
	d.slots[i] = item.Slot
	d.history = append([]interaction{item}, d.history[:min(len(d.history), historyLimit-1)]...)
	d.revision = rand.Text()
	return nil
}

func listDomains(ctx context.Context, tx *sql.Tx, region string) (any, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.id,d.name,p.domain IS NOT NULL
        FROM aws_catalog_resources d LEFT JOIN aws_health_appointment_practice p ON p.domain=d.arn
        WHERE d.service='connecthealth' AND d.region=? AND d.kind='domain' AND d.parent=''
        ORDER BY d.seq`, region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	domains := []domain{}
	for rows.Next() {
		var d domain
		if err := rows.Scan(&d.ID, &d.Name, &d.Enabled); err != nil {
			return nil, err
		}
		domains = append(domains, d)
	}
	return map[string]any{"domains": domains}, rows.Err()
}

// Run uses the team's existing immediate SQLite transaction for the domain
// lookup, revision check and schedule update, including interaction history.
func (s *Store) Run(ctx context.Context, r Request) (any, error) {
	if !Operator(ctx) {
		return nil, ErrDenied
	}
	if !r.valid() {
		return nil, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := r.apply(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func (r Request) apply(ctx context.Context, tx *sql.Tx) (any, error) {
	if r.Operation == "ListDomains" {
		return listDomains(ctx, tx, r.Region)
	}
	var arn string
	if err := tx.QueryRowContext(ctx, `SELECT arn FROM aws_catalog_resources
        WHERE service='connecthealth' AND region=? AND kind='domain' AND parent='' AND id=?`, r.Region, r.DomainID).Scan(&arn); err != nil {
		return nil, err
	}
	if r.Operation == "StartPractice" {
		d := day{[2]string{none, none}, []interaction{}, rand.Text()}
		err := one(tx.ExecContext(ctx, `INSERT INTO aws_health_appointment_practice(domain,revision,first_slot,second_slot,interactions)
          VALUES(?,?,'none','none','[]') ON CONFLICT(domain) DO NOTHING`, arn, d.revision))
		return d.view(), err
	}
	var d day
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT revision,first_slot,second_slot,interactions
        FROM aws_health_appointment_practice WHERE domain=?`, arn).Scan(&d.revision, &d.slots[0], &d.slots[1], &raw); err != nil {
		return nil, err
	}
	if r.Operation != "GetPractice" && d.revision != r.Revision {
		return nil, ErrConflict
	}
	if r.Operation == "EndPractice" {
		return nil, one(tx.ExecContext(ctx, "DELETE FROM aws_health_appointment_practice WHERE domain=? AND revision=?", arn, r.Revision))
	}
	if err := json.Unmarshal([]byte(raw), &d.history); err != nil {
		return nil, err
	}
	if r.Operation == "GetPractice" {
		return d.view(), nil
	}
	if err := d.record(r); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(d.history)
	if err != nil {
		return nil, err
	}
	err = one(tx.ExecContext(ctx, `UPDATE aws_health_appointment_practice SET revision=?,first_slot=?,second_slot=?,interactions=?
        WHERE domain=? AND revision=?`, d.revision, d.slots[0], d.slots[1], string(encoded), arn, r.Revision))
	return d.view(), err
}

func one(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}
