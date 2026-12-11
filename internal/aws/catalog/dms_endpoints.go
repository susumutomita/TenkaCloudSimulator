package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

// Amazon S3 is the only endpoint engine the local service can read and write.
// Every other engine, and every S3 setting the full load does not honour, is
// refused instead of being stored without effect.

var (
	dmsS3Common = []string{"ServiceAccessRoleArn", "BucketName", "BucketFolder", "CsvDelimiter", "CsvRowDelimiter", "CompressionType", "DataFormat", "CsvNullValue", "Rfc4180"}
	dmsS3Source = []string{"ExternalTableDefinition", "IgnoreHeaderRows"}
	dmsS3Target = []string{"AddColumnName", "IncludeOpForFullLoad"}
	// Top-level CreateEndpoint and ModifyEndpoint members no S3 endpoint of
	// the local service uses.
	dmsEndpointRefused = []string{"Username", "Password", "ServerName", "Port", "DatabaseName", "ExtraConnectionAttributes", "KmsKeyId", "Tags",
		"CertificateArn", "DynamoDbSettings", "DmsTransferSettings", "MongoDbSettings", "KinesisSettings", "KafkaSettings", "ElasticsearchSettings",
		"NeptuneSettings", "RedshiftSettings", "PostgreSQLSettings", "MySQLSettings", "OracleSettings", "SybaseSettings", "MicrosoftSQLServerSettings",
		"IBMDb2Settings", "DocDbSettings", "RedisSettings", "GcpMySQLSettings", "TimestreamSettings"}
)

// dmsS3Settings validates the settings of an S3 endpoint and fills the
// documented defaults. role is the account the role ARN must belong to.
func dmsS3Settings(endpointType, account string, settings map[string]any) (map[string]any, error) {
	allowed := append(append([]string{}, dmsS3Common...), dmsS3Target...)
	if endpointType == "source" {
		allowed = append(append([]string{}, dmsS3Common...), dmsS3Source...)
	}
	out := map[string]any{}
	for key, value := range settings {
		found := false
		for _, name := range allowed {
			found = found || name == key
		}
		if !found {
			return nil, invalid("S3Settings.%s is not supported for an S3 %s endpoint by the local Database Migration Service.", key, endpointType)
		}
		out[key] = value
	}
	role, _ := out["ServiceAccessRoleArn"].(string)
	if !dmsRoleARN.MatchString(role) {
		return nil, invalid("S3Settings.ServiceAccessRoleArn must be the ARN of an IAM role; it is required for an S3 endpoint.")
	}
	if !strings.HasPrefix(role, "arn:aws:iam::"+account+":") {
		return nil, invalid("S3Settings.ServiceAccessRoleArn must name a role of account %s.", account)
	}
	if bucket, _ := out["BucketName"].(string); !dmsBucket.MatchString(bucket) {
		return nil, invalid("S3Settings.BucketName must be an S3 bucket name; it is required for an S3 endpoint.")
	}
	if folder, ok := out["BucketFolder"].(string); ok {
		if err := dmsText("S3Settings.BucketFolder", folder, false); err != nil {
			return nil, err
		}
		if strings.Contains(strings.Trim(folder, "/"), "//") {
			return nil, invalid("S3Settings.BucketFolder must not contain an empty path segment.")
		}
	}
	delimiter, ok := out["CsvDelimiter"].(string)
	if !ok {
		delimiter = ","
	}
	r, size := utf8.DecodeRuneInString(delimiter)
	if size == 0 || size != len(delimiter) || r == utf8.RuneError || r == '"' || r == '\n' || r == '\r' || r != '\t' && r < 0x20 {
		return nil, invalid("S3Settings.CsvDelimiter must be one character other than a double quote or a line break.")
	}
	out["CsvDelimiter"] = delimiter
	if rows, ok := out["CsvRowDelimiter"].(string); ok && rows != "\n" {
		return nil, invalid("S3Settings.CsvRowDelimiter supports only the default line feed (\\n) in the local Database Migration Service.")
	}
	out["CsvRowDelimiter"] = "\n"
	if v, ok := out["CompressionType"].(string); ok && v != "none" {
		return nil, invalid("S3Settings.CompressionType supports only none in the local Database Migration Service.")
	}
	out["CompressionType"] = "none"
	if v, ok := out["DataFormat"].(string); ok && v != "csv" {
		return nil, invalid("S3Settings.DataFormat supports only csv in the local Database Migration Service.")
	}
	out["DataFormat"] = "csv"
	if v, ok := out["Rfc4180"].(bool); ok && !v {
		return nil, invalid("S3Settings.Rfc4180 false is not supported by the local Database Migration Service.")
	}
	out["Rfc4180"] = true
	if v, ok := out["CsvNullValue"].(string); ok {
		if err := dmsText("S3Settings.CsvNullValue", v, false); err != nil {
			return nil, err
		}
		if strings.ContainsAny(v, "\"\n") || strings.Contains(v, delimiter) {
			return nil, invalid("S3Settings.CsvNullValue must not contain the delimiter, a double quote or a line break.")
		}
	}
	if endpointType == "source" {
		def, _ := out["ExternalTableDefinition"].(string)
		if def == "" {
			return nil, invalid("An S3 source endpoint needs ExternalTableDefinition.")
		}
		if _, err := dmsParseTables(def); err != nil {
			return nil, err
		}
		if n, ok := out["IgnoreHeaderRows"].(json.Number); ok {
			// A stored record decodes numbers as json.Number.
			value, err := n.Int64()
			if err != nil {
				return nil, invalid("S3Settings.IgnoreHeaderRows must be 0 or 1.")
			}
			out["IgnoreHeaderRows"] = value
		}
		if n, ok := out["IgnoreHeaderRows"].(int64); ok && n != 0 && n != 1 {
			return nil, invalid("S3Settings.IgnoreHeaderRows must be 0 or 1.")
		}
		if _, ok := out["IgnoreHeaderRows"]; !ok {
			out["IgnoreHeaderRows"] = int64(0)
		}
		return out, nil
	}
	header, _ := out["AddColumnName"].(bool)
	op, _ := out["IncludeOpForFullLoad"].(bool)
	if header && op {
		return nil, invalid("AddColumnName and IncludeOpForFullLoad cannot both be true in the local Database Migration Service, which does not know the documented header of the operation column.")
	}
	out["AddColumnName"], out["IncludeOpForFullLoad"] = header, op
	return out, nil
}

// dmsEndpointDocument builds the stored S3 endpoint from settings and the
// top-level members that repeat two of them.
func (q *request) dmsEndpointDocument(doc map[string]any, settings map[string]any) error {
	endpointType, _ := doc["EndpointType"].(string)
	for _, member := range []string{"ServiceAccessRoleArn", "ExternalTableDefinition"} {
		top, ok := q.input[member].(string)
		if !ok {
			continue
		}
		if member == "ExternalTableDefinition" && endpointType != "source" {
			return invalid("ExternalTableDefinition applies only to an S3 source endpoint.")
		}
		if inner, has := settings[member].(string); has && inner != top {
			return invalid("%s and S3Settings.%s differ.", member, member)
		}
		settings[member] = top
	}
	normalized, err := dmsS3Settings(endpointType, q.e.cfg.Account, settings)
	if err != nil {
		return err
	}
	doc["S3Settings"] = normalized
	doc["ServiceAccessRoleArn"] = normalized["ServiceAccessRoleArn"]
	delete(doc, "ExternalTableDefinition")
	if endpointType == "source" {
		doc["ExternalTableDefinition"] = normalized["ExternalTableDefinition"]
	}
	return nil
}

func dmsEndpointCommon(q *request) error {
	if err := dmsRefuse(q.input, dmsEndpointRefused...); err != nil {
		return err
	}
	if mode, ok := q.input["SslMode"].(string); ok && mode != "none" {
		return invalid("SslMode supports only none for an S3 endpoint in the local Database Migration Service.")
	}
	for _, member := range []string{"ExternalTableDefinition", "ServiceAccessRoleArn"} {
		if v, ok := q.input[member].(string); ok {
			if err := dmsText(member, v, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func dmsCreateEndpoint(q *request) (map[string]any, error) {
	if err := dmsEndpointCommon(q); err != nil {
		return nil, err
	}
	ident, _ := q.input["EndpointIdentifier"].(string)
	if err := dmsIdentifier("EndpointIdentifier", ident, 255); err != nil {
		return nil, err
	}
	endpointType, _ := q.input["EndpointType"].(string)
	if engine, _ := q.input["EngineName"].(string); engine != "s3" {
		return nil, invalid("EngineName %q is not supported: the local Database Migration Service connects only to Amazon S3 (s3) endpoints.", engine)
	}
	settings, _ := q.input["S3Settings"].(map[string]any)
	if settings == nil {
		settings = map[string]any{}
	}
	doc := map[string]any{"EndpointIdentifier": ident, "EndpointType": endpointType, "EngineName": "s3", "EngineDisplayName": "Amazon S3",
		"Status": "active", "SslMode": "none"}
	if err := q.dmsEndpointDocument(doc, settings); err != nil {
		return nil, err
	}
	id, err := dmsResourceID(q.input)
	if err != nil {
		return nil, err
	}
	arn := q.dmsARN("endpoint", id)
	doc["EndpointArn"] = arn
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", doc["ServiceAccessRoleArn"].(string)); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_endpoints WHERE region=? AND (ident=? OR arn=?)", q.region, ident, arn); err != nil || n > 0 {
			if err == nil {
				err = dmsExists("Endpoint %s already exists.", ident)
			}
			return err
		}
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_endpoints WHERE region=?", q.region); err != nil || n >= dmsMaxEndpoints {
			if err == nil {
				err = dmsQuota("At most %d endpoints can exist in a Region.", dmsMaxEndpoints)
			}
			return err
		}
		_, err := tx.ExecContext(q.ctx, "INSERT INTO aws_dms_endpoints(region,ident,arn,doc) VALUES(?,?,?,?)", q.region, ident, arn, dmsEncode(doc))
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{"Endpoint": doc})
}

func dmsDescribeEndpoints(q *request) (map[string]any, error) {
	filters, err := dmsFilters(q.input, "endpoint-arn", "endpoint-type", "endpoint-id", "engine-name")
	if err != nil {
		return nil, err
	}
	return q.dmsList("aws_dms_endpoints", "Endpoints", "endpoints", 20, 100, 100, func(r dmsRow) bool {
		kind, _ := r.Doc["EndpointType"].(string)
		return dmsMatch(filters, "endpoint-arn", r.ARN) && dmsMatch(filters, "endpoint-type", kind) &&
			dmsMatch(filters, "endpoint-id", r.Ident) && dmsMatch(filters, "engine-name", "s3")
	}, func(r dmsRow) map[string]any { return r.Doc })
}

func dmsModifyEndpoint(q *request) (map[string]any, error) {
	if err := dmsEndpointCommon(q); err != nil {
		return nil, err
	}
	arn, _ := q.input["EndpointArn"].(string)
	ident, rename := q.input["EndpointIdentifier"].(string)
	if rename {
		if err := dmsIdentifier("EndpointIdentifier", ident, 255); err != nil {
			return nil, err
		}
	}
	if engine, ok := q.input["EngineName"].(string); ok && engine != "s3" {
		return nil, invalid("EngineName %q is not supported: the local Database Migration Service connects only to Amazon S3 (s3) endpoints.", engine)
	}
	// A top-level member and its S3Settings twin must agree, as on
	// CreateEndpoint, so iam:PassRole is checked on the role that is stored.
	supplied, _ := q.input["S3Settings"].(map[string]any)
	for _, member := range []string{"ServiceAccessRoleArn", "ExternalTableDefinition"} {
		top, hasTop := q.input[member].(string)
		inner, hasInner := supplied[member].(string)
		if hasTop && hasInner && top != inner {
			return nil, invalid("%s and S3Settings.%s differ.", member, member)
		}
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	role, _ := q.input["ServiceAccessRoleArn"].(string)
	if v, ok := supplied["ServiceAccessRoleArn"].(string); ok {
		role = v
	}
	if role != "" {
		if !dmsRoleARN.MatchString(role) {
			return nil, invalid("S3Settings.ServiceAccessRoleArn must be the ARN of an IAM role.")
		}
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	var doc map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.dmsLoad(tx, "aws_dms_endpoints", arn)
		if errors.Is(err, dmsNotLoaded) {
			return dmsNotFound("Endpoint %s does not exist.", arn)
		}
		if err != nil {
			return err
		}
		doc = r.Doc
		if t, ok := q.input["EndpointType"].(string); ok && t != doc["EndpointType"] {
			return invalid("EndpointType of an endpoint cannot be changed in the local Database Migration Service.")
		}
		settings := map[string]any{}
		exact, _ := q.input["ExactSettings"].(bool)
		if _, ok := q.input["S3Settings"].(map[string]any); !exact || !ok {
			current, _ := doc["S3Settings"].(map[string]any)
			for k, v := range current {
				settings[k] = v
			}
		}
		// A supplied top-level member replaces the stored S3Settings twin.
		for _, member := range []string{"ServiceAccessRoleArn", "ExternalTableDefinition"} {
			if _, ok := q.input[member]; ok {
				delete(settings, member)
			}
		}
		for k, v := range supplied {
			settings[k] = v
		}
		if err := q.dmsEndpointDocument(doc, settings); err != nil {
			return err
		}
		if rename && ident != r.Ident {
			if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_endpoints WHERE region=? AND ident=?", q.region, ident); err != nil || n > 0 {
				if err == nil {
					err = dmsExists("Endpoint %s already exists.", ident)
				}
				return err
			}
			doc["EndpointIdentifier"] = ident
			r.Ident = ident
		}
		_, err = tx.ExecContext(q.ctx, "UPDATE aws_dms_endpoints SET ident=?, doc=? WHERE seq=?", r.Ident, dmsEncode(doc), r.Seq)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{"Endpoint": doc})
}

func dmsDeleteEndpoint(q *request) (map[string]any, error) {
	arn, _ := q.input["EndpointArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var doc map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.dmsLoad(tx, "aws_dms_endpoints", arn)
		if errors.Is(err, dmsNotLoaded) {
			return dmsNotFound("Endpoint %s does not exist.", arn)
		}
		if err != nil {
			return err
		}
		n, err := q.dmsCount(tx, "SELECT (SELECT count(*) FROM aws_dms_tasks WHERE source=?1 OR target=?1)+(SELECT count(*) FROM aws_dms_configs WHERE source=?1 OR target=?1)", r.Seq)
		if err != nil {
			return err
		}
		if n > 0 {
			return dmsState("Endpoint %s is used by %d replication tasks or replication configurations; delete them first.", r.Ident, n)
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_dms_endpoints WHERE seq=?", r.Seq); err != nil {
			return err
		}
		doc = r.Doc
		doc["Status"] = "deleting"
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{"Endpoint": doc})
}
