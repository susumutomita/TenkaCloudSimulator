package aws

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestCloudControlParameterUsesTheNativeStore(t *testing.T) {
	host, err := core.New(filepath.Join(t.TempDir(), "control.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	db := host.Database()
	ssm, err := NewParameterStore(db)
	if err != nil {
		t.Fatal(err)
	}
	stacks, err := NewStackStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const region = "us-east-1"
	const name = "/params/local"
	apply := func(op, id, body string) error {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err = applyControlParameter(ctx, tx, region, op, id, body, time.Now()); err != nil {
			return err
		}
		return tx.Commit()
	}
	code := func(got error, expected string) {
		t.Helper()
		var e cloudControlError
		if !errors.As(got, &e) || e.code != expected {
			t.Fatalf("want %s, got %v", expected, got)
		}
	}
	check := func(value string, version int64) {
		t.Helper()
		p, err := ssm.Get(region, name)
		if err != nil || p.Value != value || p.Version != version {
			t.Fatalf("native SSM parameter: %+v, %v", p, err)
		}
		var public map[string]string
		if err = json.Unmarshal([]byte(p.cloudControlProperties()), &public); err != nil {
			t.Fatal(err)
		}
		if public["Arn"] != p.ARN || public["Value"] != value || public["Name"] != name || public["Type"] != "String" || public["DataType"] != "text" || len(public) != 5 {
			t.Fatal(public)
		}
	}
	initial := `{"Name":"/params/local","Type":"String","Value":"one","Description":"write-only"}`
	if err = apply("CREATE", name, initial); err != nil {
		t.Fatal(err)
	}
	check("one", 1)
	code(apply("CREATE", name, initial), "AlreadyExistsException")
	code(apply("UPDATE", name, `[{"op":"replace","path":"/Value","value":"uncommitted"},{"op":"test","path":"/Value","value":"absent"}]`), "InvalidRequestException")
	check("one", 1)
	if err = apply("UPDATE", name, `[{"op":"test","path":"/Value","value":"one"},{"op":"replace","path":"/Value","value":"two"},{"op":"test","path":"/Value","value":"two"}]`); err != nil {
		t.Fatal(err)
	}
	check("two", 2)
	if err = apply("UPDATE", name, `[{"op":"test","path":"/Value","value":"two"}]`); err != nil {
		t.Fatal(err)
	}
	check("two", 2)
	if _, err = ssm.Put(region, name, "String", "updated via SSM", nil, true); err != nil {
		t.Fatal(err)
	}
	if err = apply("UPDATE", name, `[{"op":"test","path":"/Value","value":"updated via SSM"},{"op":"add","path":"/Value","value":"from control"}]`); err != nil {
		t.Fatal(err)
	}
	check("from control", 4)
	if err = apply("DELETE", name, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = ssm.Get(region, name); err == nil {
		t.Fatal("deleted parameter remained in native SSM")
	}
	code(apply("DELETE", name, ""), "ResourceNotFoundException")

	const stackName = "/params/stack"
	template := `{"Resources":{"Setting":{"Type":"AWS::SSM::Parameter","Properties":{"Name":"/params/stack","Type":"String","Value":"original"}}}}`
	record, err := compileStack(region, "parameter-owner", template, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	code(apply("DELETE", stackName, ""), "ResourceConflictException")
	code(apply("UPDATE", stackName, `[{"op":"replace","path":"/Value","value":"other"}]`), "ResourceConflictException")
	p, err := ssm.Get(region, stackName)
	if err != nil || p.Value != "original" || p.Version != 1 {
		t.Fatalf("stack-owned parameter changed: %+v, %v", p, err)
	}
}

func TestCloudControlParameterShapes(t *testing.T) {
	for _, name := range []string{"/demo/name", `{"Name":"/demo/name"}`} {
		got, err := cloudControlIdentifier(name)
		if err != nil || got != "/demo/name" {
			t.Fatalf("identifier %q returned %q, %v", name, got, err)
		}
	}
	for _, name := range []string{`{"Name":"/first","Name":"/second"}`, `{"Name":"/a","Value":"excess"}`, "/aws/managed", "{}"} {
		if _, err := cloudControlIdentifier(name); err == nil {
			t.Errorf("accepted identifier %s", name)
		}
	}
	for _, doc := range []string{
		`{"Name":"a","Type":"String","Value":"a","value":"case"}`,
		`{"Name":"a","Type":"String","Value":"a","Value":"duplicate"}`,
		`{"Name":"a","Type":"String","Value":"\ud800"}`,
		`{"Name":"a","Type":"String","Value":""}`,
		`{"Name":"a","Type":"SecureString","Value":"secret"}`,
		`{"Name":"a","Type":"String","Value":"v","Tags":{"k":"v"}}`,
		`{"Name":"a","Type":"String","Value":"v","Tier":"Advanced"}`,
	} {
		if _, err := cloudControlDesiredParameter(doc); err == nil {
			t.Errorf("accepted invalid model %q", doc)
		}
	}
	for _, patch := range []string{
		`[{"op":"replace","path":"/Name","value":"new"}]`,
		`[{"op":"remove","path":"/Value"}]`, `[]`,
		`[{"op":"replace","path":"/Value","value":null}]`,
		`[{"op":"test","path":"/Description","value":"write-only"}]`,
		"[" + strings.Repeat(`{"op":"test","path":"/Value","value":"x"},`, 32) + `{"op":"test","path":"/Value","value":"x"}]`,
	} {
		if _, err := cloudControlPatch(patch); err == nil {
			t.Errorf("accepted invalid patch %q", patch)
		}
	}
}

func TestCloudControlNativeParameterWriteHonorsCancelledContext(t *testing.T) {
	host, err := core.New(filepath.Join(t.TempDir(), "cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	ssm, err := NewParameterStore(host.Database())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ssm.PutContext(ctx, "us-east-1", "/cancel", "String", "unused", nil, false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var count int
	if err := host.Database().QueryRow("SELECT count(*) FROM aws_ssm_parameters").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("cancelled parameter was stored")
	}
}
