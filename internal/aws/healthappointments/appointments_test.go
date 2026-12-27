package healthappointments

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func TestHealthAppointmentAtomicity(t *testing.T) {
	team, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer team.Close()
	db := team.Database()
	exec := func(stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE aws_catalog_resources(service TEXT,region TEXT,kind TEXT,parent TEXT,id TEXT,arn TEXT UNIQUE);
 INSERT INTO aws_catalog_resources VALUES('connecthealth','us-east-1','domain','','dom-12345678901234567','test-domain')`)
	store, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := provider.WithActor(t.Context(), provider.Actor{CredentialIdentity: "simulator-admin", ExerciseIdentity: "simulator-admin", CredentialRole: provider.CredentialOperator})
	start := Request{Operation: "StartPractice", Region: "us-east-1", DomainID: "dom-12345678901234567", Fixture: "TrainingDay"}
	if _, err := store.Run(t.Context(), start); !errors.Is(err, ErrDenied) {
		t.Fatal(err)
	}
	run := func(r Request) schedule {
		t.Helper()
		got, err := store.Run(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return got.(schedule)
	}
	initial := run(start)
	get := Request{Operation: "GetPractice", Region: start.Region, DomainID: start.DomainID}
	book := Request{Operation: "RecordInteraction", Region: start.Region, DomainID: start.DomainID, Revision: initial.Revision, Visitor: "Visitor1", Action: "Book", Slot: "09:00"}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	expired, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer stop()
	for _, c := range []context.Context{canceled, expired} {
		if _, err := store.Run(c, book); !errors.Is(err, c.Err()) {
			t.Fatalf("got %v, want %v", err, c.Err())
		}
	}
	exec(`CREATE TRIGGER interrupt AFTER UPDATE ON aws_health_appointment_practice BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
	if _, err := store.Run(ctx, book); err == nil {
		t.Fatal("update should fail")
	}
	exec("DROP TRIGGER interrupt")
	if got := run(get); !reflect.DeepEqual(got, initial) {
		t.Fatalf("partial update: %+v", got)
	}

	// Two operators read the same day and attempt the same slot for different visitors.
	results := make(chan error, 2)
	for _, visitor := range []string{"Visitor1", "Visitor2"} {
		go func() {
			request := book
			request.Visitor = visitor
			_, err := store.Run(ctx, request)
			results <- err
		}()
	}
	a, b := <-results, <-results
	if !(a == nil && b == ErrConflict || a == ErrConflict && b == nil) {
		t.Fatalf("concurrent booking: %v, %v", a, b)
	}
	got := run(get)
	if got.Revision == initial.Revision || len(got.Appointments) != 1 || len(got.Interactions) != 1 || got.Interactions[0].Visitor != got.Appointments[0].Visitor || got.Appointments[0].Slot != "09:00" {
		t.Fatalf("inconsistent result: %+v", got)
	}
	exec("DELETE FROM aws_catalog_resources")
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_health_appointment_practice").Scan(&n); err != nil || n != 0 {
		t.Fatalf("remaining practice rows %d, %v", n, err)
	}
}
