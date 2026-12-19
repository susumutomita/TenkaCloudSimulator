package catalog

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// CodeGuru Profiler agent data path. Posted agent profiles are merged into
// one stored aggregate per profiling group and UTC-aligned five-minute bucket.
// Hourly and daily aggregates are computed from those buckets on read, and
// the documented retention of each aggregation period (15 days, 60 days and
// 3 years) is evaluated against the engine clock on every read.
const cgpSchema = `
CREATE TABLE IF NOT EXISTS aws_codeguru_aggregates(
 group_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 start_ms INTEGER NOT NULL CHECK(start_ms % 300000 = 0),
 callgraph TEXT NOT NULL, nodes INTEGER NOT NULL CHECK(nodes BETWEEN 1 AND 20000), profiles INTEGER NOT NULL CHECK(profiles >= 1),
 PRIMARY KEY(group_arn, start_ms));
CREATE TABLE IF NOT EXISTS aws_codeguru_profile_tokens(
 group_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 token TEXT NOT NULL, digest TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(group_arn, token));
CREATE TABLE IF NOT EXISTS aws_codeguru_agent_status(
 group_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 orchestrated TEXT, reported TEXT);
CREATE TABLE IF NOT EXISTS aws_codeguru_page_key(id INTEGER PRIMARY KEY CHECK(id=1), key BLOB NOT NULL CHECK(length(key)=32));
INSERT OR IGNORE INTO aws_codeguru_page_key VALUES(1, randomblob(32));
`

// Simulator bounds. None of them is an AWS quota.
const (
	cgpProfileNodes   = 5000     // call-graph nodes in one posted agent profile
	cgpProfileDepth   = 1000     // nesting depth of one posted call graph
	cgpBucketNodes    = 20000    // nodes in one stored five-minute aggregate
	cgpStoredBytes    = 64 << 20 // stored aggregate call graphs per team
	cgpCountMax       = 1e12     // one sample count in a posted profile
	cgpFrameBytes     = 1024
	cgpFileBytes      = 4096
	cgpGroupTokens    = 10000 // profile tokens kept per group for 24 hours
	cgpAgentPeriod    = 300   // periodInSeconds returned by ConfigureAgent
	cgpMaxRange       = 7 * 24 * time.Hour
	cgpFiveMinutes    = 5 * time.Minute
	cgpAgentMediaType = "application/json"
)

var (
	cgpCountType = regexp.MustCompile(`^[A-Za-z_]{1,64}$`)
	cgpDuration  = regexp.MustCompile(`^P(?:([0-9]{1,4})W)?(?:([0-9]{1,4})D)?(?:T(?:([0-9]{1,6})H)?(?:([0-9]{1,8})M)?(?:([0-9]{1,10})(?:\.([0-9]{1,3}))?S)?)?$`)
)

// cgpPeriod is one documented aggregation period with its documented retention.
type cgpPeriod struct {
	name   string
	length time.Duration
	keep   func(start time.Time) time.Time // the instant the aggregate expires
}

var cgpPeriods = []cgpPeriod{
	{"PT5M", cgpFiveMinutes, func(s time.Time) time.Time { return s.AddDate(0, 0, 15) }},
	{"PT1H", time.Hour, func(s time.Time) time.Time { return s.AddDate(0, 0, 60) }},
	{"P1D", 24 * time.Hour, func(s time.Time) time.Time { return s.AddDate(3, 0, 0) }},
}

// cgpPeriodNamed finds a period the official AggregationPeriod enum admitted.
func cgpPeriodNamed(name string) cgpPeriod {
	return cgpPeriods[slices.IndexFunc(cgpPeriods, func(p cgpPeriod) bool { return p.name == name })]
}

func (p cgpPeriod) floor(t time.Time) time.Time { return t.UTC().Truncate(p.length) }

// retained reports whether the aggregate of period p that holds the five-minute
// bucket starting at s still exists at now.
func (p cgpPeriod) retained(s, now time.Time) bool { return now.Before(p.keep(p.floor(s))) }

type cgpNode struct {
	Counts   map[string]int64    `json:"counts,omitempty"`
	File     string              `json:"file,omitempty"`
	Line     []int64             `json:"line,omitempty"`
	Children map[string]*cgpNode `json:"children,omitempty"`
}

func (n *cgpNode) size() int {
	total := 1
	for _, child := range n.Children {
		total += child.size()
	}
	return total
}

// merge adds other into n. Counts are summed per type; the file and line of a
// frame are kept from the first profile that reported them.
func (n *cgpNode) merge(other *cgpNode, depth, maxDepth int) {
	for kind, count := range other.Counts {
		if n.Counts == nil {
			n.Counts = map[string]int64{}
		}
		n.Counts[kind] += count
	}
	if n.File == "" {
		n.File = other.File
	}
	if n.Line == nil {
		n.Line = other.Line
	}
	if depth >= maxDepth {
		return
	}
	for frame, child := range other.Children {
		if n.Children == nil {
			n.Children = map[string]*cgpNode{}
		}
		mine := n.Children[frame]
		if mine == nil {
			mine = &cgpNode{}
			n.Children[frame] = mine
		}
		mine.merge(child, depth+1, maxDepth)
	}
}

func cgpText(value, what string, limit int) error {
	if value == "" || len(value) > limit || !utf8.ValidString(value) {
		return invalid("%s must be 1 to %d bytes of UTF-8 text.", what, limit)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return invalid("%s must not contain control characters.", what)
		}
	}
	return nil
}

func cgpInteger(value any, low, high int64, what string) (int64, error) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, invalid("%s must be an integer.", what)
	}
	n, err := strconv.ParseInt(string(number), 10, 64)
	if err != nil || n < low || n > high {
		return 0, invalid("%s must be an integer from %d to %d.", what, low, high)
	}
	return n, nil
}

type cgpParser struct{ nodes int }

func (p *cgpParser) node(raw any, depth int) (*cgpNode, error) {
	p.nodes++
	if p.nodes > cgpProfileNodes {
		return nil, invalid("An agent profile may hold at most %d call-graph nodes in the simulator.", cgpProfileNodes)
	}
	if depth > cgpProfileDepth {
		return nil, invalid("An agent profile call graph may be at most %d frames deep in the simulator.", cgpProfileDepth)
	}
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, invalid("Each call-graph node must be a JSON object.")
	}
	node := &cgpNode{}
	for _, key := range sortedKeys(object) {
		value := object[key]
		switch key {
		case "counts":
			counts, ok := value.(map[string]any)
			if !ok {
				return nil, invalid("counts must be an object of sample counts.")
			}
			node.Counts = map[string]int64{}
			for kind, count := range counts {
				if !cgpCountType.MatchString(kind) {
					return nil, invalid("Sample count types are 1 to 64 letters or underscores.")
				}
				n, err := cgpInteger(count, 0, cgpCountMax, "A sample count")
				if err != nil {
					return nil, err
				}
				node.Counts[kind] = n
			}
		case "file":
			text, ok := value.(string)
			if !ok {
				return nil, invalid("file must be a string.")
			}
			if err := cgpText(text, "file", cgpFileBytes); err != nil {
				return nil, err
			}
			node.File = text
		case "line":
			items, ok := value.([]any)
			if !ok || len(items) < 1 || len(items) > 2 {
				return nil, invalid("line must list a line number or a first and last line number.")
			}
			for _, item := range items {
				n, err := cgpInteger(item, 0, 1<<31-1, "A line number")
				if err != nil {
					return nil, err
				}
				node.Line = append(node.Line, n)
			}
		case "children":
			children, ok := value.(map[string]any)
			if !ok {
				return nil, invalid("children must be an object keyed by frame name.")
			}
			node.Children = map[string]*cgpNode{}
			for _, frame := range sortedKeys(children) {
				if err := cgpText(frame, "A frame name", cgpFrameBytes); err != nil {
					return nil, err
				}
				child, err := p.node(children[frame], depth+1)
				if err != nil {
					return nil, err
				}
				node.Children[frame] = child
			}
		default:
			return nil, invalid("Call-graph node member %s is not part of the agent profile format the simulator reads.", key)
		}
	}
	return node, nil
}

func sortedKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// cgpParseProfile reads the JSON agent profile format that the AWS CodeGuru
// Profiler Python agent submits: start, end, callgraph and the agentMetadata
// and debugInfo objects, which are accepted and not aggregated.
func cgpParseProfile(data []byte) (*cgpNode, error) {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		return nil, invalid("The simulator reads uncompressed JSON agent profiles only.")
	}
	if !utf8.Valid(data) {
		return nil, invalid("The agent profile must be UTF-8 JSON.")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil || object == nil {
		return nil, invalid("The agent profile must be one JSON object.")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, invalid("The agent profile must be one JSON object.")
	}
	for key, value := range object {
		switch key {
		case "start", "end", "callgraph":
		case "agentMetadata", "debugInfo":
			if _, ok := value.(map[string]any); !ok {
				return nil, invalid("%s must be a JSON object.", key)
			}
		default:
			return nil, invalid("Agent profile member %s is not part of the agent profile format the simulator reads.", key)
		}
	}
	start, err := cgpInteger(object["start"], 0, 253402300799999, "start")
	if err != nil {
		return nil, err
	}
	end, err := cgpInteger(object["end"], 0, 253402300799999, "end")
	if err != nil {
		return nil, err
	}
	if start > end {
		return nil, invalid("The agent profile start must not be after its end.")
	}
	if _, ok := object["callgraph"]; !ok {
		return nil, invalid("The agent profile has no callgraph.")
	}
	return (&cgpParser{}).node(object["callgraph"], 0)
}

func (q *request) cgpGroupARN() string {
	name, _ := q.input["profilingGroupName"].(string)
	return "arn:aws:codeguru-profiler:" + q.region + ":" + q.e.cfg.Account + ":profilingGroup/" + name
}

func cgpString(value any) string {
	text, _ := value.(string)
	return text
}

func cgpMissing() error {
	return &fault{kind: "notfound", message: "The profiling group does not exist."}
}

// cgpGroup reads the profiling group row inside tx.
func (q *request) cgpGroup(tx *sql.Tx, arn string) (row, error) {
	r, err := findARN(tx, "codeguruprofiler", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, cgpMissing()
	}
	return r, err
}

// cgpStatus records one agent timestamp beside the group. Agent traffic never
// rewrites the group row, so it does not race generic updates, tags or deletes.
func (q *request) cgpStatus(tx *sql.Tx, arn, column string) error {
	_, err := tx.ExecContext(q.ctx, "INSERT INTO aws_codeguru_agent_status(group_arn,"+column+") VALUES(?,?) ON CONFLICT(group_arn) DO UPDATE SET "+column+"=excluded."+column, arn, q.now().Format(time.RFC3339Nano))
	return err
}

// cgpDecorate replaces profilingStatus in a profiling group document read by
// DescribeProfilingGroup, ListProfilingGroups or UpdateProfilingGroup with the
// stored agent timestamps. Those outputs are rendered after any transaction.
func (q *request) cgpDecorate(arn string, doc map[string]any) {
	delete(doc, "profilingStatus")
	if q.op.Kind != Read && q.op.Kind != List && q.op.Kind != Update {
		return
	}
	var orchestrated, reported sql.NullString
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT orchestrated,reported FROM aws_codeguru_agent_status WHERE group_arn=?", arn).Scan(&orchestrated, &reported)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		q.useErr = err
		return
	}
	status := map[string]any{}
	if orchestrated.Valid {
		status["latestAgentOrchestratedAt"] = orchestrated.String
	}
	if reported.Valid {
		status["latestAgentProfileReportedAt"] = reported.String
	}
	doc["profilingStatus"] = status
}

func cgpConfigureAgent(q *request) (map[string]any, error) {
	arn := q.cgpGroupARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var enabled bool
	err := q.commit(func(tx *sql.Tx) error {
		group, err := q.cgpGroup(tx, arn)
		if err != nil {
			return err
		}
		enabled = true
		if config, ok := group.Document["agentOrchestrationConfig"].(map[string]any); ok {
			if value, ok := config["profilingEnabled"].(bool); ok {
				enabled = value
			}
		}
		return q.cgpStatus(tx, arn, "orchestrated")
	})
	if err != nil {
		return nil, err
	}
	return q.cgpOutput(map[string]any{"configuration": map[string]any{"shouldProfile": enabled, "periodInSeconds": int64(cgpAgentPeriod)}})
}

func cgpPostAgentProfile(q *request) (map[string]any, error) {
	arn := q.cgpGroupARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	media, _, err := mime.ParseMediaType(cgpString(q.input["contentType"]))
	if err != nil || media != cgpAgentMediaType {
		return nil, invalid("The simulator accepts agent profiles with Content-Type application/json only; Amazon Ion is not supported.")
	}
	data, _ := q.input["agentProfile"].([]byte)
	profile, err := cgpParseProfile(data)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	token, _ := q.input["profileToken"].(string)
	now := q.now()
	bucket := now.Truncate(cgpFiveMinutes).UnixMilli()
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		_, err := q.cgpGroup(tx, arn)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_codeguru_profile_tokens WHERE group_arn=? AND created_ms<=?", arn, now.UnixMilli()-idempotencyLifetime*1000); err != nil {
			return err
		}
		if token != "" {
			var saved string
			err := tx.QueryRowContext(q.ctx, "SELECT digest FROM aws_codeguru_profile_tokens WHERE group_arn=? AND token=?", arn, token).Scan(&saved)
			if err == nil {
				if saved != hex.EncodeToString(digest[:]) {
					return invalid("The profile token already identifies a different agent profile.")
				}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			var held int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_codeguru_profile_tokens WHERE group_arn=?", arn).Scan(&held); err != nil {
				return err
			}
			if held >= cgpGroupTokens {
				return invalid("The profiling group already holds %d profile tokens from the last 24 hours in the simulator.", cgpGroupTokens)
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_codeguru_profile_tokens VALUES(?,?,?,?)", arn, token, hex.EncodeToString(digest[:]), now.UnixMilli())); err != nil {
				return err
			}
		}
		// Five-minute buckets older than the longest documented retention are gone.
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_codeguru_aggregates WHERE group_arn=? AND start_ms<?", arn, now.AddDate(-3, 0, -1).UnixMilli()); err != nil {
			return err
		}
		merged := &cgpNode{}
		profiles := int64(0)
		var stored string
		err = tx.QueryRowContext(q.ctx, "SELECT callgraph,profiles FROM aws_codeguru_aggregates WHERE group_arn=? AND start_ms=?", arn, bucket).Scan(&stored, &profiles)
		switch {
		case err == nil:
			if err := json.Unmarshal([]byte(stored), merged); err != nil {
				return errors.New("stored CodeGuru Profiler aggregate is corrupt")
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		merged.merge(profile, 0, cgpProfileDepth)
		nodes := merged.size()
		if nodes > cgpBucketNodes {
			return invalid("The five-minute aggregate would exceed the simulator's %d call-graph nodes.", cgpBucketNodes)
		}
		raw, _ := json.Marshal(merged) // a tree of maps, strings and integers always encodes
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_codeguru_aggregates VALUES(?,?,?,?,1)
			ON CONFLICT(group_arn,start_ms) DO UPDATE SET callgraph=excluded.callgraph, nodes=excluded.nodes, profiles=profiles+1`, arn, bucket, string(raw), nodes); err != nil {
			return err
		}
		var used int64
		if err := tx.QueryRowContext(q.ctx, "SELECT COALESCE(sum(length(CAST(callgraph AS BLOB))),0) FROM aws_codeguru_aggregates").Scan(&used); err != nil {
			return err
		}
		if used > cgpStoredBytes {
			return invalid("The simulator's 64 MiB budget for stored CodeGuru Profiler aggregates is exhausted.")
		}
		return q.cgpStatus(tx, arn, "reported")
	})
}

// cgpTimestamp returns an optional timestamp member truncated to milliseconds.
func (q *request) cgpTimestamp(member string) (time.Time, bool, error) {
	value, ok := q.input[member].(time.Time)
	if !ok {
		return time.Time{}, false, nil
	}
	if value.Year() < 1 || value.Year() > 9999 {
		return time.Time{}, false, invalid("%s must lie in the years 0001 to 9999.", member)
	}
	return value.UTC().Truncate(time.Millisecond), true, nil
}

// cgpParseDuration reads the ISO 8601 durations the simulator supports: weeks,
// days, hours, minutes and seconds with up to millisecond precision.
func cgpParseDuration(text string) (time.Duration, error) {
	match := cgpDuration.FindStringSubmatch(text)
	if match == nil || text == "P" || strings.HasSuffix(text, "T") {
		return 0, invalid("period must be an ISO 8601 duration of weeks, days, hours, minutes and seconds, such as P1DT1H1M1S.")
	}
	units := []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute, time.Second}
	var total time.Duration
	for i, unit := range units {
		if match[i+1] != "" {
			n, _ := strconv.ParseInt(match[i+1], 10, 64)
			total += time.Duration(n) * unit
		}
	}
	if match[6] != "" {
		fraction := match[6] + strings.Repeat("0", 3-len(match[6]))
		n, _ := strconv.ParseInt(fraction, 10, 64)
		total += time.Duration(n) * time.Millisecond
	}
	return total, nil
}

// cgpRange resolves the GetProfile time range from 1 or 2 of startTime,
// endTime and period, as the GetProfile API reference describes.
func (q *request) cgpRange() (time.Time, time.Time, error) {
	start, hasStart, err := q.cgpTimestamp("startTime")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	end, hasEnd, err := q.cgpTimestamp("endTime")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	text, hasPeriod := q.input["period"].(string)
	var period time.Duration
	if hasPeriod {
		if period, err = cgpParseDuration(text); err != nil {
			return time.Time{}, time.Time{}, err
		}
		if period <= 0 {
			return time.Time{}, time.Time{}, invalid("period must be longer than zero.")
		}
		if period > cgpMaxRange {
			return time.Time{}, time.Time{}, invalid("The maximum time range allowed is 7 days.")
		}
	}
	switch {
	case hasStart && hasEnd && hasPeriod:
		return time.Time{}, time.Time{}, invalid("Specify 1 or 2 of startTime, endTime and period, not all 3.")
	case hasStart && hasEnd:
	case hasStart && hasPeriod:
		end = start.Add(period)
	case hasEnd && hasPeriod:
		start = end.Add(-period)
	case hasPeriod:
		// The latest aggregate: the range ends with the current five-minute bucket.
		end = q.now().Truncate(cgpFiveMinutes).Add(cgpFiveMinutes)
		start = end.Add(-period)
	case hasStart:
		return time.Time{}, time.Time{}, invalid("If you specify startTime, then you must also specify period or endTime.")
	case hasEnd:
		return time.Time{}, time.Time{}, invalid("If you specify endTime, then you must also specify period or startTime.")
	default:
		return time.Time{}, time.Time{}, invalid("Specify 1 or 2 of startTime, endTime and period.")
	}
	if !start.Before(end) {
		return time.Time{}, time.Time{}, invalid("startTime must be before endTime.")
	}
	if end.Sub(start) > cgpMaxRange {
		return time.Time{}, time.Time{}, invalid("The maximum time range allowed is 7 days.")
	}
	return start, end, nil
}

type cgpBucket struct {
	start     time.Time
	callgraph string
}

// cgpBuckets reads the stored five-minute aggregates of one group that start
// before limit, in start order, inside one read transaction with the group.
func (q *request) cgpBuckets(arn string, from, limit time.Time) ([]cgpBucket, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.cgpGroup(tx, arn); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT start_ms,callgraph FROM aws_codeguru_aggregates WHERE group_arn=? AND start_ms>=? AND start_ms<? ORDER BY start_ms", arn, from.UnixMilli(), limit.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cgpBucket
	for rows.Next() {
		var ms int64
		var b cgpBucket
		if err := rows.Scan(&ms, &b.callgraph); err != nil {
			return nil, err
		}
		b.start = time.UnixMilli(ms).UTC()
		out = append(out, b)
	}
	return out, rows.Err()
}

func cgpGetProfile(q *request) (map[string]any, error) {
	arn := q.cgpGroupARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if media, _, err := mime.ParseMediaType(cgpString(q.input["accept"])); err != nil || media != cgpAgentMediaType {
		return nil, invalid("The simulator returns aggregated profiles as application/json only; send Accept: application/json. Amazon Ion is not supported.")
	}
	from, to, err := q.cgpRange()
	if err != nil {
		return nil, err
	}
	maxDepth := cgpProfileDepth
	if n, ok := Number(q.input["maxDepth"]); ok {
		maxDepth = int(n)
	}
	// A five-minute bucket can only fall inside a daily aggregate that starts
	// at or after the floor of the range start.
	buckets, err := q.cgpBuckets(arn, cgpPeriods[2].floor(from), to)
	if err != nil {
		return nil, err
	}
	now := q.now()
	merged := &cgpNode{}
	var first, last time.Time
	for _, b := range buckets {
		// Use the finest aggregation period whose aggregate still exists and
		// lies inside the requested range, so each posted profile counts once.
		for _, p := range cgpPeriods {
			start := p.floor(b.start)
			if !p.retained(b.start, now) || start.Before(from) || start.Add(p.length).After(to) {
				continue
			}
			var graph cgpNode
			if err := json.Unmarshal([]byte(b.callgraph), &graph); err != nil {
				return nil, errors.New("stored CodeGuru Profiler aggregate is corrupt")
			}
			merged.merge(&graph, 0, maxDepth)
			if first.IsZero() || start.Before(first) {
				first = start
			}
			if end := start.Add(p.length); end.After(last) {
				last = end
			}
			break
		}
	}
	if first.IsZero() {
		first, last = from, to
	}
	profile, _ := json.Marshal(map[string]any{"start": first.UnixMilli(), "end": last.UnixMilli(), "callgraph": merged})
	out, err := q.cgpOutput(map[string]any{"contentType": cgpAgentMediaType})
	if err != nil {
		return nil, err
	}
	out["profile"] = profile
	return out, nil
}

// cgpCursor names the start of the last profile time a page returned, so a
// later page continues after it even when new aggregates appear meanwhile.
func (q *request) cgpCursor(key []byte, last time.Time) string {
	var position [8]byte
	binary.BigEndian.PutUint64(position[:], uint64(last.UnixMilli()))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(q.region + "\x00" + q.principal + "\x00" + fingerprint(q.input, "maxResults", "nextToken")))
	mac.Write(position[:])
	return base64.RawURLEncoding.EncodeToString(mac.Sum(position[:])[:24])
}

func cgpListProfileTimes(q *request) (map[string]any, error) {
	arn := q.cgpGroupARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	from, _, err := q.cgpTimestamp("startTime")
	if err != nil {
		return nil, err
	}
	to, _, err := q.cgpTimestamp("endTime")
	if err != nil {
		return nil, err
	}
	if !from.Before(to) {
		return nil, invalid("startTime must be before endTime.")
	}
	period := cgpPeriodNamed(cgpString(q.input["period"]))
	var key []byte
	if err := q.e.store.db.QueryRowContext(q.ctx, "SELECT key FROM aws_codeguru_page_key WHERE id=1").Scan(&key); err != nil {
		return nil, err
	}
	// Five-minute buckets that belong to an aggregate starting in the range.
	buckets, err := q.cgpBuckets(arn, from, period.floor(to).Add(period.length))
	if err != nil {
		return nil, err
	}
	now := q.now()
	var starts []time.Time
	for _, b := range buckets {
		start := period.floor(b.start)
		if !period.retained(b.start, now) || start.Before(from) || !start.Before(to) {
			continue
		}
		if len(starts) == 0 || !starts[len(starts)-1].Equal(start) {
			starts = append(starts, start)
		}
	}
	descending := cgpString(q.input["orderBy"]) != "TimestampAscending"
	if descending {
		slices.Reverse(starts)
	}
	if token, ok := q.input["nextToken"].(string); ok {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || len(raw) != 24 {
			return nil, invalid("Invalid nextToken.")
		}
		last := time.UnixMilli(int64(binary.BigEndian.Uint64(raw[:8]))).UTC()
		if !hmac.Equal([]byte(token), []byte(q.cgpCursor(key, last))) {
			return nil, invalid("Invalid nextToken.")
		}
		// Keep only the times after the last one returned, in the requested order.
		starts = slices.DeleteFunc(starts, func(start time.Time) bool {
			return descending && !start.Before(last) || !descending && !start.After(last)
		})
	}
	end := len(starts)
	if n, ok := Number(q.input["maxResults"]); ok && int(n) < end {
		end = int(n)
	}
	items := []any{}
	for _, start := range starts[:end] {
		items = append(items, map[string]any{"start": start.Format(time.RFC3339Nano)})
	}
	out := map[string]any{"profileTimes": items}
	if end < len(starts) {
		out["nextToken"] = q.cgpCursor(key, starts[end-1])
	}
	return q.cgpOutput(out)
}

func (q *request) cgpOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode CodeGuru Profiler output")
	}
	return out.(map[string]any), nil
}
