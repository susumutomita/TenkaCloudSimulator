package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// CleanRoomsS3Request is one access a protected query makes on behalf of a
// member. Op is "table" (glue:GetTable on GlueTable), "list" (s3:ListBucket,
// the keys under Key as a prefix, at most Max), "get" (s3:GetObject of Key, at
// most Max bytes) or "put" (s3:PutObject of Data at Key). With a Role the
// access is made with that role, which must trust cleanrooms.amazonaws.com;
// without one ("put" only) the caller was already authorized for the write.
type CleanRoomsS3Request struct {
	Op, Region, Role, Bucket, Key, GlueTable string
	Data                                     []byte
	Max                                      int
}

// CleanRoomsS3Object is one listed key, with its data for "get".
type CleanRoomsS3Object struct {
	Key  string
	Data []byte
}

// CleanRoomsS3Error fails the protected query with a documented
// ProtectedQueryError code (RESOURCE_NOT_FOUND, RESOURCE_ACCESS_DENIED or
// INVALID_RESOURCE). Any other error is a fault of the store.
type CleanRoomsS3Error struct{ Code, Message string }

func (e *CleanRoomsS3Error) Error() string { return e.Message }

type crPlan struct {
	membership  row
	association *row
	query       crQuery
	parseErr    error
	result      map[string]any
	bucket, key string
	writeDenied string
}

func crStartQuery(q *request) (map[string]any, error) {
	membershipID, _ := q.input["membershipIdentifier"].(string)
	params, _ := q.input["sqlParameters"].(map[string]any)
	for _, member := range []string{"analysisTemplateArn", "parameters"} {
		if _, ok := params[member]; ok {
			return nil, crInvalid("sqlParameters.%s is not supported: analysis templates are not simulated.", member)
		}
	}
	text, _ := params["queryString"].(string)
	if strings.TrimSpace(text) == "" {
		return nil, crInvalid("sqlParameters.queryString is required.")
	}
	requested, err := crResultConfiguration("resultConfiguration", q.input["resultConfiguration"], false)
	if err != nil {
		return nil, err
	}
	membershipARN := q.crARN("membership", membershipID)
	if err := q.authorize(membershipARN); err != nil {
		return nil, err
	}
	hook := q.e.cfg.CleanRoomsS3
	if hook == nil {
		return nil, crInvalid("Protected queries need the local S3 bridge, which this simulator was started without.")
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	plan, err := q.crPlan(membershipID, id, text, requested)
	if err != nil {
		return nil, err
	}
	if plan.association != nil {
		if err := q.authorize(plan.association.ARN); err != nil {
			return nil, err
		}
	}
	role, _ := lookupPath(plan.membership.Document, "defaultResultConfiguration.roleArn").(string)
	if role == "" {
		// Without a result role the member who queries and receives results
		// writes the result with its own permissions.
		decision, err := q.e.cfg.Authorize(q.ctx, q.principal, "s3:PutObject", "arn:aws:s3:::"+plan.bucket+"/"+plan.key)
		if err != nil {
			return nil, err
		}
		if decision != "allowed" {
			plan.writeDenied = "The caller may not write s3://" + plan.bucket + "/" + plan.key + " (IAM evaluation: " + decision + ")."
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		m, err := q.crMembership(tx, membershipID)
		if err != nil {
			return err
		}
		if m.Generation != plan.membership.Generation || m.Seq != plan.membership.Seq {
			return crInvalid("The membership %s changed while the query was prepared; start the query again.", membershipID)
		}
		if plan.association != nil {
			a, err := findBy(tx, crService, q.region, "configuredTableAssociation", m.ID, plan.association.ID, "id")
			if errors.Is(err, sql.ErrNoRows) || err == nil && (a.Seq != plan.association.Seq || a.Generation != plan.association.Generation) {
				return crInvalid("The configured table association %s changed while the query was prepared; start the query again.", plan.query.Table)
			}
			if err != nil {
				return err
			}
		}
		var stored int
		if err := tx.QueryRow("SELECT count(*) FROM aws_cleanrooms_queries WHERE membership=?", m.ARN).Scan(&stored); err != nil {
			return err
		}
		if stored >= crQueriesPerMembership {
			return crQuota("The membership keeps at most %d protected queries (a simulator limit); delete and recreate the membership to clear them.", crQueriesPerMembership)
		}
		doc := map[string]any{"id": id, "membershipId": m.ID, "membershipArn": m.ARN, "createTime": q.crStamp(),
			"sqlParameters": map[string]any{"queryString": text}, "resultConfiguration": plan.result,
			"statistics": map[string]any{"totalDurationInMillis": 0}}
		if v, ok := q.input["computeConfiguration"]; ok {
			doc["computeConfiguration"] = v
		}
		runErr := q.crRun(tx, plan, role)
		var failed *crRunError
		var bridge *CleanRoomsS3Error
		switch {
		case runErr == nil:
			doc["status"] = "SUCCESS"
			doc["result"] = map[string]any{"output": map[string]any{"s3": map[string]any{"location": "s3://" + plan.bucket + "/" + plan.key}}}
		case errors.As(runErr, &failed):
			doc["status"] = "FAILED"
			doc["error"] = map[string]any{"code": failed.Code, "message": failed.Message}
		case errors.As(runErr, &bridge):
			doc["status"] = "FAILED"
			doc["error"] = map[string]any{"code": bridge.Code, "message": bridge.Message}
		default:
			return runErr
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_cleanrooms_queries(id,membership,seq,status,document,created_ms) VALUES(?,?,?,?,?,?)",
			id, m.ARN, seq, doc["status"], crJSON(doc), q.now().UnixMilli())); err != nil {
			return err
		}
		out = doc
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.crProject(map[string]any{"protectedQuery": out})
}

// crPlan reads the membership and the association the query names in one
// transaction and fixes the result location.
func (q *request) crPlan(membershipID, queryID, text string, requested map[string]any) (crPlan, error) {
	var plan crPlan
	tx, err := q.crReadTx()
	if err != nil {
		return plan, err
	}
	defer tx.Rollback()
	m, err := q.crMembership(tx, membershipID)
	if err != nil {
		return plan, err
	}
	plan.membership = m
	if m.Document["status"] != "ACTIVE" {
		return plan, crInvalid("The membership %s is %v; only an ACTIVE membership can query.", membershipID, m.Document["status"])
	}
	abilities := crStrings(m.Document["memberAbilities"])
	if !slices.Contains(abilities, "CAN_QUERY") {
		return plan, crInvalid("The membership %s does not have the CAN_QUERY member ability.", membershipID)
	}
	if !slices.Contains(abilities, "CAN_RECEIVE_RESULTS") {
		return plan, crInvalid("Results can only be written to S3 for a member with CAN_RECEIVE_RESULTS; other receivers are not simulated.")
	}
	plan.result = requested
	if plan.result == nil {
		if def, ok := m.Document["defaultResultConfiguration"].(map[string]any); ok {
			plan.result = map[string]any{"outputConfiguration": def["outputConfiguration"]}
		}
	}
	if plan.result == nil {
		return plan, crInvalid("resultConfiguration is required: the membership has no defaultResultConfiguration.")
	}
	if c, err := q.crCollaboration(tx, crString(m.Document["collaborationId"])); err == nil {
		if regions := crStrings(c.Document["allowedResultRegions"]); len(regions) > 0 && !slices.Contains(regions, q.region) {
			return plan, crInvalid("The collaboration allows results only in %s; the simulator writes results in the query's Region %s.", strings.Join(regions, ", "), q.region)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return plan, err
	}
	s3, _ := lookupPath(plan.result, "outputConfiguration.s3").(map[string]any)
	plan.bucket, _ = s3["bucket"].(string)
	prefix, _ := s3["keyPrefix"].(string)
	plan.key = strings.Trim(prefix, "/")
	if plan.key != "" {
		plan.key += "/"
	}
	plan.key += queryID + "/result.csv"
	plan.query, plan.parseErr = crParse(text)
	if plan.parseErr == nil {
		associations, err := list(tx, crService, q.region, "configuredTableAssociation", m.ID)
		if err != nil {
			return plan, err
		}
		for i := range associations {
			if associations[i].Name == plan.query.Table {
				plan.association = &associations[i]
			}
		}
	}
	return plan, nil
}

func crString(v any) string {
	s, _ := v.(string)
	return s
}

// crRun executes a planned query inside the write transaction. A
// *crRunError or *CleanRoomsS3Error fails the query and writes nothing.
func (q *request) crRun(tx *sql.Tx, plan crPlan, resultRole string) error {
	if plan.parseErr != nil {
		return plan.parseErr
	}
	if plan.association == nil {
		return crMalformed("No configured table association named %s exists in this membership.", plan.query.Table)
	}
	a := plan.association
	table, err := findBy(tx, crService, q.region, "configuredTable", "", crString(a.Document["configuredTableId"]), "id")
	if errors.Is(err, sql.ErrNoRows) {
		return crFail("RESOURCE_NOT_FOUND", "The configured table of association %s no longer exists.", a.Name)
	}
	if err != nil {
		return err
	}
	switch table.Document["analysisMethod"] {
	case "DIRECT_QUERY":
	case "MULTIPLE":
		if !slices.Contains(crStrings(table.Document["selectedAnalysisMethods"]), "DIRECT_QUERY") {
			return crFail("INVALID_RESOURCE", "The configured table of %s does not allow direct queries.", a.Name)
		}
	default:
		return crFail("INVALID_RESOURCE", "The configured table of %s does not allow direct queries.", a.Name)
	}
	rule, err := crLoadRule(tx, table.ARN)
	if errors.Is(err, sql.ErrNoRows) {
		return crFail("INVALID_RESOURCE", "The configured table of %s has no analysis rule, so it cannot be queried.", a.Name)
	}
	if err != nil {
		return err
	}
	if err := crCheckRule(plan.query, rule); err != nil {
		return err
	}
	glueRef, _ := lookupPath(table.Document, "tableReference.glue").(map[string]any)
	if glueRef == nil {
		return crFail("INVALID_RESOURCE", "Only configured tables that reference a Glue table can be queried by the simulator.")
	}
	if region, ok := glueRef["region"].(string); ok && region != q.region {
		return crFail("INVALID_RESOURCE", "The Glue table must be in the collaboration's Region %s.", q.region)
	}
	database, _ := glueRef["databaseName"].(string)
	name, _ := glueRef["tableName"].(string)
	glueRow, err := findBy(tx, "glue", q.region, "table", database, name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return crFail("RESOURCE_NOT_FOUND", "The Glue table %s.%s does not exist in %s.", database, name, q.region)
	}
	if err != nil {
		return err
	}
	src, err := crGlueSource(glueRow.Document)
	if err != nil {
		return err
	}
	allowed := crStrings(table.Document["allowedColumns"])
	for _, column := range rule.columns() {
		if !slices.Contains(allowed, column) {
			return crFail("INVALID_RESOURCE", "Column %s of the analysis rule is no longer an allowed column.", column)
		}
	}
	if plan.writeDenied != "" {
		return crFail("RESOURCE_ACCESS_DENIED", "%s", plan.writeDenied)
	}
	hook := q.e.cfg.CleanRoomsS3
	role := crString(a.Document["roleArn"])
	base := CleanRoomsS3Request{Region: q.region, Role: role}
	check := base
	check.Op, check.GlueTable = "table", glueRow.ARN
	if _, err := hook(q.ctx, tx, check); err != nil {
		return err
	}
	listing := base
	listing.Op, listing.Bucket, listing.Key, listing.Max = "list", src.Bucket, src.Prefix, crMaxObjects*10
	keys, err := hook(q.ctx, tx, listing)
	if err != nil {
		return err
	}
	var objects [][]byte
	total := 0
	for _, object := range keys {
		if !crReadable(src.Prefix, object.Key) {
			continue
		}
		if len(objects) >= crMaxObjects {
			return crFail("INSUFFICIENT_COMPUTE", "The table location holds more than %d data objects, the simulator's limit for one protected query.", crMaxObjects)
		}
		get := base
		get.Op, get.Bucket, get.Key, get.Max = "get", src.Bucket, object.Key, crMaxDataBytes-total
		data, err := hook(q.ctx, tx, get)
		if err != nil {
			return err
		}
		if len(data) != 1 {
			return errors.New("clean rooms S3 bridge returned no object")
		}
		total += len(data[0].Data)
		objects = append(objects, data[0].Data)
	}
	rows, err := crRows(src, objects)
	if err != nil {
		return err
	}
	result, _, err := crEvaluate(plan.query, rule, src, rows)
	if err != nil {
		return err
	}
	put := CleanRoomsS3Request{Op: "put", Region: q.region, Role: resultRole, Bucket: plan.bucket, Key: plan.key, Data: result}
	_, err = hook(q.ctx, tx, put)
	return err
}

func crQueryDocument(raw string) (map[string]any, error) {
	var doc map[string]any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		return nil, errors.New("clean rooms protected query row is corrupt; preserved for explicit repair")
	}
	return doc, nil
}

func crGetQuery(q *request) (map[string]any, error) {
	membershipID, _ := q.input["membershipIdentifier"].(string)
	id, _ := q.input["protectedQueryIdentifier"].(string)
	if err := q.authorize(q.crARN("membership", membershipID)); err != nil {
		return nil, err
	}
	tx, err := q.crReadTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	m, err := q.crMembership(tx, membershipID)
	if err != nil {
		return nil, err
	}
	var raw string
	err = tx.QueryRow("SELECT document FROM aws_cleanrooms_queries WHERE id=? AND membership=?", id, m.ARN).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, crMissing("The protected query %s does not exist in membership %s.", id, membershipID)
	}
	if err != nil {
		return nil, err
	}
	doc, err := crQueryDocument(raw)
	if err != nil {
		return nil, err
	}
	return q.crProject(map[string]any{"protectedQuery": doc})
}

func crListQueries(q *request) (map[string]any, error) {
	membershipID, _ := q.input["membershipIdentifier"].(string)
	if err := q.authorize(q.crARN("membership", membershipID)); err != nil {
		return nil, err
	}
	status, _ := q.input["status"].(string)
	tx, err := q.crReadTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	m, err := q.crMembership(tx, membershipID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT seq,document FROM aws_cleanrooms_queries WHERE membership=? AND (?='' OR status=?) ORDER BY seq DESC", m.ARN, status, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []any
	var seqs []int64
	for rows.Next() {
		var seq int64
		var raw string
		if err := rows.Scan(&seq, &raw); err != nil {
			return nil, err
		}
		doc, err := crQueryDocument(raw)
		if err != nil {
			return nil, err
		}
		doc["receiverConfigurations"] = []any{map[string]any{"analysisType": "DIRECT_ANALYSIS",
			"configurationDetails": map[string]any{"directAnalysisConfigurationDetails": map[string]any{"receiverAccountIds": []any{q.e.cfg.Account}}}}}
		items, seqs = append(items, doc), append(seqs, seq)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page, token, err := q.crPage(membershipID+"\x00"+status, items, seqs, true)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"protectedQueries": page}
	if token != "" {
		out["nextToken"] = token
	}
	return q.crProject(out)
}
