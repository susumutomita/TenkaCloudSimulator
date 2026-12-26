package aws

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestLocalSupplyChainS3FollowsPutsWithTheRightsOfThePrincipal(t *testing.T) {
	state, s3 := s3TestState(t)
	if _, err := NewIAMRoleStore(state.Database()); err != nil {
		t.Fatal(err)
	}
	author := func(principal string) catalog.SupplyChainAuthor {
		return catalog.SupplyChainAuthor{Principal: principal}
	}
	put := func(key, data string) {
		t.Helper()
		if _, err := s3.Put("versions-test", key, "text/csv", []byte(data), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	tx := func(run func(*sql.Tx) error) error {
		t.Helper()
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := run(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	refused := func(err error) bool { var r *catalog.ObjectRefusal; return errors.As(err, &r) }
	next := func(principal, region string, after int64) (key string, at int64, err error) {
		err = tx(func(tx *sql.Tx) (err error) {
			key, at, err = LocalSupplyChainS3.Next(t.Context(), tx, author(principal), region, "versions-test", "in/", after)
			return err
		})
		return key, at, err
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::versions-test"},` +
		`{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::versions-test/in/*"},{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/out/*"}]}`
	if _, err := state.Database().Exec("INSERT INTO identity_policies(name,document) VALUES('ana',?),('ben',?)", policy, strings.ReplaceAll(policy, "versions-test", "other-files")); err != nil {
		t.Fatal(err)
	}

	put("in/old.csv", "old")
	var start int64
	if err := tx(func(tx *sql.Tx) (err error) { start, err = LocalSupplyChainS3.Latest(t.Context(), tx); return err }); err != nil {
		t.Fatal(err)
	}
	if key, at, err := next("ana", "us-east-1", start-1); err != nil || key != "in/old.csv" || at != start {
		t.Fatal(key, at, err)
	}
	if key, at, err := next("ana", "us-east-1", start); err != nil || key != "" || at != start {
		t.Fatal(key, at, err)
	}
	// A folder marker and a neighbouring prefix are no new files. An overwrite is.
	put("in/", "")
	put("inside.csv", "x")
	put("in/b.csv", "b")
	put("in/old.csv", "new")
	key, at, err := next("ana", "us-east-1", start)
	if err != nil || key != "in/b.csv" {
		t.Fatal(key, err)
	}
	if key, at, err = next("ana", "us-east-1", at); err != nil || key != "in/old.csv" {
		t.Fatal(key, err)
	}
	// Objects of other prefixes move the position too.
	put("elsewhere.csv", "x")
	if key, end, err := next("ana", "us-east-1", at); err != nil || key != "" || end != at+1 {
		t.Fatal(key, end, at, err)
	}
	if key, _, err := next("ana", "ap-northeast-1", start); err != nil || key != "" {
		t.Fatal("a bucket of another Region was read", key, err)
	}
	for _, principal := range []string{"ben", "nobody"} {
		if _, _, err := next(principal, "us-east-1", start); !refused(err) {
			t.Fatal(principal, err)
		}
	}

	if err := tx(func(tx *sql.Tx) error {
		keys, err := LocalSupplyChainS3.Keys(t.Context(), tx, author("ana"), "us-east-1", "versions-test", "in/", 10)
		if err != nil || !slices.Equal(keys, []string{"in/b.csv", "in/old.csv"}) {
			t.Error(keys, err)
		}
		if _, err := LocalSupplyChainS3.Keys(t.Context(), tx, author("ben"), "us-east-1", "versions-test", "in/", 10); !refused(err) {
			t.Error(err)
		}
		read := func(principal string, max int, keys ...string) (string, error) {
			files, err := LocalSupplyChainS3.Read(t.Context(), tx, author(principal), "us-east-1", "versions-test", keys, max)
			text := ""
			for _, file := range files {
				text += file.Key + "=" + string(file.Data) + " "
			}
			return text, err
		}
		if text, err := read("ana", 4, "in/b.csv", "in/old.csv"); err != nil || text != "in/b.csv=b in/old.csv=new " {
			t.Error(text, err)
		}
		if _, err := read("ana", 3, "in/b.csv", "in/old.csv"); !refused(err) {
			t.Error("the limit is not for all files together", err)
		}
		for key, principal := range map[string]string{"inside.csv": "ana", "in/b.csv": "ben", "in/gone.csv": "ana"} {
			if _, err := read(principal, 10, "in/old.csv", key); !refused(err) {
				t.Error(key, err)
			}
		}
		for region, bucket := range map[string]string{"us-east-1": "no-such-bucket", "ap-northeast-1": "versions-test"} {
			if err := LocalSupplyChainS3.Bucket(t.Context(), tx, region, bucket); !refused(err) {
				t.Error(region, bucket, err)
			}
		}
		if err := LocalSupplyChainS3.Bucket(t.Context(), tx, "us-east-1", "versions-test"); err != nil {
			t.Error(err)
		}
		if err := LocalSupplyChainS3.Write(t.Context(), tx, author("ana"), "us-east-1", "versions-test", "in/no.csv", "text/csv", nil); !refused(err) {
			t.Error(err)
		}
		if err := LocalSupplyChainS3.Write(t.Context(), tx, author("ana"), "us-east-1", "versions-test", "out/flow.csv", "text/csv", []byte("id\n")); err != nil {
			t.Error(err)
		}
		return LocalSupplyChainS3.Write(t.Context(), tx, author(core.Administrator), "us-east-1", "versions-test", "any.csv", "text/csv", []byte("id\n"))
	}); err != nil {
		t.Fatal(err)
	}
	if object, err := s3.Get("versions-test", "out/flow.csv", ""); err != nil || string(object.Data) != "id\n" {
		t.Fatal(err)
	}
}

// The rights of a flow go with the role that wrote it, not with its name.
func TestLocalSupplyChainS3TellsARoleFromItsSuccessor(t *testing.T) {
	state, _ := s3TestState(t)
	if _, err := NewIAMRoleStore(state.Database()); err != nil {
		t.Fatal(err)
	}
	if _, err := state.Database().Exec(`INSERT INTO identity_policies(name,document) VALUES('writer','{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}');
		INSERT INTO aws_iam_roles(name,role_id,trust,created,description,duration,deleted) VALUES('writer','AROA0000000000000001','{}','','',3600,0)`); err != nil {
		t.Fatal(err)
	}
	author := func(ctx context.Context) (author catalog.SupplyChainAuthor, allowed bool) {
		t.Helper()
		tx, err := state.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if author, err = LocalSupplyChainS3.Author(ctx, tx, "writer"); err != nil {
			t.Fatal(err)
		}
		_, err = LocalSupplyChainS3.Keys(ctx, tx, author, "us-east-1", "versions-test", "", 1)
		var refused *catalog.ObjectRefusal
		if err != nil && !errors.As(err, &refused) {
			t.Fatal(err)
		}
		return author, err == nil
	}
	session := context.WithValue(t.Context(), sdkIdentityContextKey{}, SDKIdentity{Principal: "writer", UserID: "AROA0000000000000001:session"})
	for _, ctx := range []context.Context{t.Context(), session} {
		if got, allowed := author(ctx); got.Role != "AROA0000000000000001" || !allowed {
			t.Fatal(got, allowed)
		}
	}
	if _, err := state.Database().Exec("UPDATE aws_iam_roles SET role_id='AROA0000000000000002'"); err != nil {
		t.Fatal(err)
	}
	if got, allowed := author(session); got.Role != "AROA0000000000000001" || allowed {
		t.Fatal("a session of the old role acts as the new one", got, allowed)
	}
	if got, allowed := author(t.Context()); got.Role != "AROA0000000000000002" || !allowed {
		t.Fatal(got, allowed)
	}
}
