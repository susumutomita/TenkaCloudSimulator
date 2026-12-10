package catalog

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Remote write limits. The request size, labels per series, label size,
// one-hour age and 60-second out-of-order window are documented quotas
// (AMP_quotas.html). The ten-minute future bound is not documented by AWS;
// it is the create grace period of the Cortex ingester the service is built
// on. The decoded size and the team-wide series, sample and label budgets are
// the simulator's own: together they keep a team's samples near 16 MiB.
const (
	ampRequestBytes     = 1 << 20
	ampDecodedBytes     = 8 << 20
	ampLabelsPerSeries  = 150
	ampLabelBytes       = 7 * 1024
	ampMaxAge           = time.Hour
	ampOutOfOrderWindow = 60 * time.Second
	ampRetention        = 150 * 24 * time.Hour
	ampFutureBound      = 10 * time.Minute
)

// Team-wide budgets over every workspace and Region of one database. They are
// variables so tests can exercise them with small values.
var (
	ampSeriesLimit = 10_000
	ampSampleLimit = 250_000
	ampLabelBudget = 4 << 20
)

// ampStaleBits is the Prometheus staleness marker, a NaN with this payload.
const ampStaleBits = 0x7ff0000000000002

type ampLabel struct{ Name, Value string }

type ampWriteSeries struct {
	labels  []ampLabel
	samples []ampPoint
}

type ampPoint struct {
	ts   int64
	bits uint64
}

// ampSnappy decodes one snappy block, the remote write body encoding.
func ampSnappy(src []byte) ([]byte, error) {
	size, n := binary.Uvarint(src)
	if n <= 0 || size > ampDecodedBytes {
		return nil, errors.New("the snappy block length is invalid or exceeds the simulator's 8 MiB decoded bound")
	}
	src = src[n:]
	dst := make([]byte, 0, size)
	for len(src) > 0 {
		tag := src[0]
		src = src[1:]
		var length, offset int
		switch tag & 3 {
		case 0:
			length = int(tag >> 2)
			if length >= 60 {
				extra := length - 59
				if len(src) < extra {
					return nil, errors.New("the snappy literal is truncated")
				}
				length = 0
				for i := extra - 1; i >= 0; i-- {
					length = length<<8 | int(src[i])
				}
				src = src[extra:]
			}
			length++
			if length <= 0 || len(src) < length || uint64(len(dst)+length) > size {
				return nil, errors.New("the snappy literal is truncated or too long")
			}
			dst = append(dst, src[:length]...)
			src = src[length:]
			continue
		case 1:
			if len(src) < 1 {
				return nil, errors.New("the snappy copy is truncated")
			}
			length, offset = 4+int(tag>>2&7), int(tag&0xe0)<<3|int(src[0])
			src = src[1:]
		case 2:
			if len(src) < 2 {
				return nil, errors.New("the snappy copy is truncated")
			}
			length, offset = 1+int(tag>>2), int(binary.LittleEndian.Uint16(src))
			src = src[2:]
		default:
			if len(src) < 4 {
				return nil, errors.New("the snappy copy is truncated")
			}
			length, offset = 1+int(tag>>2), int(binary.LittleEndian.Uint32(src))
			src = src[4:]
		}
		if offset <= 0 || offset > len(dst) || uint64(len(dst)+length) > size {
			return nil, errors.New("the snappy copy is out of range")
		}
		for i := 0; i < length; i++ {
			dst = append(dst, dst[len(dst)-offset])
		}
	}
	if uint64(len(dst)) != size {
		return nil, errors.New("the snappy block is shorter than its declared length")
	}
	return dst, nil
}

// ampField reads one protobuf field: its number, wire type and payload (a
// varint, fixed64 or length-delimited bytes).
func ampField(buf []byte) (num int, wire int, value uint64, data []byte, rest []byte, err error) {
	key, n := binary.Uvarint(buf)
	if n <= 0 || key>>3 == 0 || key>>3 > 1<<29 {
		return 0, 0, 0, nil, nil, errors.New("invalid protobuf field key")
	}
	buf, num, wire = buf[n:], int(key>>3), int(key&7)
	switch wire {
	case 0:
		value, n = binary.Uvarint(buf)
		if n <= 0 {
			return 0, 0, 0, nil, nil, errors.New("invalid protobuf varint")
		}
		return num, wire, value, nil, buf[n:], nil
	case 1:
		if len(buf) < 8 {
			return 0, 0, 0, nil, nil, errors.New("truncated protobuf fixed64")
		}
		return num, wire, binary.LittleEndian.Uint64(buf), nil, buf[8:], nil
	case 2:
		size, n := binary.Uvarint(buf)
		if n <= 0 || size > uint64(len(buf)-n) {
			return 0, 0, 0, nil, nil, errors.New("truncated protobuf bytes")
		}
		return num, wire, 0, buf[n : n+int(size)], buf[n+int(size):], nil
	}
	return 0, 0, 0, nil, nil, fmt.Errorf("unsupported protobuf wire type %d", wire)
}

// ampDecodeWrite decodes a Prometheus remote write 1.0 WriteRequest. Only
// time series with labels and float samples are accepted: metadata,
// exemplars and native histograms would be ignored, so they are refused.
func ampDecodeWrite(buf []byte) ([]ampWriteSeries, error) {
	var out []ampWriteSeries
	for len(buf) > 0 {
		num, wire, _, data, rest, err := ampField(buf)
		if err != nil {
			return nil, err
		}
		buf = rest
		if num == 3 {
			return nil, errors.New("metric metadata is not stored by the simulator; disable metadata sending")
		}
		if num != 1 || wire != 2 {
			return nil, fmt.Errorf("unexpected WriteRequest field %d", num)
		}
		var series ampWriteSeries
		for len(data) > 0 {
			num, wire, _, item, more, err := ampField(data)
			if err != nil {
				return nil, err
			}
			data = more
			switch {
			case num == 1 && wire == 2:
				var label ampLabel
				var seen [3]bool
				for len(item) > 0 {
					n, w, _, text, next, err := ampField(item)
					if err != nil {
						return nil, err
					}
					item = next
					if n < 1 || n > 2 || w != 2 || seen[n] {
						return nil, fmt.Errorf("unexpected Label field %d", n)
					}
					seen[n] = true
					if n == 1 {
						label.Name = string(text)
					} else {
						label.Value = string(text)
					}
				}
				series.labels = append(series.labels, label)
			case num == 2 && wire == 2:
				var point ampPoint
				for len(item) > 0 {
					n, w, value, _, next, err := ampField(item)
					if err != nil {
						return nil, err
					}
					item = next
					switch {
					case n == 1 && w == 1:
						point.bits = value
					case n == 2 && w == 0:
						point.ts = int64(value)
					default:
						return nil, fmt.Errorf("unexpected Sample field %d", n)
					}
				}
				series.samples = append(series.samples, point)
			case num == 3:
				return nil, errors.New("exemplars are not stored by the simulator")
			case num == 4:
				return nil, errors.New("native histograms are not stored by the simulator")
			default:
				return nil, fmt.Errorf("unexpected TimeSeries field %d", num)
			}
		}
		out = append(out, series)
	}
	return out, nil
}

// ampCanonical checks a series' labels and returns them sorted by name and
// encoded as the stored identity of the series.
func ampCanonical(labels []ampLabel) (string, error) {
	if len(labels) > ampLabelsPerSeries {
		return "", fmt.Errorf("a series has more than %d labels", ampLabelsPerSeries)
	}
	sorted := append([]ampLabel(nil), labels...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	size, named := 0, false
	for i, label := range sorted {
		if !ampLabelName.MatchString(label.Name) {
			return "", fmt.Errorf("%q is not a valid label name", label.Name)
		}
		if i > 0 && sorted[i-1].Name == label.Name {
			return "", fmt.Errorf("the label %s is repeated", label.Name)
		}
		if label.Value == "" || !utf8.ValidString(label.Value) {
			return "", fmt.Errorf("the label %s has an empty or non-UTF-8 value", label.Name)
		}
		if label.Name == "__name__" {
			if !ampMetricName.MatchString(label.Value) {
				return "", fmt.Errorf("%q is not a valid metric name", label.Value)
			}
			named = true
		}
		size += len(label.Name) + len(label.Value)
	}
	if !named {
		return "", errors.New("every series needs a metric name (__name__)")
	}
	if size > ampLabelBytes {
		return "", fmt.Errorf("the labels of a series exceed %d bytes", ampLabelBytes)
	}
	return ampEncodeLabels(sorted), nil
}

func ampQuote(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}

// ampEncodeLabels writes sorted labels as a JSON object with sorted keys.
func ampEncodeLabels(labels []ampLabel) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, l := range labels {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(ampQuote(l.Name))
		b.WriteByte(':')
		b.WriteString(ampQuote(l.Value))
	}
	b.WriteByte('}')
	return b.String()
}

// ampIngest stores one decoded write request in one transaction: either all
// of its samples are stored or none.
func (e *Engine) ampIngest(ctx context.Context, workspace string, series []ampWriteSeries) error {
	now := e.cfg.Now().UTC().Truncate(time.Millisecond).UnixMilli()
	oldest := now - ampMaxAge.Milliseconds()
	type prepared struct {
		key     string
		samples []ampPoint
	}
	var batch []prepared
	for _, s := range series {
		key, err := ampCanonical(s.labels)
		if err != nil {
			return &ampError{400, "bad_data", err.Error()}
		}
		for _, p := range s.samples {
			if p.ts < oldest {
				return &ampError{400, "bad_data", "samples older than 1 hour are refused"}
			}
			if p.ts > now+ampFutureBound.Milliseconds() {
				return &ampError{400, "bad_data", "samples more than 10 minutes ahead of the clock are refused"}
			}
		}
		batch = append(batch, prepared{key, s.samples})
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := ampWorkspaceRow(tx, workspace); err != nil {
		return err
	}
	// Retention is applied on write to every workspace of the team, so expired
	// samples do not count against the budgets; reads also skip them.
	if _, err := tx.ExecContext(ctx, "DELETE FROM aws_amp_samples WHERE ts_ms<?", now-ampRetention.Milliseconds()); err != nil {
		return err
	}
	for _, item := range batch {
		var id int64
		err := tx.QueryRowContext(ctx, "INSERT INTO aws_amp_series(workspace,labels) VALUES(?,?) ON CONFLICT(workspace,labels) DO UPDATE SET labels=excluded.labels RETURNING id", workspace, item.key).Scan(&id)
		if err != nil {
			return err
		}
		for _, p := range item.samples {
			var last sql.NullInt64
			if err := tx.QueryRowContext(ctx, "SELECT max(ts_ms) FROM aws_amp_samples WHERE series=?", id).Scan(&last); err != nil {
				return err
			}
			if last.Valid && p.ts < last.Int64-ampOutOfOrderWindow.Milliseconds() {
				return &ampError{400, "bad_data", "a sample is older than the 60-second out-of-order window of its series"}
			}
			var stored int64
			err := tx.QueryRowContext(ctx, "SELECT bits FROM aws_amp_samples WHERE series=? AND ts_ms=?", id, p.ts).Scan(&stored)
			switch {
			case err == nil && uint64(stored) == p.bits:
				continue
			case err == nil:
				return &ampError{400, "bad_data", "a sample repeats a stored timestamp with a different value"}
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO aws_amp_samples(series,ts_ms,bits) VALUES(?,?,?)", id, p.ts, int64(p.bits)); err != nil {
				return err
			}
		}
	}
	var seriesCount, sampleCount, labelBytes int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*), coalesce(sum(length(CAST(labels AS BLOB))),0), (SELECT count(*) FROM aws_amp_samples) FROM aws_amp_series").Scan(&seriesCount, &labelBytes, &sampleCount); err != nil {
		return err
	}
	if seriesCount > int64(ampSeriesLimit) || sampleCount > int64(ampSampleLimit) || labelBytes > int64(ampLabelBudget) {
		return &ampError{429, "unavailable", fmt.Sprintf("the simulator stores at most %d series, %d samples and %d bytes of series labels per team", ampSeriesLimit, ampSampleLimit, ampLabelBudget)}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

func ampWorkspaceRow(tx *sql.Tx, arn string) (row, error) {
	r, err := ampWorkspace(tx, arn)
	var f *fault
	if errors.As(err, &f) {
		return row{}, &ampError{404, "not_found", "The workspace does not exist."}
	}
	return r, err
}

// ampError is a data-plane refusal with its HTTP status and Prometheus error
// type.
type ampError struct {
	status  int
	kind    string
	message string
}

func (e *ampError) Error() string { return e.message }

func ampFloat(bits uint64) float64 { return math.Float64frombits(bits) }
