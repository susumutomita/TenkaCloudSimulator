package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// AuroraSecret reads the current SecretString of a Secrets Manager secret,
// named by its full ARN in a Region, inside the caller's transaction. found
// is false when no such secret exists there.
type AuroraSecret func(ctx context.Context, tx *sql.Tx, region, arn string) (value string, found bool, err error)

// rdsData serves ExecuteStatement of the RDS Data API (rest-json, signing
// name rds-data) against tracked Aurora DB clusters of the rds model, with
// the local SQL subset of aurora_sql.go.
var rdsData = &Service{
	Model: "rds-data", Title: "Amazon RDS Data API", IAMPrefix: "rds-data", Issues: []int{122},
	Ops: []Op{
		{Name: "ExecuteStatement", Kind: Native, Handle: auroraExecuteStatement, Check: auroraStatementInput},
	},
	Bounds: []string{
		"ExecuteStatement runs one statement of the simulator's local SQL subset against an Amazon Aurora DB cluster of the rds model that this release created (Engine aurora-mysql or aurora-postgresql), is available, has HttpEndpointEnabled true (EnableHttpEndpoint at CreateDBCluster or ModifyDBCluster) and has an available writer instance. The subset is not MySQL or PostgreSQL: CREATE TABLE with BIGINT (INT, INTEGER), TEXT, VARCHAR(n) and BOOLEAN (BOOL) columns, NOT NULL and one PRIMARY KEY column; DROP TABLE [IF EXISTS]; INSERT INTO t [(columns)] VALUES (...)[, (...)]; SELECT * or columns FROM t [WHERE] [ORDER BY column [ASC|DESC], ...] [LIMIT n]; UPDATE t SET column = value, ... [WHERE]; DELETE FROM t [WHERE]. WHERE is comparisons (=, <>, !=, <, <=, >, >=) of a column with an integer, 'string', TRUE, FALSE or NULL literal or a :parameter, and IS [NOT] NULL, joined by AND. Unquoted identifiers of at most 63 characters, folded to lowercase; no joins, functions, expressions, OR, quoted identifiers, comments or other SQL. Any other text answers DatabaseErrorException. Text compares byte by byte for both engines; NULL sorts last ascending for aurora-postgresql and first for aurora-mysql. Values are typed strictly: a string is never converted to a number.",
		"Every statement runs alone in one transaction and is committed when it succeeds; a failed statement changes nothing. transactionId answers TransactionNotFoundException because BeginTransaction, CommitTransaction, RollbackTransaction, BatchExecuteStatement and ExecuteSql are not implemented (HTTP 501 UnknownOperationException). schema answers BadRequestException (\"Schema parameter isn't supported\"). parameters take name and a value of isNull, booleanValue, longValue or stringValue; doubleValue, blobValue, arrayValue and typeHint answer BadRequestException. includeResultMetadata adds columnMetadata with name, label, typeName (BIGINT, TEXT, VARCHAR or BOOLEAN), type (java.sql.Types -5, 12 or 16), nullable, isSigned and tableName; these are the simulator's values, not an engine's. resultSetOptions longReturnType STRING returns BIGINT values as stringValue; decimalReturnType is accepted and has no effect because no decimal type exists. formatRecordsAs JSON returns formattedRecords, an array of objects keyed by column name. continueAfterTimeout is accepted; no statement runs long enough to time out. numberOfRecordsUpdated counts inserted, updated or deleted rows; generatedFields is never returned.",
		"Authentication: secretArn must be the full ARN of a secret in this Region of the simulator's Secrets Manager whose current SecretString is a JSON object with string members username and password, and username must equal the cluster's MasterUsername. The password is not checked, because the simulator stores no database password. A missing secret answers SecretsErrorException, another value InvalidSecretException, another user DatabaseErrorException. database must be omitted or equal the cluster's DatabaseName. The tables belong to the DB cluster and are deleted with it; a DB cluster snapshot of the rds model holds a copy of them, and RestoreDBClusterFromSnapshot gives that copy to a new cluster.",
		"Errors: a resourceArn that is not a tracked Aurora DB cluster of this account and Region, or a cluster without HttpEndpointEnabled, answers HttpEndpointNotEnabledException (the Data API troubleshooting page names this message for an ARN that does not match a cluster); a cluster that is not available answers InvalidResourceStateException; a cluster without DB instances DatabaseNotFoundException; a writer that is still creating DatabaseUnavailableException (HTTP 504); a writer of a db.t instance class InvalidResourceStateException (the Data API is not supported on T classes). IAM: rds-data:ExecuteStatement on the resourceArn and secretsmanager:GetSecretValue on the secretArn (the Data API access page: both Data API and Secrets Manager authorize the caller) are checked before anything is read; AccessDeniedException is HTTP 403.",
		"Limits: the documented 1 MiB result size (UnsupportedResultException beyond it). Simulator limits, not AWS quotas: 32 tables per DB cluster, 32 columns per table, 1000 rows per table, 16384 bytes per text value and VARCHAR length, 8 MiB of row data per DB cluster, counted in bytes (DatabaseErrorException).",
	},
}

func dataFault(code, format string, args ...any) error {
	return &fault{kind: "validation", code: code, message: fmt.Sprintf(format, args...)}
}

// auroraStatementInput refuses members the local SQL subset cannot honour.
func auroraStatementInput(input map[string]any) error {
	if _, given := input["schema"]; given {
		return dataFault("BadRequestException", "Schema parameter isn't supported.")
	}
	if text, _ := input["sql"].(string); strings.ContainsRune(text, 0) {
		return dataFault("BadRequestException", "The SQL statement may not contain NUL characters.")
	}
	parameters, _ := input["parameters"].([]any)
	seen := map[string]bool{}
	for _, item := range parameters {
		p, _ := item.(map[string]any)
		name, _ := p["name"].(string)
		if name == "" {
			return dataFault("BadRequestException", "Every parameter needs a name; positional parameters are not supported.")
		}
		if seen[strings.ToLower(name)] {
			return dataFault("BadRequestException", "The parameter %s is given more than once.", name)
		}
		seen[strings.ToLower(name)] = true
		if _, given := p["typeHint"]; given {
			return dataFault("BadRequestException", "typeHint is not supported by the simulator's SQL subset.")
		}
		value, _ := p["value"].(map[string]any)
		if len(value) != 1 {
			return dataFault("BadRequestException", "The parameter %s needs exactly one value member.", name)
		}
		for member, v := range value {
			switch member {
			case "isNull":
				if v != true {
					return dataFault("BadRequestException", "isNull of parameter %s must be true.", name)
				}
			case "booleanValue", "longValue", "stringValue":
				if text, ok := v.(string); ok && strings.ContainsRune(text, 0) {
					return dataFault("BadRequestException", "The parameter %s may not contain NUL characters.", name)
				}
			default:
				return dataFault("BadRequestException", "%s parameters are not supported by the simulator's SQL subset.", member)
			}
		}
	}
	return nil
}

func auroraParameters(input map[string]any) map[string]any {
	params := map[string]any{}
	parameters, _ := input["parameters"].([]any)
	for _, item := range parameters {
		p := item.(map[string]any)
		name := strings.ToLower(p["name"].(string))
		for member, v := range p["value"].(map[string]any) {
			if member == "isNull" {
				v = nil
			}
			params[name] = v
		}
	}
	return params
}

// auroraExecuteStatement serves the RDS Data API ExecuteStatement.
func auroraExecuteStatement(q *request) (map[string]any, error) {
	resourceARN, _ := q.input["resourceArn"].(string)
	secretARN, _ := q.input["secretArn"].(string)
	if err := q.authorize(resourceARN); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("secretsmanager:GetSecretValue", secretARN); err != nil {
		return nil, err
	}
	if id, given := q.input["transactionId"].(string); given {
		return nil, &fault{kind: "notfound", code: "TransactionNotFoundException", message: fmt.Sprintf("Transaction %s isn't found", id)}
	}
	options, _ := q.input["resultSetOptions"].(map[string]any)
	longAsString := options["longReturnType"] == "STRING"
	asJSON := q.input["formatRecordsAs"] == "JSON"
	withMetadata, _ := q.input["includeResultMetadata"].(bool)
	var result *sqlResult
	err := q.commit(func(tx *sql.Tx) error {
		cluster, err := findARN(tx, "rds", resourceARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (cluster.Kind != "dbCluster" || cluster.Region != q.region || !auroraEngine(cluster.Document)) {
			return dataFault("HttpEndpointNotEnabledException", "HttpEndpoint isn't enabled for cluster %s", resourceARN)
		}
		if err != nil {
			return err
		}
		if !auroraTracked(cluster.Document) {
			return dataFault("InvalidResourceStateException", "The DB cluster %s is creating: it was stored by an earlier simulator release and has no lifecycle.", cluster.Name)
		}
		status, err := auroraStatus(cluster.Document, q.now())
		if err != nil {
			return err
		}
		if enabled, _ := cluster.Document["HttpEndpointEnabled"].(bool); !enabled {
			return dataFault("HttpEndpointNotEnabledException", "HttpEndpoint isn't enabled for cluster %s", resourceARN)
		}
		if status != "available" {
			return dataFault("InvalidResourceStateException", "The DB cluster %s is %s.", cluster.Name, status)
		}
		members, err := auroraMembers(tx, cluster.Region, cluster.Name)
		if err != nil {
			return err
		}
		if len(members) == 0 {
			return &fault{kind: "notfound", code: "DatabaseNotFoundException", message: "The DB cluster doesn't have a DB instance."}
		}
		writer := members[0]
		writerStatus, err := auroraStatus(writer.Document, q.now())
		if err != nil {
			return err
		}
		if writerStatus != "available" {
			return &fault{kind: "validation", code: "DatabaseUnavailableException", message: "The writer instance in the DB cluster isn't available."}
		}
		if class, _ := writer.Document["DBInstanceClass"].(string); strings.HasPrefix(class, "db.t") {
			return dataFault("InvalidResourceStateException", "Data API isn't supported on T DB instance classes; the writer %s is %s.", writer.Name, class)
		}
		if err := q.auroraAuthenticate(tx, cluster, secretARN); err != nil {
			return err
		}
		database, given := q.input["database"].(string)
		if stored, _ := cluster.Document["DatabaseName"].(string); given && database != stored {
			return sqlError("database %q does not exist", database)
		}
		statement, err := parseSQL(q.input["sql"].(string))
		if err != nil {
			return err
		}
		run := &sqlRun{tx: tx, cluster: cluster.Seq, nullsLo: cluster.Document["Engine"] == "aurora-mysql", params: auroraParameters(q.input)}
		result, err = run.exec(statement)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"numberOfRecordsUpdated": result.updated}
	if result.columns == nil {
		return out, nil
	}
	if asJSON {
		text, err := formatted(result, longAsString)
		if err != nil {
			return nil, err
		}
		if len(text) > auroraMaxResult {
			return nil, dataFault("UnsupportedResultException", "Database response exceeded size limit")
		}
		out["formattedRecords"] = text
		return out, nil
	}
	records := make([]any, 0, len(result.rows))
	for _, values := range result.rows {
		fields := make([]any, len(values))
		for i, v := range values {
			fields[i] = field(v, longAsString)
		}
		records = append(records, fields)
	}
	out["records"] = records
	if withMetadata {
		metadata := make([]any, len(result.columns))
		for i, c := range result.columns {
			nullable := int64(1)
			if c.NotNull {
				nullable = 0
			}
			metadata[i] = map[string]any{"name": c.Name, "label": c.Name, "typeName": c.Type, "type": sqlJSONTypes[c.Type],
				"nullable": nullable, "isSigned": c.Type == "BIGINT", "tableName": result.table, "schemaName": ""}
		}
		out["columnMetadata"] = metadata
	}
	if size, err := json.Marshal(out); err != nil {
		return nil, err
	} else if len(size) > auroraMaxResult {
		return nil, dataFault("UnsupportedResultException", "Database response exceeded size limit")
	}
	return out, nil
}

// auroraAuthenticate resolves the secret in the simulator's Secrets Manager
// and compares its user name with the cluster's master user.
func (q *request) auroraAuthenticate(tx *sql.Tx, cluster row, secretARN string) error {
	if q.e.cfg.AuroraSecret == nil {
		return dataFault("SecretsErrorException", "The simulator has no Secrets Manager to read the secret from.")
	}
	if !strings.HasPrefix(secretARN, "arn:") {
		return dataFault("SecretsErrorException", "The secret provided wasn't found: the simulator resolves secretArn only as a full secret ARN.")
	}
	value, found, err := q.e.cfg.AuroraSecret(q.ctx, tx, q.region, secretARN)
	if err != nil {
		return err
	}
	if !found {
		return dataFault("SecretsErrorException", "The secret provided wasn't found.")
	}
	var credentials map[string]any
	if json.Unmarshal([]byte(value), &credentials) != nil {
		return dataFault("InvalidSecretException", "The secret is not a JSON object with username and password.")
	}
	user, _ := credentials["username"].(string)
	password, _ := credentials["password"].(string)
	if user == "" || password == "" {
		return dataFault("InvalidSecretException", "The secret is not a JSON object with username and password.")
	}
	if master, _ := cluster.Document["MasterUsername"].(string); user != master {
		return sqlError("The user %s is not the master user of DB cluster %s; the simulator has only the master user.", user, cluster.Name)
	}
	return nil
}
