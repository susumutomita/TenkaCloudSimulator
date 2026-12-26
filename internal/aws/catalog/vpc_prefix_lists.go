package catalog

import (
	"database/sql"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	prefixListKind = "prefixList"
	// https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html
	prefixListEntries  = 1000
	prefixListVersions = 1000

	ec2IPv4, ec2IPv6 = "IPv4", "IPv6"
)

// ec2PrefixListSchema keeps an entry once with the versions that have it: from
// since until the version before until. storedBytes counts the rows, because the
// versions of a list can hold many more entries than the list.
const ec2PrefixListSchema = `CREATE TABLE IF NOT EXISTS aws_ec2_prefix_list_entries(
 region TEXT NOT NULL, list TEXT NOT NULL, cidr TEXT NOT NULL, description TEXT NOT NULL,
 since INTEGER NOT NULL, until INTEGER NOT NULL,
 PRIMARY KEY(region, list, cidr, since)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_ec2_prefix_list_entries_until ON aws_ec2_prefix_list_entries(region, list, until);`

// prefixListCurrent is the until of an entry that the current version has.
const prefixListCurrent = math.MaxInt64

var prefixListResources = []*Resource{{
	Kind: prefixListKind, Shape: "ManagedPrefixList", ID: "hex:17:pl-", IDMember: "PrefixListId", ARNMember: "PrefixListArn",
	ARN: "arn:{partition}:ec2:{region}:{account}:prefix-list/{id}", Missing: "InvalidPrefixListID.NotFound",
	Limit: 100, LimitCode: "ResourceLimitExceeded", TagOnCreate: "CreateTags",
	Generate: map[string]any{"State": "create-complete", "Version": int64(1), "OwnerId": "$account"},
}}

var prefixListOps = []Op{
	{Name: "CreateManagedPrefixList", Kind: Create, Resource: prefixListKind, Accept: []string{"Entries"}, Check: checkPrefixList, Record: createPrefixList},
	ec2Describe("DescribeManagedPrefixLists", prefixListKind, "PrefixListIds", map[string]string{
		"owner-id": "OwnerId", "prefix-list-id": "PrefixListId", "prefix-list-name": "PrefixListName"}),
	{Name: "GetManagedPrefixListEntries", Kind: Native, Handle: (*request).ec2PrefixListEntries},
	{Name: "GetManagedPrefixListAssociations", Kind: Native, Handle: (*request).ec2PrefixListAssociations},
	{Name: "ModifyManagedPrefixList", Kind: Update, Resource: prefixListKind, Lookup: "PrefixListId", By: "id",
		Fields: []string{"PrefixListName", "MaxEntries"}, Accept: []string{"CurrentVersion", "AddEntries", "RemoveEntries"},
		Check: checkPrefixListChange, Record: changePrefixList},
	{Name: "RestoreManagedPrefixListVersion", Kind: Update, Resource: prefixListKind, Lookup: "PrefixListId", By: "id",
		Accept: []string{"CurrentVersion", "PreviousVersion"}, Record: restorePrefixList},
	{Name: "DeleteManagedPrefixList", Kind: Delete, Resource: prefixListKind, Lookup: "PrefixListId", By: "id",
		Set: map[string]any{"State": "delete-complete"}, Record: deletePrefixList},
}

var prefixListBounds = []string{
	"Customer-managed prefix lists keep up to 1,000 entries and the last 1,000 versions, 100 lists per Region. An entry needs a CIDR block without host bits. A change is complete when it is answered. The entries of all versions count towards the metadata budget of the catalog. A list is a record. Rules of security groups can name it, and it cannot be deleted before them; no route or transit gateway can name one. There are no AWS-managed prefix lists, no IPAM resolver and no use of a list of another account. A CurrentVersion that is not the current one answers IncorrectState; adding an entry that the list has, or removing one that it does not have, answers InvalidParameterValue.",
}

func checkPrefixList(input map[string]any) error {
	family := input["AddressFamily"]
	if family != ec2IPv4 && family != ec2IPv6 {
		return invalid("AddressFamily must be IPv4 or IPv6.")
	}
	if err := checkPrefixListSettings(input); err != nil {
		return err
	}
	entries, err := prefixEntries(family, input["Entries"])
	if maximum, _ := int64Of(input["MaxEntries"]); err == nil && int64(len(entries)) > maximum {
		err = invalid("The prefix list has more entries than its MaxEntries of %d.", maximum)
	}
	return err
}

func checkPrefixListSettings(input map[string]any) error {
	if name, sent := input["PrefixListName"]; sent && (dataText(name) == "" || utf8.RuneCountInString(dataText(name)) > 255 || strings.HasPrefix(dataText(name), "com.amazonaws")) {
		return invalid("PrefixListName has 1 to 255 characters and does not start with com.amazonaws.")
	}
	if maximum, sent := int64Of(input["MaxEntries"]); sent && (maximum < 1 || maximum > prefixListEntries) {
		return invalid("MaxEntries must be from 1 to %d.", prefixListEntries)
	}
	return nil
}

func checkPrefixListChange(input map[string]any) error {
	if input["MaxEntries"] != nil && (input["AddEntries"] != nil || input["RemoveEntries"] != nil) {
		return ec2Refusal("InvalidParameterCombination", "The entries and MaxEntries of a prefix list cannot be modified in one request.")
	}
	return checkPrefixListSettings(input)
}

// prefixEntries reads the entries of a request: their descriptions by CIDR block.
func prefixEntries(family, items any) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range erList(items) {
		block, err := netip.ParsePrefix(dataText(item["Cidr"]))
		if err != nil || block != block.Masked() || block.Addr().Is4() != (family == ec2IPv4) || block.Addr().Is4In6() {
			return nil, invalid("The entry %s must be an %v CIDR block without host bits.", clip(dataText(item["Cidr"])), family)
		}
		description := dataText(item["Description"])
		if utf8.RuneCountInString(description) > 255 {
			return nil, invalid("The description of an entry has at most 255 characters.")
		}
		if _, twice := out[block.String()]; twice {
			return nil, invalid("The entry %s is in the request twice.", block)
		}
		out[block.String()] = description
	}
	return out, nil
}

func createPrefixList(q *request, tx *sql.Tx, r *row) error {
	entries, err := prefixEntries(r.Document["AddressFamily"], q.input["Entries"])
	if err != nil {
		return err
	}
	return addPrefixEntries(tx, r, entries, 1)
}

func addPrefixEntries(tx *sql.Tx, r *row, entries map[string]string, version int64) error {
	for cidr, description := range entries {
		if err := exactlyOne(tx.Exec("INSERT INTO aws_ec2_prefix_list_entries VALUES(?,?,?,?,?,?)", r.Region, r.ID, cidr, description, version, prefixListCurrent)); err != nil {
			return err
		}
	}
	return nil
}

// prefixListAt reads the entries of one version of a list.
func prefixListAt(db querier, region, list string, version int64) (map[string]string, error) {
	rows, err := db.Query("SELECT cidr, description FROM aws_ec2_prefix_list_entries WHERE region=? AND list=? AND since<=? AND until>?", region, list, version, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var cidr, description string
		if err := rows.Scan(&cidr, &description); err != nil {
			return nil, err
		}
		out[cidr] = description
	}
	return out, rows.Err()
}

func prefixListVersion(q *request, r row) (int64, error) {
	version, _ := int64Of(r.Document["Version"])
	if current, sent := int64Of(q.input["CurrentVersion"]); sent && current != version {
		return 0, ec2Refusal("IncorrectState", "The current version of the prefix list is %d, not %d.", version, current)
	}
	return version, nil
}

func changePrefixList(q *request, tx *sql.Tx, r *row) error {
	version, err := prefixListVersion(q, *r)
	if err != nil {
		return err
	}
	added, err := prefixEntries(r.Document["AddressFamily"], q.input["AddEntries"])
	if err != nil {
		return err
	}
	removed, err := prefixEntries(r.Document["AddressFamily"], q.input["RemoveEntries"])
	if err != nil {
		return err
	}
	entries, err := prefixListAt(tx, r.Region, r.ID, version)
	if err != nil {
		return err
	}
	next := maps.Clone(entries)
	for cidr := range removed {
		if _, found := entries[cidr]; !found {
			return invalid("The prefix list has no entry %s.", cidr)
		}
		delete(next, cidr)
	}
	for cidr, description := range added {
		if _, found := entries[cidr]; found {
			return invalid("The prefix list already has the entry %s; remove it in a request of its own first.", cidr)
		}
		next[cidr] = description
	}
	r.Document["State"] = "modify-complete"
	if _, resized := q.input["MaxEntries"]; resized {
		if err := sgFitsResized(tx, *r); err != nil {
			return err
		}
	}
	if len(added)+len(removed) == 0 {
		return prefixListFits(r, entries)
	}
	return putPrefixListVersion(tx, r, version, entries, next)
}

func restorePrefixList(q *request, tx *sql.Tx, r *row) error {
	version, err := prefixListVersion(q, *r)
	if err != nil {
		return err
	}
	previous, _ := int64Of(q.input["PreviousVersion"])
	if previous < oldestPrefixListVersion(version) || previous >= version {
		return invalid("The prefix list has no previous version %d.", previous)
	}
	entries, err := prefixListAt(tx, r.Region, r.ID, version)
	if err != nil {
		return err
	}
	next, err := prefixListAt(tx, r.Region, r.ID, previous)
	if err != nil {
		return err
	}
	r.Document["State"] = "restore-complete"
	return putPrefixListVersion(tx, r, version, entries, next)
}

func oldestPrefixListVersion(current int64) int64 { return max(1, current-prefixListVersions+1) }

func prefixListFits(r *row, entries map[string]string) error {
	if maximum, _ := int64Of(r.Document["MaxEntries"]); int64(len(entries)) > maximum {
		return invalid("The prefix list has %d entries, which is more than its MaxEntries of %d.", len(entries), maximum)
	}
	return nil
}

// putPrefixListVersion stores the version that follows, and drops what only a
// version that is no longer kept had.
func putPrefixListVersion(tx *sql.Tx, r *row, version int64, entries, next map[string]string) error {
	if err := prefixListFits(r, next); err != nil {
		return err
	}
	version++
	fresh := map[string]string{}
	for cidr, description := range next {
		if old, found := entries[cidr]; !found || old != description {
			fresh[cidr] = description
		}
	}
	for cidr, description := range entries {
		if kept, found := next[cidr]; !found || kept != description {
			if err := exactlyOne(tx.Exec("UPDATE aws_ec2_prefix_list_entries SET until=? WHERE region=? AND list=? AND cidr=? AND until=?", version, r.Region, r.ID, cidr, prefixListCurrent)); err != nil {
				return err
			}
		}
	}
	if err := addPrefixEntries(tx, r, fresh, version); err != nil {
		return err
	}
	r.Document["Version"] = version
	_, err := tx.Exec("DELETE FROM aws_ec2_prefix_list_entries WHERE region=? AND list=? AND until<=?", r.Region, r.ID, oldestPrefixListVersion(version))
	return err
}

func deletePrefixList(_ *request, tx *sql.Tx, r *row) error {
	naming, err := sgRulesNaming(tx, r.Region, r.ID)
	if err != nil {
		return err
	}
	if len(naming) > 0 {
		return ec2Refusal("DependencyViolation", "The rule %s of the security group %s still names the prefix list %s.", naming[0].ID, naming[0].Parent, r.ID)
	}
	_, err = tx.Exec("DELETE FROM aws_ec2_prefix_list_entries WHERE region=? AND list=?", r.Region, r.ID)
	return err
}

// ec2PrefixList authorizes a read of a prefix list and finds it.
func (q *request) ec2PrefixList() (row, error) {
	id := dataText(q.input["PrefixListId"])
	if err := q.authorizeAction("ec2:"+q.op.Name, q.ec2ARNs("prefix-list/" + id)[0]); err != nil {
		return row{}, err
	}
	r, err := findBy(q.e.store.db, ec2Model, q.region, prefixListKind, "", id, "id")
	if err == sql.ErrNoRows {
		err = ec2Refusal("InvalidPrefixListID.NotFound", "The prefix list ID '%s' does not exist.", clip(id))
	}
	return r, err
}

func (q *request) ec2PrefixListEntries() (map[string]any, error) {
	r, err := q.ec2PrefixList()
	if err != nil {
		return nil, err
	}
	version, _ := int64Of(r.Document["Version"])
	if target, sent := int64Of(q.input["TargetVersion"]); sent {
		if target < oldestPrefixListVersion(version) || target > version {
			return nil, invalid("The prefix list has no version %d.", target)
		}
		version = target
	}
	q.input["TargetVersion"] = version // a page token belongs to one version
	entries, err := prefixListAt(q.e.store.db, q.region, r.ID, version)
	if err != nil {
		return nil, err
	}
	rows := []row{}
	for _, cidr := range slices.Sorted(maps.Keys(entries)) {
		document := map[string]any{"Cidr": cidr}
		if entries[cidr] != "" {
			document["Description"] = entries[cidr]
		}
		rows = append(rows, row{Document: document})
	}
	return q.ec2Page("Entries", rows)
}
