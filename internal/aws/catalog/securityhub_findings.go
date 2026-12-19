package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// shProviderFields are the attributes a finding provider gives through
// FindingProviderFields and a customer changes with BatchUpdateFindings.
var shProviderFields = []string{"Confidence", "Criticality", "RelatedFindings", "Severity", "Types"}

// shCustomerFields are the attributes BatchImportFindings cannot change on an
// existing finding.
var shCustomerFields = []string{"Note", "UserDefinedFields", "VerificationState", "Workflow"}

var shSeverityFloor = []struct {
	label string
	floor int64
}{{"CRITICAL", 90}, {"HIGH", 70}, {"MEDIUM", 40}, {"LOW", 1}, {"INFORMATIONAL", 0}}

// shFillSeverity populates Label from Normalized or Normalized from Label, as
// the Severity documentation describes. It reports whether either is present.
func shFillSeverity(severity map[string]any) bool {
	label, hasLabel := severity["Label"].(string)
	normalized, hasNormalized := Number(severity["Normalized"])
	for _, level := range shSeverityFloor {
		if !hasLabel && hasNormalized && int64(normalized) >= level.floor {
			severity["Label"] = level.label
			hasLabel = true
		}
		if hasLabel && !hasNormalized && level.label == label {
			severity["Normalized"] = level.floor
		}
	}
	return hasLabel || hasNormalized
}

func shRatio(document map[string]any, name string) bool {
	value, present := document[name]
	number, _ := Number(value)
	return !present || number >= 0 && number <= 100
}

// shChars counts characters, the unit the ASFF limits are stated in, not
// bytes of the UTF-8 encoding.
func shChars(text string) int { return utf8.RuneCountInString(text) }

func shFieldMap(value any, pairs, key, text int) bool {
	fields, _ := value.(map[string]any)
	if len(fields) > pairs {
		return false
	}
	for name, entry := range fields {
		content, _ := entry.(string)
		if shChars(name) > key || shChars(content) > text {
			return false
		}
	}
	return true
}

func shCopy(value any) any {
	var out any
	decoder := json.NewDecoder(strings.NewReader(shJSON(value)))
	decoder.UseNumber()
	_ = decoder.Decode(&out)
	return out
}

// shValidate checks one imported finding against the ASFF rules the user
// guide and the API reference state beyond the official shape, and rounds its
// top-level timestamps. It returns the reason for a refusal.
func shValidate(finding map[string]any) (updated time.Time, reason string) {
	text := func(name string) string { value, _ := finding[name].(string); return value }
	if text("SchemaVersion") != "2018-10-08" {
		return updated, "SchemaVersion must be 2018-10-08."
	}
	if shChars(text("Id")) > 512 || shChars(text("Title")) > 256 || shChars(text("Description")) > 1024 {
		return updated, "Id, Title and Description hold at most 512, 256 and 1024 characters."
	}
	if count := len(anyList(finding["Resources"])); count < 1 || count > 32 {
		return updated, "Resources needs 1 to 32 items."
	}
	if !shFieldMap(finding["ProductFields"], 50, 128, 2048) || !shFieldMap(finding["UserDefinedFields"], 50, 128, 1024) {
		return updated, "ProductFields and UserDefinedFields hold at most 50 pairs with keys of at most 128 characters and values of at most 2048 and 1024 characters."
	}
	for _, name := range []string{"CreatedAt", "UpdatedAt", "FirstObservedAt", "LastObservedAt"} {
		value, present := finding[name].(string)
		if !present {
			continue
		}
		at, stored, ok := shParseTime(value)
		if !ok {
			return updated, name + " is not a timestamp in a documented format."
		}
		finding[name] = stored
		if name == "UpdatedAt" {
			updated = at
		}
	}
	if note, present := finding["Note"].(map[string]any); present {
		noted, _ := note["UpdatedAt"].(string)
		_, stored, ok := shParseTime(noted)
		if noteText, _ := note["Text"].(string); !ok || shChars(noteText) > 512 {
			return updated, "Note needs an UpdatedAt timestamp in a documented format and a Text of at most 512 characters."
		}
		note["UpdatedAt"] = stored
	}
	provider, _ := finding["FindingProviderFields"].(map[string]any)
	severity, hasSeverity := finding["Severity"].(map[string]any)
	if normalized, sent := Number(severity["Normalized"]); sent && (normalized < 0 || normalized > 100) {
		return updated, "Severity.Normalized must be between 0 and 100."
	}
	_, hasLabel := severity["Label"]
	_, hasNormalized := severity["Normalized"]
	providerSeverity, _ := provider["Severity"].(map[string]any)
	_, hasProviderLabel := providerSeverity["Label"]
	if hasSeverity && !hasLabel && !hasNormalized || !hasSeverity && !hasProviderLabel {
		return updated, "Severity needs a Label or a Normalized value, or FindingProviderFields.Severity a Label."
	}
	types, providerTypes := len(anyList(finding["Types"])), len(anyList(provider["Types"]))
	if types == 0 && providerTypes == 0 || types > 50 || providerTypes > 50 {
		return updated, "Types needs 1 to 50 items."
	}
	if !shRatio(finding, "Confidence") || !shRatio(finding, "Criticality") {
		return updated, "Confidence and Criticality must be between 0 and 100."
	}
	return updated, ""
}

// shProviderSeverity is the part of a top-level Severity that
// FindingProviderFields.Severity holds: Label and Original.
func shProviderSeverity(top any) any {
	severity, _ := shCopy(top).(map[string]any)
	shFillSeverity(severity)
	out := map[string]any{}
	for _, member := range []string{"Label", "Original"} {
		if value, present := severity[member]; present {
			out[member] = value
		}
	}
	return out
}

// shApplyProvider applies the documented handling of the five attributes a
// provider may send at the top level, in FindingProviderFields, or in both.
// previous is nil for a new finding.
func shApplyProvider(finding map[string]any, previous *shStored) string {
	provider, _ := finding["FindingProviderFields"].(map[string]any)
	if provider == nil {
		provider = map[string]any{}
	}
	var oldTop, oldProvider map[string]any
	customer := map[string]bool{}
	if previous != nil {
		oldTop, customer = previous.document, previous.customer
		oldProvider, _ = oldTop["FindingProviderFields"].(map[string]any)
	}
	keep := func(target, source map[string]any, name string) {
		delete(target, name)
		if value, present := source[name]; present {
			target[name] = value
		}
	}
	for _, name := range shProviderFields {
		fromProvider, inProvider := provider[name]
		fromTop, atTop := finding[name]
		switch {
		case !inProvider && !atTop:
			// The finding names neither place: both keep their stored values.
			keep(provider, oldProvider, name)
			keep(finding, oldTop, name)
			continue
		case !inProvider && name == "Severity":
			provider[name] = shProviderSeverity(fromTop)
		case !inProvider:
			provider[name] = shCopy(fromTop)
		}
		switch {
		case customer[name]:
			// BatchUpdateFindings already changed the top-level attribute.
			keep(finding, oldTop, name)
		case previous == nil && inProvider || !atTop:
			// A new finding always takes the FindingProviderFields value; an
			// update takes it when the top-level attribute was not sent.
			finding[name] = shCopy(fromProvider)
		}
	}
	finding["FindingProviderFields"] = provider
	// Provider precedence can replace otherwise valid top-level fields.
	severity, _ := finding["Severity"].(map[string]any)
	if !shFillSeverity(severity) {
		return "Severity needs a Label or a Normalized value."
	}
	if len(anyList(finding["Types"])) == 0 {
		return "Types needs 1 to 50 items."
	}
	return ""
}

// shFinish fills the attributes Security Hub populates and, for an update,
// restores the attributes only a customer can change.
func (q *request) shFinish(finding map[string]any, previous *shStored, now time.Time) {
	if previous != nil {
		for _, name := range shCustomerFields {
			delete(finding, name)
			if value, present := previous.document[name]; present {
				finding[name] = value
			}
		}
	}
	if _, present := finding["Workflow"]; !present {
		finding["Workflow"] = map[string]any{"Status": "NEW"}
	}
	if _, present := finding["RecordState"]; !present {
		finding["RecordState"] = "ACTIVE"
	}
	finding["Region"] = q.region
	finding["ProcessedAt"] = now.Format("2006-01-02T15:04:05.000Z")
	if previous == nil {
		return
	}
	// The documented resets of the workflow status to NEW.
	reactivated := previous.document["RecordState"] == "ARCHIVED" && finding["RecordState"] == "ACTIVE"
	before, _ := lookupPath(previous.document, "Compliance.Status").(string)
	after, _ := lookupPath(finding, "Compliance.Status").(string)
	failing := before == "PASSED" && (after == "WARNING" || after == "FAILED" || after == "NOT_AVAILABLE")
	status, _ := lookupPath(finding, "Workflow.Status").(string)
	if (reactivated || failing) && (status == "NOTIFIED" || status == "RESOLVED") {
		finding["Workflow"] = map[string]any{"Status": "NEW"}
	}
}

// shStored is one finding row.
type shStored struct {
	seq      int64
	updated  int64
	customer map[string]bool
	document map[string]any
}

func shLoadFinding(tx querier, region, product, id string, now int64) (*shStored, error) {
	s := &shStored{}
	var customer, attributes, document string
	err := tx.QueryRow("SELECT seq,updated_ms,customer,attributes,document FROM aws_securityhub_finding WHERE region=? AND product_arn=? AND id=? AND expires_ms>?", region, product, id, now).
		Scan(&s.seq, &s.updated, &customer, &attributes, &document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The attributes column is derived from the document; damage to it is
	// reported, not silently rewritten by the next import or update.
	var values map[string][]any
	if err := json.Unmarshal([]byte(attributes), &values); err != nil || values == nil {
		return nil, errors.New("stored Security Hub finding attributes are corrupt")
	}
	if err := json.Unmarshal([]byte(customer), &s.customer); err != nil || s.customer == nil {
		return nil, errors.New("stored Security Hub finding state is corrupt")
	}
	if s.document, err = shDecodeDocument(document); err != nil {
		return nil, err
	}
	return s, nil
}

// shExpiry is the time a finding that is not updated again is deleted: the
// retention of its record state after the later of ProcessedAt and UpdatedAt.
func shExpiry(document map[string]any, updated, processed time.Time) (archived int, expires int64) {
	latest, retention := processed, shActiveRetention
	if updated.After(latest) {
		latest = updated
	}
	if state, _ := document["RecordState"].(string); state == "ARCHIVED" {
		archived, retention = 1, shArchivedRetention
	}
	return archived, latest.Add(retention).UnixMilli()
}

func shBatchImportFindings(q *request) (map[string]any, error) {
	findings := anyList(q.input["Findings"])
	products := map[string]bool{}
	for _, item := range findings {
		finding, _ := item.(map[string]any)
		arn, _ := finding["ProductArn"].(string)
		if !products[arn] {
			products[arn] = true
			if err := q.authorize(arn); err != nil {
				return nil, err
			}
		}
	}
	now := q.now()
	failed := []any{}
	fail := func(id, code, message string) {
		failed = append(failed, map[string]any{"Id": id, "ErrorCode": code, "ErrorMessage": message})
	}
	err := q.commit(func(tx *sql.Tx) error {
		failed = failed[:0]
		hub, err := shLoadHub(tx, q.region)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_securityhub_finding WHERE region=? AND expires_ms<=?", q.region, now.UnixMilli()); err != nil {
			return err
		}
		for _, item := range findings {
			finding, _ := shCopy(item).(map[string]any)
			id, _ := finding["Id"].(string)
			product, _ := finding["ProductArn"].(string)
			account, _ := finding["AwsAccountId"].(string)
			if hub == nil || hub.disabled.Valid {
				fail(id, "InvalidAccess", "Account "+q.e.cfg.Account+" is not subscribed to AWS Security Hub in "+q.region+".")
				continue
			}
			if product != q.shDefaultProduct() || account != q.e.cfg.Account {
				fail(id, "InvalidAccess", "ProductArn must be the default product ARN of this account and Region, and AwsAccountId must be the account that sends the finding.")
				continue
			}
			updated, reason := shValidate(finding)
			if reason != "" {
				fail(id, "InvalidInput", reason)
				continue
			}
			old, err := shLoadFinding(tx, q.region, product, id, now.UnixMilli())
			if err != nil {
				return err
			}
			if old != nil && updated.UnixMilli() <= old.updated {
				// An update whose UpdatedAt is not later than the stored one is ignored.
				continue
			}
			customer := map[string]bool{}
			if old != nil {
				customer = old.customer
			}
			if reason := shApplyProvider(finding, old); reason != "" {
				fail(id, "InvalidInput", reason)
				continue
			}
			q.shFinish(finding, old, now)
			document := shJSON(finding)
			if len(document) > shFindingBytes {
				fail(id, "InvalidInput", "The finding is larger than 240 KB.")
				continue
			}
			archived, expires := shExpiry(finding, updated, now)
			if old != nil {
				err = exactlyOne(tx.Exec("UPDATE aws_securityhub_finding SET updated_ms=?,archived=?,expires_ms=?,customer=?,attributes=?,document=? WHERE seq=?",
					updated.UnixMilli(), archived, expires, shJSON(customer), shAttributes(finding), document, old.seq))
				if err == nil {
					err = shStoreFields(tx, old.seq, finding)
				}
			} else {
				var live int
				if err := tx.QueryRow("SELECT COUNT(*) FROM aws_securityhub_finding WHERE region=?", q.region).Scan(&live); err != nil {
					return err
				}
				if live >= shFindingLimit {
					return shFault("limit", "LimitExceededException", "The simulator stores at most 10000 findings in each Region.")
				}
				var seq int64
				err = tx.QueryRow("INSERT INTO aws_securityhub_finding(region,product_arn,id,updated_ms,archived,expires_ms,customer,attributes,document) VALUES(?,?,?,?,?,?,?,?,?) RETURNING seq",
					q.region, product, id, updated.UnixMilli(), archived, expires, shJSON(customer), shAttributes(finding), document).Scan(&seq)
				if err == nil {
					err = shStoreFields(tx, seq, finding)
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FailedCount": int64(len(failed)), "SuccessCount": int64(len(findings) - len(failed)), "FailedFindings": failed}, nil
}

// shCheckImport applies the official pattern of AssumeRolePolicyDocument,
// which the generic validation cannot compile, and refuses the request as the
// other shape violations do.
func shCheckImport(input map[string]any) error {
	for i, item := range anyList(input["Findings"]) {
		finding, _ := item.(map[string]any)
		for j, entry := range anyList(finding["Resources"]) {
			resource, _ := entry.(map[string]any)
			details, _ := resource["Details"].(map[string]any)
			role, _ := details["AwsIamRole"].(map[string]any)
			if document, sent := role["AssumeRolePolicyDocument"].(string); sent && !shAssumeRolePolicy.MatchString(document) {
				return shInvalid("Findings[%d].Resources[%d].Details.AwsIamRole.AssumeRolePolicyDocument does not match the official pattern.", i, j)
			}
		}
	}
	return nil
}

func shGetFindings(q *request) (map[string]any, error) {
	now := q.now()
	query, err := shCompile(q.input, now)
	if err != nil {
		return nil, err
	}
	scope := fingerprint(q.input, "NextToken", "MaxResults")
	limit, after, err := q.shPage(scope, shFindingsPage)
	if err != nil {
		return nil, err
	}
	// Only the filter attributes the query names are read, from the small
	// attributes column; key and value filters are answered by the index of
	// aws_securityhub_finding_field; and only the documents of the page are
	// decoded. The cost of a query does not grow with the size of the stored
	// documents.
	names := query.attributes()
	columns := "seq"
	for _, name := range names {
		columns += `,json_extract(attributes,'$."` + name + `"')`
	}
	var found []shFound
	page, next := []any{}, ""
	err = q.shRead(func(tx *sql.Tx) error {
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		if err := query.resolveFields(tx); err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+columns+" FROM aws_securityhub_finding WHERE region=? AND expires_ms>? ORDER BY seq", q.region, now.UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			texts := make([]sql.NullString, len(names))
			targets := []any{&seq}
			for i := range texts {
				targets = append(targets, &texts[i])
			}
			if err := rows.Scan(targets...); err != nil {
				return err
			}
			values := make(map[string][]any, len(names))
			for i, name := range names {
				if texts[i].Valid {
					list, err := shDecodeValues(texts[i].String)
					if err != nil {
						return err
					}
					values[name] = list
				}
			}
			if query.matches(seq, values) {
				found = append(found, shFound{seq, values})
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Without SortCriteria the token is the sequence number of the last
		// finding of the page; with it, the number of findings already returned.
		sorted := len(query.sorts) > 0
		query.order(found)
		var seqs []int64
		for index, item := range found {
			if sorted && int64(index) < after || !sorted && item.seq <= after {
				continue
			}
			if len(seqs) == limit {
				cursor := found[index-1].seq
				if sorted {
					cursor = int64(index)
				}
				next = pageToken(q.op.Name, q.region, scope, cursor)
				break
			}
			seqs = append(seqs, item.seq)
		}
		for _, seq := range seqs {
			var text string
			if err := tx.QueryRow("SELECT document FROM aws_securityhub_finding WHERE seq=?", seq).Scan(&text); err != nil {
				return err
			}
			document, err := shDecodeDocument(text)
			if err != nil {
				return err
			}
			page = append(page, document)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Findings": page}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

// shUpdateFields lists the BatchUpdateFindings members that change a finding.
var shUpdateFields = []string{"Note", "Severity", "VerificationState", "Confidence", "Criticality", "Types", "UserDefinedFields", "Workflow", "RelatedFindings"}

func shCheckBatchUpdate(input map[string]any) error {
	if count := len(anyList(input["FindingIdentifiers"])); count < 1 || count > shBatchUpdateLimit {
		return shInvalid("FindingIdentifiers needs 1 to %d findings.", shBatchUpdateLimit)
	}
	changes := 0
	for _, name := range shUpdateFields {
		if _, sent := input[name]; sent {
			changes++
		}
	}
	if changes == 0 {
		return shInvalid("BatchUpdateFindings needs at least one of %s.", strings.Join(shUpdateFields, ", "))
	}
	if severity, sent := input["Severity"].(map[string]any); sent && len(severity) == 0 {
		return shInvalid("Severity needs a Label, a Normalized or a Product value.")
	}
	if workflow, sent := input["Workflow"].(map[string]any); sent && len(workflow) == 0 {
		return shInvalid("Workflow needs a Status.")
	}
	if note, _ := input["Note"].(map[string]any); shChars(dataText(note["Text"])) > 512 {
		return shInvalid("Note.Text holds at most 512 characters.")
	}
	if len(anyList(input["Types"])) > 50 {
		return shInvalid("Types holds at most 50 items.")
	}
	if !shFieldMap(input["UserDefinedFields"], 50, 128, 1024) {
		return shInvalid("UserDefinedFields holds at most 50 pairs with keys of at most 128 and values of at most 1024 characters.")
	}
	return nil
}

func shBatchUpdateFindings(q *request) (map[string]any, error) {
	now := q.now()
	identifiers := anyList(q.input["FindingIdentifiers"])
	count := map[[2]string]int{}
	keys := make([][2]string, len(identifiers))
	for index, item := range identifiers {
		identifier, _ := item.(map[string]any)
		keys[index] = [2]string{dataText(identifier["ProductArn"]), dataText(identifier["Id"])}
		count[keys[index]]++
	}
	processed, unprocessed := []any{}, []any{}
	err := q.commit(func(tx *sql.Tx) error {
		processed, unprocessed = processed[:0], unprocessed[:0]
		if _, err := q.shEnabledHub(tx); err != nil {
			return err
		}
		for index, key := range keys {
			refuse := func(code, message string) {
				unprocessed = append(unprocessed, map[string]any{"FindingIdentifier": identifiers[index], "ErrorCode": code, "ErrorMessage": message})
			}
			if count[key] > 1 {
				refuse("DuplicatedFindingIdentifier", "Finding Identifier is duplicated")
				continue
			}
			stored, err := shLoadFinding(tx, q.region, key[0], key[1], now.UnixMilli())
			if err != nil {
				return err
			}
			if stored == nil {
				refuse("FindingNotFound", "Finding Not Found")
				continue
			}
			document := stored.document
			for _, name := range shUpdateFields {
				value, sent := q.input[name]
				if !sent {
					continue
				}
				switch name {
				case "Note":
					note, _ := shCopy(value).(map[string]any)
					note["UpdatedAt"] = now.Format("2006-01-02T15:04:05.000Z")
					document[name] = note
				case "Severity":
					severity, _ := document[name].(map[string]any)
					if severity == nil {
						severity = map[string]any{}
					}
					update, _ := value.(map[string]any)
					// A new Label or Normalized replaces the pair, so the one
					// that was not sent is populated from the one that was.
					if _, hasLabel := update["Label"]; hasLabel {
						delete(severity, "Normalized")
					} else if _, hasNormalized := update["Normalized"]; hasNormalized {
						delete(severity, "Label")
					}
					for member, entry := range update {
						severity[member] = entry
					}
					shFillSeverity(severity)
					document[name] = severity
				default:
					document[name] = shCopy(value)
				}
				if slices.Contains(shProviderFields, name) {
					stored.customer[name] = true
				}
			}
			encoded := shJSON(document)
			if len(encoded) > shFindingBytes {
				refuse("FindingSizeExceeded", "Finding size exceeded 240 KB")
				continue
			}
			if err := exactlyOne(tx.Exec("UPDATE aws_securityhub_finding SET customer=?,attributes=?,document=? WHERE seq=?", shJSON(stored.customer), shAttributes(document), encoded, stored.seq)); err != nil {
				return err
			}
			if err := shStoreFields(tx, stored.seq, document); err != nil {
				return err
			}
			processed = append(processed, identifiers[index])
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProcessedFindings": processed, "UnprocessedFindings": unprocessed}, nil
}
