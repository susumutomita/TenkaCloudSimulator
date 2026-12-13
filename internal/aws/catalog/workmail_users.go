package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// WorkMail users and their mailbox metadata. A user is a row of kind "user"
// whose parent is its organization. The kind is not a catalog resource, so
// the generic console tables do not show it (the WorkMail users panel lists
// users through ListUsers); DeleteOrganization deletes the users in its own
// transaction through workMailDeleteUsers.
// Every operation authorizes its own workmail action on the organization ARN,
// the only resource the service authorization reference lists for it; the
// ARN is formed from the OrganizationId before anything is read, and the
// organization, its state and the user are then read and written in one
// transaction. No mail is received, stored or sent: a mailbox is metadata
// (state, address, quota) and its size is always 0 MB.

const (
	// workMailUserLimit is the documented default quota of users per
	// organization (Amazon WorkMail quotas page).
	workMailUserLimit = 1000
	// workMailMaxQuota is the documented hard mailbox size of 50 GB, in MB.
	workMailMaxQuota = 50 * 1024
	// workMailUsersPage is the simulator's page size when MaxResults is
	// absent; the official pages state none.
	workMailUsersPage = 100
)

// workMailUserMembers are the user attributes CreateUser and UpdateUser store
// as given.
var workMailUserMembers = []string{"DisplayName", "FirstName", "LastName", "Initials", "Telephone", "Street", "JobTitle", "City",
	"Company", "ZipCode", "Department", "Country", "Office"}

// workMailDeleteUsers deletes the users of an organization that is being
// deleted, in the delete transaction.
func workMailDeleteUsers(q querier, organization row) error {
	// The generic delete always calls the hook with its write transaction.
	_, err := q.(*sql.Tx).Exec("DELETE FROM aws_catalog_resources WHERE service='workmail' AND region=? AND kind='user' AND parent=?", organization.Region, organization.ID)
	return err
}

// workMailOrganizationDomain records the organization's test mail domain, in
// the documented form <alias>.awsapps.com, when the organization is created.
func workMailOrganizationDomain(document map[string]any) {
	if alias, ok := document["Alias"].(string); ok && alias != "" {
		document["DefaultMailDomain"] = strings.ToLower(alias) + ".awsapps.com"
	}
}

// workMailText refuses control characters in a stored text member: SQLite
// and the wire must see the text exactly as stored.
func workMailText(input map[string]any, members ...string) error {
	for _, member := range members {
		text, ok := input[member].(string)
		if !ok {
			continue
		}
		for _, r := range text {
			if r < 0x20 || r == 0x7f {
				return Failure("InvalidParameterException", member+" must not contain control characters.")
			}
		}
	}
	return nil
}

// workMailUserCheck refuses the members the simulator cannot honour before
// anything is authorized or read: passwords are never stored, no IAM
// Identity Center is configured, and CreateUser cannot pass the SYSTEM_USER
// or RESOURCE role (CreateUser reference).
func workMailUserCheck(input map[string]any) error {
	if _, ok := input["Password"]; ok {
		return Failure("InvalidParameterException", "Password is not supported: the simulator never stores a password.")
	}
	if id, ok := input["IdentityProviderUserId"].(string); ok && id != "" {
		return Failure("InvalidParameterException", "IdentityProviderUserId is not supported: no IAM Identity Center configuration exists in the simulator.")
	}
	if role, _ := input["Role"].(string); role == "SYSTEM_USER" || role == "RESOURCE" {
		return Failure("InvalidParameterException", "The SYSTEM_USER and RESOURCE roles cannot be passed in this request.")
	}
	return workMailText(input, append([]string{"Name", "UserId", "EntityId", "Email"}, workMailUserMembers...)...)
}

// workMailScope authorizes the operation on the organization ARN formed from
// the request, then reads the organization inside the transaction and
// requires it to be Active.
func (q *request) workMailScope() (string, error) {
	org, _ := q.input["OrganizationId"].(string)
	arn := q.formatARN(q.b.spec.resource("organization"), org, org, nil)
	return org, q.authorize(arn)
}

func workMailOrganizationRow(tx *sql.Tx, region, org string) (row, error) {
	found, err := findIdentity(tx, "workmail", region, "organization", "", org)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, Failure("OrganizationNotFoundException", "The organization "+org+" does not exist in this Region.")
	}
	if err != nil {
		return row{}, err
	}
	if found.Document["State"] != "Active" {
		return row{}, Failure("OrganizationStateException", fmt.Sprintf("The organization %s is in state %v, not Active.", org, found.Document["State"]))
	}
	return found, nil
}

// workMailFindUser resolves a user of the organization by its UserId, its
// user name or its email address. DeleteUser documents only the first two,
// but only an enabled user has an address and DeleteUser refuses enabled
// users, so the address form can never select a user to delete.
func workMailFindUser(tx *sql.Tx, region, org, identifier string) (row, error) {
	users, err := list(tx, "workmail", region, "user", org)
	if err != nil {
		return row{}, err
	}
	for _, match := range []func(row) bool{
		func(u row) bool { return u.ID == identifier },
		func(u row) bool { return u.Name == identifier },
		func(u row) bool {
			email, ok := u.Document["Email"].(string)
			return ok && strings.EqualFold(email, identifier)
		},
	} {
		for _, u := range users {
			if match(u) {
				return u, nil
			}
		}
	}
	return row{}, Failure("EntityNotFoundException", "The user "+identifier+" does not exist in the organization "+org+".")
}

func (q *request) workMailProject(value map[string]any) map[string]any {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	// Every bound operation has an output structure, so the projection is
	// always a map (empty for the operations that return no members).
	projected, _ := enc.project(q.b.model.Operations[q.op.Name].Output, value, 0)
	out, _ := projected.(map[string]any)
	return out
}

func (q *request) workMailStamp() string { return q.now().Format(time.RFC3339Nano) }

// workMailUser runs the user and mailbox operations.
func workMailUser(q *request) (map[string]any, error) {
	org, err := q.workMailScope()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		organization, err := workMailOrganizationRow(tx, q.region, org)
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "CreateUser":
			out, err = q.workMailCreateUser(tx, organization)
		case "ListUsers":
			out, err = q.workMailListUsers(tx, org)
		default:
			out, err = q.workMailChangeUser(tx, organization)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.workMailProject(out), nil
}

func (q *request) workMailCreateUser(tx *sql.Tx, organization row) (map[string]any, error) {
	users, err := list(tx, "workmail", q.region, "user", organization.ID)
	if err != nil {
		return nil, err
	}
	name, _ := q.input["Name"].(string)
	for _, u := range users {
		if u.Name == name {
			return nil, Failure("NameAvailabilityException", "The name "+name+" is already used in the organization "+organization.ID+".")
		}
	}
	if len(users) >= workMailUserLimit {
		return nil, &fault{kind: "limit", code: "InvalidParameterException", message: fmt.Sprintf("The organization %s already holds %d users, the default quota.", organization.ID, workMailUserLimit)}
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	document := map[string]any{"UserId": id, "Name": name, "State": "DISABLED", "UserRole": "USER", "MailboxQuota": int64(workMailMaxQuota)}
	if role, ok := q.input["Role"].(string); ok {
		document["UserRole"] = role
	}
	for _, member := range append([]string{"HiddenFromGlobalAddressList"}, workMailUserMembers...) {
		if value, ok := q.input[member]; ok {
			document[member] = value
		}
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return nil, err
	}
	r := row{Service: "workmail", Region: q.region, Kind: "user", Parent: organization.ID, ID: id, Name: name,
		ARN: organization.ARN + "/user/" + id, Document: document, Tags: map[string]string{}, Seq: seq}
	if err := insertRow(tx, r); err != nil {
		return nil, err
	}
	return map[string]any{"UserId": id}, nil
}

// workMailListUsers lists the organization's users in creation order. A token
// carries the last listed sequence number and is bound to the organization,
// Region and filters of the request that issued it.
func (q *request) workMailListUsers(tx *sql.Tx, org string) (map[string]any, error) {
	filters, _ := q.input["Filters"].(map[string]any)
	scope := fingerprint(map[string]any{"org": org, "filters": filters})
	after := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, Failure("InvalidParameterException", "The NextToken is not valid for this request.")
		}
	}
	limit := workMailUsersPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	users, err := list(tx, "workmail", q.region, "user", org)
	if err != nil {
		return nil, err
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Seq < users[j].Seq })
	page := []any{}
	last, more := int64(0), false
	for _, u := range users {
		if u.Seq <= after || !workMailUserMatches(u.Document, filters) {
			continue
		}
		if len(page) == limit {
			more = true
			break
		}
		summary := map[string]any{"Id": u.ID}
		for _, member := range []string{"Email", "Name", "DisplayName", "State", "UserRole", "EnabledDate", "DisabledDate"} {
			if value, ok := u.Document[member]; ok {
				summary[member] = value
			}
		}
		page = append(page, summary)
		last = u.Seq
	}
	out := map[string]any{"Users": page}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
	return out, nil
}

// workMailUserMatches applies the ListUsers filters: each prefix filter keeps
// the users whose member starts with it (case-sensitive), State keeps the
// users in that state, and the filters combine with AND. No user has an IAM
// Identity Center ID, so that filter keeps none.
func workMailUserMatches(document map[string]any, filters map[string]any) bool {
	for filter, member := range map[string]string{"UsernamePrefix": "Name", "DisplayNamePrefix": "DisplayName", "PrimaryEmailPrefix": "Email", "IdentityProviderUserIdPrefix": "IdentityProviderUserId"} {
		prefix, ok := filters[filter].(string)
		if !ok {
			continue
		}
		value, present := document[member].(string)
		if !present || !strings.HasPrefix(value, prefix) {
			return false
		}
	}
	if state, ok := filters["State"].(string); ok && document["State"] != state {
		return false
	}
	return true
}

// workMailChangeUser runs the operations on one existing user.
func (q *request) workMailChangeUser(tx *sql.Tx, organization row) (map[string]any, error) {
	identifier, _ := q.input["UserId"].(string)
	if q.op.Name == "RegisterToWorkMail" || q.op.Name == "DeregisterFromWorkMail" {
		identifier, _ = q.input["EntityId"].(string)
	}
	user, err := workMailFindUser(tx, q.region, organization.ID, identifier)
	if err != nil {
		if q.op.Name == "DeleteUser" {
			// DeleteUser declares no EntityNotFoundException: deleting a
			// user that is not there changes nothing.
			if f, ok := err.(*fault); ok && f.code == "EntityNotFoundException" {
				return map[string]any{}, nil
			}
		}
		return nil, err
	}
	state := user.Document["State"]
	switch q.op.Name {
	case "DescribeUser":
		// The projection keeps the DescribeUser members: MailboxQuota stays
		// internal and is read through GetMailboxDetails.
		return user.Document, nil
	case "GetMailboxDetails":
		if state != "ENABLED" {
			return nil, Failure("EntityNotFoundException", "The user "+identifier+" has no mailbox: it is not registered to WorkMail.")
		}
		return map[string]any{"MailboxQuota": user.Document["MailboxQuota"], "MailboxSize": 0.0}, nil
	case "UpdateMailboxQuota":
		if state != "ENABLED" {
			return nil, Failure("EntityStateException", "The user "+identifier+" has no mailbox: it is not registered to WorkMail.")
		}
		quota, _ := q.input["MailboxQuota"].(int64)
		if quota > workMailMaxQuota {
			return nil, Failure("InvalidParameterException", fmt.Sprintf("MailboxQuota must be at most %d MB, the 50 GB mailbox size quota.", workMailMaxQuota))
		}
		user.Document["MailboxQuota"] = quota
	case "UpdateUser":
		if role, ok := q.input["Role"].(string); ok {
			user.Document["UserRole"] = role
		}
		for _, member := range append([]string{"HiddenFromGlobalAddressList"}, workMailUserMembers...) {
			if value, ok := q.input[member]; ok {
				user.Document[member] = value
			}
		}
	case "RegisterToWorkMail":
		if state == "ENABLED" {
			return nil, Failure("EntityAlreadyRegisteredException", "The user "+identifier+" is already registered to WorkMail; nothing changed.")
		}
		email, _ := q.input["Email"].(string)
		domain := email[strings.LastIndex(email, "@")+1:]
		if !strings.EqualFold(domain, fmt.Sprint(organization.Document["DefaultMailDomain"])) {
			return nil, Failure("MailDomainNotFoundException", "The mail domain "+domain+" is not a domain of the organization "+organization.ID+".")
		}
		others, err := list(tx, "workmail", q.region, "user", organization.ID)
		if err != nil {
			return nil, err
		}
		for _, other := range others {
			if held, ok := other.Document["Email"].(string); ok && other.ID != user.ID && strings.EqualFold(held, email) {
				return nil, Failure("EmailAddressInUseException", "The email address "+email+" is already used by another user.")
			}
		}
		now := q.workMailStamp()
		user.Document["State"], user.Document["Email"] = "ENABLED", email
		user.Document["EnabledDate"], user.Document["MailboxProvisionedDate"] = now, now
		delete(user.Document, "DisabledDate")
		delete(user.Document, "MailboxDeprovisionedDate")
	case "DeregisterFromWorkMail":
		if state != "ENABLED" {
			return nil, Failure("EntityStateException", "The user "+identifier+" is not registered to WorkMail.")
		}
		now := q.workMailStamp()
		user.Document["State"] = "DISABLED"
		user.Document["DisabledDate"], user.Document["MailboxDeprovisionedDate"] = now, now
		delete(user.Document, "Email")
	case "DeleteUser":
		if state != "DISABLED" {
			return nil, Failure("EntityStateException", "The user "+identifier+" must be DISABLED before it is deleted.")
		}
		return map[string]any{}, deleteRow(tx, user)
	}
	return map[string]any{}, updateRow(tx, user)
}
