package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const bkRole = "arn:aws:iam::000000000000:role/backup"

// bkIn sends one AWS Backup REST request signed for region.
func (h *harness) bkIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "backup", region)
	return h.do(req)
}

func (h *harness) bk(method, path string, input any) reply {
	h.t.Helper()
	return h.bkIn("us-east-1", method, path, input)
}

func newBackupHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, awsBackup, timestreamWrite)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

// bkTable creates database db and table name with n records inside the memory window.
func (h *harness) bkTable(db, name string, n int) string {
	h.t.Helper()
	if r := h.json1("timestream-write", "DescribeDatabase", map[string]any{"DatabaseName": db}); r.status != 200 {
		expect(h.t, h.json1("timestream-write", "CreateDatabase", map[string]any{"DatabaseName": db}), 200, "")
	}
	expect(h.t, h.json1("timestream-write", "CreateTable", map[string]any{"DatabaseName": db, "TableName": name,
		"Tags": []any{map[string]any{"Key": "team", "Value": "blue"}}}), 200, "")
	if n > 0 {
		records := []any{}
		for i := range n {
			records = append(records, map[string]any{"Dimensions": []any{map[string]any{"Name": "host", "Value": fmt.Sprintf("h%d", i)}},
				"MeasureName": "cpu", "MeasureValue": fmt.Sprint(i), "MeasureValueType": "BIGINT", "Time": fmt.Sprint(h.now.Add(-time.Minute).UnixMilli())})
		}
		expect(h.t, h.json1("timestream-write", "WriteRecords", map[string]any{"DatabaseName": db, "TableName": name, "Records": records}), 200, "")
	}
	return "arn:aws:timestream:us-east-1:000000000000:database/" + db + "/table/" + name
}

func (h *harness) bkVault(name string) {
	h.t.Helper()
	expect(h.t, h.bk("PUT", "/backup-vaults/"+name, map[string]any{}), 200, "")
}

func (h *harness) bkBackup(vault, resource string, extra map[string]any) reply {
	h.t.Helper()
	input := map[string]any{"BackupVaultName": vault, "ResourceArn": resource, "IamRoleArn": bkRole}
	for k, v := range extra {
		input[k] = v
	}
	return h.bk("PUT", "/backup-jobs", input)
}

func bkPath(arn string) string { return url.PathEscape(arn) }

func (h *harness) bkRows(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) bkTableRecords(arn string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_timestream_records r JOIN aws_catalog_resources t ON t.seq=r.table_seq WHERE t.arn=?", arn).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestBackupTimestreamBackupAndRestoreCopyRecords(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("metrics", "cpu", 3)
	h.bkVault("vault-a")
	started := h.bkBackup("vault-a", source, map[string]any{"RecoveryPointTags": map[string]any{"kind": "daily"}})
	expect(t, started, 200, "")
	point := str(started.body["RecoveryPointArn"])
	if !strings.HasPrefix(point, "arn:aws:backup:us-east-1:000000000000:recovery-point:") || started.body["CreationDate"] != json.Number("1793966400.123") {
		t.Fatalf("start output: %s", started.raw)
	}
	job := h.bk("GET", "/backup-jobs/"+str(started.body["BackupJobId"]), nil)
	expect(t, job, 200, "")
	if job.body["State"] != "COMPLETED" || job.body["RecoveryPointArn"] != point || job.body["ResourceType"] != "Timestream" || job.body["StartBy"] != json.Number("1793995200.123") {
		t.Fatalf("job: %s", job.raw)
	}
	described := h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+bkPath(point), nil)
	expect(t, described, 200, "")
	if described.body["Status"] != "AVAILABLE" || described.body["StorageClass"] != "WARM" || described.body["ResourceArn"] != source {
		t.Fatalf("recovery point: %s", described.raw)
	}
	if v := h.bk("GET", "/backup-vaults/vault-a", nil); v.body["NumberOfRecoveryPoints"] != json.Number("1") {
		t.Fatalf("vault: %s", v.raw)
	}
	// The source changes after the backup; the recovery point keeps the copy.
	expect(t, h.json1("timestream-write", "DeleteTable", map[string]any{"DatabaseName": "metrics", "TableName": "cpu"}), 200, "")
	metadata := h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+bkPath(point)+"/restore-metadata", nil)
	expect(t, metadata, 200, "")
	want := map[string]any{"DatabaseName": "metrics", "TableName": "cpu", "MemoryStoreRetentionPeriodInHours": "6", "MagneticStoreRetentionPeriodInDays": "73000"}
	got, _ := metadata.body["RestoreMetadata"].(map[string]any)
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("restore metadata %s: %s", k, metadata.raw)
		}
	}
	restore := h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "IamRoleArn": bkRole, "CopySourceTagsToRestoredResource": true,
		"Metadata": map[string]any{"DatabaseName": "metrics", "TableName": "cpu-restored", "MemoryStoreRetentionPeriodInHours": "12"}})
	expect(t, restore, 200, "")
	rj := h.bk("GET", "/restore-jobs/"+str(restore.body["RestoreJobId"]), nil)
	created := "arn:aws:timestream:us-east-1:000000000000:database/metrics/table/cpu-restored"
	if rj.body["Status"] != "COMPLETED" || rj.body["CreatedResourceArn"] != created || rj.body["SourceResourceArn"] != source {
		t.Fatalf("restore job: %s", rj.raw)
	}
	table := h.json1("timestream-write", "DescribeTable", map[string]any{"DatabaseName": "metrics", "TableName": "cpu-restored"})
	expect(t, table, 200, "")
	retention := table.body["Table"].(map[string]any)["RetentionProperties"].(map[string]any)
	if retention["MemoryStoreRetentionPeriodInHours"] != json.Number("12") || retention["MagneticStoreRetentionPeriodInDays"] != json.Number("73000") {
		t.Fatalf("restored table: %s", table.raw)
	}
	if n := h.bkTableRecords(created); n != 3 {
		t.Fatalf("restored %d records", n)
	}
	tags := h.json1("timestream-write", "ListTagsForResource", map[string]any{"ResourceARN": created})
	if !strings.Contains(tags.raw, `"blue"`) {
		t.Fatalf("restored tags: %s", tags.raw)
	}
	if p := h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+bkPath(point), nil); p.body["LastRestoreTime"] != json.Number("1793966400.123") {
		t.Fatalf("last restore: %s", p.raw)
	}
	// Deleting the recovery point never touches the restored table.
	expect(t, h.bk("DELETE", "/backup-vaults/vault-a/recovery-points/"+bkPath(point), nil), 200, "")
	if n := h.bkTableRecords(created); n != 3 || h.bkRows("aws_backup_rp_records") != 0 {
		t.Fatalf("delete removed table records or kept copies")
	}
	expect(t, h.bk("DELETE", "/backup-vaults/vault-a", nil), 200, "")
}
