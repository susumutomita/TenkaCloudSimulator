package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

type swfType struct {
	kind, name, version, status, description string
	config                                   map[string]any
	created                                  int64
	deprecated                               sql.NullInt64
}

func (q *request) swfTypeKind() string {
	switch q.op.Name {
	case "RegisterWorkflowType", "DescribeWorkflowType", "ListWorkflowTypes", "DeprecateWorkflowType", "UndeprecateWorkflowType", "DeleteWorkflowType":
		return "workflow"
	}
	return "activity"
}

func swfTypeMember(kind string) string {
	if kind == "workflow" {
		return "workflowType"
	}
	return "activityType"
}

func swfLoadType(tx *sql.Tx, region, domain, kind, name, version string) (*swfType, error) {
	t := &swfType{kind: kind, name: name, version: version}
	var config string
	err := tx.QueryRow(`SELECT status, description, config, created_ms, deprecated_ms FROM swf_types WHERE region=? AND domain=? AND kind=? AND name=? AND version=?`,
		region, domain, kind, name, version).Scan(&t.status, &t.description, &config, &t.created, &t.deprecated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, swfNotFound("Unknown %s type: name=%s, version=%s", kind, name, version)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(config), &t.config); err != nil {
		return nil, fmt.Errorf("stored SWF type configuration is damaged: %w", err)
	}
	return t, nil
}

// effective is DEPRECATED while the domain is deprecated.
func (t *swfType) effective(d *swfDomain) string {
	if d.status == "DEPRECATED" {
		return "DEPRECATED"
	}
	return t.status
}

func (q *request) swfTypeInfo(t *swfType, d *swfDomain) map[string]any {
	info := map[string]any{
		swfTypeMember(t.kind): map[string]any{"name": t.name, "version": t.version},
		"status":              t.effective(d), "creationDate": swfTime(t.created),
	}
	if t.description != "" {
		info["description"] = t.description
	}
	if t.status == "DEPRECATED" && t.deprecated.Valid {
		info["deprecationDate"] = swfTime(t.deprecated.Int64)
	} else if d.status == "DEPRECATED" && d.deprecated.Valid {
		info["deprecationDate"] = swfTime(d.deprecated.Int64)
	}
	return info
}

func swfTypeConfig(kind string, input map[string]any) (map[string]any, error) {
	members := []string{"defaultTaskStartToCloseTimeout", "defaultTaskList", "defaultTaskPriority"}
	if kind == "workflow" {
		members = append(members, "defaultExecutionStartToCloseTimeout", "defaultChildPolicy", "defaultLambdaRole")
	} else {
		members = append(members, "defaultTaskHeartbeatTimeout", "defaultTaskScheduleToStartTimeout", "defaultTaskScheduleToCloseTimeout")
	}
	config := map[string]any{}
	for _, m := range members {
		value, ok := input[m]
		if !ok {
			continue
		}
		if text, ok := value.(string); ok && len(m) > 7 && m[len(m)-7:] == "Timeout" {
			if text == "" {
				continue
			}
			if err := swfDuration(m, text, m != "defaultExecutionStartToCloseTimeout"); err != nil {
				return nil, err
			}
		}
		if m == "defaultTaskPriority" {
			if err := swfPriority(value.(string)); err != nil {
				return nil, err
			}
		}
		config[m] = value
	}
	return config, nil
}

func (q *request) swfTypes() (map[string]any, error) {
	region, kind := q.region, q.swfTypeKind()
	domain, _ := q.input["domain"].(string)
	return q.swfTypesIn(region, kind, domain)
}

func (q *request) swfTypesIn(region, kind, domain string) (map[string]any, error) {
	var config map[string]any
	name, version := "", ""
	if object, ok := q.input[swfTypeMember(kind)].(map[string]any); ok {
		name, _ = object["name"].(string)
		version, _ = object["version"].(string)
	}
	scope := domain
	if q.op.Name == "RegisterWorkflowType" || q.op.Name == "RegisterActivityType" {
		name, _ = q.input["name"].(string)
		version, _ = q.input["version"].(string)
		var err error
		if config, err = swfTypeConfig(kind, q.input); err != nil {
			return nil, err
		}
	}
	var page swfPage
	var status, filter string
	if q.op.Name == "ListWorkflowTypes" || q.op.Name == "ListActivityTypes" {
		status, _ = q.input["registrationStatus"].(string)
		filter, _ = q.input["name"].(string)
		scope = domain + "\x00" + status + "\x00" + filter
		var err error
		if page, err = q.swfPage(scope); err != nil {
			return nil, err
		}
	}
	return q.swfRun(q.swfDomainARN(domain), "", func(tx *sql.Tx) (map[string]any, error) {
		d, err := swfLoadDomain(tx, region, domain)
		if err != nil {
			return nil, err
		}
		switch q.op.Name {
		case "RegisterWorkflowType", "RegisterActivityType":
			if d.status == "DEPRECATED" {
				return nil, swfInvalid("Domain %s is deprecated; no new types can be registered.", domain)
			}
			var exists, count int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM swf_types WHERE region=? AND domain=? AND kind=? AND name=? AND version=?`, region, domain, kind, name, version).Scan(&exists); err != nil {
				return nil, err
			}
			if exists > 0 {
				return nil, swfFault("TypeAlreadyExistsFault", "conflict", fmt.Sprintf("Type already exists: name=%s, version=%s", name, version))
			}
			if err := tx.QueryRow(`SELECT COUNT(*) FROM swf_types WHERE region=? AND domain=? AND kind=?`, region, domain, kind).Scan(&count); err != nil {
				return nil, err
			}
			if count >= swfMaxTypes {
				return nil, swfFault("LimitExceededFault", "limit", "The simulator keeps at most 1000 workflow types and 1000 activity types per domain.")
			}
			description, _ := q.input["description"].(string)
			raw, _ := json.Marshal(config)
			_, err := tx.Exec(`INSERT INTO swf_types(region,domain,kind,name,version,status,description,config,created_ms) VALUES(?,?,?,?,?,?,?,?,?)`,
				region, domain, kind, name, version, "REGISTERED", description, string(raw), q.swfNow())
			return nil, err
		case "ListWorkflowTypes", "ListActivityTypes":
			order := "ASC"
			if page.reverse {
				order = "DESC"
			}
			rows, err := tx.Query(`SELECT name, version FROM swf_types WHERE region=? AND domain=? AND kind=? ORDER BY name `+order+`, version `+order, region, domain, kind)
			if err != nil {
				return nil, err
			}
			var keys [][2]string
			for rows.Next() {
				var k [2]string
				if err := rows.Scan(&k[0], &k[1]); err != nil {
					rows.Close()
					return nil, err
				}
				keys = append(keys, k)
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			rows.Close()
			var matching [][2]string
			infos := map[[2]string]*swfType{}
			for _, k := range keys {
				if filter != "" && k[0] != filter {
					continue
				}
				t, err := swfLoadType(tx, region, domain, kind, k[0], k[1])
				if err != nil {
					return nil, err
				}
				if t.effective(d) != status {
					continue
				}
				matching = append(matching, k)
				infos[k] = t
			}
			window, next := swfWindow(matching, func(k [2]string) string { return k[0] + "\x00" + k[1] }, page, page.reverse)
			list := make([]any, 0, len(window))
			for _, k := range window {
				list = append(list, q.swfTypeInfo(infos[k], d))
			}
			out := map[string]any{"typeInfos": list}
			if next != "" {
				out["nextPageToken"] = q.swfToken(scope, next)
			}
			return out, nil
		}
		t, err := swfLoadType(tx, region, domain, kind, name, version)
		if err != nil {
			return nil, err
		}
		key := []any{region, domain, kind, name, version}
		switch q.op.Name {
		case "DescribeWorkflowType", "DescribeActivityType":
			return map[string]any{"typeInfo": q.swfTypeInfo(t, d), "configuration": t.config}, nil
		case "DeprecateWorkflowType", "DeprecateActivityType":
			if t.effective(d) == "DEPRECATED" {
				return nil, swfFault("TypeDeprecatedFault", "conflict", fmt.Sprintf("Type already deprecated: name=%s, version=%s", name, version))
			}
			_, err = tx.Exec(`UPDATE swf_types SET status='DEPRECATED', deprecated_ms=? WHERE region=? AND domain=? AND kind=? AND name=? AND version=?`, append([]any{q.swfNow()}, key...)...)
		case "UndeprecateWorkflowType", "UndeprecateActivityType":
			if t.status == "REGISTERED" {
				return nil, swfFault("TypeAlreadyExistsFault", "conflict", fmt.Sprintf("Type is not deprecated: name=%s, version=%s", name, version))
			}
			_, err = tx.Exec(`UPDATE swf_types SET status='REGISTERED', deprecated_ms=NULL WHERE region=? AND domain=? AND kind=? AND name=? AND version=?`, key...)
		default:
			if t.effective(d) != "DEPRECATED" {
				return nil, swfFault("TypeNotDeprecatedFault", "conflict", fmt.Sprintf("Type is not deprecated: name=%s, version=%s", name, version))
			}
			_, err = tx.Exec(`DELETE FROM swf_types WHERE region=? AND domain=? AND kind=? AND name=? AND version=?`, key...)
		}
		return nil, err
	})
}
