package aws

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// Every inventory address belongs to a single team database and lease. Remove
// its records in the same transaction that retires or deletes that generation.
const inventoryTables = `
CREATE TABLE IF NOT EXISTS aws_ssm_inventory(
	region TEXT NOT NULL, instance TEXT NOT NULL, type TEXT NOT NULL,
	fence TEXT NOT NULL, nonce TEXT NOT NULL, attributes TEXT NOT NULL,
	content TEXT NOT NULL CHECK(length(CAST(content AS BLOB))<=524288),
	PRIMARY KEY(region,instance,type));
CREATE TRIGGER IF NOT EXISTS aws_ssm_inventory_lease_change
AFTER UPDATE OF record,lease ON aws_ec2_guest_leases
WHEN OLD.record IS NOT NEW.record OR OLD.lease IS NOT NEW.lease
BEGIN
	DELETE FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance;
	SELECT CASE WHEN EXISTS(SELECT 1 FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance)
		THEN RAISE(ABORT,'inventory retirement not acknowledged') END;
END;
CREATE TRIGGER IF NOT EXISTS aws_ssm_inventory_lease_delete
AFTER DELETE ON aws_ec2_guest_leases
BEGIN
	DELETE FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance;
	SELECT CASE WHEN EXISTS(SELECT 1 FROM aws_ssm_inventory WHERE region=OLD.region AND instance=OLD.instance)
		THEN RAISE(ABORT,'inventory retirement not acknowledged') END;
END;`

type inventoryRow struct{ fence, nonce, attributes, content string }

func readInventory(ctx context.Context, tx *sql.Tx, lease EC2GuestLease, name string) (inventoryRow, bool, error) {
	var row inventoryRow
	err := tx.QueryRowContext(ctx, `SELECT fence,nonce,attributes,content FROM aws_ssm_inventory WHERE region=? AND instance=? AND type=?`, lease.Owner.Region, lease.Owner.Instance, name).Scan(&row.fence, &row.nonce, &row.attributes, &row.content)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	if row.fence != lease.Intent.Fence {
		return row, false, invalidInventoryNode
	}
	nonce, err := hex.DecodeString(row.nonce)
	if err != nil || len(nonce) != 32 {
		return row, false, errInventoryStorage
	}
	return row, true, nil
}

var errInventoryStorage = errors.New("inventory storage did not retain the addressed snapshot")

func (a *SSMCommandAPI) inventory(ctx context.Context, node inventoryNode, principal string, in inventoryRequest) (any, error) {
	lease := node.lease
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := inventoryTarget(ctx, tx, node); err != nil {
		return nil, err
	}
	if in.Item != nil {
		if _, err = tx.ExecContext(ctx, inventoryTables); err != nil {
			return nil, err
		}
	} else {
		var initialized int
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_ssm_inventory')`).Scan(&initialized); err != nil {
			return nil, err
		}
		if initialized == 0 {
			result, err := inventoryPage(lease, principal, in, inventoryRow{}, false)
			if err != nil {
				return nil, err
			}
			return result, tx.Commit()
		}
	}
	before, found, err := readInventory(ctx, tx, lease, in.TypeName)
	if err != nil {
		return nil, err
	}
	var result any
	if in.Item != nil {
		err = writeInventory(ctx, tx, lease, *in.Item, before, found)
		if err == nil {
			err = inventoryTarget(ctx, tx, node)
		}
		result = struct{}{}
	} else {
		result, err = inventoryPage(lease, principal, in, before, found)
	}
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

// The native runtime resolves the retained guest and its immutable plan. This check
// confirms its lease and CloudFormation ownership in the SQLite transaction,
// both on admission and after the physical write before commit.
func inventoryTarget(ctx context.Context, tx *sql.Tx, node inventoryNode) error {
	lease := node.lease
	if node.plan == "" {
		return invalidInventoryNode
	}
	if _, err := managedInstanceTags(ctx, tx, lease); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var ready int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM aws_ec2_instance_runtime WHERE region=? AND stack_id=? AND instance=? AND state='ready' AND plan=?`, lease.Owner.Region, lease.Owner.Deployment, lease.Owner.Instance, node.plan).Scan(&ready); err != nil {
		return err
	}
	if ready != 1 {
		return invalidInventoryNode
	}
	return nil
}

func writeInventory(ctx context.Context, tx *sql.Tx, lease EC2GuestLease, item inventoryItem, before inventoryRow, found bool) error {
	region, instance, name := lease.Owner.Region, lease.Owner.Instance, item.TypeName
	if len(item.Content) == 0 {
		if !found {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM aws_ssm_inventory WHERE region=? AND instance=? AND type=? AND fence=? AND nonce=?`, region, instance, name, before.fence, before.nonce); err != nil {
			return err
		}
		_, still, err := readInventory(ctx, tx, lease, name)
		if err != nil {
			return err
		}
		if still {
			return errInventoryStorage
		}
		return nil
	}
	attrs, err := inventoryAttributes(item.Content)
	if err != nil {
		return err
	}
	attributes := ssmEncode(attrs)
	content := ssmEncode(item)
	if found && before.content == content && before.attributes == attributes {
		return nil
	}
	// Retain one attribute schema per live regional type; a type with no live
	// entries can be introduced again with a new schema.
	var mismatch int
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aws_ssm_inventory WHERE region=? AND type=? AND attributes<>?)`, region, name, attributes).Scan(&mismatch)
	if err != nil {
		return err
	}
	if mismatch != 0 {
		return ssmFailure{"ItemContentMismatchException", "Use the existing live custom inventory attribute names and spelling."}
	}
	var count, types, known, used int
	err = tx.QueryRowContext(ctx, `SELECT count(*),count(DISTINCT CASE WHEN region=? THEN type END),COALESCE(MAX(region=? AND type=?),0),COALESCE(sum(length(CAST(content AS BLOB))),0) FROM aws_ssm_inventory`, region, region, name).Scan(&count, &types, &known, &used)
	if err != nil {
		return err
	}
	if known == 0 && types >= 20 {
		return ssmFailure{"CustomSchemaCountLimitExceededException", "The regional custom inventory type limit is 20."}
	}
	if !found && count >= 256 || used-len(before.content)+len(content) > 8<<20 {
		return ssmFailure{"TotalSizeLimitExceededException", "The team inventory storage limit is reached."}
	}
	nonce, err := ssmRandom()
	if err != nil {
		return err
	}
	want := inventoryRow{lease.Intent.Fence, nonce, attributes, content}
	_, err = tx.ExecContext(ctx, `INSERT INTO aws_ssm_inventory(region,instance,type,fence,nonce,attributes,content) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(region,instance,type) DO UPDATE SET nonce=excluded.nonce,attributes=excluded.attributes,content=excluded.content WHERE aws_ssm_inventory.fence=excluded.fence`,
		region, instance, name, want.fence, want.nonce, want.attributes, want.content)
	if err != nil {
		return err
	}
	got, ok, err := readInventory(ctx, tx, lease, name)
	if err != nil {
		return err
	}
	if !ok || got != want {
		return errInventoryStorage
	}
	return nil
}

func inventoryToken(row inventoryRow, lease EC2GuestLease, principal string, in inventoryRequest, offset int) string {
	// A private random per-snapshot key survives SQLite reopen, while any
	// replacement, recreation or other team has a distinct key.
	mac := hmac.New(sha256.New, []byte(row.nonce))
	data, _ := json.Marshal([]string{lease.Owner.Account, lease.Owner.Region, lease.Owner.Instance, lease.Intent.Fence, principal, in.TypeName, strconv.Itoa(in.MaxResults), strconv.Itoa(offset)})
	mac.Write(data)
	return strconv.Itoa(offset) + "." + hex.EncodeToString(mac.Sum(nil))
}

func inventoryPage(lease EC2GuestLease, principal string, in inventoryRequest, row inventoryRow, found bool) (any, error) {
	out := map[string]any{"InstanceId": lease.Owner.Instance, "TypeName": in.TypeName, "Entries": []map[string]string{}}
	if !found {
		if in.NextToken != "" {
			return nil, invalidInventoryToken
		}
		return out, nil
	}
	var item inventoryItem
	if strictDocumentJSON([]byte(row.content), &item) != nil || ssmEncode(item) != row.content || item.TypeName != in.TypeName || item.SchemaVersion != "1.0" || !validInventoryCaptureTime(item.CaptureTime) || len(item.Content) == 0 || len(item.Content) > 128 {
		return nil, errInventoryStorage
	}
	names, err := inventoryAttributes(item.Content)
	if err != nil || ssmEncode(names) != row.attributes {
		return nil, errInventoryStorage
	}
	start := 0
	if in.NextToken != "" {
		raw, _, ok := strings.Cut(in.NextToken, ".")
		idx, err := strconv.Atoi(raw)
		if !ok || err != nil || idx <= 0 || idx >= len(item.Content) || idx%in.MaxResults != 0 || !hmac.Equal([]byte(in.NextToken), []byte(inventoryToken(row, lease, principal, in, idx))) {
			return nil, invalidInventoryToken
		}
		start = idx
	}
	end := min(start+in.MaxResults, len(item.Content))
	out["Entries"] = item.Content[start:end]
	out["SchemaVersion"] = item.SchemaVersion
	out["CaptureTime"] = item.CaptureTime
	if end < len(item.Content) {
		out["NextToken"] = inventoryToken(row, lease, principal, in, end)
	}
	return out, nil
}
