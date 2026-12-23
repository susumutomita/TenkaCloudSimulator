package aws

import (
	"context"
	"errors"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestMedicalImagingBridgeResolvesTrustedRoles(t *testing.T) {
	state, _ := s3TestState(t)
	ctx := context.Background()
	roles, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	trust := func(service string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"` + service + `"}}]}`
	}
	for name, service := range map[string]string{"imaging": "medical-imaging.amazonaws.com", "imaging-bare": "medical-imaging.amazonaws.com", "glue-role": "glue.amazonaws.com"} {
		if _, err := roles.Create(ctx, name, trust(service), "", 3600); err != nil {
			t.Fatal(err)
		}
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket","s3:GetObject"],"Resource":["arn:aws:s3:::in","arn:aws:s3:::in/*"]}]}`
	if err := roles.PutPolicy(ctx, "imaging", "s3", policy); err != nil {
		t.Fatal(err)
	}
	tx, err := state.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := LocalMedicalImagingS3
	allow, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/imaging")
	if err != nil || !allow("s3:GetObject", "arn:aws:s3:::in/a") || allow("s3:PutObject", "arn:aws:s3:::in/a") {
		t.Fatalf("policy evaluation: %v", err)
	}
	bare, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/imaging-bare")
	if err != nil || bare("s3:ListBucket", "arn:aws:s3:::in") {
		t.Fatalf("a role without a policy is allowed nothing: %v", err)
	}
	for _, arn := range []string{"arn:aws:iam::000000000000:role/glue-role", "arn:aws:iam::000000000000:role/absent",
		"arn:aws:iam::111111111111:role/imaging", "arn:aws:iam::000000000000:role/bad name"} {
		if _, err := b.Role(ctx, tx, arn); !errors.Is(err, catalog.ErrMedicalImagingRole) {
			t.Fatalf("%s: %v", arn, err)
		}
	}
	if _, err := tx.Exec("UPDATE identity_policies SET document='{' WHERE name='imaging'"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/imaging"); err == nil || errors.Is(err, catalog.ErrMedicalImagingRole) {
		t.Fatalf("a damaged policy is a fault, not a refusal: %v", err)
	}
}

func TestMedicalImagingBridgeListsAndWritesInOneTransaction(t *testing.T) {
	state, s3 := s3TestState(t)
	ctx := context.Background()
	for bucket, region := range map[string]string{"in": "us-east-1", "out": "us-east-1", "west": "us-west-2"} {
		if err := s3.Create(bucket, region); err != nil {
			t.Fatal(err)
		}
	}
	for key, data := range map[string]string{"dicom/a.dcm": "alpha", "dicom/b.dcm": "bravo", "other": "x", "合成/a.dcm": "charlie"} {
		if _, err := s3.Put("in", key, "application/dicom", []byte(data), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := state.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	b := LocalMedicalImagingS3
	if err := b.Bucket(ctx, tx, "in", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ bucket, region string }{{"absent", "us-east-1"}, {"west", "us-east-1"}} {
		if err := b.Bucket(ctx, tx, c.bucket, c.region); !errors.Is(err, catalog.ErrMedicalImagingBucket) {
			t.Fatalf("%v: %v", c, err)
		}
	}
	listed, err := b.List(ctx, tx, "in", "dicom/", 1)
	if err != nil || len(listed) != 2 || listed[0].Key != "dicom/a.dcm" || string(listed[1].Data) != "bravo" {
		t.Fatalf("list %v %v", listed, err)
	}
	if listed, err = b.List(ctx, tx, "in", "合成/", 1); err != nil || len(listed) != 1 || string(listed[0].Data) != "charlie" {
		t.Fatalf("list under a prefix outside ASCII %v %v", listed, err)
	}
	if err := b.Write(ctx, tx, "out", "job/manifest.json", "application/json", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := b.Write(ctx, tx, "out", string([]byte{0}), "application/json", []byte("{}")); !errors.Is(err, catalog.ErrMedicalImagingStorage) {
		t.Fatalf("an unreadable key: %v", err)
	}
	// A full store refuses the output; the job reports it instead of failing the request.
	full := make([]byte, core.MaxObjectBytes)
	err = nil
	for i := 0; i < core.MaxStoredBytes/core.MaxObjectBytes+1 && err == nil; i++ {
		err = b.Write(ctx, tx, "out", "fill"+string(rune('a'+i)), "application/octet-stream", full)
	}
	if !errors.Is(err, catalog.ErrMedicalImagingStorage) {
		t.Fatalf("full store: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Get("out", "job/manifest.json", ""); err == nil {
		t.Fatal("a rolled back job left an object")
	}
	// A closed transaction is a fault for every call.
	if _, err := b.List(ctx, tx, "in", "", 1); err == nil {
		t.Fatal("list on a closed transaction")
	}
	if err := b.Bucket(ctx, tx, "in", "us-east-1"); err == nil || errors.Is(err, catalog.ErrMedicalImagingBucket) {
		t.Fatal("bucket on a closed transaction")
	}
	if err := b.Write(ctx, tx, "out", "late", "application/json", []byte("{}")); err == nil || errors.Is(err, catalog.ErrMedicalImagingStorage) {
		t.Fatal("write on a closed transaction")
	}
	if _, err := b.Role(ctx, tx, "arn:aws:iam::000000000000:role/imaging"); err == nil {
		t.Fatal("role on a closed transaction")
	}
}
