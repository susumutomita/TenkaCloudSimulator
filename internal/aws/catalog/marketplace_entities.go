package catalog

import (
	"errors"
	"strings"
)

func (q *request) mpcDescribeEntity() (map[string]any, error) {
	id, _ := q.input["EntityId"].(string)
	if err := q.mpcAuthorize("DescribeEntity", q.mpcEntityARN(id)); err != nil {
		return nil, err
	}
	if err := q.mpcSettled(); err != nil {
		return nil, err
	}
	entity, err := q.mpcLoadEntity(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	return q.mpcEntityOutput(entity)
}

func (q *request) mpcBatchDescribeEntities() (map[string]any, error) {
	list, _ := q.input["EntityRequestList"].([]any)
	type wanted struct{ id, catalog string }
	var requests []wanted
	seen := map[string]bool{}
	for _, item := range list {
		m := item.(map[string]any)
		id, _ := m["EntityId"].(string)
		catalog, _ := m["Catalog"].(string)
		if seen[id] {
			continue
		}
		seen[id] = true
		requests = append(requests, wanted{id, catalog})
	}
	details, failures := map[string]any{}, map[string]any{}
	fail := func(id, code, message string) {
		failures[id] = map[string]any{"ErrorCode": code, "ErrorMessage": message}
	}
	var allowed []string
	for _, r := range requests {
		if r.catalog != mpcCatalog {
			fail(r.id, "ValidationException", "Catalog must be "+mpcCatalog+".")
			continue
		}
		err := q.mpcAuthorize("DescribeEntity", q.mpcEntityARN(r.id))
		var f *fault
		if errors.As(err, &f) && f.kind == "denied" {
			fail(r.id, "AccessDeniedException", "Access is denied.")
			continue
		}
		if err != nil {
			return nil, err
		}
		allowed = append(allowed, r.id)
	}
	if len(allowed) > 0 {
		if err := q.mpcSettled(); err != nil {
			return nil, err
		}
	}
	for _, id := range allowed {
		entity, err := q.mpcLoadEntity(q.e.store.db, id)
		var f *fault
		if errors.As(err, &f) && f.kind == "notfound" {
			fail(id, "ResourceNotFoundException", "The entity "+id+" does not exist.")
			continue
		}
		if err != nil {
			return nil, err
		}
		out, err := q.mpcEntityOutput(entity)
		if err != nil {
			return nil, err
		}
		delete(out, "Details")
		details[id] = out
	}
	return map[string]any{"EntityDetails": details, "Errors": failures}, nil
}

var mpcEntitySorts = map[string]bool{"EntityId": true, "ProductTitle": true, "Visibility": true, "LastModifiedDate": true}

// mpcEntityFilter is the combined ListEntities filter for SaaS products.
type mpcEntityFilter struct {
	ids, titles, visibilities []string
	wildcard                  string
	hasIDs                    bool
	after, before             int64
	hasAfter, hasBefore       bool
	extraIDs                  []string
	hasExtraIDs               bool
}

func (f mpcEntityFilter) match(e mpcEntity) bool {
	if f.hasIDs && !mpcContains(f.ids, e.id) || f.hasExtraIDs && !mpcContains(f.extraIDs, e.id) {
		return false
	}
	if len(f.titles) > 0 && !mpcContains(f.titles, e.title()) {
		return false
	}
	if f.wildcard != "" && !strings.Contains(e.title(), f.wildcard) {
		return false
	}
	if len(f.visibilities) > 0 && !mpcContains(f.visibilities, e.visibility()) {
		return false
	}
	modified := e.modified / 1000 * 1000
	// The model documents both DateRange bounds as inclusive.
	if f.hasAfter && modified < f.after || f.hasBefore && modified > f.before {
		return false
	}
	return true
}

func mpcStrings(value any) []string {
	list, _ := value.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, item.(string))
	}
	return out
}

func (q *request) mpcEntityFilter() (mpcEntityFilter, error) {
	var f mpcEntityFilter
	filters, err := mpcFilterValues(q.input)
	if err != nil {
		return f, err
	}
	for name, values := range filters {
		if name != "EntityId" {
			return f, invalid("ListEntities supports only the EntityId filter in FilterList.")
		}
		f.extraIDs, f.hasExtraIDs = values, true
	}
	union, _ := q.input["EntityTypeFilters"].(map[string]any)
	for name := range union {
		if name != "SaaSProductFilters" {
			return f, invalid("EntityTypeFilters supports only SaaSProductFilters in the simulator.")
		}
	}
	saas, _ := union["SaaSProductFilters"].(map[string]any)
	if m, ok := saas["EntityId"].(map[string]any); ok {
		f.ids, f.hasIDs = mpcStrings(m["ValueList"]), true
	}
	if m, ok := saas["ProductTitle"].(map[string]any); ok {
		f.titles = mpcStrings(m["ValueList"])
		f.wildcard, _ = m["WildCardValue"].(string)
	}
	if m, ok := saas["Visibility"].(map[string]any); ok {
		f.visibilities = mpcStrings(m["ValueList"])
	}
	if m, ok := saas["LastModifiedDate"].(map[string]any); ok {
		r, _ := m["DateRange"].(map[string]any)
		for key, target := range map[string]*int64{"AfterValue": &f.after, "BeforeValue": &f.before} {
			if text, ok := r[key].(string); ok {
				ms, valid := mpcParseTime(text)
				if !valid {
					return f, invalid("LastModifiedDate.DateRange.%s must be a time in the form 2018-02-27T13:45:22Z.", key)
				}
				*target = ms
				if key == "AfterValue" {
					f.hasAfter = true
				} else {
					f.hasBefore = true
				}
			}
		}
	}
	return f, nil
}

func (q *request) mpcListEntities() (map[string]any, error) {
	if entityType, _ := q.input["EntityType"].(string); entityType != mpcType {
		return nil, invalid("The simulator lists only the %s entity type.", mpcType)
	}
	if ownership, _ := q.input["OwnershipType"].(string); ownership == "SHARED" {
		return nil, invalid("OwnershipType SHARED is not supported: the simulator has no AWS RAM shares.")
	}
	filter, err := q.mpcEntityFilter()
	if err != nil {
		return nil, err
	}
	sortBy, descending := "LastModifiedDate", true
	sorts := []map[string]any{}
	if s, ok := q.input["Sort"].(map[string]any); ok {
		sorts = append(sorts, s)
	}
	if union, ok := q.input["EntityTypeSort"].(map[string]any); ok {
		for name, value := range union {
			if name != "SaaSProductSort" {
				return nil, invalid("EntityTypeSort supports only SaaSProductSort in the simulator.")
			}
			sorts = append(sorts, value.(map[string]any))
		}
	}
	for _, s := range sorts {
		if by, ok := s["SortBy"].(string); ok {
			if !mpcEntitySorts[by] {
				return nil, invalid("The simulator sorts SaaS products only by EntityId, ProductTitle, Visibility or LastModifiedDate.")
			}
			sortBy = by
		}
		if order, ok := s["SortOrder"].(string); ok {
			descending = order != "ASCENDING"
		}
	}
	limit := 20
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	// ListEntities has no resource; DescribeEntity is checked on every SaaS
	// product of the account, the simulator's reading of the reference.
	if err := q.mpcAuthorize("ListEntities", "*"); err != nil {
		return nil, err
	}
	if err := q.mpcAuthorize("DescribeEntity", q.mpcEntityARN("*")); err != nil {
		return nil, err
	}
	if err := q.mpcSettled(); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+mpcEntityColumns+" FROM aws_mpc_entities WHERE region=?", q.region)
	if err != nil {
		return nil, err
	}
	var matched []mpcEntity
	for rows.Next() {
		var e mpcEntity
		if err := e.scan(rows); err != nil {
			rows.Close()
			return nil, err
		}
		if filter.match(e) {
			matched = append(matched, e)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	cursor := func(e mpcEntity) mpcCursor {
		switch sortBy {
		case "EntityId":
			return mpcCursor{key: e.id, seq: e.seq}
		case "ProductTitle":
			return mpcCursor{key: e.title(), seq: e.seq}
		case "Visibility":
			return mpcCursor{key: e.visibility(), seq: e.seq}
		}
		return mpcCursor{key: mpcSortKey(e.modified), seq: e.seq}
	}
	page, next, err := mpcPage(q, matched, cursor, descending, limit,
		mpcScope(q.input, "EntityType", "FilterList", "EntityTypeFilters", "Sort", "EntityTypeSort", "MaxResults", "OwnershipType"))
	if err != nil {
		return nil, err
	}
	summaries := []any{}
	for _, e := range page {
		summary := map[string]any{"EntityType": mpcType, "EntityId": e.id, "EntityArn": q.mpcEntityARN(e.id),
			"LastModifiedDate": mpcTime(e.modified), "Visibility": e.visibility()}
		product := map[string]any{"Visibility": e.visibility()}
		if title := e.title(); title != "" {
			summary["Name"] = title
			product["ProductTitle"] = title
		}
		summary["SaaSProductSummary"] = product
		summaries = append(summaries, summary)
	}
	out := map[string]any{"EntitySummaryList": summaries}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}
