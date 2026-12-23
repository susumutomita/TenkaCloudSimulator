package catalog

import (
	"crypto/md5" // Kinesis specifies MD5 for partition-key placement.
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"strconv"
	"strings"
	"time"
)

func kinesisShardCount(stream row) (int64, error) {
	n, ok := Number(stream.Document["OpenShardCount"])
	if !ok || n < 1 || n > 999999999999 || float64(int64(n)) != n {
		return 0, errors.New("invalid Kinesis open shard count")
	}
	return int64(n), nil
}
func kinesisShardID(i int64) string { return fmt.Sprintf("shardId-%012d", i) }
func kinesisShardIndex(id string, count int64) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimPrefix(id, "shardId-"), 10, 64)
	if err != nil || n < 0 || n >= count || kinesisShardID(n) != id {
		return 0, kinesisInvalid("Invalid shard ID for this stream.")
	}
	return n, nil
}

// The boundary is the ceiling of i * 2^128 / count. This is the inverse of
// floor(hash * count / 2^128), including exact boundaries for odd shard counts.
func kinesisHashBoundary(i, count int64) *big.Int {
	n := new(big.Int).Lsh(big.NewInt(i), 128)
	n.Add(n, big.NewInt(count-1))
	return n.Quo(n, big.NewInt(count))
}
func kinesisShardFor(key, explicit string, count int64) (int64, error) {
	digest := md5.Sum([]byte(key))
	hash := new(big.Int).SetBytes(digest[:])
	if explicit != "" {
		if _, ok := hash.SetString(explicit, 10); !ok || hash.Sign() < 0 || hash.BitLen() > 128 || hash.String() != explicit {
			return 0, kinesisInvalid("ExplicitHashKey must be an unsigned canonical 128-bit decimal.")
		}
	}
	hash.Mul(hash, big.NewInt(count))
	return hash.Rsh(hash, 128).Int64(), nil
}

func (q *request) kinesisShards(stream row, cursor kinesisCursor, now time.Time) (map[string]any, error) {
	count, err := kinesisShardCount(stream)
	if err != nil {
		return nil, err
	}
	start := cursor.After
	var maximum int64 = 1000
	limitKey := "MaxResults"
	if q.op.Name == "DescribeStream" {
		maximum = 100
		limitKey = "Limit"
	}
	if filter, ok := q.input["ShardFilter"].(map[string]any); ok {
		if q.input["ExclusiveStartShardId"] != nil {
			return nil, kinesisInvalid("Use one shard selector.")
		}
		switch filter["Type"] {
		case "AT_TRIM_HORIZON", "FROM_TRIM_HORIZON", "AT_LATEST":
			if len(filter) != 1 {
				return nil, kinesisInvalid("The shard filter contains incompatible fields.")
			}
		case "AFTER_SHARD_ID":
			if len(filter) != 2 || filter["ShardId"] == nil {
				return nil, kinesisInvalid("AFTER_SHARD_ID requires only a shard ID.")
			}
			q.input["ExclusiveStartShardId"] = filter["ShardId"]
		default:
			return nil, kinesisInvalid("Timestamp shard-topology filters are unavailable for this fixed local topology.")
		}
	}
	if id, ok := q.input["ExclusiveStartShardId"].(string); ok {
		idx, err := kinesisShardIndex(id, count)
		if err != nil {
			return nil, err
		}
		start = idx + 1
	}
	if ts, ok := q.input["StreamCreationTimestamp"].(time.Time); ok {
		stored, _ := stream.Document["StreamCreationTimestamp"].(string)
		creation, err := time.Parse(time.RFC3339Nano, stored)
		if err != nil {
			return nil, err
		}
		if ts.UnixMilli() != creation.UnixMilli() {
			return nil, Failure("ResourceNotFoundException", "Stream creation timestamp does not match.")
		}
	}
	limit := maximum
	if n, ok := q.input[limitKey].(int64); ok {
		limit = min(n, maximum)
	}
	end := min(count, start+limit)
	shards := []any{}
	for i := start; i < end; i++ {
		finish := kinesisHashBoundary(i+1, count)
		finish.Sub(finish, big.NewInt(1))
		shards = append(shards, map[string]any{"ShardId": kinesisShardID(i), "HashKeyRange": map[string]any{"StartingHashKey": kinesisHashBoundary(i, count).String(), "EndingHashKey": finish.String()}, "SequenceNumberRange": map[string]any{"StartingSequenceNumber": "1"}})
	}
	if q.op.Name == "DescribeStream" {
		doc := maps.Clone(stream.Document)
		doc["HasMoreShards"] = end < count
		doc["Shards"] = shards
		enc := encoder{q.b.model, q.b.model.Metadata.Protocol}
		result, _ := enc.project("StreamDescription", doc, 0)
		return map[string]any{"StreamDescription": result}, nil
	}
	out := map[string]any{"Shards": shards}
	if end < count {
		out["NextToken"] = q.kinesisToken("list", stream, 0, end, now)
	}
	return out, nil
}

// kinesisPosition is the sequence number after which TRIM_HORIZON, LATEST or
// AT_TIMESTAMP starts to read a shard.
func (q *request) kinesisPosition(tx *sql.Tx, stream, shard int64, kind string, at time.Time) (after int64, err error) {
	if kind == "TRIM_HORIZON" {
		return 0, nil
	}
	if err = tx.QueryRowContext(q.ctx, "SELECT coalesce(max(sequence),0) FROM aws_kinesis_records WHERE stream=? AND shard=?", stream, shard).Scan(&after); err != nil || kind == "LATEST" {
		return after, err
	}
	var first sql.NullInt64
	if err = tx.QueryRowContext(q.ctx, "SELECT min(sequence) FROM aws_kinesis_records WHERE stream=? AND shard=? AND arrived>=?", stream, shard, at.UnixMilli()).Scan(&first); first.Valid {
		after = first.Int64 - 1
	}
	return after, err
}

func (q *request) kinesisIterator(tx *sql.Tx, stream row, now time.Time) (map[string]any, error) {
	count, err := kinesisShardCount(stream)
	if err != nil {
		return nil, err
	}
	id, _ := q.input["ShardId"].(string)
	shard, err := kinesisShardIndex(id, count)
	if err != nil {
		return nil, err
	}
	kind, _ := q.input["ShardIteratorType"].(string)
	seq, hasSeq := q.input["StartingSequenceNumber"].(string)
	at, hasTime := q.input["Timestamp"].(time.Time)
	bySeq := kind == "AT_SEQUENCE_NUMBER" || kind == "AFTER_SEQUENCE_NUMBER"
	if hasSeq != bySeq || hasTime != (kind == "AT_TIMESTAMP") {
		return nil, kinesisInvalid("The iterator type requires its matching position fields.")
	}
	var after int64
	switch kind {
	case "AT_SEQUENCE_NUMBER", "AFTER_SEQUENCE_NUMBER":
		after, err = strconv.ParseInt(seq, 10, 64)
		if err != nil || after < 1 || strconv.FormatInt(after, 10) != seq {
			return nil, kinesisInvalid("Invalid local sequence number.")
		}
		if _, err = kinesisSequence(q.ctx, tx, stream.Seq, shard, after); err != nil {
			return nil, err
		}
		if kind == "AT_SEQUENCE_NUMBER" {
			after--
		}
	case "LATEST", "AT_TIMESTAMP", "TRIM_HORIZON":
		if after, err = q.kinesisPosition(tx, stream.Seq, shard, kind, at); err != nil {
			return nil, err
		}
	default:
		return nil, kinesisInvalid("Unknown shard iterator type.")
	}
	return map[string]any{"ShardIterator": q.kinesisToken("records", stream, shard, after, now)}, nil
}
