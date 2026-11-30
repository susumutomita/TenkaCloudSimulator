package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const (
	ecrTestRegistry = "000000000000"
	ecrTestEast     = "us-east-1"
	ecrTestWest     = "us-west-2"
)

func ecrTagTestTarget(region, name string) ECRTagMutabilityTarget {
	return ECRTagMutabilityTarget{
		Region: region, RegistryID: ecrTestRegistry, RepositoryName: name,
		RepositoryARN: "arn:aws:ecr:" + region + ":" + ecrTestRegistry + ":repository/" + name,
	}
}

func ecrTagTestContext(ctx context.Context) context.Context {
	return provider.WithActor(ctx, provider.Actor{
		CredentialIdentity: core.Administrator, ExerciseIdentity: core.Administrator, CredentialRole: provider.CredentialOperator,
	})
}

func ecrTagTestEngine(t *testing.T) *harness {
	t.Helper()
	host, err := core.New(filepath.Join(t.TempDir(), "ecr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := host.Close(); err != nil {
			t.Error(err)
		}
	})
	ids := core.NewIdentities(host)
	cfg := Config{
		Regions: []string{ecrTestEast, ecrTestWest}, Account: ecrTestRegistry, DefaultPrincipal: core.Administrator,
		Authorize: ids.DecisionContext, AuthorizeSnapshot: ids.DecisionSnapshot,
		Now: func() time.Time { return time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) },
	}
	engine, err := New(host.Database(), cfg, []*Service{ecr})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, db: host.Database(), engine: engine}
}

func ecrTagTestEditor(t *testing.T, engine *Engine) *ECRTagMutabilityEditor {
	t.Helper()
	editor, err := engine.NewECRTagMutabilityEditor()
	if err != nil {
		t.Fatal(err)
	}
	return editor
}

// ecrTagNative uses the ordinary catalog JSON 1.1 operations with their
// signed-scope fixture, not the new helper or a replacement store.
func ecrTagNative(h *harness, region, op string, input map[string]any) reply {
	h.t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		h.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "AmazonEC2ContainerRegistry_V20150921."+op)
	sign(req, "ecr", region)
	return h.do(req)
}

func ecrTagCreate(h *harness, target ECRTagMutabilityTarget) map[string]any {
	h.t.Helper()
	r := ecrTagNative(h, target.Region, "CreateRepository", map[string]any{
		"registryId": target.RegistryID, "repositoryName": target.RepositoryName,
		"imageScanningConfiguration": map[string]any{"scanOnPush": true},
		"tags":                       []any{map[string]any{"Key": "App", "Value": "test"}},
	})
	expect(h.t, r, http.StatusOK, "")
	repo, ok := r.body["repository"].(map[string]any)
	if !ok || repo["repositoryArn"] != target.RepositoryARN || repo["imageTagMutability"] != "MUTABLE" {
		h.t.Fatalf("wrong native create result: %s", r.raw)
	}
	return repo
}

func ecrTagDescribe(h *harness, target ECRTagMutabilityTarget) reply {
	h.t.Helper()
	return ecrTagNative(h, target.Region, "DescribeRepositories", map[string]any{
		"registryId": target.RegistryID, "repositoryNames": []string{target.RepositoryName},
	})
}

func ecrTagNativeRepository(h *harness, target ECRTagMutabilityTarget) map[string]any {
	h.t.Helper()
	r := ecrTagDescribe(h, target)
	expect(h.t, r, http.StatusOK, "")
	items, ok := r.body["repositories"].([]any)
	if !ok || len(items) != 1 || r.header.Get("ETag") != "" || len(r.body) != 1 {
		h.t.Fatalf("unexpected native describe wire: %s", r.raw)
	}
	return items[0].(map[string]any)
}

func ecrTagDelete(h *harness, target ECRTagMutabilityTarget) {
	h.t.Helper()
	expect(h.t, ecrTagNative(h, target.Region, "DeleteRepository", map[string]any{
		"registryId": target.RegistryID, "repositoryName": target.RepositoryName,
	}), http.StatusOK, "")
	expect(h.t, ecrTagDescribe(h, target), http.StatusBadRequest, "RepositoryNotFoundException")
}

func ecrTagStored(h *harness, target ECRTagMutabilityTarget) row {
	h.t.Helper()
	r, err := findARN(h.db, "ecr", target.RepositoryARN)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

func ecrTagSelect(t *testing.T, editor *ECRTagMutabilityEditor, ctx context.Context, target ECRTagMutabilityTarget, mode string) ECRTagMutabilitySnapshot {
	t.Helper()
	view, err := editor.Select(ctx, target)
	if err != nil || view.Target != target || view.Mode != mode || !validECRTagRevision(view.Revision) {
		t.Fatalf("Select returned wrong state or revision: %s, %v", view.Mode, err)
	}
	return view
}

func ecrTagRefusal(t *testing.T, view ECRTagMutabilitySnapshot, err, want error) {
	t.Helper()
	if view != (ECRTagMutabilitySnapshot{}) || !errors.Is(err, want) {
		t.Fatalf("expected refusal %v with no receipt, got %v (receipt=%t)", want, err, view != (ECRTagMutabilitySnapshot{}))
	}
}

func TestECRTagMutabilityConditionalReadbackAndCleanup(t *testing.T) {
	h := ecrTagTestEngine(t)
	editor, ctx := ecrTagTestEditor(t, h.engine), ecrTagTestContext(t.Context())
	east, west := ecrTagTestTarget(ecrTestEast, "demo/shared"), ecrTagTestTarget(ecrTestWest, "demo/shared")
	ecrTagCreate(h, east)
	ecrTagCreate(h, west)
	old := ecrTagSelect(t, editor, ctx, east, "MUTABLE")
	other := ecrTagSelect(t, editor, ctx, west, "MUTABLE")
	if old.Revision == other.Revision {
		t.Fatal("same-name repositories shared a revision")
	}
	original := ecrTagStored(h, east)
	beforeWest := ecrTagStored(h, west)
	beforeWire := ecrTagNativeRepository(h, east)
	saved, err := editor.Update(ctx, east, old.Revision, "IMMUTABLE")
	if err != nil || saved.Target != east || saved.Mode != "IMMUTABLE" || saved.Revision == old.Revision {
		t.Fatalf("conditional save did not apply: %s, %v", saved.Mode, err)
	}
	if view := ecrTagSelect(t, editor, ctx, east, "IMMUTABLE"); view != saved {
		t.Fatal("committed receipt did not match the subsequent selected row")
	}
	after := ecrTagStored(h, east)
	want := original
	want.Document = maps.Clone(original.Document)
	want.Document["imageTagMutability"] = "IMMUTABLE"
	want.Generation++
	if !reflect.DeepEqual(after, want) || !reflect.DeepEqual(ecrTagStored(h, west), beforeWest) {
		t.Fatal("change did not preserve exact row identity, tags, other metadata and the other Region")
	}
	beforeWire["imageTagMutability"] = "IMMUTABLE"
	if actual := ecrTagNativeRepository(h, east); !reflect.DeepEqual(actual, beforeWire) {
		t.Fatalf("ordinary DescribeRepositories did not observe just the setting: %v", actual)
	}
	got, err := editor.Update(ctx, east, old.Revision, "MUTABLE")
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityStale)
	got, err = editor.Update(ctx, west, saved.Revision, "IMMUTABLE")
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityStale)
	otherEditor := ecrTagTestEditor(t, h.engine)
	got, err = otherEditor.Update(ctx, east, saved.Revision, "MUTABLE")
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityStale)
	restore, err := editor.Update(ctx, east, saved.Revision, "MUTABLE")
	if err != nil || restore.Mode != "MUTABLE" || restore.Revision == saved.Revision {
		t.Fatalf("restore failed: %v", err)
	}
	// Ordinary AWS clients still need no revision and receive no private fields.
	native := ecrTagNative(h, east.Region, "PutImageTagMutability", map[string]any{
		"repositoryName": east.RepositoryName, "imageTagMutability": "IMMUTABLE",
	})
	expect(t, native, http.StatusOK, "")
	wantNative := map[string]any{"imageTagMutability": "IMMUTABLE", "registryId": east.RegistryID, "repositoryName": east.RepositoryName}
	if !reflect.DeepEqual(native.body, wantNative) || native.header.Get("ETag") != "" {
		t.Fatalf("unexpected public PutImageTagMutability response: %s", native.raw)
	}
	ecrTagDelete(h, east)
	ecrTagDelete(h, west)
	got, err = editor.Select(ctx, east)
	ecrTagRefusal(t, got, err, sql.ErrNoRows)
	got, err = editor.Update(ctx, east, restore.Revision, "IMMUTABLE")
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityStale)
}

func TestECRTagMutabilityNativeChangesInvalidateSelection(t *testing.T) {
	h := ecrTagTestEngine(t)
	editor, ctx := ecrTagTestEditor(t, h.engine), ecrTagTestContext(t.Context())
	target := ecrTagTestTarget(ecrTestEast, "demo/recreated")
	created := ecrTagCreate(h, target)
	original := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	ecrTagDelete(h, target)
	recreated := ecrTagCreate(h, target)
	if recreated["createdAt"] != created["createdAt"] || recreated["repositoryArn"] != created["repositoryArn"] {
		t.Fatal("test must recreate the same visible ARN and timestamp")
	}
	replacement := ecrTagStored(h, target)
	got, err := editor.Update(ctx, target, original.Revision, "IMMUTABLE")
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityStale)
	if !reflect.DeepEqual(ecrTagStored(h, target), replacement) {
		t.Fatal("a stale save changed the recreated repository")
	}
	view := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	expect(t, ecrTagNative(h, target.Region, "PutImageTagMutability", map[string]any{
		"repositoryName": target.RepositoryName, "imageTagMutability": "IMMUTABLE_WITH_EXCLUSION",
		"imageTagMutabilityExclusionFilters": []any{map[string]any{"filterType": "WILDCARD", "filter": "preview*"}},
	}), http.StatusOK, "")
	withExclusions := ecrTagStored(h, target)
	got, err = editor.Update(ctx, target, view.Revision, "IMMUTABLE")
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityStale)
	got, err = editor.Select(ctx, target)
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityUnsupported)
	if !reflect.DeepEqual(ecrTagStored(h, target), withExclusions) {
		t.Fatal("the conditional editor changed a repository using exclusions")
	}
	ecrTagDelete(h, target)
}

func TestECRTagMutabilityConcurrentSavesAndNativeChange(t *testing.T) {
	h := ecrTagTestEngine(t)
	ctx, cancel := context.WithTimeout(ecrTagTestContext(t.Context()), 10*time.Second)
	defer cancel()
	target := ecrTagTestTarget(ecrTestEast, "demo/parallel")
	ecrTagCreate(h, target)
	editor := ecrTagTestEditor(t, h.engine)
	orig := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	first := ecrTagStored(h, target)
	type result struct {
		view ECRTagMutabilitySnapshot
		err  error
	}
	saves := make(chan result, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			view, err := editor.Update(ctx, target, orig.Revision, "IMMUTABLE")
			saves <- result{view, err}
		}()
	}
	close(start)
	var accepted int
	for range 2 {
		r := <-saves
		if r.err == nil && r.view.Target == target && r.view.Mode == "IMMUTABLE" && r.view.Revision != orig.Revision {
			accepted++
		} else {
			ecrTagRefusal(t, r.view, r.err, ErrECRTagMutabilityStale)
		}
	}
	current := ecrTagSelect(t, editor, ctx, target, "IMMUTABLE")
	if accepted != 1 || ecrTagStored(h, target).Generation != first.Generation+1 {
		t.Fatal("two competing conditional writes did not produce exactly one revision")
	}

	// The editor's save is already pending. Let an independent normal AWS
	// action update that row before the editor acquires its write transaction.
	authorize := h.engine.cfg.AuthorizeSnapshot
	arrived, release := make(chan struct{}), make(chan struct{})
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, actor string) (func(string, string) string, error) {
		eval, err := authorize(ctx, actor)
		close(arrived)
		select {
		case <-release:
			return eval, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	go func() {
		view, err := editor.Update(ctx, target, current.Revision, "MUTABLE")
		saves <- result{view, err}
	}()
	select {
	case <-arrived:
	case <-ctx.Done():
		t.Fatal("conditional writer did not reach its policy check")
	}
	expect(t, ecrTagNative(h, target.Region, "PutImageScanningConfiguration", map[string]any{
		"repositoryName": target.RepositoryName, "imageScanningConfiguration": map[string]any{"scanOnPush": false},
	}), http.StatusOK, "")
	native := ecrTagStored(h, target)
	close(release)
	r := <-saves
	h.engine.cfg.AuthorizeSnapshot = authorize
	ecrTagRefusal(t, r.view, r.err, ErrECRTagMutabilityStale)
	if !reflect.DeepEqual(ecrTagStored(h, target), native) ||
		native.Document["imageScanningConfiguration"].(map[string]any)["scanOnPush"] != false {
		t.Fatal("interleaved standard SDK update was not preserved")
	}
	ecrTagDelete(h, target)
}

func TestECRTagMutabilityAuthorizedSelectionAndExactIAM(t *testing.T) {
	h := ecrTagTestEngine(t)
	ctx := ecrTagTestContext(t.Context())
	editor := ecrTagTestEditor(t, h.engine)
	target := ecrTagTestTarget(ecrTestEast, "demo/permission")
	ecrTagCreate(h, target)
	before := ecrTagStored(h, target)
	view := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	nativePolicy := h.engine.cfg.AuthorizeSnapshot
	listAction, writeAction := "ecr:DescribeRepositories", "ecr:PutImageTagMutability"
	listResource := "arn:aws:ecr:" + ecrTestEast + ":" + ecrTestRegistry + ":repository/*"
	var denied string
	var policyCalls int
	var policyChecks []string
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		policyCalls++
		if principal != core.Administrator {
			t.Fatalf("unexpected selected IAM principal %q", principal)
		}
		decide, err := nativePolicy(ctx, principal)
		return func(action, resource string) string {
			policyChecks = append(policyChecks, action+" "+resource)
			if action == denied {
				return "explicitDeny"
			}
			return decide(action, resource)
		}, err
	}
	for _, actor := range []context.Context{
		t.Context(),
		provider.WithActor(t.Context(), provider.Actor{CredentialIdentity: "participant", ExerciseIdentity: "participant", CredentialRole: provider.CredentialParticipant}),
		provider.WithActor(t.Context(), provider.Actor{CredentialIdentity: core.Administrator, ExerciseIdentity: "participant", CredentialRole: provider.CredentialOperator}),
	} {
		got, err := editor.Select(actor, target)
		ecrTagRefusal(t, got, err, ErrECRTagMutabilityDenied)
		got, err = editor.Update(actor, target, view.Revision, "IMMUTABLE")
		ecrTagRefusal(t, got, err, ErrECRTagMutabilityDenied)
	}
	for _, mismatch := range []ECRTagMutabilityTarget{
		{Region: "", RegistryID: target.RegistryID, RepositoryName: target.RepositoryName, RepositoryARN: target.RepositoryARN},
		{Region: target.Region, RegistryID: "111111111111", RepositoryName: target.RepositoryName, RepositoryARN: target.RepositoryARN},
		{Region: ecrTestWest, RegistryID: target.RegistryID, RepositoryName: target.RepositoryName, RepositoryARN: target.RepositoryARN},
		{Region: target.Region, RegistryID: target.RegistryID, RepositoryName: "x", RepositoryARN: target.RepositoryARN},
		{Region: target.Region, RegistryID: target.RegistryID, RepositoryName: target.RepositoryName, RepositoryARN: strings.Replace(target.RepositoryARN, "arn:aws:", "arn:aws-cn:", 1)},
	} {
		got, err := editor.Select(ctx, mismatch)
		ecrTagRefusal(t, got, err, ErrECRTagMutabilityInvalid)
	}
	if policyCalls != 0 {
		t.Fatal("invalid actor or selection reached IAM")
	}
	denied = listAction
	missing := ecrTagTestTarget(target.Region, "demo/missing")
	got, err := editor.Update(ctx, missing, view.Revision, "IMMUTABLE")
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityDenied)
	if policyCalls != 1 || !slices.Equal(policyChecks, []string{listAction + " " + listResource}) {
		t.Fatalf("missing repository bypassed or changed the native list policy: %v", policyChecks)
	}
	denied, policyChecks = writeAction, nil
	got, err = editor.Update(ctx, target, view.Revision, "IMMUTABLE")
	ecrTagRefusal(t, got, err, ErrECRTagMutabilityDenied)
	if policyCalls != 2 || !slices.Equal(policyChecks, []string{listAction + " " + listResource, writeAction + " " + target.RepositoryARN}) {
		t.Fatalf("write did not use one snapshot and the exact native IAM targets: %v", policyChecks)
	}
	h.engine.cfg.AuthorizeSnapshot = nativePolicy
	for _, c := range []struct {
		revision, mode string
		want           error
	}{
		{"", "IMMUTABLE", ErrECRTagMutabilityRevisionRequired},
		{"not-a-selected-revision", "IMMUTABLE", ErrECRTagMutabilityInvalid},
		{view.Revision, "MUTABLE_WITH_EXCLUSION", ErrECRTagMutabilityInvalid},
	} {
		got, err := editor.Update(ctx, target, c.revision, c.mode)
		ecrTagRefusal(t, got, err, c.want)
	}
	if !reflect.DeepEqual(ecrTagStored(h, target), before) {
		t.Fatal("a refused operator, input or policy changed stored state")
	}
	ecrTagDelete(h, target)
}

func TestECRTagMutabilityCommitFaultWithholdsReceipt(t *testing.T) {
	db := newFaultDB(t)
	h := &harness{t: t, db: db.DB}
	cfg := Config{
		Regions: []string{ecrTestEast}, Account: ecrTestRegistry, DefaultPrincipal: core.Administrator,
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil },
		AuthorizeSnapshot: func(context.Context, string) (func(string, string) string, error) {
			return func(string, string) string { return "allowed" }, nil
		},
	}
	var err error
	h.engine, err = New(db.DB, cfg, []*Service{ecr})
	if err != nil {
		t.Fatal(err)
	}
	ctx := ecrTagTestContext(t.Context())
	editor := ecrTagTestEditor(t, h.engine)
	target := ecrTagTestTarget(ecrTestEast, "demo/rollback")
	ecrTagCreate(h, target)
	view := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	before := db.dump(t)
	// BEGIN, read, CAS UPDATE, budget read, then COMMIT. The shared fault
	// driver's failed commit rolls back the written row before it returns.
	db.arm(5)
	got, err := editor.Update(ctx, target, view.Revision, "IMMUTABLE")
	ecrTagRefusal(t, got, err, errInjectedStorage)
	if db.faults.seen.Load() != 5 || db.dump(t) != before {
		t.Fatal("failed commit changed persisted state")
	}
	if reread := ecrTagSelect(t, editor, ctx, target, "MUTABLE"); reread != view {
		t.Fatal("failed commit invalidated the last committed selection")
	}
	got, err = editor.Update(ctx, target, view.Revision, "IMMUTABLE")
	if err != nil || got.Mode != "IMMUTABLE" || got.Revision == view.Revision {
		t.Fatalf("fresh authorized save after rollback failed: %v", err)
	}
	ecrTagDelete(h, target)
}
