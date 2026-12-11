package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Outposts keeps sites and Outposts as stored records. The operations in this
// file add the pieces the generic resource kinds cannot express: site
// addresses, rack physical properties, filtered listing with the official
// NextToken form, and the references between an Outpost and its site.

// outpostsAddressKeys maps the official AddressType values to the stored
// document member that holds the whole Address structure.
var outpostsAddressKeys = map[string]string{
	"OPERATING_ADDRESS": "OperatingAddress",
	"SHIPPING_ADDRESS":  "ShippingAddress",
}

// outpostsDeriveAddress copies the three members a Site reports about its
// operating address from the stored address, and removes them when there is
// no operating address.
func outpostsDeriveAddress(document map[string]any) {
	address, _ := document["OperatingAddress"].(map[string]any)
	for member, source := range map[string]string{
		"OperatingAddressCountryCode":   "CountryCode",
		"OperatingAddressStateOrRegion": "StateOrRegion",
		"OperatingAddressCity":          "City",
	} {
		if value, ok := address[source]; ok {
			document[member] = value
		} else {
			delete(document, member)
		}
	}
}

// outpostsSiteARN is the IAM resource of the site a request names, by ID or
// by ARN. A supplied ARN is authorized as written so that a request cannot
// learn whether a site of another account or Region exists.
func outpostsSiteARN(q *request, _ string) string {
	site, _ := q.input["SiteId"].(string)
	if strings.HasPrefix(site, "arn:") {
		return site
	}
	return q.formatARN(q.b.spec.resource("site"), site, site, nil)
}

// outpostsAnySite authorizes site creation against "*": the service
// authorization reference lists no resource type for CreateSite.
func outpostsAnySite(*request, string) string { return "*" }

// outpostsResolveSite requires the site of a new Outpost to exist in the
// Region and records its ID and ARN. It runs in the create transaction.
func outpostsResolveSite(tx querier, r row) error {
	given, _ := r.Document["SiteId"].(string)
	id := given[strings.LastIndex(given, "/")+1:]
	site, err := findIdentity(tx, r.Service, r.Region, "site", "", id)
	if err == nil && (given == id || given == site.ARN) {
		r.Document["SiteId"] = site.ID
		r.Document["SiteArn"] = site.ARN
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return &fault{kind: "notfound", message: fmt.Sprintf("The site %s does not exist.", given)}
}

// outpostsCheckDeleteSite refuses to delete a site that an Outpost names.
func outpostsCheckDeleteSite(tx querier, site row) error {
	outposts, err := list(tx, site.Service, site.Region, "outpost", "")
	if err != nil {
		return err
	}
	for _, outpost := range outposts {
		if outpost.Document["SiteId"] == site.ID {
			return &fault{kind: "conflict", message: fmt.Sprintf("The site %s is still used by the Outpost %s.", site.ID, outpost.ID),
				fields: map[string]any{"ResourceId": outpost.ID, "ResourceType": "OUTPOST"}}
		}
	}
	return nil
}

// outpostsSiteAddress reads or replaces one stored site address.
func outpostsSiteAddress(q *request) (map[string]any, error) {
	site, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	kind, _ := q.input["AddressType"].(string)
	key := outpostsAddressKeys[kind]
	if q.op.Name == "GetSiteAddress" {
		address, ok := site.Document[key].(map[string]any)
		if !ok {
			return nil, &fault{kind: "notfound", message: fmt.Sprintf("The site %s has no stored %s.", site.ID, kind)}
		}
		return q.addressOutput(site, kind, address, true), nil
	}
	address, _ := q.input["Address"].(map[string]any)
	site.Document[key] = stored(address)
	outpostsDeriveAddress(site.Document)
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, site) }); err != nil {
		return nil, err
	}
	return q.addressOutput(site, kind, site.Document[key].(map[string]any), false), nil
}

func (q *request) addressOutput(site row, kind string, address map[string]any, withSite bool) map[string]any {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out := map[string]any{"AddressType": kind}
	if value, ok := enc.project("Address", address, 0); ok {
		out["Address"] = value
	}
	if withSite {
		out["SiteId"] = site.ID
	}
	return out
}

// outpostsRackProperties merges the supplied members into the stored rack
// physical properties of a site. Only the members that were sent change.
func outpostsRackProperties(q *request) (map[string]any, error) {
	site, parent, err := q.lookup()
	if err != nil {
		return nil, err
	}
	properties, _ := site.Document["RackPhysicalProperties"].(map[string]any)
	merged := map[string]any{}
	for key, value := range properties {
		merged[key] = value
	}
	for key, value := range q.input {
		if key != "SiteId" {
			merged[key] = stored(value)
		}
	}
	site.Document["RackPhysicalProperties"] = merged
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, site) }); err != nil {
		return nil, err
	}
	return map[string]any{"Site": q.output(site, parent)["Site"]}, nil
}

// outpostsDefaultPage is the simulator's page size when MaxResults is absent.
// It is above the local limit of 50 resources per kind and Region, so a list
// without MaxResults is never cut short.
const outpostsDefaultPage = 100

// outpostsToken is the official NextToken form "<digits>##<non-space>": the
// last listed sequence number, then a digest that binds the token to the
// operation, Region and filters of the request that issued it.
func outpostsToken(op, region, scope string, after int64) string {
	return fmt.Sprintf("%d##%s", after, pageDigest(op, region, scope))
}

func outpostsAfter(token, op, region, scope string) (int64, bool) {
	number, digest, ok := strings.Cut(token, "##")
	after, err := strconv.ParseInt(number, 10, 64)
	return after, ok && err == nil && after >= 0 && number == strconv.FormatInt(after, 10) && digest == pageDigest(op, region, scope)
}

// outpostsList lists sites or Outposts. A filter keeps the rows that match any
// of its values; the filters together keep only the rows that match them all.
func outpostsList(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filters := map[string]string{}
	kind := "outpost"
	if q.op.Name == "ListSites" {
		kind = "site"
		filters = map[string]string{"OperatingAddressCountryCodeFilter": "OperatingAddressCountryCode",
			"OperatingAddressStateOrRegionFilter": "OperatingAddressStateOrRegion", "OperatingAddressCityFilter": "OperatingAddressCity"}
	} else {
		filters = map[string]string{"LifeCycleStatusFilter": "LifeCycleStatus", "AvailabilityZoneFilter": "AvailabilityZone", "AvailabilityZoneIdFilter": "AvailabilityZoneId"}
	}
	scope := map[string]any{}
	for member := range filters {
		if value, ok := q.input[member]; ok {
			scope[member] = value
		}
	}
	scopeKey := fingerprint(scope, "")
	start := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		if start, ok = outpostsAfter(token, q.op.Name, q.region, scopeKey); !ok {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
	}
	limit := outpostsDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok && n < int64(limit) {
		limit = int(n)
	}
	rows, err := list(q.readStore(), q.b.spec.Model, q.region, kind, "")
	if err != nil {
		return nil, err
	}
	page := []row{}
	more := false
	for _, r := range rows {
		if r.Seq <= start || !outpostsMatches(r, filters, q.input) {
			continue
		}
		if len(page) == limit {
			more = true
			break
		}
		page = append(page, r)
	}
	next := ""
	if more {
		next = outpostsToken(q.op.Name, q.region, scopeKey, page[len(page)-1].Seq)
	}
	return q.listOutput(page, nil, "NextToken", next), nil
}

func outpostsMatches(r row, filters map[string]string, input map[string]any) bool {
	for member, stored := range filters {
		values, ok := input[member].([]any)
		if !ok {
			continue
		}
		matched := false
		for _, value := range values {
			if value == r.Document[stored] {
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// outpostsInventoryMembers names the list member of each inventory read.
var outpostsInventoryMembers = map[string]string{"ListAssets": "Assets", "ListAssetInstances": "AssetInstances"}

// outpostsInventory answers ListAssets and ListAssetInstances for a stored
// Outpost of the Region. The simulator installs no hardware and runs no
// instance on an Outpost (no other service places a workload there), so the
// inventory of every stored Outpost is computed as empty. The Outpost is
// looked up and authorized first, so a missing Outpost is NotFoundException
// and a denied caller learns nothing. A list that never issues a NextToken
// accepts none.
func outpostsInventory(q *request) (map[string]any, error) {
	if _, _, err := q.lookup(); err != nil {
		return nil, err
	}
	if _, ok := q.input["NextToken"]; ok {
		return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
	}
	return map[string]any{outpostsInventoryMembers[q.op.Name]: []any{}}, nil
}
