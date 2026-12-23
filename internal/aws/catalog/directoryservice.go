package catalog

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	directoryModel     = "ds"
	directoryDataModel = "ds-data"
	// trustIterations is the PBKDF2-HMAC-SHA256 work factor of a trust password.
	trustIterations = 600000
)

// directoryService records AWS Managed Microsoft AD directories and the trusts
// between them. No domain controller runs: directoryServiceData keeps the
// accounts of a directory, and nothing answers LDAP, Kerberos, DNS or SMB.
var directoryService = &Service{
	Model: directoryModel, Title: "AWS Directory Service", IAMPrefix: "ds", Issues: []int{254}, Preflight: (*request).directoryPreflight,
	Resources: []*Resource{
		{Kind: "directory", Shape: "DirectoryDescription", ARN: "arn:{partition}:ds:{region}:{account}:directory/{id}",
			ID: "hex:10:d-", IDMember: "DirectoryId", NameMember: "Name", IdentityOnly: true, Limit: 20, TagOnCreate: "AddTagsToResource",
			Beside: []string{"DataAccessStatus", "DomainSID"}, InitDocument: newDomain,
			Generate: map[string]any{"Alias": "$id", "Edition": "Enterprise", "NetworkType": "IPv4", "Type": "MicrosoftAD", "SsoEnabled": false,
				"LaunchTime": "$now", "StageLastUpdatedDateTime": "$now", "DataAccessStatus": "Disabled", "RegionsInfo": map[string]any{"PrimaryRegion": "$region"},
				"Stage":       "Active",
				"StageReason": "The simulator keeps this directory's accounts and trusts as records. No domain controller runs, and LDAP, Kerberos, DNS and SMB are not served."}},
		// The remote domain is the last part of the ARN, so a directory cannot
		// hold two trusts with one domain.
		{Kind: "trust", Shape: "Trust", ARN: "arn:{partition}:ds:{region}:{account}:directory/{member:DirectoryId}/trust/{lower:RemoteDomainName}",
			ID: "hex:10:t-", IDMember: "TrustId", NameMember: "RemoteDomainName", IdentityOnly: true, RefIDs: map[string]string{"DirectoryId": "directory"}, CheckRef: trustingDomain,
			Beside: []string{"Domain", "NetBIOS", "Verifier"}, Aliases: map[string]string{"TrustPassword": "Verifier"},
			Generate: map[string]any{"TrustType": "Forest", "SelectiveAuth": "Disabled", "TrustState": "Created",
				"CreatedDateTime": "$now", "LastUpdatedDateTime": "$now", "StateLastUpdatedDateTime": "$now"}},
	},
	Ops: directoryOps([]Op{
		{Name: "CreateMicrosoftAD", Kind: Create, Resource: "directory", Accept: []string{"Password"}, Check: checkMicrosoftAD, Record: (*request).foundDirectory,
			AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "DescribeDirectories", Kind: List, Resource: "directory", Names: "DirectoryIds", ListRequiresWildcard: true},
		{Name: "DeleteDirectory", Kind: Delete, Resource: "directory", Lookup: "DirectoryId", Record: (*request).emptyDirectory},
		// executeKind as the handler keeps the console's detail view on the
		// directory's description, which this answer is not.
		{Name: "DescribeDirectoryDataAccess", Kind: Read, Resource: "directory", Lookup: "DirectoryId", Handle: (*request).executeKind},
		{Name: "EnableDirectoryDataAccess", Kind: Update, Resource: "directory", Lookup: "DirectoryId", Set: map[string]any{"DataAccessStatus": "Enabled"}, CheckUpdate: dataAccessChanges},
		{Name: "DisableDirectoryDataAccess", Kind: Update, Resource: "directory", Lookup: "DirectoryId", Set: map[string]any{"DataAccessStatus": "Disabled"}, CheckUpdate: dataAccessChanges},
		{Name: "CreateAlias", Kind: Update, Resource: "directory", Lookup: "DirectoryId", Fields: []string{"Alias"}, Check: checkAlias, CheckUpdate: firstAlias, Record: (*request).reserveAlias},
		{Name: "ResetUserPassword", Kind: Native, Handle: (*request).resetUserPassword},
		{Name: "AddTagsToResource", Kind: Tag, Lookup: "ResourceId"},
		{Name: "RemoveTagsFromResource", Kind: Untag, Lookup: "ResourceId"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceId"},
		{Name: "CreateTrust", Kind: Create, Resource: "trust", Record: (*request).pairTrust},
		{Name: "DescribeTrusts", Kind: List, Resource: "trust", Names: "TrustIds", Filters: map[string]string{"DirectoryId": "DirectoryId"}, ListRequiresWildcard: true},
		{Name: "VerifyTrust", Kind: Update, Resource: "trust", Lookup: "TrustId", Touch: []string{"LastUpdatedDateTime", "StateLastUpdatedDateTime"}, Record: (*request).verifyTrust},
		{Name: "DeleteTrust", Kind: Delete, Resource: "trust", Lookup: "TrustId", Accept: []string{"DeleteAssociatedConditionalForwarder"}, Check: keepsForwarder},
	}),
	Bounds: []string{
		"A directory is a local record of an AWS Managed Microsoft AD. No domain controller, network interface, security group or DNS server is created, and LDAP, Kerberos, DNS, SMB, domain join, sign-in and the access URL are not served. DescribeDirectories says so in StageReason and leaves out DnsIpAddrs, SecurityGroupId, AccessUrl, OsVersion and DesiredNumberOfDomainControllers. The directory is Active as soon as it is created and gone as soon as it is deleted.",
		"CreateMicrosoftAD checks in native EC2 that the two subnets exist, belong to VpcId and are in different Availability Zones; it does not evaluate the caller's EC2 permissions, and EC2 does not know that a directory uses them. Edition is Enterprise or Standard and NetworkType IPv4. A Region holds 20 directories. Simple AD, AD Connector, shared and hybrid directories, snapshots, further Regions, domain controllers, RADIUS, LDAPS, conditional forwarders, log forwarding and settings are not served.",
		"The administrator's password and the passwords of ResetUserPassword are checked against the default domain policy (length, three of four character classes, not the account name) and then dropped: they are neither stored nor returned, and no operation signs a user in. The built-in and AWS Delegated groups are not created; the Admin user is.",
		"A trust is a record in one directory. CreateTrust keeps a salted PBKDF2-HMAC-SHA256 digest of the trust password, never the password. VerifyTrust answers Verified only when a directory of this simulator, in any Region, has the remote domain name and holds the complementary trust with the same type and password, and the two NetBIOS names differ; otherwise the state is VerifyFailed with the reason in TrustStateReason. This is the simulator's own check of two records: no Kerberos or LDAP traffic is exchanged, a domain outside the simulator never verifies, and the state is not evaluated again until the next VerifyTrust. AWS cannot verify an incoming trust, so VerifyTrust refuses One-Way: Incoming.",
		"Conditional forwarder addresses are refused because no DNS query is sent. A directory holds one trust for each remote domain. UpdateTrust is not served: delete and create the trust.",
		"A directory takes one alias. It stays reserved in every Region after the directory is deleted, because AWS never releases an alias.",
		"Amazon WorkSpaces and other services of the simulator do not use these directories.",
	},
}

// directoryOps authorizes every operation of the two services that names a
// resource on the ARN of its directory.
func directoryOps(ops []Op) []Op {
	for i := range ops {
		if ops[i].AuthorizeResource == nil && !ops[i].ListRequiresWildcard {
			ops[i].AuthorizeResource = directoryOf
		}
	}
	return ops
}

// directoryOf cuts the stored ARN of a trust or an account down to its
// directory, the only resource type of ds and ds-data in the service
// authorization reference.
func directoryOf(_ *request, own string) string {
	parts := strings.SplitN(own, "/", 3)
	return strings.Join(parts[:min(2, len(parts))], "/")
}

func (q *request) directoryARN(id string) string {
	return "arn:aws:ds:" + q.region + ":" + q.e.cfg.Account + ":directory/" + id
}

// directoryRow reads a directory for a request that is already authorized.
func (q *request) directoryRow(id string) (row, error) {
	r, err := findIdentity(q.e.store.db, directoryModel, q.region, "directory", "", id)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", code: "EntityDoesNotExistException", message: "The directory " + id + " does not exist."}
	}
	return r, err
}

// directoryPreflight gives the shared engine what this API leaves to the
// service: tag operations name a directory by its ID, Limit 0 is the
// operation's own page size, an empty list of identifiers is an error, and a
// trust password must be gone before anything is stored.
func (q *request) directoryPreflight() error {
	if id, ok := q.input["ResourceId"].(string); ok {
		q.input["ResourceId"] = q.directoryARN(id)
	}
	if q.input["Limit"] == int64(0) {
		delete(q.input, "Limit")
	}
	for _, member := range []string{"DirectoryIds", "TrustIds"} {
		if ids, ok := q.input[member].([]any); ok && len(ids) == 0 {
			return invalid("%s must not be an empty list.", member)
		}
	}
	id, named := q.input["DirectoryId"].(string)
	switch {
	case q.op.Name == "DescribeTrusts" && named:
		if err := q.authorizeAction("ds:DescribeTrusts", "*"); err != nil {
			return err
		}
		_, err := q.directoryRow(id)
		return err
	case q.op.Name == "CreateTrust":
		return q.sealTrustPassword(id)
	}
	return nil
}

func checkMicrosoftAD(input map[string]any) error {
	if edition := input["Edition"]; edition == "Hybrid" {
		return invalid("Edition Hybrid belongs to CreateHybridAD; use Enterprise or Standard.")
	}
	if network, ok := input["NetworkType"]; ok && network != "IPv4" {
		return Failure("UnsupportedOperationException", "The simulator serves NetworkType IPv4 only.")
	}
	if subnets, _ := lookupPath(input, "VpcSettings.SubnetIds").([]any); len(subnets) != 2 {
		return invalid("VpcSettings.SubnetIds must name two subnets.")
	}
	if problem := passwordProblem(dataText(input["Password"]), "admin", 8, 64); problem != "" {
		return invalid("Password %s.", problem)
	}
	return nil
}

// passwordProblem names the rule of the default domain password policy that a
// password breaks, or "". It never repeats the password.
func passwordProblem(password, account string, shortest, longest int) string {
	if n := utf8.RuneCountInString(password); n < shortest || n > longest {
		return fmt.Sprintf("must have %d to %d characters", shortest, longest)
	}
	var lower, upper, digit, symbol int
	for _, c := range password {
		switch {
		case unicode.IsLower(c):
			lower = 1
		case unicode.IsUpper(c):
			upper = 1
		case unicode.IsDigit(c):
			digit = 1
		case !unicode.IsSpace(c) && !unicode.IsLetter(c):
			symbol = 1
		}
	}
	if lower+upper+digit+symbol < 3 {
		return "must have characters of three of these classes: lowercase letters, uppercase letters, digits, symbols"
	}
	if len(account) > 2 && strings.Contains(strings.ToLower(password), strings.ToLower(account)) {
		return "must not contain the account name"
	}
	return ""
}

// newDomain gives a directory its NetBIOS name and the security identifier
// that the SIDs of its accounts start with.
func newDomain(document map[string]any) {
	if document["ShortName"] == nil {
		label, _, _ := strings.Cut(dataText(document["Name"]), ".")
		document["ShortName"] = strings.ToUpper(label)
	}
	var b [12]byte
	_, _ = rand.Read(b[:]) // crypto/rand never returns an error.
	document["DomainSID"] = fmt.Sprintf("S-1-5-21-%d-%d-%d", binary.BigEndian.Uint32(b[:4]), binary.BigEndian.Uint32(b[4:8]), binary.BigEndian.Uint32(b[8:]))
}

// foundDirectory places a new directory in its subnets and creates its Admin.
func (q *request) foundDirectory(tx *sql.Tx, r *row) error {
	if q.e.cfg.WorkSpacesReferences == nil {
		return invalid("The native EC2 store that the directory's subnets are checked against is not connected.")
	}
	settings, _ := r.Document["VpcSettings"].(map[string]any)
	vpc, ids, zones := settings["VpcId"], refValues(settings, "SubnetIds[]"), []any{}
	network, err := q.e.cfg.WorkSpacesReferences(q.ctx, tx, q.region, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		i := slices.IndexFunc(network.Subnets, func(s WorkSpacesSubnet) bool { return s.ID == id && s.VPCID == vpc })
		if i < 0 {
			return invalid("The subnet %s does not exist in the VPC %s.", id, vpc)
		}
		if zone := network.Subnets[i].AvailabilityZone; !slices.Contains(zones, any(zone)) {
			zones = append(zones, zone)
		}
	}
	if len(zones) != 2 {
		return invalid("The two subnets must be in different Availability Zones.")
	}
	r.Document["VpcSettings"] = map[string]any{"VpcId": vpc, "SubnetIds": settings["SubnetIds"], "AvailabilityZones": zones}
	admin := row{Service: directoryDataModel, Region: r.Region, Kind: "user", Parent: r.ID, Name: "Admin", ARN: accountARN(r.ARN, "Admin"), Tags: map[string]string{},
		Document: map[string]any{"DirectoryId": r.ID, "Realm": r.Name, "SAMAccountName": "Admin", "Enabled": true}}
	if err := identifyAccount(tx, *r, &admin); err != nil {
		return err
	}
	return insertRow(tx, admin)
}

// emptyDirectory deletes everything whose stored ARN lies below the
// directory's: its trusts, users, groups and memberships.
func (q *request) emptyDirectory(tx *sql.Tx, r *row) error {
	below := r.ARN + "/"
	_, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service IN (?,?) AND substr(arn,1,length(?))=?", directoryModel, directoryDataModel, below, below)
	return err
}

func dataAccessChanges(_ querier, previous, next row) error {
	if status := next.Document["DataAccessStatus"]; previous.Document["DataAccessStatus"] == status {
		return Failure("DirectoryInDesiredStateException", fmt.Sprintf("Directory data access is already %s.", status))
	}
	return nil
}

// aliasName is the official pattern without the lookahead, which checkAlias
// writes out.
var aliasName = regexp.MustCompile(`^[0-9A-Za-z]+(-*[0-9A-Za-z])*$`)

func checkAlias(input map[string]any) error {
	if alias := dataText(input["Alias"]); !aliasName.MatchString(alias) || strings.HasPrefix(strings.ToLower(alias), "d-") {
		return invalid("Alias must have letters, digits and inner hyphens, and must not start with d-.")
	}
	return nil
}

func firstAlias(_ querier, previous, _ row) error {
	if alias := previous.Document["Alias"]; alias != previous.ID {
		return Failure("EntityAlreadyExistsException", fmt.Sprintf("The directory already has the alias %s.", alias))
	}
	return nil
}

// reserveAlias stores the alias as a row of its own that nothing deletes. Its
// ARN is unique, so no other directory can take the alias, even later.
func (q *request) reserveAlias(tx *sql.Tx, r *row) error {
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	alias := strings.ToLower(dataText(r.Document["Alias"]))
	return insertRow(tx, row{Service: directoryModel, Region: globalScope, Kind: "alias", ID: alias, Name: alias, ARN: "arn:aws:ds::" + q.e.cfg.Account + ":alias/" + alias,
		Tags: map[string]string{}, Document: map[string]any{"DirectoryId": r.ID}, Seq: seq})
}

// resetUserPassword enables the user, as the API reference documents. The
// password is checked and dropped.
func (q *request) resetUserPassword() (map[string]any, error) {
	id, name := dataText(q.input["DirectoryId"]), dataText(q.input["UserName"])
	if err := q.authorize(q.directoryARN(id)); err != nil {
		return nil, err
	}
	directory, err := q.directoryRow(id)
	if err != nil {
		return nil, err
	}
	if problem := passwordProblem(dataText(q.input["NewPassword"]), name, 7, 127); problem != "" {
		return nil, Failure("InvalidPasswordException", "NewPassword "+problem+".")
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		user, err := findARN(tx, directoryDataModel, accountARN(directory.ARN, name))
		if errors.Is(err, sql.ErrNoRows) || err == nil && user.Kind != "user" {
			return &fault{kind: "notfound", code: "UserDoesNotExistException", message: "The directory has no user " + name + "."}
		}
		if err != nil {
			return err
		}
		user.Document["Enabled"] = true
		return updateRow(tx, user)
	})
}

// trustingDomain copies the names of the directory, which never change, into
// its trust.
func trustingDomain(_, _ string, trust map[string]any, directory row) error {
	trust["Domain"], trust["NetBIOS"] = strings.ToLower(directory.Name), strings.ToUpper(dataText(directory.Document["ShortName"]))
	if strings.EqualFold(dataText(trust["RemoteDomainName"]), directory.Name) {
		return invalid("RemoteDomainName must be another domain than the directory's own.")
	}
	return nil
}

// trustsBetween reads the trusts that directories of any Region hold between
// two domains, from either side.
func trustsBetween(db querier, a, b string) ([]row, error) {
	a, b = strings.ToLower(a), strings.ToLower(b)
	rows, err := listWhere(db, "service=? AND kind='trust' AND name IN (?,?)", directoryModel, a, b)
	return slices.DeleteFunc(rows, func(r row) bool {
		return !(r.Name == a && r.Document["Domain"] == b || r.Name == b && r.Document["Domain"] == a)
	}), err
}

// trustVerifier is all a trust keeps of its password. The trusts between two
// domains share a random salt, so VerifyTrust can compare their digests.
func trustVerifier(password, salt string) (string, error) {
	digest, err := pbkdf2.Key(sha256.New, password, []byte(salt), trustIterations, 32)
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", trustIterations, salt, base64.RawStdEncoding.EncodeToString(digest)), err
}

func trustSalt(trust row) string {
	parts := strings.Split(dataText(trust.Document["Verifier"]), "$")
	return parts[min(2, len(parts)-1)]
}

// sealTrustPassword replaces the password in the request with its verifier,
// before any transaction is open and after the caller was authorized.
func (q *request) sealTrustPassword(id string) error {
	if err := q.authorize(q.directoryARN(id)); err != nil {
		return err
	}
	directory, err := q.directoryRow(id)
	if err != nil {
		return err
	}
	password, remote := dataText(q.input["TrustPassword"]), strings.TrimSuffix(dataText(q.input["RemoteDomainName"]), ".")
	if strings.ContainsFunc(password, func(c rune) bool { return (c < ' ' || c > '~') && !unicode.IsLetter(c) && !unicode.IsDigit(c) }) {
		return invalid("TrustPassword may have letters, digits, punctuation and spaces.")
	}
	between, err := trustsBetween(q.e.store.db, directory.Name, remote)
	if err != nil {
		return err
	}
	salt := rand.Text()
	if len(between) > 0 {
		salt = trustSalt(between[0])
	}
	q.input["RemoteDomainName"] = remote
	q.input["TrustPassword"], err = trustVerifier(password, salt)
	return err
}

// pairTrust refuses a digest that a trust created meanwhile between the same
// domains, with another salt, could not be compared with.
func (q *request) pairTrust(tx *sql.Tx, r *row) error {
	r.Name = strings.ToLower(r.Name)
	between, err := trustsBetween(tx, dataText(r.Document["Domain"]), r.Name)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(between, func(other row) bool { return trustSalt(other) != trustSalt(*r) }) {
		return Failure("ClientException", "Another trust between these domains was created at the same time. Send the request again.")
	}
	return nil
}

// complementary maps the direction of a trust that can be verified to the
// direction its other side must have.
var complementary = map[string]string{"One-Way: Outgoing": "One-Way: Incoming", "Two-Way": "Two-Way"}

func (q *request) verifyTrust(tx *sql.Tx, r *row) error {
	if complementary[dataText(r.Document["TrustDirection"])] == "" {
		return Failure("UnsupportedOperationException", "An incoming trust cannot be verified. Verify the outgoing trust of the other domain.")
	}
	between, err := trustsBetween(tx, dataText(r.Document["Domain"]), r.Name)
	if err != nil {
		return err
	}
	state, reason := "VerifyFailed", "The specified domain name does not exist or could not be contacted: no directory of the simulator with this domain name has a trust with this directory."
	for _, other := range between {
		if other.Document["Domain"] != r.Name {
			continue
		}
		if reason = trustMismatch(r.Document, other.Document); reason == "" {
			state, reason = "Verified", "Two directories of the simulator hold complementary trusts with the same trust password. No Kerberos or LDAP traffic was exchanged."
			break
		}
	}
	r.Document["TrustState"], r.Document["TrustStateReason"] = state, reason
	return nil
}

// trustMismatch says why two trust records do not form one trust, or "".
func trustMismatch(own, other map[string]any) string {
	switch {
	case own["NetBIOS"] == other["NetBIOS"]:
		return fmt.Sprintf("The operation could not be performed on this domain: both domains have the NetBIOS name %s.", own["NetBIOS"])
	case complementary[dataText(own["TrustDirection"])] != other["TrustDirection"]:
		return fmt.Sprintf("The other side's trust is %s, which does not complement %s.", other["TrustDirection"], own["TrustDirection"])
	case own["TrustType"] != other["TrustType"]:
		return fmt.Sprintf("The other side's trust has the type %s, not %s.", other["TrustType"], own["TrustType"])
	case own["Verifier"] != other["Verifier"]:
		return "Access is denied: the two sides have different trust passwords."
	}
	return ""
}

func keepsForwarder(input map[string]any) error {
	if input["DeleteAssociatedConditionalForwarder"] == true {
		return Failure("UnsupportedOperationException", "The simulator has no conditional forwarders to delete.")
	}
	return nil
}
