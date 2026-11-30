package catalog

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
)

func TestECRTagMutabilityInterruptedStoragePreservesSelection(t *testing.T) {
	owner := ecrTagTestEngine(t)
	db := newFaultDB(t)
	engine, err := New(db.DB, owner.engine.cfg, []*Service{ecr})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, engine: engine, db: db.DB}
	editor, ctx := ecrTagTestEditor(t, engine), ecrTagTestContext(t.Context())
	target := ecrTagTestTarget(ecrTestEast, "test/storage-recovery")
	ecrTagCreate(h, target)
	selected := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	before := db.dump(t)

	// Exercise failures before and after the CAS using the real file-backed
	// database. The existing commit-failure test separately covers COMMIT.
	for i, stage := range []string{"begin", "read-current", "write-setting", "read-budget"} {
		t.Run(stage, func(t *testing.T) {
			db.arm(int64(i + 1))
			got, err := editor.Update(ctx, target, selected.Revision, "IMMUTABLE")
			ecrTagRefusal(t, got, err, errInjectedStorage)
			if seen := db.faults.seen.Load(); seen != int64(i+1) {
				t.Fatalf("storage failure reached %d operations, want %d", seen, i+1)
			}
			if db.dump(t) != before || ecrTagSelect(t, editor, ctx, target, "MUTABLE") != selected {
				t.Fatal("storage failure published data or invalidated the committed selection")
			}
		})
	}

	fresh := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	saved, err := editor.Update(ctx, target, fresh.Revision, "IMMUTABLE")
	if err != nil || saved.Target != target || saved.Revision == fresh.Revision || saved.Mode != "IMMUTABLE" {
		t.Fatalf("an explicit fresh save did not commit after recovery: %v", err)
	}
	if mode := ecrTagNativeRepository(h, target)["imageTagMutability"]; mode != "IMMUTABLE" {
		t.Fatalf("native Describe did not observe the saved mode: %v", mode)
	}
	ecrTagDelete(h, target)
}

func TestECRTagMutabilityUnavailableBindingKeepsNativeReads(t *testing.T) {
	h := ecrTagTestEngine(t)
	target := ecrTagTestTarget(ecrTestEast, "test/settings-unavailable")
	ecrTagCreate(h, target)

	noSnapshot := h.engine.cfg
	noSnapshot.AuthorizeSnapshot = nil
	for _, tc := range []struct {
		name     string
		cfg      Config
		services []*Service
		reason   string
		native   bool
	}{
		{"missing policy snapshot", noSnapshot, []*Service{ecr}, "ECR settings require native storage and one IAM policy snapshot", true},
		{"only another catalog", h.engine.cfg, []*Service{amplify}, "ECR settings require the native private repository binding", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, err := New(h.db, tc.cfg, tc.services)
			if err != nil {
				t.Fatal(err)
			}
			if editor, err := engine.NewECRTagMutabilityEditor(); editor != nil || err == nil || err.Error() != tc.reason {
				t.Fatalf("unavailable setting was composed: editor=%t, err=%v", editor != nil, err)
			}
			if tc.native {
				fixture := &harness{t: t, engine: engine, db: h.db}
				if mode := ecrTagNativeRepository(fixture, target)["imageTagMutability"]; mode != "MUTABLE" {
					t.Fatalf("ordinary ECR discovery did not retain the setting: %v", mode)
				}
			}
		})
	}
	ecrTagDelete(h, target)
}

func TestECRTagMutabilityUnavailablePolicySnapshotWithholdsReceipt(t *testing.T) {
	h := ecrTagTestEngine(t)
	ctx, editor := ecrTagTestContext(t.Context()), ecrTagTestEditor(t, h.engine)
	target := ecrTagTestTarget(ecrTestEast, "test/policy-unavailable")
	ecrTagCreate(h, target)
	selected := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	snapshot := h.engine.cfg.AuthorizeSnapshot
	t.Cleanup(func() { h.engine.cfg.AuthorizeSnapshot = snapshot })
	policyUnavailable := errors.New("test: policy storage unavailable")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"failed policy read", policyUnavailable, policyUnavailable.Error()},
		{"missing policy evaluator", nil, "ECR settings received no IAM policy snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, tc.err }
			read, readErr := editor.Select(ctx, target)
			write, writeErr := editor.Update(ctx, target, selected.Revision, "IMMUTABLE")
			if read != (ECRTagMutabilitySnapshot{}) || write != (ECRTagMutabilitySnapshot{}) ||
				readErr == nil || writeErr == nil || readErr.Error() != tc.want || writeErr.Error() != tc.want {
				t.Fatalf("unavailable policy did not withhold read/write receipts: %v, %v", readErr, writeErr)
			}
			if mode := ecrTagNativeRepository(h, target)["imageTagMutability"]; mode != "MUTABLE" {
				t.Fatalf("ordinary ECR discovery changed during the snapshot failure: %v", mode)
			}
		})
	}
	h.engine.cfg.AuthorizeSnapshot = snapshot
	if ecrTagSelect(t, editor, ctx, target, "MUTABLE") != selected {
		t.Fatal("restoring the policy source did not recover the last committed selection")
	}
	ecrTagDelete(h, target)
}

func TestECRTagMutabilityExhaustedRevisionPreservesStoredSetting(t *testing.T) {
	h := ecrTagTestEngine(t)
	ctx, editor := ecrTagTestContext(t.Context()), ecrTagTestEditor(t, h.engine)
	target := ecrTagTestTarget(ecrTestEast, "test/revision-limit")
	ecrTagCreate(h, target)
	// Restore a valid row at the generation limit. The setting can be read
	// but must not wrap the persisted concurrency counter on save.
	if _, err := h.db.ExecContext(ctx, "UPDATE aws_catalog_resources SET generation=? WHERE arn=?", int64(math.MaxInt64), target.RepositoryARN); err != nil {
		t.Fatal(err)
	}
	selected := ecrTagSelect(t, editor, ctx, target, "MUTABLE")
	got, err := editor.Update(ctx, target, selected.Revision, "IMMUTABLE")
	if got != (ECRTagMutabilitySnapshot{}) || err == nil || err.Error() != "ECR repository revision is exhausted" {
		t.Fatalf("the generation limit did not withhold a save receipt: %v", err)
	}
	if row := ecrTagStored(h, target); row.Generation != math.MaxInt64 || row.Document["imageTagMutability"] != "MUTABLE" {
		t.Fatal("the exhausted generation or plain setting changed")
	}
	ecrTagDelete(h, target)
}

func TestECRTagMutabilityInconsistentRestoreNeedsRepair(t *testing.T) {
	h := ecrTagTestEngine(t)
	ctx, editor := ecrTagTestContext(t.Context()), ecrTagTestEditor(t, h.engine)
	target := ecrTagTestTarget(ecrTestEast, "test/restore-settings")
	ecrTagCreate(h, target)
	selected := ecrTagSelect(t, editor, ctx, target, "MUTABLE")

	// Model a damaged restore, not an admissible SDK mutation. The local
	// editor must leave the stored identity and contents alone for repair.
	setStoredName := func(name string) {
		t.Helper()
		if _, err := h.db.ExecContext(ctx, "UPDATE aws_catalog_resources SET name=? WHERE arn=?", name, target.RepositoryARN); err != nil {
			t.Fatal(err)
		}
	}
	setStoredName("test/wrong-restored-name")
	before := ecrTagStored(h, target)
	const reason = "ECR repository state has inconsistent identity; preserved for repair"
	read, readErr := editor.Select(ctx, target)
	write, writeErr := editor.Update(ctx, target, selected.Revision, "IMMUTABLE")
	if read != (ECRTagMutabilitySnapshot{}) || write != (ECRTagMutabilitySnapshot{}) ||
		readErr == nil || writeErr == nil || readErr.Error() != reason || writeErr.Error() != reason {
		t.Fatalf("inconsistent store identity was not refused: %v, %v", readErr, writeErr)
	}
	if after := ecrTagStored(h, target); !reflect.DeepEqual(after, before) {
		t.Fatal("refusal changed the damaged restore rather than preserving it for repair")
	}
	setStoredName(target.RepositoryName)
	if ecrTagSelect(t, editor, ctx, target, "MUTABLE") != selected {
		t.Fatal("repair did not recover the original setting")
	}
	ecrTagDelete(h, target)
}
