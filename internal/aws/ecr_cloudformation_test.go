package aws

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestECRStack(t *testing.T) {
	const region = "us-east-1"
	const arn = "arn:aws:ecr:us-east-1:000000000000:repository/team/app"
	const template = `Resources:
  App:
    Type: AWS::ECR::Repository
    Properties:
      RepositoryName: team/app
      Tags: [{Key: team, Value: dev}]
  Scratch:
    Type: AWS::ECR::Repository
    Properties: {EmptyOnDelete: true}
Outputs:
  Name: {Value: !Ref App}
  ARN: {Value: !GetAtt App.Arn}
  URI: {Value: !GetAtt App.RepositoryUri}
  Generated: {Value: !Ref Scratch}
`
	for _, prop := range []string{"LifecyclePolicy: {}", "EmptyOnDelete: sometimes", "ImageScanningConfiguration: {Other: true}"} {
		if _, err := compileStack(region, "invalid", strings.Replace(template, "EmptyOnDelete: true", prop, 1), nil, ""); err == nil {
			t.Fatal("accepted", prop)
		}
	}
	g := ssmValueGateway(t)
	db := g.Store.Database()
	engine, err := catalog.New(db, catalog.Config{Regions: Regions, Account: stackRepositoryAccount,
		DefaultPrincipal: core.Administrator, Authorize: g.Identities.DecisionContext}, catalog.Services())
	if err != nil {
		t.Fatal(err)
	}
	record, err := compileStack(region, "images", template, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	out := record.Outputs
	if out["Name"] != "team/app" || out["ARN"] != arn || out["URI"] != "000000000000.dkr.ecr.us-east-1.amazonaws.com/team/app" || !strings.HasPrefix(out["Generated"], "images-scratch-") {
		t.Fatal(out)
	}
	denied := errors.New("denied")
	deny := func(want string) func(string, string) error {
		return func(action, resource string) error {
			if action == want && resource == arn {
				return denied
			}
			return nil
		}
	}
	for _, action := range []string{"ecr:CreateRepository", "ecr:TagResource"} {
		if err := g.Stacks.createChecked(record, deny(action)); !errors.Is(err, denied) {
			t.Fatal(action, err)
		}
	}
	if err := g.Stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	if err := g.Stacks.deleteChecked(region, record.ID, func(r StackRecord) error {
		return stackResourcePermissions(r, true, deny("ecr:DeleteRepository"))
	}); !errors.Is(err, denied) {
		t.Fatal("delete permission", err)
	}
	// The second repository conflicts after the first was written.
	fail, err := compileStack(region, "conflict", `Resources:
  First: {Type: AWS::ECR::Repository, Properties: {RepositoryName: temporary}}
  Last: {Type: AWS::ECR::Repository, DependsOn: First, Properties: {RepositoryName: team/app}}`, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Stacks.Create(fail); err == nil || !strings.Contains(err.Error(), "already belongs") {
		t.Fatal("expected ownership conflict", err)
	}
	counts := func(repos, images int) {
		t.Helper()
		var resources, claims, manifests int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM aws_catalog_resources WHERE service='ecr'),
			(SELECT count(*) FROM aws_cfn_ownership), (SELECT count(*) FROM aws_ecr_images)`).Scan(&resources, &claims, &manifests); err != nil || resources != repos || claims != repos || manifests != images {
			t.Fatal(resources, claims, manifests, err)
		}
	}
	counts(2, 0)
	push := func(name string) {
		t.Helper()
		req := httptest.NewRequest("PUT", "/v2/"+name+"/manifests/v1", strings.NewReader(`{"schemaVersion":2,"manifests":[]}`))
		req.Header.Set("Content-Type", "application/vnd.oci.image.index.v1+json")
		w := httptest.NewRecorder()
		engine.ServeRegistry(w, req, region)
		if w.Code != 201 {
			t.Fatal(w.Code, w.Body)
		}
	}
	push(out["Name"])
	push(out["Generated"])
	if err = g.Stacks.Delete(region, record.ID); err == nil || !strings.Contains(err.Error(), "still contains images") {
		t.Fatal("nonempty repository", err)
	}
	counts(2, 2)
	if _, err = db.Exec("DELETE FROM aws_ecr_images WHERE repository=?", arn); err != nil {
		t.Fatal(err)
	}
	if err = g.Stacks.Delete(region, record.ID); err != nil {
		t.Fatal(err)
	}
	counts(0, 0)

	// Stopping a running machine cannot be rolled back with the SQL transaction.
	network, err := compileStack(region, "running", networkTemplate(t), map[string]string{"NamePrefix": "tc-hello-team"}, "")
	if err != nil {
		t.Fatal(err)
	}
	network.Resources = append(network.Resources, StackResource{
		Type: stackRepository, LogicalID: "Repo", PhysicalID: "team/app", Properties: map[string]any{"RepositoryName": "team/app"},
	}, fixturePlacedStackInstance(network))
	attempt := &fixtureStackInstanceAttempt{started: make(chan struct{}), release: make(chan struct{})}
	close(attempt.release)
	if err = g.Stacks.ConfigureInstanceRuntime(fixtureStackInstanceRuntime{attempt}); err != nil {
		t.Fatal(err)
	}
	if err = g.Stacks.Create(network); err != nil {
		t.Fatal(err)
	}
	push("team/app")
	if err = g.Stacks.Delete(region, network.ID); err == nil || !strings.Contains(err.Error(), "still contains images") || attempt.sealed.Load() {
		t.Fatal("nonempty repository must prevent VM shutdown", err, attempt.sealed.Load())
	}
	if _, err = db.Exec("DELETE FROM aws_ecr_images WHERE repository=?", arn); err != nil {
		t.Fatal(err)
	}
	if err = g.Stacks.Delete(region, network.ID); err != nil || !attempt.sealed.Load() {
		t.Fatal("empty repository should permit VM shutdown", err)
	}
	counts(0, 0)
	if err = g.Store.ForeignKeyCheck(); err != nil {
		t.Fatal(err)
	}
}
