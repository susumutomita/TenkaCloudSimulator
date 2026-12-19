package catalog

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const kinesisSchema = `
CREATE TABLE IF NOT EXISTS aws_kinesis_authority(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
CREATE TABLE IF NOT EXISTS aws_kinesis_records(
 sequence INTEGER PRIMARY KEY AUTOINCREMENT, stream INTEGER NOT NULL, shard INTEGER NOT NULL,
 partition_key TEXT NOT NULL, data BLOB NOT NULL, arrived INTEGER NOT NULL, expires INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_kinesis_shard ON aws_kinesis_records(stream,shard,sequence);
CREATE INDEX IF NOT EXISTS aws_kinesis_expiry ON aws_kinesis_records(expires);
CREATE TRIGGER IF NOT EXISTS aws_kinesis_delete_stream AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='kinesis' AND OLD.kind='stream' BEGIN
 DELETE FROM aws_kinesis_records WHERE stream=OLD.seq;
 SELECT RAISE(ABORT,'stream records were not retired') WHERE EXISTS(SELECT 1 FROM aws_kinesis_records WHERE stream=OLD.seq);
END;`

func (e *Engine) openKinesisRecords() error {
	tx, err := e.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(kinesisSchema); err != nil {
		return err
	}
	key := make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT OR IGNORE INTO aws_kinesis_authority VALUES(1,?)", key); err != nil {
		return err
	}
	if err = tx.QueryRow("SELECT key FROM aws_kinesis_authority WHERE id=1").Scan(&key); err != nil {
		return err
	}
	if len(key) != len(e.kinesisCursorKey) {
		return errors.New("invalid Kinesis iterator authority")
	}
	copy(e.kinesisCursorKey[:], key)
	return tx.Commit()
}

func kinesisInvalid(message string) error { return Failure("InvalidArgumentException", message) }

type kinesisCursor struct {
	Kind    string `json:"k"`
	Region  string `json:"r"`
	Name    string `json:"n"`
	Stream  int64  `json:"s"`
	Shard   int64  `json:"h"`
	After   int64  `json:"a"`
	Expires int64  `json:"e"`
}

func (q *request) kinesisToken(kind string, stream row, shard, after int64, now time.Time) string {
	raw, _ := json.Marshal(kinesisCursor{kind, q.region, stream.Name, stream.Seq, shard, after, now.Add(5 * time.Minute).UnixMilli()})
	mac := hmac.New(sha256.New, q.e.kinesisCursorKey[:])
	mac.Write(raw)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (q *request) parseKinesisToken(token, kind string) (kinesisCursor, error) {
	var c kinesisCursor
	payload, tag, ok := strings.Cut(token, ".")
	raw, e1 := base64.RawURLEncoding.Strict().DecodeString(payload)
	signature, e2 := base64.RawURLEncoding.Strict().DecodeString(tag)
	mac := hmac.New(sha256.New, q.e.kinesisCursorKey[:])
	mac.Write(raw)
	if !ok || e1 != nil || e2 != nil || !hmac.Equal(signature, mac.Sum(nil)) || json.Unmarshal(raw, &c) != nil || c.Kind != kind || c.Region != q.region {
		return c, kinesisInvalid("The continuation does not identify a local stream for this operation and Region.")
	}
	return c, nil
}

func kinesisHours(r row) (int64, error) {
	n, ok := Number(r.Document["RetentionPeriodHours"])
	if !ok || n < 24 || n > 8760 || float64(int64(n)) != n {
		return 0, errors.New("invalid Kinesis retention in stored stream")
	}
	return int64(n), nil
}

func (q *request) changeKinesisRetention(tx *sql.Tx, replacement row) error {
	before, err := findARN(tx, "kinesis", replacement.ARN)
	if err != nil {
		return err
	}
	if before.Seq != replacement.Seq || before.Generation != replacement.Generation {
		return &fault{kind: "conflict", message: "The stream changed during retention update."}
	}
	old, err := kinesisHours(before)
	if err != nil {
		return err
	}
	hours, err := kinesisHours(replacement)
	if err != nil {
		return err
	}
	if q.op.Name == "IncreaseStreamRetentionPeriod" && hours <= old || q.op.Name == "DecreaseStreamRetentionPeriod" && hours >= old {
		return kinesisInvalid("The retention period must move in the requested direction.")
	}
	now := q.e.cfg.Now().UnixMilli()
	age := hours * time.Hour.Milliseconds()
	if _, err = tx.ExecContext(q.ctx, `DELETE FROM aws_kinesis_records WHERE stream=? AND (expires<=? OR arrived+?<=?)`, before.Seq, now, age, now); err != nil {
		return err
	}
	var untrimmed bool
	if err = tx.QueryRowContext(q.ctx, `SELECT EXISTS(SELECT 1 FROM aws_kinesis_records WHERE stream=? AND (expires<=? OR arrived+?<=?))`, before.Seq, now, age, now).Scan(&untrimmed); err != nil {
		return err
	}
	if untrimmed {
		return errors.New("expired Kinesis records were not removed before extending retention")
	}
	if _, err = tx.ExecContext(q.ctx, `UPDATE aws_kinesis_records SET expires=arrived+? WHERE stream=?`, age, before.Seq); err != nil {
		return err
	}
	var invalid bool
	err = tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_kinesis_records WHERE stream=? AND (expires<=? OR expires!=arrived+?))", before.Seq, now, age).Scan(&invalid)
	if err == nil && invalid {
		return errors.New("Kinesis retention update was not recorded")
	}
	return err
}

func (q *request) kinesisData() (map[string]any, error) {
	key, _ := q.input["StreamName"].(string)
	arn, _ := q.input["StreamARN"].(string)
	var c kinesisCursor
	var err error
	next, isPage := q.input["NextToken"].(string)
	iterator, isRead := q.input["ShardIterator"].(string)
	if isPage {
		if key != "" || arn != "" || q.input["ExclusiveStartShardId"] != nil || q.input["StreamCreationTimestamp"] != nil || q.input["ShardFilter"] != nil {
			return nil, kinesisInvalid("NextToken cannot be combined with stream or shard selectors.")
		}
		c, err = q.parseKinesisToken(next, "list")
	} else if isRead {
		c, err = q.parseKinesisToken(iterator, "records")
	}
	if err != nil {
		return nil, err
	}
	if isPage || isRead {
		key = c.Name
	}
	prefix := fmt.Sprintf("arn:aws:kinesis:%s:%s:stream/", q.region, q.e.cfg.Account)
	if arn != "" {
		name, ok := strings.CutPrefix(arn, prefix)
		if !ok || key != "" && name != key {
			return nil, kinesisInvalid("StreamARN and stream identity must match the current request.")
		}
		key = name
	}
	if key == "" {
		return nil, kinesisInvalid("Supply the stream name, ARN or corresponding continuation.")
	}
	if err = q.authorize(prefix + key); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := q.e.cfg.Now().UTC()
	if (isPage || isRead) && now.UnixMilli() >= c.Expires {
		code := "ExpiredIteratorException"
		if isPage {
			code = "ExpiredNextTokenException"
		}
		return nil, Failure(code, "The five-minute continuation has expired.")
	}
	stream, err := findARN(tx, "kinesis", prefix+key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Failure("ResourceNotFoundException", "The stream does not exist.")
	}
	if err != nil {
		return nil, err
	}
	if (isPage || isRead) && c.Stream != stream.Seq {
		return nil, kinesisInvalid("The continuation belongs to a previous stream incarnation.")
	}
	if err = q.fisKinesisFault(tx, stream, now); err != nil {
		return nil, err
	}
	var output map[string]any
	switch q.op.Name {
	case "DescribeStream", "ListShards":
		output, err = q.kinesisShards(stream, c, now)
	case "PutRecord", "PutRecords":
		output, err = q.kinesisAppend(tx, stream, now)
	default:
		if _, err = tx.ExecContext(q.ctx, `DELETE FROM aws_kinesis_records WHERE stream=? AND expires<=?`, stream.Seq, now.UnixMilli()); err == nil {
			if q.op.Name == "GetShardIterator" {
				output, err = q.kinesisIterator(tx, stream, now)
			} else {
				output, err = q.kinesisRead(tx, stream, c, now)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if err = q.commitMutation(tx); err != nil {
		return nil, err
	}
	return output, nil
}

func kinesisSequence(ctx context.Context, tx *sql.Tx, stream, shard, seq int64) (string, error) {
	var key string
	err := tx.QueryRowContext(ctx, `SELECT partition_key FROM aws_kinesis_records WHERE stream=? AND shard=? AND sequence=?`, stream, shard, seq).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", kinesisInvalid("The sequence number must name a retained record in the requested shard.")
	}
	return key, err
}
