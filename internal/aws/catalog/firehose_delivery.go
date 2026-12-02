package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// FirehoseDestination carries the immutable native identities checked at first
// binding and each subsequent use. Routes never accept these fields from clients.
type FirehoseDestination struct {
	Stream, Region, RoleARN, Bucket, Prefix, RoleID, BucketCreated, BucketGeneration string
}

type FirehoseOutput struct {
	Key  string
	Data []byte
}

// A nil output verifies the binding without writing. Non-nil data and removal
// of the corresponding queue records must share the caller's transaction.
type FirehoseSink func(context.Context, *sql.Tx, FirehoseDestination, string, *FirehoseOutput) (FirehoseDestination, error)

const firehoseSchema = `CREATE TABLE IF NOT EXISTS aws_firehose_destinations (
 stream INTEGER PRIMARY KEY, arn TEXT NOT NULL UNIQUE REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 name TEXT NOT NULL, region TEXT NOT NULL, role TEXT NOT NULL, bucket TEXT NOT NULL, prefix TEXT NOT NULL,
 role_id TEXT NOT NULL, bucket_created TEXT NOT NULL, size_bytes INTEGER NOT NULL, seconds INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS aws_firehose_bucket_bindings (
 stream INTEGER PRIMARY KEY REFERENCES aws_firehose_destinations(stream) ON DELETE CASCADE,
 generation TEXT NOT NULL CHECK(length(generation)=32));
 CREATE TABLE IF NOT EXISTS aws_firehose_records (
 sequence INTEGER PRIMARY KEY AUTOINCREMENT, stream INTEGER NOT NULL REFERENCES aws_firehose_destinations(stream) ON DELETE CASCADE,
 record_id TEXT NOT NULL UNIQUE, admitted INTEGER NOT NULL, payload BLOB NOT NULL);
 CREATE INDEX IF NOT EXISTS aws_firehose_records_stream ON aws_firehose_records(stream,sequence)`

const fhMiB = 1 << 20

var firehosePrefix = regexp.MustCompile(`^[a-zA-Z0-9._/-]{0,180}$`)

type firehoseStream struct {
	seq int64
	arn string
	FirehoseDestination
	size, interval int64
}

func firehoseState(ctx context.Context, tx *sql.Tx, seq int64) (firehoseStream, error) {
	s := firehoseStream{seq: seq}
	err := tx.QueryRowContext(ctx, `SELECT d.arn,d.name,d.region,d.role,d.bucket,d.prefix,d.role_id,d.bucket_created,coalesce(b.generation,''),d.size_bytes,d.seconds
 FROM aws_firehose_destinations d LEFT JOIN aws_firehose_bucket_bindings b ON b.stream=d.stream WHERE d.stream=?`, seq).Scan(&s.arn, &s.Stream, &s.Region, &s.RoleARN, &s.Bucket, &s.Prefix, &s.RoleID, &s.BucketCreated, &s.BucketGeneration, &s.size, &s.interval)
	if err == nil && (s.RoleID == "" || s.BucketGeneration == "") {
		return s, Failure("ServiceUnavailableException", "The stored delivery destination has no verified bucket or role generation.")
	}
	return s, err
}
func firehoseKey(s FirehoseDestination, id string, t time.Time) string {
	t = t.UTC()
	return s.Prefix + t.Format("2006/01/02/15/") + s.Stream + "-1-" + t.Format("2006-01-02-15-04-05") + "-" + id
}

func (q *request) configureFirehose(r row) (firehoseStream, error) {
	dests, _ := r.Document["Destinations"].([]any)
	if len(dests) != 1 {
		return firehoseStream{}, invalid("One local S3 destination is required.")
	}
	dest, _ := dests[0].(map[string]any)
	d, _ := dest["ExtendedS3DestinationDescription"].(map[string]any)
	prefix := dataText(d["Prefix"])
	enc, _ := d["EncryptionConfiguration"].(map[string]any)
	hints, _ := d["BufferingHints"].(map[string]any)
	size, hasSize := hints["SizeInMBs"].(int64)
	seconds, hasInterval := hints["IntervalInSeconds"].(int64)
	if !hasSize || !hasInterval || size < 1 || size > 5 || seconds < 0 || seconds > 900 || !firehosePrefix.MatchString(prefix) ||
		d["CompressionFormat"] != "UNCOMPRESSED" || len(enc) != 1 || enc["NoEncryptionConfig"] != "NoEncryption" {
		return firehoseStream{}, Failure("InvalidArgumentException", "Local delivery requires uncompressed, unencrypted bytes, a literal S3 prefix, 1–5 MiB and 0–900 seconds.")
	}
	for k := range d {
		switch k {
		case "RoleARN", "BucketARN", "Prefix", "BufferingHints", "CompressionFormat", "EncryptionConfiguration":
		default:
			return firehoseStream{}, Failure("InvalidArgumentException", "This S3 destination feature is unavailable for local delivery.")
		}
	}
	if c, _ := r.Document["DeliveryStreamEncryptionConfiguration"].(map[string]any); c["Status"] != "DISABLED" {
		return firehoseStream{}, Failure("InvalidArgumentException", "Encrypted Firehose delivery is unavailable.")
	}
	s := firehoseStream{FirehoseDestination: FirehoseDestination{Stream: r.Name, Region: q.region, RoleARN: dataText(d["RoleARN"]), Bucket: strings.TrimPrefix(dataText(d["BucketARN"]), "arn:aws:s3:::"), Prefix: prefix}, size: size * fhMiB, interval: seconds}
	if q.e.cfg.AuthorizeSnapshot == nil {
		return s, errors.New("Firehose caller snapshot unavailable")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return s, err
	}
	if decide == nil {
		return s, errors.New("Firehose caller evaluator unavailable")
	}
	if err = q.checkDecision(decide("firehose:CreateDeliveryStream", r.ARN)); err != nil {
		return s, err
	}
	return s, q.checkDecision(decide("iam:PassRole", s.RoleARN))
}

func (q *request) bindFirehose(tx *sql.Tx, r row, s firehoseStream) error {
	key := firehoseKey(s.FirehoseDestination, "00000000-0000-4000-8000-000000000000", q.now())
	d, err := q.e.cfg.FirehoseS3(q.ctx, tx, s.FirehoseDestination, key, nil)
	if err != nil {
		return err
	}
	err = exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_firehose_destinations(stream,arn,name,region,role,bucket,prefix,role_id,bucket_created,size_bytes,seconds)VALUES(?,?,?,?,?,?,?,?,?,?,?)`, r.Seq, r.ARN, d.Stream, d.Region, d.RoleARN, d.Bucket, d.Prefix, d.RoleID, d.BucketCreated, s.size, s.interval))
	if err != nil {
		return err
	}
	if err = exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_firehose_bucket_bindings(stream,generation) VALUES(?,?)", r.Seq, d.BucketGeneration)); err != nil {
		return err
	}
	s.seq, s.arn, s.FirehoseDestination = r.Seq, r.ARN, d
	stored, err := firehoseState(q.ctx, tx, r.Seq)
	if err != nil {
		return err
	}
	if stored != s {
		return errors.New("Firehose destination was not stored as bound")
	}
	return nil
}

// Firehose paginates by the last lexicographic stream name, including after
// that stream is deleted. No opaque simulator token is part of this API.
func (q *request) listFirehoseStreams() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, ok := q.input["Limit"].(int64)
	if !ok {
		limit = 10
	}
	filter := dataText(q.input["DeliveryStreamType"])
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT name FROM aws_catalog_resources
 WHERE service='firehose' AND kind='deliveryStream' AND region=? AND name>?
 AND (?='' OR json_extract(document,'$.DeliveryStreamType')=?) ORDER BY name LIMIT ?`,
		q.region, dataText(q.input["ExclusiveStartDeliveryStreamName"]), filter, filter, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	more := int64(len(names)) > limit
	if more {
		names = names[:limit]
	}
	return map[string]any{"DeliveryStreamNames": names, "HasMoreDeliveryStreams": more}, nil
}

func (q *request) describeFirehoseStream() (map[string]any, error) {
	r, parent, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if after := dataText(q.input["ExclusiveStartDestinationId"]); after != "" {
		destinations, _ := r.Document["Destinations"].([]any)
		if len(destinations) != 1 {
			return nil, invalid("Unknown destination ID for this stream.")
		}
		destination, _ := destinations[0].(map[string]any)
		if after != dataText(destination["DestinationId"]) {
			return nil, Failure("InvalidArgumentException", "Unknown destination ID for this stream.")
		}
		r.Document["Destinations"] = []any{}
	}
	return q.output(r, parent), nil
}

func (q *request) firehoseRecords() (map[string]any, error) {
	name := dataText(q.input["DeliveryStreamName"])
	arn := q.formatARN(q.resource(), name, name, nil)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if q.e.cfg.FirehoseS3 == nil {
		return nil, Failure("ServiceUnavailableException", "Local Firehose delivery is disabled.")
	}
	batch := q.op.Name == "PutRecordBatch"
	items := []any{q.input["Record"]}
	if batch {
		items, _ = q.input["Records"].([]any)
	}
	if len(items) < 1 || len(items) > 32 {
		return nil, invalid("A local batch admits one to 32 records.")
	}
	records := make([][]byte, 0, len(items))
	total := 0
	for _, item := range items {
		record, _ := item.(map[string]any)
		b, ok := record["Data"].([]byte)
		if !ok || len(b) > 64<<10 {
			return nil, invalid("A local record admits at most 64 KiB.")
		}
		total += len(b)
		records = append(records, b)
	}
	if total > 128<<10 {
		return nil, invalid("A local batch admits at most 128 KiB.")
	}
	tx, err := q.beginMutation()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := findARN(tx, "firehose", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", message: "The delivery stream does not exist."}
	}
	if err != nil {
		return nil, err
	}
	s, err := firehoseState(q.ctx, tx, r.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Failure("InvalidArgumentException", "This stream has no verified delivery destination.")
	}
	if err != nil {
		return nil, err
	}
	now := q.now()
	if _, err = tx.ExecContext(q.ctx, "DELETE FROM aws_firehose_records WHERE stream=? AND admitted<=?", s.seq, now.Add(-24*time.Hour).UnixMilli()); err != nil {
		return nil, err
	}
	var used, count int
	if err = tx.QueryRowContext(q.ctx, "SELECT coalesce(sum(length(payload)),0),count(*) FROM aws_firehose_records").Scan(&used, &count); err != nil {
		return nil, err
	}
	if total+used > 32*fhMiB || count+len(records) > 8192 {
		return nil, Failure("ServiceUnavailableException", "The local Firehose buffer is full.")
	}
	response := make([]any, 0, len(records))
	for _, b := range records {
		id, err := newID("uuid", "")
		if err != nil {
			return nil, err
		}
		if len(response) == 0 {
			if _, err = q.e.cfg.FirehoseS3(q.ctx, tx, s.FirehoseDestination, firehoseKey(s.FirehoseDestination, id, now), nil); err != nil {
				return nil, err
			}
		}
		if _, err = tx.ExecContext(q.ctx, "INSERT INTO aws_firehose_records(stream,record_id,admitted,payload)VALUES(?,?,?,?)", s.seq, id, now.UnixMilli(), b); err != nil {
			return nil, err
		}
		var recorded bool
		err = tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_firehose_records WHERE stream=? AND record_id=? AND admitted=? AND payload=?)", s.seq, id, now.UnixMilli(), b).Scan(&recorded)
		if err != nil {
			return nil, err
		}
		if !recorded {
			return nil, errors.New("Firehose record was not persisted")
		}
		response = append(response, map[string]any{"RecordId": id})
	}
	if err = q.e.flushFirehose(q.ctx, tx, s, now); err != nil {
		return nil, err
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	if batch {
		return map[string]any{"FailedPutCount": 0, "RequestResponses": response}, nil
	}
	return response[0].(map[string]any), nil
}

func (e *Engine) flushFirehose(ctx context.Context, tx *sql.Tx, s firehoseStream, now time.Time) error {
	var first sql.NullInt64
	var amount int64
	if err := tx.QueryRowContext(ctx, "SELECT min(admitted),coalesce(sum(length(payload)),0) FROM aws_firehose_records WHERE stream=?", s.seq).Scan(&first, &amount); err != nil {
		return err
	}
	if first.Valid && first.Int64 <= now.Add(-24*time.Hour).UnixMilli() {
		return errors.New("expired Firehose records were not retired")
	}
	if !first.Valid || amount < s.size && now.UnixMilli() < first.Int64+s.interval*1000 {
		return nil
	}
	if amount > 6*fhMiB {
		return fmt.Errorf("Firehose buffer exceeds the validated S3 delivery size")
	}
	rows, err := tx.QueryContext(ctx, "SELECT record_id,admitted,payload FROM aws_firehose_records WHERE stream=? ORDER BY sequence", s.seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	var data bytes.Buffer
	var key string
	for rows.Next() {
		var id string
		var at int64
		var body []byte
		if err = rows.Scan(&id, &at, &body); err != nil {
			return err
		}
		if key == "" {
			key = firehoseKey(s.FirehoseDestination, id, time.UnixMilli(at))
		}
		data.Write(body)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	// Exhausting the single SQLite result closes its cursor. The aggregate and
	// ordered read share this transaction, so a due nonempty queue has a key.
	if _, err = e.cfg.FirehoseS3(ctx, tx, s.FirehoseDestination, key, &FirehoseOutput{Key: key, Data: data.Bytes()}); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM aws_firehose_records WHERE stream=?", s.seq); err != nil {
		return err
	}
	var pending bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_firehose_records WHERE stream=?)", s.seq).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return errors.New("published Firehose records were not acknowledged")
	}
	return nil
}

// RunFirehoseDelivery owns only this engine's database. Shutdown cancels the
// current transaction and leaves committed input available for the next run.
func (e *Engine) RunFirehoseDelivery(ctx context.Context) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.deliverFirehoseDue(ctx)
		}
	}
}
func (e *Engine) deliverFirehoseDue(ctx context.Context) {
	now := e.cfg.Now().UTC()
	cutoff := now.Add(-24 * time.Hour).UnixMilli()
	rows, err := e.store.db.QueryContext(ctx, "SELECT stream,min(admitted) FROM aws_firehose_records GROUP BY stream ORDER BY stream")
	if err != nil {
		return
	}
	var streams []int64
	var expired bool
	for rows.Next() {
		var seq, oldest int64
		if err = rows.Scan(&seq, &oldest); err != nil {
			break
		}
		streams = append(streams, seq)
		expired = expired || oldest <= cutoff
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return
	}
	// Expired input must leave the quota even when younger records cannot be delivered.
	if expired {
		if _, err = e.store.db.ExecContext(ctx, "DELETE FROM aws_firehose_records WHERE admitted<=?", cutoff); err != nil {
			return
		}
	}
	for _, seq := range streams {
		func() {
			tx, err := e.store.db.BeginTx(ctx, nil)
			if err != nil {
				return
			}
			defer tx.Rollback()
			s, err := firehoseState(ctx, tx, seq)
			if err != nil {
				return
			}
			if err = e.flushFirehose(ctx, tx, s, now); err != nil || ctx.Err() != nil {
				return
			}
			_ = tx.Commit()
		}()
	}
}
