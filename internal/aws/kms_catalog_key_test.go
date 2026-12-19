package aws

import (
	"context"
	"path/filepath"
	"testing"
)

func TestLocalKMSKeyReportsOnlyEnabledKeysOfTheAccountAndRegion(t *testing.T) {
	db, store := kmsTestStore(t, filepath.Join(t.TempDir(), "kms.sqlite"))
	ctx := context.Background()
	key, err := store.CreateKey(ctx, "us-east-1", "cluster key")
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := store.CreateKey(ctx, "us-east-1", "disabled key")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetEnabled(ctx, "us-east-1", disabled.KeyID, false); err != nil {
		t.Fatal(err)
	}
	pending, err := store.CreateKey(ctx, "us-east-1", "pending key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.scheduleDeletion(ctx, "us-east-1", pending.KeyID, 7); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Database().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		region, key     string
		exists, enabled bool
	}{
		"a key ID":                      {"us-east-1", key.KeyID, true, true},
		"a key ARN":                     {"us-east-1", key.Arn, true, true},
		"a disabled key":                {"us-east-1", disabled.KeyID, true, false},
		"a key pending deletion":        {"us-east-1", pending.Arn, true, false},
		"a key ID that does not exist":  {"us-east-1", "1234abcd-12ab-44cd-96ef-1234567890ab", false, false},
		"the key ID in another Region":  {"us-west-2", key.KeyID, false, false},
		"the key ARN in another Region": {"us-west-2", key.Arn, false, false},
		"an ARN of another account":     {"us-east-1", "arn:aws:kms:us-east-1:111111111111:key/" + key.KeyID, false, false},
		"an alias":                      {"us-east-1", "alias/app", false, false},
		"a Region the simulator lacks":  {"eu-central-1", key.KeyID, false, false},
	} {
		arn, exists, enabled, err := LocalKMSKey(ctx, tx, c.region, c.key)
		if err != nil || exists != c.exists || enabled != c.enabled || exists && arn != kmsARN(c.region, kmsMustID(t, c.region, c.key)) {
			t.Fatalf("%s: got %q exists=%v enabled=%v err=%v", name, arn, exists, enabled, err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// A read that fails is an error; it must never be reported as a missing key.
	if _, exists, _, err := LocalKMSKey(ctx, tx, "us-east-1", key.KeyID); err == nil || exists {
		t.Fatalf("a finished transaction reads no key: exists=%v err=%v", exists, err)
	}
}

func kmsMustID(t *testing.T, region, key string) string {
	t.Helper()
	id, err := kmsID(region, key)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
