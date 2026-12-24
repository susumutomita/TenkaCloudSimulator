package catalog

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The Amazon Redshift Data API runs SQL against a cluster of the redshift
// model or a workgroup of the redshift-serverless model. The simulator has no
// warehouse: it evaluates one bounded statement form itself (rsdParse) and
// records the statement and its result.

const (
	rsdModel  = "redshift-data"
	rsdSchema = `CREATE TABLE IF NOT EXISTS aws_redshift_data_statements(
		id TEXT NOT NULL PRIMARY KEY, region TEXT NOT NULL, principal TEXT NOT NULL,
		cluster TEXT NOT NULL, database TEXT NOT NULL, db_user TEXT NOT NULL,
		statement_name TEXT, query TEXT NOT NULL,
		status TEXT NOT NULL CHECK(status IN ('FINISHED','FAILED')),
		error TEXT, result TEXT, result_rows INTEGER NOT NULL,
		created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
		client_token TEXT, fingerprint TEXT NOT NULL,
		CHECK((status='FINISHED') = (result IS NOT NULL)),
		CHECK((status='FAILED') = (error IS NOT NULL)));
CREATE UNIQUE INDEX IF NOT EXISTS aws_redshift_data_tokens ON aws_redshift_data_statements(region, principal, client_token) WHERE client_token IS NOT NULL;
CREATE INDEX IF NOT EXISTS aws_redshift_data_listing ON aws_redshift_data_statements(region, principal, created_ms);`

	// Documented in "Considerations when calling the Amazon Redshift Data API".
	rsdRetention     = 24 * time.Hour // maximum retention time for query results
	rsdTokenLifetime = 8 * time.Hour  // maximum retention time for a client token
	rsdMaxSQL        = 200 * 1024     // maximum query statement size, 200 KB
	// Simulator choices, not AWS quotas.
	rsdMaxColumns = 1600 // select-list items; Redshift's documented columns-per-table quota
	rsdMaxAlias   = 127  // identifier bytes, the documented Redshift name length
	rsdPageSize   = 100  // ListStatements page when MaxResults is absent or 0
	// Bytes of statement text, names, results and errors one Region keeps.
	rsdMaxStoredBytes = 32 << 20
	// A cluster reports available this long after ClusterCreateTime.
	redshiftProvisioning = time.Second
)

func (e *Engine) initRedshiftData() error {
	if _, err := rand.Read(e.rsdPageKey[:]); err != nil {
		return err
	}
	if _, err := e.store.db.Exec(rsdSchema); err != nil {
		return err
	}
	// Statements that an earlier version stored ran on a cluster. A statement
	// names exactly one warehouse: its cluster, or its workgroup.
	for _, column := range []string{"workgroup_arn TEXT NOT NULL DEFAULT ''", "workgroup TEXT NOT NULL DEFAULT '' CHECK((workgroup='') = (cluster<>''))"} {
		name, _, _ := strings.Cut(column, " ")
		var present int
		if err := e.store.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('aws_redshift_data_statements') WHERE name=?", name).Scan(&present); err != nil {
			return err
		}
		if present == 0 {
			if _, err := e.store.db.Exec("ALTER TABLE aws_redshift_data_statements ADD COLUMN " + column); err != nil {
				return err
			}
		}
	}
	return nil
}

// redshiftClusterStatus evaluates a stored cluster's status at now: a cluster
// stored as creating is available once redshiftProvisioning has passed.
func redshiftClusterStatus(document map[string]any, now time.Time) any {
	status := document["ClusterStatus"]
	if status != "creating" {
		return status
	}
	created, err := time.Parse(time.RFC3339Nano, dataText(document["ClusterCreateTime"]))
	if err == nil && !now.Before(created.Add(redshiftProvisioning)) {
		return "available"
	}
	return status
}

// rsdNodeTypes are the provisioned node types the Data API documentation
// ("Considerations when calling the Amazon Redshift Data API") lists.
var rsdNodeTypes = map[string]bool{"rg.large": true, "rg.xlarge": true, "rg.4xlarge": true, "rg.12xlarge": true,
	"ra3.large": true, "ra3.xlplus": true, "ra3.4xlarge": true, "ra3.16xlarge": true}

// rsdReserved are the Amazon Redshift reserved words ("Reserved words" in the
// Database Developer Guide); an unquoted alias cannot be one of them.
var rsdReserved = func() map[string]bool {
	words := map[string]bool{}
	for _, w := range strings.Fields(`AES128 AES256 ALL ALLOWOVERWRITE ANALYSE ANALYZE AND ANY ARRAY AS ASC AUTHORIZATION AZ64
		BACKUP BETWEEN BINARY BLANKSASNULL BOTH BYTEDICT BZIP2 CASE CAST CHECK COLLATE COLUMN CONSTRAINT CREATE CREDENTIALS
		CROSS CURRENT_DATE CURRENT_TIME CURRENT_TIMESTAMP CURRENT_USER CURRENT_USER_ID DEFAULT DEFERRABLE DEFLATE DEFRAG
		DELTA DELTA32K DESC DISABLE DISTINCT DO ELSE EMPTYASNULL ENABLE ENCODE ENCRYPT ENCRYPTION END EXCEPT EXPLICIT FALSE
		FOR FOREIGN FREEZE FROM FULL GLOBALDICT256 GLOBALDICT64K GRANT GROUP GZIP HAVING IDENTITY IGNORE ILIKE IN INITIALLY
		INNER INTERSECT INTERVAL INTO IS ISNULL JOIN LEADING LEFT LIKE LIMIT LOCALTIME LOCALTIMESTAMP LUN LUNS LZO LZOP
		MINUS MOSTLY16 MOSTLY32 MOSTLY8 NATURAL NEW NOT NOTNULL NULL NULLS OFF OFFLINE OFFSET OID OLD ON ONLY OPEN OR ORDER
		OUTER OVERLAPS PARALLEL PARTITION PERCENT PERMISSIONS PIVOT PLACING PRIMARY RAW READRATIO RECOVER REFERENCES
		REJECTLOG RESORT RESPECT RESTORE RIGHT SELECT SESSION_USER SIMILAR SNAPSHOT SOME SYSDATE SYSTEM TABLE TAG TDES
		TEXT255 TEXT32K THEN TIMESTAMP TO TOP TRAILING TRUE TRUNCATECOLUMNS UNION UNIQUE UNNEST UNPIVOT USER USING VERBOSE
		WALLET WHEN WHERE WITH WITHOUT`) {
		words[strings.ToLower(w)] = true
	}
	return words
}()

// rsdColumn is one result column of the supported statement form.
type rsdColumn struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
}

// rsdParse accepts exactly one statement of the form
//
//	SELECT <int4 literal> [AS <identifier>] {, <int4 literal> [AS <identifier>]} [;]
//
// and returns its single result row and, when an alias is a reserved word
// (valid input that Redshift itself rejects), the error the statement fails
// with. Anything else is refused.
func rsdParse(sqlText string) ([]rsdColumn, string, error) {
	syntax := ""
	refuse := func(reason string) ([]rsdColumn, string, error) {
		return nil, "", invalid("The simulator runs only SELECT statements whose select list holds integer literals in the int4 range, each with an optional AS alias, and no FROM clause or other clause (%s).", reason)
	}
	s := sqlText
	pos := 0
	skip := func() {
		for pos < len(s) && strings.IndexByte(" \t\r\n", s[pos]) >= 0 {
			pos++
		}
	}
	word := func() string {
		start := pos
		for pos < len(s) && (s[pos] == '_' || s[pos] == '$' || s[pos] >= 'a' && s[pos] <= 'z' || s[pos] >= 'A' && s[pos] <= 'Z' || s[pos] >= '0' && s[pos] <= '9') {
			if pos == start && (s[pos] == '$' || s[pos] >= '0' && s[pos] <= '9') {
				break
			}
			pos++
		}
		return s[start:pos]
	}
	skip()
	if !strings.EqualFold(word(), "select") || pos >= len(s) || strings.IndexByte(" \t\r\n", s[pos]) < 0 {
		return refuse("the statement must start with SELECT")
	}
	var columns []rsdColumn
	for {
		skip()
		start := pos
		if pos < len(s) && s[pos] == '-' {
			pos++
		}
		digits := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		if pos == digits {
			return refuse("each select-list item must be an integer literal")
		}
		value, err := strconv.ParseInt(s[start:pos], 10, 32)
		if err != nil {
			return refuse("integer literals must fit int4")
		}
		if pos < len(s) && (s[pos] == '.' || s[pos] == 'e' || s[pos] == 'E' || s[pos] == '_' || s[pos] >= 'a' && s[pos] <= 'z' || s[pos] >= 'A' && s[pos] <= 'Z') {
			return refuse("each select-list item must be an integer literal")
		}
		column := rsdColumn{Name: "?column?", Value: value}
		skip()
		mark := pos
		if strings.EqualFold(word(), "as") && pos < len(s) && strings.IndexByte(" \t\r\n", s[pos]) >= 0 {
			skip()
			alias := word()
			if alias == "" {
				return refuse("an alias must be an unquoted identifier of ASCII letters, digits, _ or $ that starts with a letter or _")
			}
			if len(alias) > rsdMaxAlias {
				return refuse("an alias must be at most 127 bytes")
			}
			column.Name = strings.ToLower(alias)
			if rsdReserved[column.Name] && syntax == "" {
				syntax = fmt.Sprintf("syntax error at or near %q", alias)
			}
		} else {
			pos = mark
		}
		columns = append(columns, column)
		if len(columns) > rsdMaxColumns {
			return refuse("at most 1600 select-list items")
		}
		skip()
		if pos < len(s) && s[pos] == ',' {
			pos++
			continue
		}
		break
	}
	if pos < len(s) && s[pos] == ';' {
		pos++
		skip()
	}
	if pos != len(s) {
		return refuse("only one statement without FROM, WHERE, comments, quoted aliases or other clauses is supported")
	}
	return columns, syntax, nil
}

// rsdText refuses control characters in a stored text member.
func rsdText(input map[string]any, member string, allowLines bool) error {
	text, _ := input[member].(string)
	for _, r := range text {
		if r < 0x20 && !(allowLines && (r == '\t' || r == '\n' || r == '\r')) || r == 0x7f {
			return invalid("%s must not contain control characters.", member)
		}
	}
	return nil
}

// rsdCheckExecute validates ExecuteStatement before authorization: only the
// temporary-credentials forms are simulated, with a database user (DbUser) on
// a provisioned cluster and as the calling identity on a workgroup.
func rsdCheckExecute(input map[string]any) error {
	for member, reason := range map[string]string{
		"SecretArn":               "the simulator does not read Secrets Manager secrets",
		"Parameters":              "named SQL parameters are not supported",
		"SessionKeepAliveSeconds": "Data API sessions are not simulated",
		"SessionId":               "Data API sessions are not simulated",
	} {
		if _, sent := input[member]; sent {
			return invalid("%s is not supported: %s.", member, reason)
		}
	}
	if event, _ := input["WithEvent"].(bool); event {
		return invalid("WithEvent true is not supported: the simulator sends no EventBridge events for statements.")
	}
	if format, sent := input["ResultFormat"].(string); sent && format != "JSON" {
		return invalid("ResultFormat %s is not supported: GetStatementResultV2 is not implemented, so only JSON results exist.", format)
	}
	required := []string{"ClusterIdentifier", "Database", "DbUser"}
	if _, serverless := input["WorkgroupName"]; serverless {
		required = []string{"Database"}
		for _, member := range []string{"ClusterIdentifier", "DbUser"} {
			if _, sent := input[member]; sent {
				return invalid("%s can't be specified with WorkgroupName: a statement on a workgroup connects as the calling IAM identity.", member)
			}
		}
	}
	for _, member := range required {
		if text, _ := input[member].(string); text == "" {
			return invalid("%s is required: the simulator runs statements only with temporary credentials, on a provisioned cluster for a database user (ClusterIdentifier, Database and DbUser) or on a workgroup (WorkgroupName and Database).", member)
		}
	}
	for _, member := range []string{"Database", "DbUser", "StatementName", "ClientToken"} {
		if err := rsdText(input, member, false); err != nil {
			return err
		}
	}
	if err := rsdText(input, "Sql", true); err != nil {
		return err
	}
	text, _ := input["Sql"].(string)
	if len(text) > rsdMaxSQL {
		return invalid("The SQL statement exceeds the maximum query statement size of 200 KB.")
	}
	_, _, err := rsdParse(text)
	return err
}

func rsdNotFound(id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "Query does not exist.", fields: map[string]any{"ResourceId": id}}
}

func (q *request) rsdOutput(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode Redshift Data API output")
	}
	return raw.(map[string]any), nil
}

func rsdTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// rsdTarget is the warehouse a statement names: a provisioned cluster and its
// database user, or a workgroup. The members of the other one are empty.
type rsdTarget struct {
	cluster, dbUser         string
	workgroup, workgroupARN string
}

// output adds the members that name the warehouse, as the Data API returns
// them: ClusterIdentifier never beside WorkgroupName.
func (t rsdTarget) output(out map[string]any) map[string]any {
	if t.workgroup != "" {
		out["WorkgroupName"] = t.workgroup
	} else {
		out["ClusterIdentifier"], out["DbUser"] = t.cluster, t.dbUser
	}
	return out
}

// rsdStatement is one stored statement as the owner reads it.
type rsdStatement struct {
	rsdTarget
	id, database, query, status string
	name, errorText, result     sql.NullString
	rows, created, updated, seq int64
}

const rsdColumns = "id, cluster, workgroup, database, db_user, query, status, statement_name, error, result, result_rows, created_ms, updated_ms, rowid"

func scanStatement(s scanner) (rsdStatement, error) {
	var st rsdStatement
	err := s.Scan(&st.id, &st.cluster, &st.workgroup, &st.database, &st.dbUser, &st.query, &st.status, &st.name, &st.errorText, &st.result, &st.rows, &st.created, &st.updated, &st.seq)
	return st, err
}

// rsdLoad reads a statement of this caller in this Region that is still
// within the documented 24-hour retention.
func (q *request) rsdLoad(id string) (rsdStatement, error) {
	st, err := scanStatement(q.e.store.db.QueryRowContext(q.ctx, "SELECT "+rsdColumns+" FROM aws_redshift_data_statements WHERE id=? AND region=? AND principal=? AND created_ms>?",
		id, q.region, q.principal, q.now().Add(-rsdRetention).UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return st, rsdNotFound(id)
	}
	return st, err
}

// rsdAuthorize authorizes the statement on the warehouse the request names.
// The Data API connects with temporary credentials obtained as the caller
// (ExecuteStatement documentation), so the caller must be allowed them.
func (q *request) rsdAuthorize() (rsdTarget, error) {
	name, serverless := q.input["WorkgroupName"].(string)
	if !serverless {
		t := rsdTarget{cluster: q.input["ClusterIdentifier"].(string), dbUser: q.input["DbUser"].(string)}
		prefix := "arn:aws:redshift:" + q.region + ":" + q.e.cfg.Account
		if err := q.authorize(prefix + ":cluster:" + t.cluster); err != nil {
			return t, err
		}
		return t, q.authorizeAction("redshift:GetClusterCredentials", prefix+":dbuser:"+t.cluster+"/"+t.dbUser)
	}
	t := rsdTarget{workgroup: name, workgroupARN: name}
	workgroup, err := redshiftWorkgroup(q.readStore(), q.region, name)
	switch {
	case err == nil:
		t.workgroup, t.workgroupARN = workgroup.Name, workgroup.ARN
	case !errors.Is(err, sql.ErrNoRows):
		return t, err
	case !strings.HasPrefix(name, "arn:"):
		t.workgroupARN = "arn:aws:redshift-serverless:" + q.region + ":" + q.e.cfg.Account + ":workgroup/" + name
	}
	if err := q.authorize(t.workgroupARN); err != nil {
		return t, err
	}
	return t, q.authorizeAction("redshift-serverless:GetCredentials", t.workgroupARN)
}

// rsdConnect returns the only database and database user of the authorized
// warehouse, or why no statement runs on it now. A workgroup connects as the
// caller, so it has no database user to compare.
func (q *request) rsdConnect(tx querier, t rsdTarget, now time.Time) (database, dbUser string, err error) {
	missing := func(kind, name string) error {
		return &fault{kind: "notfound", code: "ResourceNotFoundException", message: kind + " " + name + " does not exist in this Region.", fields: map[string]any{"ResourceId": name}}
	}
	if t.workgroup != "" {
		workgroup, err := redshiftWorkgroup(tx, q.region, t.workgroupARN)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", missing("Workgroup", t.workgroup)
		}
		if err != nil {
			return "", "", err
		}
		namespace, err := redshiftNamespace(tx, workgroup)
		return dataText(namespace.Document["dbName"]), "", err
	}
	cluster, err := findBy(tx, "redshift", q.region, "cluster", "", t.cluster, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", missing("Cluster", t.cluster)
	}
	if err != nil {
		return "", "", err
	}
	if status := redshiftClusterStatus(cluster.Document, now); status != "available" {
		return "", "", invalid("Cluster %s is not available (its status is %v).", t.cluster, status)
	}
	if node := dataText(cluster.Document["NodeType"]); !rsdNodeTypes[node] {
		return "", "", invalid("Cluster %s has node type %s: the Data API serves provisioned clusters of the rg.large, rg.xlarge, rg.4xlarge, rg.12xlarge, ra3.large, ra3.xlplus, ra3.4xlarge and ra3.16xlarge node types.", t.cluster, node)
	}
	return dataText(cluster.Document["DBName"]), dataText(cluster.Document["MasterUsername"]), nil
}

func rsdExecute(q *request) (map[string]any, error) {
	database, _ := q.input["Database"].(string)
	text, _ := q.input["Sql"].(string)
	name, named := q.input["StatementName"].(string)
	token, tokened := q.input["ClientToken"].(string)
	target, err := q.rsdAuthorize()
	if err != nil {
		return nil, err
	}
	columns, syntax, _ := rsdParse(text) // rsdCheckExecute refused every text it cannot parse
	request := fingerprint(q.input, "ClientToken")
	now := q.now()
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_redshift_data_statements WHERE region=? AND created_ms<=?", q.region, now.Add(-rsdRetention).UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "UPDATE aws_redshift_data_statements SET client_token=NULL WHERE region=? AND client_token IS NOT NULL AND created_ms<=?", q.region, now.Add(-rsdTokenLifetime).UnixMilli()); err != nil {
			return err
		}
		if tokened {
			var id, previous string
			var created int64
			err := tx.QueryRowContext(q.ctx, "SELECT id, fingerprint, created_ms FROM aws_redshift_data_statements WHERE region=? AND principal=? AND client_token=?",
				q.region, q.principal, token).Scan(&id, &previous, &created)
			if err == nil {
				if previous != request {
					return invalid("The client token was already used for a different statement request within the last 8 hours.")
				}
				out = target.output(map[string]any{"Id": id, "CreatedAt": rsdTime(created), "Database": database})
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		itsDatabase, itsUser, err := q.rsdConnect(tx, target, now)
		if err != nil {
			return err
		}
		status, result, failure, rows := "FINISHED", sql.NullString{}, sql.NullString{}, int64(1)
		switch {
		case database != itsDatabase:
			status, failure, rows = "FAILED", sql.NullString{String: fmt.Sprintf("database %q does not exist", database), Valid: true}, -1
		case target.dbUser != itsUser:
			status, failure, rows = "FAILED", sql.NullString{String: fmt.Sprintf("user %q does not exist", target.dbUser), Valid: true}, -1
		case syntax != "":
			status, failure, rows = "FAILED", sql.NullString{String: syntax, Valid: true}, -1
		default:
			data, _ := json.Marshal(columns) // integers and ASCII names always encode
			result = sql.NullString{String: string(data), Valid: true}
		}
		var stored int64
		if err := tx.QueryRowContext(q.ctx, `SELECT COALESCE(SUM(length(CAST(query AS BLOB)) + COALESCE(length(CAST(statement_name AS BLOB)), 0)
			+ COALESCE(length(CAST(result AS BLOB)), 0) + COALESCE(length(CAST(error AS BLOB)), 0)), 0) FROM aws_redshift_data_statements WHERE region=?`, q.region).Scan(&stored); err != nil {
			return err
		}
		if stored+int64(len(text)+len(name)+len(result.String)+len(failure.String)) > rsdMaxStoredBytes {
			return &fault{kind: "limit", message: fmt.Sprintf("The simulator keeps at most %d bytes of statement text, names, results and errors per Region for the 24-hour retention.", rsdMaxStoredBytes)}
		}
		id, err := newID("uuid", "")
		if err != nil {
			return err
		}
		var nameValue, tokenValue any
		if named {
			nameValue = name
		}
		if tokened {
			tokenValue = token
		}
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_redshift_data_statements(id, region, principal, cluster, workgroup, workgroup_arn, database, db_user, statement_name, query, status, error, result, result_rows, created_ms, updated_ms, client_token, fingerprint)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, q.region, q.principal, target.cluster, target.workgroup, target.workgroupARN, database, target.dbUser, nameValue, text, status, failure, result, rows, now.UnixMilli(), now.UnixMilli(), tokenValue, request); err != nil {
			return err
		}
		out = target.output(map[string]any{"Id": id, "CreatedAt": rsdTime(now.UnixMilli()), "Database": database})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.rsdOutput(out)
}

func rsdDescribe(q *request) (map[string]any, error) {
	id, _ := q.input["Id"].(string)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	st, err := q.rsdLoad(id)
	if err != nil {
		return nil, err
	}
	out := st.output(map[string]any{"Id": st.id, "Database": st.database, "QueryString": st.query,
		"Status": st.status, "CreatedAt": rsdTime(st.created), "UpdatedAt": rsdTime(st.updated), "HasResultSet": st.result.Valid,
		"ResultRows": st.rows, "ResultSize": int64(-1), "ResultFormat": "JSON"})
	if st.errorText.Valid {
		out["Error"] = st.errorText.String
	}
	return q.rsdOutput(out)
}

func rsdResult(q *request) (map[string]any, error) {
	id, _ := q.input["Id"].(string)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	st, err := q.rsdLoad(id)
	if err != nil {
		return nil, err
	}
	if _, sent := q.input["NextToken"]; sent {
		return nil, invalid("The NextToken was not issued for this statement result.")
	}
	if !st.result.Valid {
		return nil, invalid("Query does not have result: the statement status is %s.", st.status)
	}
	var columns []rsdColumn
	if err := json.Unmarshal([]byte(st.result.String), &columns); err != nil {
		return nil, err
	}
	metadata, record := []any{}, []any{}
	for _, c := range columns {
		// The members of the Data API's own SELECT 1 example for an int4 column.
		metadata = append(metadata, map[string]any{"isCaseSensitive": false, "isCurrency": false, "isSigned": true, "label": c.Name, "name": c.Name,
			"nullable": int64(1), "precision": int64(10), "scale": int64(0), "schemaName": "", "tableName": "", "typeName": "int4", "length": int64(0)})
		record = append(record, map[string]any{"longValue": c.Value})
	}
	return q.rsdOutput(map[string]any{"Records": []any{record}, "ColumnMetadata": metadata, "TotalNumRows": int64(1)})
}

func rsdCancel(q *request) (map[string]any, error) {
	id, _ := q.input["Id"].(string)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	st, err := q.rsdLoad(id)
	if err != nil {
		return nil, err
	}
	return nil, invalid("Could not cancel a query that is already in %s state: the simulator completes every statement when it is submitted, so no statement is ever running.", st.status)
}

func rsdCheckList(input map[string]any) error {
	_, cluster := input["ClusterIdentifier"]
	_, workgroup := input["WorkgroupName"]
	if cluster && workgroup {
		return invalid("ClusterIdentifier and WorkgroupName can't both be specified.")
	}
	if level, sent := input["RoleLevel"].(bool); sent && !level {
		return invalid("RoleLevel false is not supported: the simulator identifies callers without IAM sessions, so every statement belongs to the caller's role.")
	}
	return nil
}

func rsdList(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	status, _ := q.input["Status"].(string)
	if status == "" {
		status = "FINISHED" // "By default, only finished statements are shown."
	}
	limit := int64(rsdPageSize)
	if n, ok := q.input["MaxResults"].(int64); ok && n > 0 {
		limit = n
	}
	where := "region=? AND principal=? AND created_ms>?"
	args := []any{q.region, q.principal, q.now().Add(-rsdRetention).UnixMilli()}
	if status != "ALL" {
		where += " AND status=?"
		args = append(args, status)
	}
	if name, ok := q.input["StatementName"].(string); ok && name != "" {
		// Byte-wise, so a prefix of any characters matches case-sensitively.
		where += " AND statement_name IS NOT NULL AND substr(CAST(statement_name AS BLOB), 1, ?)=CAST(? AS BLOB)"
		args = append(args, len(name), name)
	}
	if cluster, ok := q.input["ClusterIdentifier"].(string); ok {
		where += " AND cluster=?"
		args = append(args, cluster)
	}
	if workgroup, ok := q.input["WorkgroupName"].(string); ok {
		where += " AND (workgroup=? OR workgroup_arn=?)"
		args = append(args, workgroup, workgroup)
	}
	if database, ok := q.input["Database"].(string); ok {
		where += " AND database=?"
		args = append(args, database)
	}
	scope := fingerprint(q.input, "NextToken", "MaxResults")
	sign := func(created, seq int64) string {
		position := strconv.FormatInt(created, 10) + "." + strconv.FormatInt(seq, 10)
		mac := hmac.New(sha256.New, q.e.rsdPageKey[:])
		fmt.Fprintf(mac, "%s\x00%s\x00%s\x00%s", q.region, q.principal, scope, position)
		return position + "." + hex.EncodeToString(mac.Sum(nil)[:16])
	}
	if token, ok := q.input["NextToken"].(string); ok {
		created, rest, _ := strings.Cut(token, ".")
		position, _, _ := strings.Cut(rest, ".")
		ms, err := strconv.ParseInt(created, 10, 64)
		seq, err2 := strconv.ParseInt(position, 10, 64)
		if err != nil || err2 != nil || !hmac.Equal([]byte(token), []byte(sign(ms, seq))) {
			return nil, invalid("The NextToken was not issued for this request.")
		}
		where += " AND (created_ms<? OR created_ms=? AND rowid<?)"
		args = append(args, ms, ms, seq)
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+rsdColumns+" FROM aws_redshift_data_statements WHERE "+where+" ORDER BY created_ms DESC, rowid DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last rsdStatement
	more := false
	for rows.Next() {
		st, err := scanStatement(rows)
		if err != nil {
			return nil, err
		}
		if int64(len(items)) == limit {
			more = true
			break
		}
		item := map[string]any{"Id": st.id, "QueryString": st.query, "Status": st.status, "CreatedAt": rsdTime(st.created), "UpdatedAt": rsdTime(st.updated),
			"IsBatchStatement": false, "ResultFormat": "JSON"}
		if st.name.Valid {
			item["StatementName"] = st.name.String
		}
		items = append(items, item)
		last = st
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Statements": items}
	if more {
		out["NextToken"] = sign(last.created, last.seq)
	}
	return q.rsdOutput(out)
}

// redshiftData serves the Amazon Redshift Data API for provisioned clusters
// of the redshift model and workgroups of the redshift-serverless model.
var redshiftData = &Service{
	Model: rsdModel, Title: "Amazon Redshift Data API", IAMPrefix: "redshift-data", Issues: []int{77},
	Ops: []Op{
		{Name: "ExecuteStatement", Kind: Native, Handle: rsdExecute, Check: rsdCheckExecute},
		{Name: "DescribeStatement", Kind: Native, Handle: rsdDescribe},
		{Name: "GetStatementResult", Kind: Native, Handle: rsdResult},
		{Name: "CancelStatement", Kind: Native, Handle: rsdCancel},
		{Name: "ListStatements", Kind: Native, Handle: rsdList, Check: rsdCheckList},
	},
	Bounds: []string{
		"ExecuteStatement runs on a provisioned cluster of the redshift model with temporary credentials for a database user: ClusterIdentifier, Database and DbUser are required. It also runs on a workgroup of the redshift-serverless model, named by WorkgroupName (its name or ARN), as the calling IAM identity: Database is required, and ClusterIdentifier and DbUser are refused beside it. The same local statement evaluation serves both. SecretArn, the IAM-identity form of a cluster without DbUser, Parameters, SessionKeepAliveSeconds, SessionId, WithEvent true and ResultFormat CSV are refused with ValidationException. A missing cluster or workgroup answers ResourceNotFoundException; a cluster that is not available, or whose NodeType is not one the Data API documentation lists (rg.large, rg.xlarge, rg.4xlarge, rg.12xlarge, ra3.large, ra3.xlplus, ra3.4xlarge, ra3.16xlarge), answers ValidationException with the simulator's message; a cluster reports available one second after its ClusterCreateTime (a simulator choice). The caller needs redshift-data:ExecuteStatement on the cluster ARN and redshift:GetClusterCredentials on arn:aws:redshift:region:account:dbuser:cluster/user, or, for a workgroup, redshift-data:ExecuteStatement and redshift-serverless:GetCredentials on the workgroup ARN.",
		"The simulator has no SQL engine. It evaluates exactly one statement form itself: SELECT followed by a comma-separated list of 1 to 1600 integer literals in the int4 range, each with an optional AS alias (an unquoted ASCII identifier of at most 127 bytes, folded to lowercase), and an optional trailing semicolon. An alias that is an Amazon Redshift reserved word makes the statement FAILED with the simulator's message syntax error at or near \"word\". Every other statement, including FROM, WHERE, functions, strings, comments, bare or quoted aliases and multiple statements, is refused with ValidationException and nothing is stored. Sql is at most 200 KB (documented) and must not contain control characters other than tab and line breaks; Database, DbUser, StatementName and ClientToken contain none.",
		"A statement completes when it is submitted. It is FINISHED with one result row when Database equals the cluster's DBName and DbUser equals its MasterUsername (the only database and user a simulated cluster has), or, on a workgroup, when Database equals the dbName of the workgroup's namespace; otherwise it is FAILED with the simulator's message database \"name\" does not exist or user \"name\" does not exist. No statement is ever SUBMITTED, PICKED, STARTED or ABORTED, so CancelStatement always answers ValidationException, and the active-statement quota cannot be reached. Error texts are the simulator's.",
		"DescribeStatement returns Id, ClusterIdentifier with DbUser or WorkgroupName, Database, QueryString, Status, Error, CreatedAt, UpdatedAt, HasResultSet, ResultRows (1, or -1 for a failed statement), ResultSize -1 (not computed) and ResultFormat JSON; Duration, RedshiftPid, RedshiftQueryId, SecretArn, QueryParameters and SubStatements are not returned, and neither is the DbUser that AWS derives from the IAM identity on a workgroup, because the simulator creates no database user. GetStatementResult returns the row with one ColumnMetadata entry per column, built from the Data API documentation's SELECT 1 example (typeName int4, label and name ?column? or the alias), and TotalNumRows 1; it issues no NextToken and refuses one. A FAILED statement has no result and answers ValidationException.",
		"Statements are visible only to the principal that ran them, in the Region where they ran: another caller, another Region, an unknown Id, a batch sub-statement Id and a statement older than the documented 24-hour retention all answer ResourceNotFoundException. DescribeStatement, GetStatementResult, CancelStatement and ListStatements are authorized on resource * (the service authorization reference lists no resource for them). Expired statements are deleted by the next ExecuteStatement in the Region. A Region keeps at most 32 MiB of statement text, names, results and errors across all callers (a simulator choice); an ExecuteStatement that would exceed it answers ValidationException and stores nothing.",
		"A ClientToken repeated by the same principal within the documented 8 hours returns the original statement without running it again; the same token with different parameters answers ValidationException (a simulator choice).",
		"ListStatements returns the caller's statements newest first (of two submitted in the same millisecond, the later one first). Status defaults to FINISHED as documented and accepts ALL; StatementName is a case-sensitive prefix compared byte by byte; ClusterIdentifier, WorkgroupName (a name or an ARN) and Database filter, and WorkgroupName cannot be combined with ClusterIdentifier. RoleLevel false is refused because the simulator has no IAM sessions. MaxResults absent or 0 returns 100 statements (a simulator choice). NextToken values are signed for the request and are valid only in the process that issued them.",
		"BatchExecuteStatement, GetStatementResultV2, DescribeTable, ListDatabases, ListSchemas, ListTables and every other official operation return UnknownOperationException with HTTP 501. Statements are stored in SQLite and survive a restart.",
	},
}
