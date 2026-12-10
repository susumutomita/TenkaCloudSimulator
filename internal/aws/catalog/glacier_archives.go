package catalog

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Amazon S3 Glacier vault archives and retrieval jobs. Archive bytes and job
// output live in SQLite beside the vault's catalog row. Nothing here runs in
// the background: a job's state is a function of the engine clock, read when
// a request asks for it.

// Simulator limits and delays. None of them is an AWS quota or timing.
const (
	glacierMiB            = 1 << 20
	glacierArchiveBytes   = 4 * glacierMiB
	glacierVaultArchives  = 100
	glacierVaultJobs      = 50
	glacierRegionBytes    = 32 * glacierMiB
	glacierInventoryDelay = 5 * time.Second
	glacierOutputHeld     = 24 * time.Hour
	glacierPolicyWindow   = time.Hour
	glacierArchiveIDSize  = 138
	glacierJobIDSize      = 92
	glacierDescription    = 1024
	glacierTimeLayout     = "2006-01-02T15:04:05.000Z"
)

// glacierTierDelay is how long an archive retrieval stays InProgress.
var glacierTierDelay = map[string]time.Duration{"Expedited": 2 * time.Second, "Standard": 5 * time.Second, "Bulk": 10 * time.Second}

var (
	glacierByteRange   = regexp.MustCompile(`^([0-9]{1,18})-([0-9]{1,18})$`)
	glacierOutputRange = regexp.MustCompile(`^bytes=([0-9]{1,18})-([0-9]{1,18})$`)
)

// An archive cannot outlive its vault row: the vault is deleted only while it
// holds no archive, and its jobs and write marker go with it.
const glacierSchema = `
CREATE TABLE IF NOT EXISTS aws_glacier_archives(
 id TEXT PRIMARY KEY, vault TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE RESTRICT,
 region TEXT NOT NULL, seq INTEGER NOT NULL, description TEXT NOT NULL, created TEXT NOT NULL,
 size INTEGER NOT NULL CHECK(size > 0 AND size = length(body)), tree_hash TEXT NOT NULL, body BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS aws_glacier_archives_vault ON aws_glacier_archives(vault, seq);
CREATE TABLE IF NOT EXISTS aws_glacier_jobs(
 id TEXT PRIMARY KEY, vault TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, seq INTEGER NOT NULL, action TEXT NOT NULL CHECK(action IN ('ArchiveRetrieval','InventoryRetrieval')),
 description TEXT NOT NULL, tier TEXT NOT NULL, archive TEXT NOT NULL, archive_description TEXT NOT NULL,
 archive_size INTEGER NOT NULL, archive_hash TEXT NOT NULL, range_start INTEGER NOT NULL, range_end INTEGER NOT NULL,
 range_hash TEXT NOT NULL, created_ms INTEGER NOT NULL, completes_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
 output BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS aws_glacier_jobs_vault ON aws_glacier_jobs(vault, seq);
CREATE TABLE IF NOT EXISTS aws_glacier_vault_writes(vault TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE);
`

// glacierTreeHash is the SHA-256 tree hash of Amazon S3 Glacier: the digests
// of 1 MiB chunks are hashed in adjacent pairs, level by level, and a digest
// without a partner moves up unchanged.
func glacierTreeHash(data []byte) string {
	var level [][sha256.Size]byte
	for start := 0; start == 0 || start < len(data); start += glacierMiB {
		level = append(level, sha256.Sum256(data[start:min(start+glacierMiB, len(data))]))
	}
	for len(level) > 1 {
		next := level[:0]
		for i := 0; i < len(level); i += 2 {
			if i+1 == len(level) {
				next = append(next, level[i])
				break
			}
			pair := append(append(make([]byte, 0, 2*sha256.Size), level[i][:]...), level[i+1][:]...)
			next = append(next, sha256.Sum256(pair))
		}
		level = next
	}
	return hex.EncodeToString(level[0][:])
}

// glacierMegabyteAligned reports whether [start, end] of total bytes starts on
// a 1 MiB boundary and ends just before one or at the last byte.
func glacierMegabyteAligned(start, end, total int64) bool {
	return start%glacierMiB == 0 && ((end+1)%glacierMiB == 0 || end+1 == total)
}

// glacierTreeHashAligned reports whether the tree hash of [start, end] is a
// node of the tree hash of all total bytes: the range covers 2^n chunks from
// a multiple of 2^n, cut short only by the end of the data.
func glacierTreeHashAligned(start, end, total int64) bool {
	if !glacierMegabyteAligned(start, end, total) {
		return false
	}
	first, last, chunks := start/glacierMiB, (end+glacierMiB)/glacierMiB, (total+glacierMiB-1)/glacierMiB
	for span := int64(1); first%span == 0; span *= 2 {
		if last == min(first+span, chunks) {
			return true
		}
		if first+span >= chunks {
			break
		}
	}
	return false
}

// glacierID returns an opaque URL-safe identifier of the documented length.
func glacierID(length int) string {
	raw := make([]byte, length)
	rand.Read(raw) // crypto/rand.Read always fills the buffer and never fails.
	return base64.RawURLEncoding.EncodeToString(raw)[:length]
}

func glacierTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(glacierTimeLayout) }

// glacierText applies the documented description rule: at most 1,024
// printable ASCII characters (0x20 to 0x7E).
func glacierText(member, text string) error {
	if len(text) > glacierDescription || strings.IndexFunc(text, func(r rune) bool { return r < 0x20 || r > 0x7E }) >= 0 {
		return Failure("InvalidParameterValueException", member+" must be at most 1,024 printable ASCII characters (0x20 to 0x7E).")
	}
	return nil
}

// glacierAuthorize checks the caller against the named vault's ARN before
// anything about the vault, its archives or its jobs is read.
func (q *request) glacierAuthorize() (string, error) {
	name := dataText(q.input["vaultName"])
	arn := q.formatARN(q.b.spec.resource("vault"), name, name, nil)
	return arn, q.authorize(arn)
}

func glacierVault(db querier, arn string) (row, error) {
	vault, err := findARN(db, "glacier", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", message: "Vault not found for ARN: " + arn}
	}
	return vault, err
}

// glacierExpire removes jobs whose output is no longer held, so they stop
// counting against the simulator limits.
func glacierExpire(tx *sql.Tx, region string, now int64) error {
	_, err := tx.Exec("DELETE FROM aws_glacier_jobs WHERE region=? AND expires_ms<=?", region, now)
	return err
}

// glacierRoom refuses bytes that would exceed the Region's archive and held
// job output total.
func glacierRoom(tx *sql.Tx, region string, more int) error {
	var used int64
	if err := tx.QueryRow(`SELECT coalesce((SELECT sum(size) FROM aws_glacier_archives WHERE region=?),0)
 + coalesce((SELECT sum(length(output)) FROM aws_glacier_jobs WHERE region=?),0)`, region, region).Scan(&used); err != nil {
		return err
	}
	if used+int64(more) > glacierRegionBytes {
		return &fault{kind: "limit", message: "The simulator stores at most 32 MiB of archives and held job output per Region."}
	}
	return nil
}

// glacierVaultDeletable applies the documented DeleteVault rule to the local
// inventory: no archive, and no write since the last inventory.
func glacierVaultDeletable(db querier, vault row) error {
	var archives, written int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM aws_glacier_archives WHERE vault=?),
 (SELECT count(*) FROM aws_glacier_vault_writes WHERE vault=?)`, vault.ARN, vault.ARN).Scan(&archives, &written); err != nil {
		return err
	}
	if archives > 0 || written > 0 {
		return Failure("InvalidParameterValueException", "Vault not empty or recently written to: "+vault.ARN+
			". In the simulator, delete its archives and then initiate an inventory-retrieval job.")
	}
	return nil
}

func glacierUploadArchive(q *request) (map[string]any, error) {
	arn, err := q.glacierAuthorize()
	if err != nil {
		return nil, err
	}
	body, _ := q.input["body"].([]byte)
	if len(body) == 0 {
		return nil, Failure("InvalidParameterValueException", "An archive holds at least 1 byte.")
	}
	sent, hash := dataText(q.input["checksum"]), glacierTreeHash(body)
	if sent == "" {
		return nil, Failure("MissingParameterValueException", "Required parameter missing: x-amz-sha256-tree-hash")
	}
	if !strings.EqualFold(sent, hash) {
		return nil, Failure("InvalidParameterValueException", "Checksum mismatch: expected "+hash)
	}
	if linear := q.header.Get("x-amz-content-sha256"); linear != "" {
		if sum := sha256.Sum256(body); !strings.EqualFold(linear, hex.EncodeToString(sum[:])) {
			return nil, Failure("InvalidParameterValueException", "x-amz-content-sha256 is not the SHA-256 hash of the request body.")
		}
	}
	description := dataText(q.input["archiveDescription"])
	if err := glacierText("x-amz-archive-description", description); err != nil {
		return nil, err
	}
	id, now := glacierID(glacierArchiveIDSize), q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := glacierVault(tx, arn); err != nil {
			return err
		}
		if err := glacierExpire(tx, q.region, now); err != nil {
			return err
		}
		var held int
		if err := tx.QueryRow("SELECT count(*) FROM aws_glacier_archives WHERE vault=?", arn).Scan(&held); err != nil {
			return err
		}
		if held >= glacierVaultArchives {
			return &fault{kind: "limit", message: "The simulator stores at most 100 archives per vault."}
		}
		if err := glacierRoom(tx, q.region, len(body)); err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_glacier_archives(id, vault, region, seq, description, created, size, tree_hash, body) VALUES(?,?,?,?,?,?,?,?,?)",
			id, arn, q.region, seq, description, glacierTime(now), len(body), hash, body); err != nil {
			return err
		}
		_, err = tx.Exec("INSERT OR IGNORE INTO aws_glacier_vault_writes(vault) VALUES(?)", arn)
		return err
	})
	if err != nil {
		return nil, err
	}
	location := "/" + q.e.cfg.Account + "/vaults/" + dataText(q.input["vaultName"]) + "/archives/" + id
	return map[string]any{"location": location, "checksum": hash, "archiveId": id}, nil
}

// glacierDeleteArchive is idempotent as documented: an archive that is not in
// the vault, already deleted or never stored, is not an error.
func glacierDeleteArchive(q *request) (map[string]any, error) {
	arn, err := q.glacierAuthorize()
	if err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if _, err := glacierVault(tx, arn); err != nil {
			return err
		}
		removed, err := tx.Exec("DELETE FROM aws_glacier_archives WHERE vault=? AND id=?", arn, dataText(q.input["archiveId"]))
		if err != nil {
			return err
		}
		if n, _ := removed.RowsAffected(); n == 0 {
			return nil
		}
		_, err = tx.Exec("INSERT OR IGNORE INTO aws_glacier_vault_writes(vault) VALUES(?)", arn)
		return err
	})
}

// glacierJob is one stored retrieval job. Its status is derived from the
// engine clock: InProgress before completes, Succeeded until expires, then
// gone.
type glacierJob struct {
	id, vault, action, description, tier                string
	archive, archiveDescription, archiveHash, rangeHash string
	seq, archiveSize, rangeStart, rangeEnd, outputSize  int64
	created, completes, expires                         int64
	output                                              []byte
}

const glacierJobColumns = `id, vault, seq, action, description, tier, archive, archive_description, archive_size,
 archive_hash, range_start, range_end, range_hash, created_ms, completes_ms, expires_ms, length(output)`

func glacierScanJob(s scanner) (glacierJob, error) {
	var j glacierJob
	err := s.Scan(&j.id, &j.vault, &j.seq, &j.action, &j.description, &j.tier, &j.archive, &j.archiveDescription, &j.archiveSize,
		&j.archiveHash, &j.rangeStart, &j.rangeEnd, &j.rangeHash, &j.created, &j.completes, &j.expires, &j.outputSize, &j.output)
	return j, err
}

// describe returns only the members that are true for this job now.
func (j glacierJob) describe(now int64) map[string]any {
	done := now >= j.completes
	out := map[string]any{"JobId": j.id, "Action": j.action, "VaultARN": j.vault, "CreationDate": glacierTime(j.created),
		"Completed": done, "StatusCode": "InProgress", "StatusMessage": "Operation in progress."}
	if done {
		out["StatusCode"], out["StatusMessage"], out["CompletionDate"] = "Succeeded", "Succeeded", glacierTime(j.completes)
	}
	if j.description != "" {
		out["JobDescription"] = j.description
	}
	if j.action == "InventoryRetrieval" {
		out["InventoryRetrievalParameters"] = map[string]any{"Format": "JSON"}
		if done {
			out["InventorySizeInBytes"] = j.outputSize
		}
		return out
	}
	out["ArchiveId"], out["ArchiveSizeInBytes"], out["ArchiveSHA256TreeHash"] = j.archive, j.archiveSize, j.archiveHash
	out["RetrievalByteRange"], out["Tier"] = fmt.Sprintf("%d-%d", j.rangeStart, j.rangeEnd), j.tier
	// The hash of a whole archive is reported once the job has succeeded,
	// that of another tree-hash aligned range at once, and no other.
	if whole := j.rangeEnd-j.rangeStart+1 == j.archiveSize; j.rangeHash != "" && (done || !whole) {
		out["SHA256TreeHash"] = j.rangeHash
	}
	return out
}

// glacierFindJob resolves an unexpired job of the vault, with its output when
// the caller downloads it.
func glacierFindJob(db querier, vault, id string, now int64, output bool) (glacierJob, error) {
	column := "NULL"
	if output {
		column = "output"
	}
	job, err := glacierScanJob(db.QueryRow("SELECT "+glacierJobColumns+", "+column+" FROM aws_glacier_jobs WHERE vault=? AND id=? AND expires_ms>?", vault, id, now))
	if errors.Is(err, sql.ErrNoRows) {
		return glacierJob{}, &fault{kind: "notfound", message: "The job ID was not found: " + id}
	}
	return job, err
}

// glacierRefuse rejects job parameters that the requested job type would not
// act on.
func glacierRefuse(parameters map[string]any, kind string, members ...string) error {
	for _, member := range members {
		if _, sent := parameters[member]; sent {
			return Failure("InvalidParameterValueException", member+" is not supported for an "+kind+" job by the simulator.")
		}
	}
	return nil
}

type glacierInventoryItem struct {
	ArchiveId          string
	ArchiveDescription string
	CreationDate       string
	Size               int64
	SHA256TreeHash     string
}

type glacierInventory struct {
	VaultARN      string
	InventoryDate string
	ArchiveList   []glacierInventoryItem
}

// glacierTakeInventory returns the vault inventory as job output. The vault's
// inventory is taken here, when an inventory-retrieval job is initiated: after
// a write, or the first time, the vault row records the new snapshot and its
// date. Without a write since the last inventory the date stays as it is.
func glacierTakeInventory(tx *sql.Tx, vault row, now int64) ([]byte, error) {
	rows, err := tx.Query("SELECT id, description, created, size, tree_hash FROM aws_glacier_archives WHERE vault=? ORDER BY seq", vault.ARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inventory := glacierInventory{VaultARN: vault.ARN, ArchiveList: []glacierInventoryItem{}}
	var size int64
	for rows.Next() {
		var item glacierInventoryItem
		if err := rows.Scan(&item.ArchiveId, &item.ArchiveDescription, &item.CreationDate, &item.Size, &item.SHA256TreeHash); err != nil {
			return nil, err
		}
		inventory.ArchiveList = append(inventory.ArchiveList, item)
		size += item.Size
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var written int
	if err := tx.QueryRow("SELECT count(*) FROM aws_glacier_vault_writes WHERE vault=?", vault.ARN).Scan(&written); err != nil {
		return nil, err
	}
	inventory.InventoryDate = dataText(vault.Document["LastInventoryDate"])
	if written > 0 || inventory.InventoryDate == "" {
		inventory.InventoryDate = glacierTime(now)
		vault.Document["LastInventoryDate"] = inventory.InventoryDate
		vault.Document["NumberOfArchives"], vault.Document["SizeInBytes"] = len(inventory.ArchiveList), size
		if err := updateRow(tx, vault); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("DELETE FROM aws_glacier_vault_writes WHERE vault=?", vault.ARN); err != nil {
			return nil, err
		}
	}
	// The documented inventory is plain JSON text: no HTML escaping.
	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	encoder.SetEscapeHTML(false)
	err = encoder.Encode(inventory)
	return bytes.TrimSuffix(output.Bytes(), []byte("\n")), err
}

// glacierRetrievalLimit returns the BytesPerHour of the Region's data
// retrieval policy, when that strategy is set.
func glacierRetrievalLimit(db querier, region string) (int64, bool, error) {
	policy, err := find(db, "glacier", region, "dataRetrievalPolicy", "", "default")
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	rules, _ := policy.Document["Rules"].([]any)
	for _, item := range rules {
		if rule, _ := item.(map[string]any); rule["Strategy"] == "BytesPerHour" {
			limit, err := strconv.ParseInt(fmt.Sprint(rule["BytesPerHour"]), 10, 64)
			return limit, true, err
		}
	}
	return 0, false, nil
}

// glacierRetrieve prepares an archive-retrieval job: the requested bytes are
// copied into the job when it is initiated, so the archive may be deleted
// afterwards without changing the job.
func glacierRetrieve(tx *sql.Tx, job *glacierJob, byteRange string, ranged bool, region string, now int64) error {
	var body []byte
	err := tx.QueryRow("SELECT description, size, tree_hash, body FROM aws_glacier_archives WHERE vault=? AND id=?", job.vault, job.archive).
		Scan(&job.archiveDescription, &job.archiveSize, &job.archiveHash, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", message: "The archive ID was not found: " + job.archive}
	}
	if err != nil {
		return err
	}
	job.rangeStart, job.rangeEnd = 0, job.archiveSize-1
	if ranged {
		match := glacierByteRange.FindStringSubmatch(byteRange)
		if match == nil {
			return Failure("InvalidParameterValueException", "RetrievalByteRange must have the form StartByteValue-EndByteValue.")
		}
		job.rangeStart, _ = strconv.ParseInt(match[1], 10, 64)
		job.rangeEnd, _ = strconv.ParseInt(match[2], 10, 64)
		if job.rangeStart > job.rangeEnd || job.rangeEnd >= job.archiveSize || !glacierMegabyteAligned(job.rangeStart, job.rangeEnd, job.archiveSize) {
			return Failure("InvalidParameterValueException", "RetrievalByteRange must lie inside the archive and be megabyte aligned: the start divisible by 1 MiB, and the end plus 1 divisible by 1 MiB or equal to the archive size.")
		}
	}
	job.output = body[job.rangeStart : job.rangeEnd+1]
	if glacierTreeHashAligned(job.rangeStart, job.rangeEnd, job.archiveSize) {
		job.rangeHash = glacierTreeHash(job.output)
	}
	if job.tier != "Standard" {
		return nil
	}
	// A BytesPerHour policy limits Standard retrievals only.
	limit, limited, err := glacierRetrievalLimit(tx, region)
	if err != nil || !limited {
		return err
	}
	var recent int64
	if err := tx.QueryRow(`SELECT coalesce(sum(range_end-range_start+1),0) FROM aws_glacier_jobs
 WHERE region=? AND action='ArchiveRetrieval' AND tier='Standard' AND created_ms>?`, region, now-glacierPolicyWindow.Milliseconds()).Scan(&recent); err != nil {
		return err
	}
	if recent+int64(len(job.output)) > limit {
		return Failure("PolicyEnforcedException", "InitiateJob request denied by current data retrieval policy.")
	}
	return nil
}

func glacierInitiateJob(q *request) (map[string]any, error) {
	arn, err := q.glacierAuthorize()
	if err != nil {
		return nil, err
	}
	parameters, _ := q.input["jobParameters"].(map[string]any)
	job := glacierJob{id: glacierID(glacierJobIDSize), vault: arn, description: dataText(parameters["Description"])}
	delay := glacierInventoryDelay
	byteRange, ranged := parameters["RetrievalByteRange"].(string)
	switch kind := parameters["Type"]; kind {
	case "archive-retrieval":
		job.action, job.archive, job.tier = "ArchiveRetrieval", dataText(parameters["ArchiveId"]), "Standard"
		if job.archive == "" {
			return nil, Failure("MissingParameterValueException", "ArchiveId is required for an archive-retrieval job.")
		}
		if tier, sent := parameters["Tier"]; sent {
			job.tier = dataText(tier)
		}
		if glacierTierDelay[job.tier] == 0 {
			return nil, Failure("InvalidParameterValueException", "Tier must be Expedited, Standard or Bulk.")
		}
		delay = glacierTierDelay[job.tier]
		err = glacierRefuse(parameters, "archive-retrieval", "Format", "InventoryRetrievalParameters", "OutputLocation", "SelectParameters", "SNSTopic")
	case "inventory-retrieval":
		job.action = "InventoryRetrieval"
		if format, sent := parameters["Format"]; sent && format != "JSON" {
			return nil, Failure("InvalidParameterValueException", "The simulator returns a vault inventory as JSON only.")
		}
		err = glacierRefuse(parameters, "inventory-retrieval", "ArchiveId", "RetrievalByteRange", "Tier", "InventoryRetrievalParameters", "OutputLocation", "SelectParameters", "SNSTopic")
	case "select":
		return nil, Failure("InvalidParameterValueException", "Select jobs are not supported by the simulator.")
	case nil:
		return nil, Failure("MissingParameterValueException", "The job parameters must name a Type.")
	default:
		return nil, Failure("InvalidParameterValueException", "Type must be archive-retrieval or inventory-retrieval.")
	}
	if err == nil {
		err = glacierText("Description", job.description)
	}
	if err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	job.created, job.completes = now, now+delay.Milliseconds()
	job.expires = job.completes + glacierOutputHeld.Milliseconds()
	err = q.commit(func(tx *sql.Tx) error {
		vault, err := glacierVault(tx, arn)
		if err != nil {
			return err
		}
		if err := glacierExpire(tx, q.region, now); err != nil {
			return err
		}
		var held int
		if err := tx.QueryRow("SELECT count(*) FROM aws_glacier_jobs WHERE vault=?", arn).Scan(&held); err != nil {
			return err
		}
		if held >= glacierVaultJobs {
			return &fault{kind: "limit", message: "The simulator holds at most 50 jobs per vault; a job leaves 24 hours after it completes."}
		}
		if job.action == "ArchiveRetrieval" {
			err = glacierRetrieve(tx, &job, byteRange, ranged, q.region, now)
		} else {
			job.output, err = glacierTakeInventory(tx, vault, now)
		}
		if err != nil {
			return err
		}
		if err := glacierRoom(tx, q.region, len(job.output)); err != nil {
			return err
		}
		if job.seq, err = nextSeq(tx); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO aws_glacier_jobs(id, vault, region, seq, action, description, tier, archive, archive_description,
 archive_size, archive_hash, range_start, range_end, range_hash, created_ms, completes_ms, expires_ms, output) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			job.id, job.vault, q.region, job.seq, job.action, job.description, job.tier, job.archive, job.archiveDescription,
			job.archiveSize, job.archiveHash, job.rangeStart, job.rangeEnd, job.rangeHash, job.created, job.completes, job.expires, job.output)
		return err
	})
	if err != nil {
		return nil, err
	}
	location := "/" + q.e.cfg.Account + "/vaults/" + dataText(q.input["vaultName"]) + "/jobs/" + job.id
	return map[string]any{"location": location, "jobId": job.id}, nil
}

func glacierDescribeJob(q *request) (map[string]any, error) {
	arn, err := q.glacierAuthorize()
	if err != nil {
		return nil, err
	}
	if _, err := glacierVault(q.e.store.db, arn); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	job, err := glacierFindJob(q.e.store.db, arn, dataText(q.input["jobId"]), now, false)
	if err != nil {
		return nil, err
	}
	return job.describe(now), nil
}

func glacierListJobs(q *request) (map[string]any, error) {
	arn, err := q.glacierAuthorize()
	if err != nil {
		return nil, err
	}
	limit := 50
	if text, sent := q.input["limit"].(string); sent {
		if limit, err = strconv.Atoi(text); err != nil || limit < 1 || limit > 50 || text != strconv.Itoa(limit) {
			return nil, Failure("InvalidParameterValueException", "limit must be an integer from 1 to 50.")
		}
	}
	status, byStatus := q.input["statuscode"].(string)
	if byStatus && status != "InProgress" && status != "Succeeded" && status != "Failed" {
		return nil, Failure("InvalidParameterValueException", "The job status code is not valid: "+status)
	}
	completed, byCompleted := q.input["completed"].(string)
	if byCompleted && completed != "true" && completed != "false" {
		return nil, Failure("InvalidParameterValueException", "completed must be true or false.")
	}
	// A marker continues only the listing it came from: the same vault and filters.
	scope, after := fingerprint(map[string]any{"vault": arn, "statuscode": q.input["statuscode"], "completed": q.input["completed"]}), int64(0)
	if marker, sent := q.input["marker"].(string); sent {
		var bound bool
		if after, bound = pageAfter(marker, q.op.Name, q.region, scope); !bound {
			return nil, &fault{kind: "token", message: "The marker does not belong to this ListJobs request."}
		}
	}
	if _, err := glacierVault(q.e.store.db, arn); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+glacierJobColumns+", NULL FROM aws_glacier_jobs WHERE vault=? AND seq>? AND expires_ms>? ORDER BY seq", arn, after, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs, out := []any{}, map[string]any{}
	for rows.Next() {
		job, err := glacierScanJob(rows)
		if err != nil {
			return nil, err
		}
		// No local job fails, so the Failed filter matches none.
		done := now >= job.completes
		if byStatus && (status == "Failed" || (status == "Succeeded") != done) || byCompleted && (completed == "true") != done {
			continue
		}
		if len(jobs) == limit {
			out["Marker"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		jobs, after = append(jobs, job.describe(now)), job.seq
	}
	out["JobList"] = jobs
	return out, rows.Err()
}

func glacierGetJobOutput(q *request) (map[string]any, error) {
	arn, err := q.glacierAuthorize()
	if err != nil {
		return nil, err
	}
	if _, err := glacierVault(q.e.store.db, arn); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	job, err := glacierFindJob(q.e.store.db, arn, dataText(q.input["jobId"]), now, true)
	if err != nil {
		return nil, err
	}
	if now < job.completes {
		return nil, Failure("InvalidParameterValueException", "The job is not currently available for download: "+job.id)
	}
	total := int64(len(job.output))
	start, end := int64(0), total-1
	out := map[string]any{"status": int64(200), "acceptRanges": "bytes", "contentType": "application/json"}
	if text, sent := q.input["range"].(string); sent {
		match := glacierOutputRange.FindStringSubmatch(text)
		if match == nil {
			return nil, Failure("InvalidParameterValueException", "Range must have the form bytes=StartByteValue-EndByteValue.")
		}
		start, _ = strconv.ParseInt(match[1], 10, 64)
		end, _ = strconv.ParseInt(match[2], 10, 64)
		if start > end || end >= total {
			return nil, Failure("InvalidParameterValueException", fmt.Sprintf("Range %s lies outside the %d bytes of job output.", text, total))
		}
		out["status"], out["contentRange"] = int64(206), fmt.Sprintf("bytes %d-%d/%d", start, end, total)
	}
	out["body"] = job.output[start : end+1]
	if job.action == "InventoryRetrieval" {
		return out, nil
	}
	out["contentType"] = "application/octet-stream"
	if job.archiveDescription != "" {
		out["archiveDescription"] = job.archiveDescription
	}
	// A checksum is sent only when both the retrieved range and the
	// downloaded range are tree-hash aligned.
	if job.rangeHash != "" && glacierTreeHashAligned(start, end, total) {
		out["checksum"] = glacierTreeHash(job.output[start : end+1])
	}
	return out, nil
}
