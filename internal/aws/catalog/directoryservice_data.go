package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// accountPath is the stored ARN of a user or a group. Both kinds share it, so
// an account name is unique in its domain whatever the kind and letter case.
const accountPath = "arn:{partition}:ds:{region}:{account}:directory/{parent}/object/{lower:SAMAccountName}"

func accountARN(directory, name string) string {
	return directory + "/object/" + strings.ToLower(name)
}

// directoryServiceData manages the users, groups and memberships of the
// directories of directoryService.
var directoryServiceData = &Service{
	Model: directoryDataModel, Title: "AWS Directory Service Data", IAMPrefix: "ds-data", Issues: []int{254}, Preflight: (*request).directoryDataPreflight,
	Resources: []*Resource{
		{Kind: "user", Shape: "DescribeUserResult", Summary: "UserSummary", Parent: "directory", ParentService: directoryModel, ARN: accountPath, ID: "name", NameMember: "SAMAccountName",
			Generate: map[string]any{"DirectoryId": "$parentId", "Realm": "$parentName", "Enabled": false}},
		{Kind: "group", Shape: "DescribeGroupResult", Summary: "GroupSummary", Parent: "directory", ParentService: directoryModel, ARN: accountPath, ID: "name", NameMember: "SAMAccountName", Cascade: true,
			Generate: map[string]any{"DirectoryId": "$parentId", "Realm": "$parentName", "GroupScope": "Global", "GroupType": "Security"}},
		{Kind: "member", Shape: "Member", Parent: "group", ID: "name", NameMember: "SAMAccountName", Aliases: map[string]string{"MemberName": "SAMAccountName"},
			ARN: "arn:{partition}:ds:{region}:{account}:directory/{grandparent}/object/{parentName}/member/{lower:MemberName}"},
	},
	Ops: directoryDataOps([]Op{
		{Name: "CreateUser", Kind: Create, Resource: "user", Record: (*request).identifyNewAccount},
		{Name: "DescribeUser", Kind: Read, Resource: "user", Lookup: "SAMAccountName"},
		{Name: "DisableUser", Kind: Update, Resource: "user", Lookup: "SAMAccountName", Set: map[string]any{"Enabled": false}},
		{Name: "UpdateUser", Kind: Update, Resource: "user", Lookup: "SAMAccountName", Fields: []string{"EmailAddress", "GivenName", "Surname"}, Record: (*request).changeAttributes},
		{Name: "DeleteUser", Kind: Delete, Resource: "user", Lookup: "SAMAccountName", Record: (*request).leaveGroups},
		{Name: "ListUsers", Kind: List, Resource: "user"},
		{Name: "CreateGroup", Kind: Create, Resource: "group", Check: ownGroupScope, Record: (*request).identifyNewAccount},
		{Name: "DescribeGroup", Kind: Read, Resource: "group", Lookup: "SAMAccountName"},
		{Name: "UpdateGroup", Kind: Update, Resource: "group", Lookup: "SAMAccountName", Fields: []string{"GroupScope", "GroupType"}, Check: ownGroupScope, Record: (*request).changeAttributes},
		{Name: "DeleteGroup", Kind: Delete, Resource: "group", Lookup: "SAMAccountName", Record: (*request).leaveGroups},
		{Name: "ListGroups", Kind: List, Resource: "group"},
		{Name: "ListGroupsForMember", Kind: List, Resource: "group", Accept: []string{"SAMAccountName"}, Handle: (*request).listGroupsForMember},
		{Name: "AddGroupMember", Kind: Create, Resource: "member", Parent: "GroupName", Record: (*request).joinGroup},
		{Name: "RemoveGroupMember", Kind: Delete, Resource: "member", Parent: "GroupName", Lookup: "MemberName"},
		{Name: "ListGroupMembers", Kind: List, Resource: "member", Parent: "SAMAccountName"},
	}),
	Bounds: []string{
		"The accounts are records of a directory created with ds CreateMicrosoftAD. Every operation needs EnableDirectoryDataAccess first, and the caller needs ds:AccessDSData beside the ds-data action, both on the directory. No LDAP, Kerberos or sign-in is served, and no operation takes or returns a password.",
		"OtherAttributes is refused, also in DescribeUser and DescribeGroup, and SearchUsers and SearchGroups are not served. DistinguishedName is left out of the descriptions. Realm and MemberRealm accept the directory's own domain only: the accounts of a trusted domain are not read.",
		"A new user is disabled until ds ResetUserPassword. The Admin user of the directory is enabled from the start. The built-in and AWS Delegated groups do not exist, so GroupScope BuiltinLocal is refused.",
		"UpdateType ADD refuses an attribute that has a value, REMOVE clears the named attribute whatever value is sent, and REPLACE sets it, also when UpdateType is absent.",
		"A Global group holds users and Global groups, a Universal group also Universal groups, and a DomainLocal group also DomainLocal groups. UpdateGroup refuses a scope that would break this rule for the group, its members or the groups it is in, and a direct change between Global and DomainLocal. ListGroupsForMember and ListGroupMembers list direct memberships only.",
		"A directory holds 100 users with Admin and 100 groups, and a group 100 members. A page holds at most 100 results.",
		"ClientToken is compared for 8 hours on CreateUser, CreateGroup and AddGroupMember; the other operations do not compare it. An IAM policy with a ds-data condition key (SAMAccountName, MemberName, Realm, Identifier) is refused.",
	},
}

// directoryDataOps completes the operations with what they have in common.
func directoryDataOps(ops []Op) []Op {
	for i := range ops {
		op := &ops[i]
		op.By = "name"
		op.Accept = append(op.Accept, "ClientToken", "DirectoryId", "Realm", "MemberRealm", "UpdateType")
		if op.Parent == "" {
			op.Parent = "DirectoryId"
		}
		if op.Kind == List && op.Handle == nil {
			op.Handle, op.Described = (*request).listAccounts, true
		}
	}
	return directoryOps(ops)
}

// refusedAccess is AccessDeniedException with its documented reason.
func refusedAccess(reason, message string) error {
	return &fault{kind: "denied", message: message, fields: map[string]any{"Reason": reason}}
}

// invalidAttribute is ValidationException with its documented reason.
func invalidAttribute(reason, format string, args ...any) error {
	return &fault{kind: "validation", message: fmt.Sprintf(format, args...), fields: map[string]any{"Reason": reason}}
}

// directoryDataPreflight authorizes the caller on the directory, then opens
// it: q.owner becomes the directory, or the group for its memberships. A
// missing directory is refused as DIRECTORY_AUTH, as the API reference says.
func (q *request) directoryDataPreflight() error {
	id := dataText(q.input["DirectoryId"])
	for _, action := range []string{"ds:AccessDSData", "ds-data:" + q.op.Name} {
		var refused *fault
		if err := q.authorizeAction(action, q.directoryARN(id)); errors.As(err, &refused) {
			return refusedAccess("IAM_AUTH", refused.message)
		} else if err != nil {
			return err
		}
	}
	directory, err := q.directoryRow(id)
	var missing *fault
	if errors.As(err, &missing) {
		return refusedAccess("DIRECTORY_AUTH", missing.message)
	}
	if err != nil {
		return err
	}
	if directory.Document["DataAccessStatus"] != "Enabled" {
		return refusedAccess("DATA_DISABLED", "Directory data access is disabled for "+id+". Call EnableDirectoryDataAccess first.")
	}
	if q.input["OtherAttributes"] != nil {
		return invalid("Member OtherAttributes of %s is not supported by the simulator.", q.op.Name)
	}
	for _, member := range []string{"Realm", "MemberRealm"} {
		if _, takes := q.b.model.shape(q.official.Input).Members[member]; !takes {
			continue
		}
		if realm, sent := q.input[member].(string); sent && !strings.EqualFold(strings.TrimSuffix(realm, "."), directory.Name) {
			return invalidAttribute("INVALID_REALM", "%s %s is not the domain of the directory; the simulator does not read trusted domains.", member, realm)
		}
		q.input[member] = directory.Name
	}
	if q.op.Kind != Create {
		// Account names are stored in lower case beside the name as given.
		for _, member := range []string{"SAMAccountName", "MemberName"} {
			if name, sent := q.input[member].(string); sent {
				q.input[member] = strings.ToLower(name)
			}
		}
	}
	q.owner = &directory
	if q.op.Resource == "member" {
		group, err := q.account(q.e.store.db, directory, dataText(q.input[q.op.Parent]))
		if err == nil && group.Kind != "group" {
			err = missingAccount("group", group.Name)
		}
		if err != nil {
			return err
		}
		q.owner = &group
	}
	return nil
}

func missingAccount(kind, name string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The directory has no %s %s.", kind, name)}
}

// account reads the user or group of a directory with this name.
func (q *request) account(db querier, directory row, name string) (row, error) {
	r, err := findARN(db, directoryDataModel, accountARN(directory.ARN, name))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, missingAccount("account", name)
	}
	return r, err
}

// identifyAccount gives an account its SID. The last part comes from the
// catalog sequence, which never repeats, so neither does a SID.
func identifyAccount(tx *sql.Tx, directory row, r *row) error {
	var err error
	if r.Seq, err = nextSeq(tx); err != nil {
		return err
	}
	r.ID, r.Name = fmt.Sprintf("%s-%d", directory.Document["DomainSID"], 1000+r.Seq), strings.ToLower(r.Name)
	r.Document["SID"] = r.ID
	if r.Kind == "user" {
		r.Document["UserPrincipalName"] = fmt.Sprintf("%s@%s", r.Document["SAMAccountName"], directory.Name)
	}
	return nil
}

func (q *request) identifyNewAccount(tx *sql.Tx, r *row) error {
	return identifyAccount(tx, *q.owner, r)
}

// listAccounts adds the members beside the list, which the shared list leaves
// out: the directory and the domains the request chose or defaulted to.
func (q *request) listAccounts() (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	for _, member := range []string{"DirectoryId", "Realm", "MemberRealm"} {
		if _, has := q.b.model.shape(q.official.Output).Members[member]; has {
			out[member] = q.input[member]
		}
	}
	return out, nil
}

// listGroupsForMember is the shared list of groups, kept to those that have a
// membership with the account's SID.
func (q *request) listGroupsForMember() (map[string]any, error) {
	account, err := q.account(q.e.store.db, *q.owner, dataText(q.input["SAMAccountName"]))
	if err != nil {
		return nil, err
	}
	memberships, err := listWhere(q.e.store.db, "service=? AND region=? AND kind='member' AND id=?", directoryDataModel, q.region, account.ID)
	if err != nil {
		return nil, err
	}
	op := *q.op
	op.Keep = func(_, group map[string]any) bool {
		return slices.ContainsFunc(memberships, func(m row) bool { return m.Parent == group["SID"] })
	}
	q.op = &op
	return q.listAccounts()
}

func ownGroupScope(input map[string]any) error {
	if input["GroupScope"] == "BuiltinLocal" {
		return invalid("GroupScope BuiltinLocal belongs to the built-in groups of a domain; use DomainLocal, Global or Universal.")
	}
	return nil
}

// changeAttributes applies UpdateType to the attributes the update has already
// written into the new document.
func (q *request) changeAttributes(tx *sql.Tx, r *row) error {
	// A row that is gone meanwhile fails in the guarded write that follows.
	previous, err := findARN(tx, r.Service, r.ARN)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for _, name := range q.op.Fields {
		if _, sent := q.input[name]; !sent {
			continue
		}
		_, had := previous.Document[name]
		switch q.input["UpdateType"] {
		case "ADD":
			if had {
				return invalidAttribute("ATTRIBUTE_EXISTS", "%s already has a value; use UpdateType REPLACE.", name)
			}
		case "REMOVE":
			if r.Kind == "group" {
				return invalidAttribute("INVALID_ATTRIBUTE_FOR_MODIFY", "%s of a group cannot be removed.", name)
			}
			if !had {
				return invalidAttribute("MISSING_ATTRIBUTE", "%s has no value.", name)
			}
			delete(r.Document, name)
		}
	}
	if r.Kind == "group" && previous.Document["GroupScope"] != r.Document["GroupScope"] {
		return changeScope(tx, previous, *r)
	}
	return nil
}

// memberScopes lists, for each group scope, the scopes of the groups it can
// hold inside one domain. The limits that the AWS Managed Microsoft AD guide
// gives for changing a scope follow from it.
var memberScopes = map[string][]string{
	"Global": {"Global"}, "Universal": {"Global", "Universal"}, "DomainLocal": {"Global", "Universal", "DomainLocal"},
}

func mayHold(group, member row) bool {
	return member.Kind != "group" || slices.Contains(memberScopes[dataText(group.Document["GroupScope"])], dataText(member.Document["GroupScope"]))
}

// changeScope checks a group's new scope against the groups on both sides of
// its memberships.
func changeScope(tx *sql.Tx, previous, r row) error {
	if previous.Document["GroupScope"] != "Universal" && r.Document["GroupScope"] != "Universal" {
		return invalidAttribute("INVALID_ATTRIBUTE_VALUE", "A group changes between Global and DomainLocal only through Universal.")
	}
	links, err := listWhere(tx, "service=? AND region=? AND kind='member' AND (parent=? OR id=?)", r.Service, r.Region, r.ID, r.ID)
	if err != nil {
		return err
	}
	for _, link := range links {
		neighbor := link.ID
		if neighbor == r.ID {
			neighbor = link.Parent
		}
		other, err := findBy(tx, r.Service, r.Region, "group", r.Parent, neighbor, "id")
		if errors.Is(err, sql.ErrNoRows) {
			continue // A user belongs to a group of any scope.
		}
		if err != nil {
			return err
		}
		if link.Parent == r.ID && !mayHold(r, other) || link.ID == r.ID && !mayHold(other, r) {
			return invalidAttribute("INVALID_ATTRIBUTE_VALUE", "The membership with the %s group %s does not allow GroupScope %s.", other.Document["GroupScope"], other.Document["SAMAccountName"], r.Document["GroupScope"])
		}
	}
	return nil
}

// joinGroup resolves the new member and its group in the transaction that
// stores the membership. A name can be reused; a SID cannot.
func (q *request) joinGroup(tx *sql.Tx, r *row) error {
	directory := row{ARN: q.directoryARN(q.owner.Parent)}
	group, err := q.account(tx, directory, q.owner.Name)
	if err == nil && group.ID != q.owner.ID {
		err = missingAccount("group", q.owner.Name)
	}
	if err != nil {
		return err
	}
	member, err := q.account(tx, directory, r.Name)
	if err != nil {
		return err
	}
	if member.ID == group.ID {
		return invalid("A group cannot be a member of itself.")
	}
	if !mayHold(group, member) {
		return invalid("A %s group cannot hold a %s group.", group.Document["GroupScope"], member.Document["GroupScope"])
	}
	r.ID, r.Name = member.ID, member.Name
	r.Document["SID"], r.Document["SAMAccountName"], r.Document["MemberType"] = member.ID, member.Document["SAMAccountName"], strings.ToUpper(member.Kind)
	return nil
}

// leaveGroups removes a deleted account from the groups it was in.
func (q *request) leaveGroups(tx *sql.Tx, r *row) error {
	_, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind='member' AND id=?", r.Service, r.Region, r.ID)
	return err
}
