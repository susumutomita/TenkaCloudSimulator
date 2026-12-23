package catalog

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"
	"unicode/utf8"
)

// Kinesis streams as the source and the target of a pipe. A stream keeps its
// records, so a pipe stores how far it has read each shard. The position moves
// in the transaction that delivers, past records in order and never past one
// that failed, except when the retry limits of the pipe discard it.
const pipesSchema = `
CREATE TABLE IF NOT EXISTS aws_pipes_positions(
 pipe TEXT NOT NULL, shard INTEGER NOT NULL, stream INTEGER NOT NULL,
 position INTEGER NOT NULL,             -- the last record that is done
 batch_end INTEGER NOT NULL DEFAULT 0,  -- the last record of the failed batch to retry, or 0
 attempts INTEGER NOT NULL DEFAULT 0,   -- how often that batch failed
 retry_at INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(pipe, shard));
CREATE TRIGGER IF NOT EXISTS aws_pipes_delete_pipe AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='pipes' BEGIN
 DELETE FROM aws_pipes_positions WHERE pipe=OLD.arn;
END;`

const (
	pipesStreamBatch  = kinesisPageRecords
	pipesRetryBackoff = 60 // seconds, the longest pause before a failed batch is read again
	pipesShards       = 1000
)

// pipesShard is the stored position of one shard; end is the last record of
// the batch read from there.
type pipesShard struct {
	index, position, batchEnd, attempts, end int64
}

func pipesStreamParameters(d map[string]any) map[string]any {
	parameters, _ := lookupPath(d, "SourceParameters.KinesisStreamParameters").(map[string]any)
	return parameters
}

// pipesLimit reads MaximumRetryAttempts or MaximumRecordAgeInSeconds; -1, the
// default, is no limit.
func pipesLimit(d map[string]any, member string) int64 {
	if limit, set := Number(pipesStreamParameters(d)[member]); set {
		return int64(limit)
	}
	return -1
}

// pipesStart checks where a stream source starts, and returns the time of
// AT_TIMESTAMP.
func (q *request) pipesStart(d map[string]any) (kind string, at time.Time, err error) {
	parameters := pipesStreamParameters(d)
	kind, _ = parameters["StartingPosition"].(string)
	text, timed := parameters["StartingPositionTimestamp"].(string)
	if kind == "" {
		return "", at, invalid("SourceParameters.KinesisStreamParameters.StartingPosition is required for a stream.")
	}
	if timed != (kind == "AT_TIMESTAMP") {
		return "", at, invalid("StartingPositionTimestamp is required for AT_TIMESTAMP and refused for other starting positions.")
	}
	if timed {
		if at, err = time.Parse(time.RFC3339Nano, text); err != nil || at.After(q.now()) {
			return "", at, invalid("StartingPositionTimestamp cannot be in the future.")
		}
	}
	return kind, at, nil
}

// stream finds the stream an ARN names.
func (p *pipe) stream(arn string) (row, error) {
	stream, err := findARN(p.tx, "kinesis", arn)
	if errors.Is(err, sql.ErrNoRows) {
		err = pipesRefuse("The stream %s does not exist.", arn)
	}
	return stream, err
}

// kinesis is a data request of the pipe on a stream. An AWS FIS experiment
// throttles it like that of any caller.
func (p *pipe) kinesis(op string, stream row, input map[string]any) (*request, error) {
	q := &request{e: p.q.e, region: p.q.region, ctx: p.q.ctx, op: &Op{Name: op}, input: input}
	return q, pipesFault(q.fisKinesisFault(p.tx, stream, p.q.now()))
}

// pipesFault turns the answer a service of the catalog gives its user into a
// delivery failure; storage errors stay as they are.
func pipesFault(err error) error {
	var refused *fault
	if errors.As(err, &refused) {
		return pipesRefuse("%s", refused.message)
	}
	return err
}

// openStream gives a pipe that starts its position in every shard. A pipe that
// already has positions goes on from there.
func (p *pipe) openStream() error {
	stream, err := p.sourceStream()
	if err != nil {
		return err
	}
	shards, err := kinesisShardCount(stream)
	if err != nil {
		return err
	}
	if shards > pipesShards {
		return pipesRefuse("The stream has %d shards; the simulator reads streams of at most %d.", shards, pipesShards)
	}
	kind, at, err := p.q.pipesStart(p.row.Document)
	if err != nil {
		return err
	}
	for shard := range shards {
		position, err := p.q.kinesisPosition(p.tx, stream.Seq, shard, kind, at)
		if err != nil {
			return err
		}
		if _, err = p.tx.ExecContext(p.q.ctx, "INSERT INTO aws_pipes_positions(pipe,shard,stream,position) VALUES(?,?,?,?) ON CONFLICT DO NOTHING", p.row.ARN, shard, stream.Seq, position); err != nil {
			return err
		}
	}
	return nil
}

// sourceStream is the stream the pipe has read so far, not another one that
// took its name.
func (p *pipe) sourceStream() (row, error) {
	stream, err := p.stream(p.text("Source"))
	if err != nil {
		return row{}, err
	}
	var replaced bool
	if err = p.tx.QueryRowContext(p.q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_pipes_positions WHERE pipe=? AND stream!=?)", p.row.ARN, stream.Seq).Scan(&replaced); err == nil && replaced {
		err = pipesRefuse("The stream was deleted and created again. To resume processing, delete the pipe and create a new one.")
	}
	return stream, err
}

// receiveStream reads one batch of each shard that has records to process.
// Records no filter matches, and those over MaximumRecordAgeInSeconds, are not
// processed; the position moves past them.
func (p *pipe) receiveStream(filters []*eventNode, size int64) ([]pipesRead, error) {
	stream, err := p.sourceStream()
	if err != nil {
		return nil, err
	}
	read, err := p.kinesis("GetRecords", stream, nil)
	if err != nil {
		return nil, err
	}
	now := p.q.now()
	shards, err := p.pendingShards(now)
	if err != nil {
		return nil, err
	}
	oldest := int64(math.MinInt64)
	if age := pipesLimit(p.row.Document, "MaximumRecordAgeInSeconds"); age >= 0 {
		oldest = now.UnixMilli() - age*1000
	}
	var reads []pipesRead
	for _, shard := range shards {
		until := shard.batchEnd // A failed batch is retried as it was.
		if until == 0 {
			until = math.MaxInt64
		}
		records, err := read.kinesisPage(p.tx, stream.Seq, shard.index, shard.position, until, size, now)
		if err != nil {
			return nil, err
		}
		shard.end = max(shard.position, shard.batchEnd)
		var messages []PipesMessage
		for _, record := range records {
			shard.end = record.sequence
			message := p.streamMessage(shard.index, record)
			if record.arrived >= oldest && pipesMatches(filters, pipesSourceItem(message.Record).view) {
				messages = append(messages, message)
			}
		}
		if len(messages) > 0 {
			reads = append(reads, pipesRead{messages, &shard})
		} else if err := p.moveTo(&shard, shard.end); err != nil {
			return nil, err
		}
	}
	return reads, nil
}

func (p *pipe) pendingShards(now time.Time) ([]pipesShard, error) {
	rows, err := p.tx.QueryContext(p.q.ctx, `SELECT shard,position,batch_end,attempts FROM aws_pipes_positions p WHERE pipe=? AND retry_at<=?
 AND EXISTS(SELECT 1 FROM aws_kinesis_records r WHERE r.stream=p.stream AND r.shard=p.shard AND r.sequence>p.position AND r.expires>?) ORDER BY shard`, p.row.ARN, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var shards []pipesShard
	for rows.Next() {
		var s pipesShard
		if err := rows.Scan(&s.index, &s.position, &s.batchEnd, &s.attempts); err != nil {
			return nil, err
		}
		shards = append(shards, s)
	}
	return shards, errors.Join(rows.Err(), rows.Close())
}

// streamMessage is the documented Kinesis event of EventBridge Pipes.
func (p *pipe) streamMessage(shard int64, r kinesisRecord) PipesMessage {
	sequence := strconv.FormatInt(r.sequence, 10)
	id := kinesisShardID(shard) + ":" + sequence
	return PipesMessage{ID: id, sequence: r.sequence, Record: map[string]any{
		"kinesisSchemaVersion": "1.0", "partitionKey": r.key, "sequenceNumber": sequence, "data": base64.StdEncoding.EncodeToString(r.data),
		"approximateArrivalTimestamp": json.Number(strconv.FormatFloat(float64(r.arrived)/1000, 'f', -1, 64)),
		"eventSource":                 "aws:kinesis", "eventVersion": "1.0", "eventID": id, "eventName": "aws:kinesis:record", "invokeIdentityArn": p.text("RoleArn"),
		"awsRegion": p.q.region, "eventSourceARN": p.text("Source")}}
}

// moveTo stores that a shard is done up to a record and has no failed batch.
func (p *pipe) moveTo(s *pipesShard, position int64) error {
	*s = pipesShard{index: s.index, position: position, end: s.end}
	return p.savePosition(s, 0)
}

func (p *pipe) savePosition(s *pipesShard, retryAt int64) error {
	return exactlyOne(p.tx.ExecContext(p.q.ctx, "UPDATE aws_pipes_positions SET position=?,batch_end=?,attempts=?,retry_at=? WHERE pipe=? AND shard=?",
		s.position, s.batchEnd, s.attempts, retryAt, p.row.ARN, s.index))
}

// retryLater keeps the position before the messages that failed together, or
// discards them after MaximumRetryAttempts retries. It returns the reason to
// show.
func (p *pipe) retryLater(s *pipesShard, failed pipesUnit) (string, error) {
	first, last := failed.messages[0].sequence, failed.messages[len(failed.messages)-1].sequence
	if s.attempts == 0 || s.position != first-1 {
		*s = pipesShard{index: s.index, position: first - 1, end: s.end}
	}
	s.batchEnd = last
	s.attempts++
	if limit := pipesLimit(p.row.Document, "MaximumRetryAttempts"); limit >= 0 && s.attempts > limit {
		return "Discarded " + strconv.Itoa(len(failed.messages)) + " record(s) of " + kinesisShardID(s.index) + " after " + strconv.FormatInt(limit, 10) + " retries: " + failed.failure, p.moveTo(s, last)
	}
	return failed.failure, p.savePosition(s, p.q.now().UnixMilli()+1000*min(s.attempts, pipesRetryBackoff))
}

// settleStream delivers the units of a batch in order up to the first failure
// and moves the position to it. The position stays if the pipe was stopped,
// changed or deleted meanwhile, so its records are read again.
func (p *pipe) settleStream(shard *pipesShard, units []pipesUnit, last bool) (goOn bool, err error) {
	if !p.live {
		return false, nil
	}
	reason, end := "", shard.position
	p.reason = &reason
	for _, unit := range units {
		if unit.failure == "" {
			if unit.failure, err = attemptDelivery(p.q.ctx, p.tx, func() error { return p.deliverAll(unit.items) }); err != nil {
				return false, err
			}
		}
		if unit.failure != "" {
			reason, err = p.retryLater(shard, unit)
			return false, err
		}
		end = unit.messages[len(unit.messages)-1].sequence
	}
	if last {
		end = shard.end // With the records behind the last one that no filter matches.
	}
	return true, p.moveTo(shard, end)
}

// putRecord writes one item to a stream.
func (p *pipe) putRecord(arn string, item pipesItem, data []byte) error {
	parameters, err := p.dynamic("KinesisStreamParameters", item)
	if err != nil {
		return err
	}
	key, _ := parameters["PartitionKey"].(string)
	if utf8.RuneCountInString(key) > 256 {
		return pipesRefuse("The partition key is longer than 256 characters.")
	}
	stream, err := p.stream(arn)
	if err != nil {
		return err
	}
	put, err := p.kinesis("PutRecord", stream, map[string]any{"PartitionKey": key, "Data": data})
	if err != nil {
		return err
	}
	_, err = put.kinesisAppend(p.tx, stream, p.q.now())
	return pipesFault(err)
}
