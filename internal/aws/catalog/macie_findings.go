package catalog

import (
	"sort"
	"strings"
)

// Amazon Macie findings. Every finding is a sensitive data finding that a
// local classification job stored; it is kept for 90 days, measured on each
// read against the engine clock.

type macieFindingRow struct {
	n, severity, created         int64
	id, job, bucket, key, source string
}

// macieFindingFields are the finding properties ListFindings can filter on,
// with the value each stored finding has for them.
var macieFindingFields = map[string]func(macieFindingRow) string{
	"classificationDetails.jobId":     func(f macieFindingRow) string { return f.job },
	"resourcesAffected.s3Bucket.name": func(f macieFindingRow) string { return f.bucket },
	"resourcesAffected.s3Object.key":  func(f macieFindingRow) string { return f.key },
	"severity.description":            func(f macieFindingRow) string { return macieSeverities[f.severity] },
	"type":                            func(macieFindingRow) string { return macieFindingType },
	"category":                        func(macieFindingRow) string { return "CLASSIFICATION" },
}

var macieFindingSort = []string{"createdAt", "updatedAt", "severity.score", "type"}

// macieFindings reads the Region's retained findings in creation order. With
// ids it reads only those findings, with their documents.
func (q *request) macieFindings(ids []any) ([]macieFindingRow, error) {
	query := "SELECT n,id,job_id,bucket,object_key,severity,created_ms,'' FROM aws_macie_findings WHERE region=? AND created_ms>?"
	args := []any{q.region, q.now().Add(-macieRetention).UnixMilli()}
	if ids != nil {
		query = strings.Replace(query, "''", "document", 1) + " AND id IN (?" + strings.Repeat(",?", len(ids)-1) + ")"
		args = append(args, ids...)
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, query+" ORDER BY n", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []macieFindingRow
	for rows.Next() {
		var f macieFindingRow
		if err := rows.Scan(&f.n, &f.id, &f.job, &f.bucket, &f.key, &f.severity, &f.created, &f.source); err != nil {
			return nil, err
		}
		found = append(found, f)
	}
	return found, rows.Err()
}

func macieSortFindings(found []macieFindingRow, attribute string, descending bool) {
	if attribute == "" || attribute == "type" {
		// Every stored finding has the same type; creation order stands.
		return
	}
	sort.SliceStable(found, func(i, j int) bool {
		a, b := found[i].created, found[j].created
		if attribute == "severity.score" {
			a, b = found[i].severity, found[j].severity
		}
		if descending {
			return a > b
		}
		return a < b
	})
}

// macieListFindings answers ListFindings with finding identifiers.
func macieListFindings(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	attribute, descending, err := macieOrder(q.input, macieFindingSort...)
	if err != nil {
		return nil, err
	}
	criteria, _ := q.input["findingCriteria"].(map[string]any)
	criterion, _ := criteria["criterion"].(map[string]any)
	for property, value := range criterion {
		condition, _ := value.(map[string]any)
		unsupported := func(name string) error {
			return invalid("The finding criterion %s %s; filter classificationDetails.jobId, resourcesAffected.s3Bucket.name, resourcesAffected.s3Object.key, severity.description, type or category with eq or neq.", name, macieOnlyThisScope)
		}
		if macieFindingFields[property] == nil && len(condition) == 0 {
			return nil, unsupported(property)
		}
		for operator := range condition {
			if macieFindingFields[property] == nil || operator != "eq" && operator != "neq" {
				return nil, unsupported(property + "." + operator)
			}
		}
	}
	all, err := q.macieFindings(nil)
	if err != nil {
		return nil, err
	}
	var found []macieFindingRow
	for _, finding := range all {
		keep := true
		for property, value := range criterion {
			condition, _ := value.(map[string]any)
			actual := macieFindingFields[property](finding)
			if eq, ok := condition["eq"].([]any); ok && !macieHas(eq, actual) {
				keep = false
			}
			if neq, ok := condition["neq"].([]any); ok && macieHas(neq, actual) {
				keep = false
			}
		}
		if keep {
			found = append(found, finding)
		}
	}
	macieSortFindings(found, attribute, descending)
	scope := fingerprint(map[string]any{"criteria": q.input["findingCriteria"], "sort": q.input["sortCriteria"]})
	from, to, err := q.maciePage(scope, len(found))
	if err != nil {
		return nil, err
	}
	ids := make([]any, 0, to-from)
	for _, finding := range found[from:to] {
		ids = append(ids, finding.id)
	}
	out := map[string]any{"findingIds": ids}
	q.macieNext(out, scope, to, len(found))
	return q.macieProject(out)
}

// macieGetFindings answers GetFindings with the retained findings among the
// requested identifiers; an identifier that names no retained finding of the
// Region is left out.
func macieGetFindings(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	attribute, descending, err := macieOrder(q.input, macieFindingSort...)
	if err != nil {
		return nil, err
	}
	ids, _ := q.input["findingIds"].([]any)
	if len(ids) == 0 || len(ids) > 50 {
		return nil, invalid("findingIds must list 1-50 finding identifiers.")
	}
	found, err := q.macieFindings(ids)
	if err != nil {
		return nil, err
	}
	macieSortFindings(found, attribute, descending)
	findings := make([]any, 0, len(found))
	for _, finding := range found {
		document, err := macieDecode(finding.source)
		if err != nil {
			return nil, err
		}
		findings = append(findings, document)
	}
	return q.macieProject(map[string]any{"findings": findings})
}
