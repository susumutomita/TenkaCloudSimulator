package catalog

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"math"
	"strconv"
	"time"
)

const (
	kinesisRecordBytes   = 64 << 10
	kinesisStreamRecords = 1024
	kinesisStreamBytes   = 4 << 20
	kinesisTeamRecords   = 8192
	kinesisTeamBytes     = 16 << 20
	kinesisPageRecords   = 100
	kinesisPageBytes     = 256 << 10
)

type kinesisEntry struct {
	key   string
	data  []byte
	shard int64
}

func (q *request) kinesisInputs(stream row) ([]kinesisEntry, error) {
	count, err := kinesisShardCount(stream)
	if err != nil {
		return nil, err
	}
	inputs := []any{q.input}
	if q.op.Name == "PutRecords" {
		inputs = q.input["Records"].([]any)
	}
	entries := make([]kinesisEntry, 0, len(inputs))
	for _, value := range inputs {
		item := value.(map[string]any)
		key := item["PartitionKey"].(string)
		data := item["Data"].([]byte)
		if len(data)+len(key) > kinesisRecordBytes {
			return nil, kinesisInvalid("A local record may contain at most 64 KiB of data and UTF-8 partition key.")
		}
		explicit, _ := item["ExplicitHashKey"].(string)
		shard, err := kinesisShardFor(key, explicit, count)
		if err != nil {
			return nil, err
		}
		entries = append(entries, kinesisEntry{key, data, shard})
	}
	return entries, nil
}

const kinesisSizeSQL = `sum(length(data)+length(CAST(partition_key AS BLOB)))`

func (q *request) kinesisAppend(tx *sql.Tx, stream row, now time.Time) (map[string]any, error) {
	if stream.Document["EncryptionType"] != "NONE" {
		return nil, kinesisInvalid("Record writes require NONE encryption; the local KMS setting does not encrypt stream data.")
	}
	entries, err := q.kinesisInputs(stream)
	if err != nil {
		return nil, err
	}
	hours, err := kinesisHours(stream)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(q.ctx, "DELETE FROM aws_kinesis_records WHERE expires<=?", now.UnixMilli()); err != nil {
		return nil, err
	}
	if prior, ok := q.input["SequenceNumberForOrdering"].(string); ok {
		n, err := strconv.ParseInt(prior, 10, 64)
		if err != nil || n <= 0 || strconv.FormatInt(n, 10) != prior {
			return nil, kinesisInvalid("Invalid local ordering sequence.")
		}
		key, err := kinesisSequence(q.ctx, tx, stream.Seq, entries[0].shard, n)
		if err != nil {
			return nil, err
		}
		if key != entries[0].key {
			return nil, kinesisInvalid("The ordering sequence belongs to another partition key.")
		}
	}
	var total, totalBytes, scoped, scopedBytes int64
	if err = tx.QueryRowContext(q.ctx, "SELECT count(*),coalesce("+kinesisSizeSQL+",0) FROM aws_kinesis_records").Scan(&total, &totalBytes); err != nil {
		return nil, err
	}
	if err = tx.QueryRowContext(q.ctx, "SELECT count(*),coalesce("+kinesisSizeSQL+",0) FROM aws_kinesis_records WHERE stream=?", stream.Seq).Scan(&scoped, &scopedBytes); err != nil {
		return nil, err
	}
	results := make([]any, 0, len(entries))
	failed := 0
	for _, entry := range entries {
		size := int64(len(entry.data) + len(entry.key))
		if total >= kinesisTeamRecords || scoped >= kinesisStreamRecords || totalBytes+size > kinesisTeamBytes || scopedBytes+size > kinesisStreamBytes {
			const code = "ProvisionedThroughputExceededException"
			const msg = "The local stored record budget is full."
			if q.op.Name == "PutRecord" {
				return nil, Failure(code, msg)
			}
			results = append(results, map[string]any{"ErrorCode": code, "ErrorMessage": msg})
			failed++
			continue
		}
		var seq int64
		expires := now.Add(time.Duration(hours) * time.Hour).UnixMilli()
		err = tx.QueryRowContext(q.ctx, `INSERT INTO aws_kinesis_records(stream,shard,partition_key,data,arrived,expires) VALUES(?,?,?,?,?,?) RETURNING sequence`, stream.Seq, entry.shard, entry.key, entry.data, now.UnixMilli(), expires).Scan(&seq)
		if err != nil {
			return nil, err
		}
		var recorded bool
		err = tx.QueryRowContext(q.ctx, `SELECT EXISTS(SELECT 1 FROM aws_kinesis_records WHERE sequence=? AND stream=? AND shard=? AND partition_key=? AND data=? AND arrived=? AND expires=?)`, seq, stream.Seq, entry.shard, entry.key, entry.data, now.UnixMilli(), expires).Scan(&recorded)
		if err != nil {
			return nil, err
		}
		if !recorded {
			return nil, errors.New("Kinesis record was not persisted")
		}
		result := map[string]any{"ShardId": kinesisShardID(entry.shard), "SequenceNumber": strconv.FormatInt(seq, 10)}
		if q.op.Name == "PutRecord" {
			result["EncryptionType"] = "NONE"
			return result, nil
		}
		results = append(results, result)
		total++
		scoped++
		totalBytes += size
		scopedBytes += size
	}
	return map[string]any{"FailedRecordCount": failed, "Records": results, "EncryptionType": "NONE"}, nil
}

// kinesisRecord is a retained record of a shard.
type kinesisRecord struct {
	sequence, arrived int64
	key               string
	data              []byte
}

// kinesisPage reads at most limit records of a shard, oldest first, within
// kinesisPageBytes: those after one sequence number and up to another.
func (q *request) kinesisPage(tx *sql.Tx, stream, shard, after, until, limit int64, now time.Time) ([]kinesisRecord, error) {
	rows, err := tx.QueryContext(q.ctx, `SELECT sequence,partition_key,data,arrived FROM aws_kinesis_records WHERE stream=? AND shard=? AND sequence>? AND sequence<=? AND expires>? ORDER BY sequence LIMIT ?`, stream, shard, after, until, now.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []kinesisRecord
	used := 0
	for rows.Next() {
		var r kinesisRecord
		if err = rows.Scan(&r.sequence, &r.key, &r.data, &r.arrived); err != nil {
			return nil, err
		}
		if used += len(r.data) + len(r.key); used > kinesisPageBytes {
			break
		}
		page = append(page, r)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return page, rows.Close()
}

func (q *request) kinesisRead(tx *sql.Tx, stream row, c kinesisCursor, now time.Time) (map[string]any, error) {
	limit := int64(kinesisPageRecords)
	if v, ok := q.input["Limit"].(int64); ok {
		if v > 10000 {
			return nil, kinesisInvalid("GetRecords Limit must be at most 10000.")
		}
		limit = min(limit, v)
	}
	page, err := q.kinesisPage(tx, stream.Seq, c.Shard, c.After, math.MaxInt64, limit, now)
	if err != nil {
		return nil, err
	}
	after := c.After
	var lastTime int64
	records := []any{}
	for _, r := range page {
		after, lastTime = r.sequence, r.arrived
		records = append(records, map[string]any{"SequenceNumber": strconv.FormatInt(r.sequence, 10), "ApproximateArrivalTimestamp": float64(r.arrived) / 1000, "Data": base64.StdEncoding.EncodeToString(r.data), "PartitionKey": r.key, "EncryptionType": "NONE"})
	}
	var tip sql.NullInt64
	err = tx.QueryRowContext(q.ctx, `SELECT max(arrived) FROM aws_kinesis_records WHERE stream=? AND shard=? AND sequence>? AND expires>?`, stream.Seq, c.Shard, after, now.UnixMilli()).Scan(&tip)
	if err != nil {
		return nil, err
	}
	var lag int64
	if tip.Valid && len(records) > 0 {
		lag = max(int64(0), tip.Int64-lastTime)
	}
	return map[string]any{"Records": records, "NextShardIterator": q.kinesisToken("records", stream, c.Shard, after, now), "MillisBehindLatest": lag}, nil
}
