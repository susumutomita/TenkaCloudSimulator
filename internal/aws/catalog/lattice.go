package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
)

// Amazon VPC Lattice associations. A service network service association and
// a service network VPC association are rows of the catalog store whose
// parent is the service network and whose name is the associated service ID
// or VPC ID, so one indexed lookup answers "is this pair associated".
const (
	latticeModel              = "vpc-lattice"
	latticeServiceAssociation = "serviceAssociation"
	latticeVpcAssociation     = "vpcAssociation"
	// The documented default quotas "Service associations per service network"
	// and "VPC associations per service network" (Quotas for Amazon VPC Lattice).
	latticeAssociationsPerNetwork = 500
	// latticeAuthPolicyKey is the stored member that holds the auth policy of a
	// service network or service. It is not a member of any official shape, so
	// no response carries it.
	latticeAuthPolicyKey = "simulatorAuthPolicy"
	latticePageSize      = 100
)

// latticeTypes names each resource kind as its ARN does. The pinned model
// does not enumerate the resourceType values of its exceptions.
var latticeTypes = map[string]string{
	"serviceNetwork": "servicenetwork", "service": "service", "listener": "listener", "targetGroup": "targetgroup",
	latticeServiceAssociation: "servicenetworkserviceassociation", latticeVpcAssociation: "servicenetworkvpcassociation",
	"resourceConfiguration": "resourceconfiguration",
}

var latticeIDs = map[string]string{latticeServiceAssociation: "alnum:17:snsa-", latticeVpcAssociation: "alnum:17:snva-"}

func latticeMissing(kind, identifier string) *fault {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The " + latticeTypes[kind] + " " + identifier + " does not exist.",
		fields: map[string]any{"resourceId": identifier, "resourceType": latticeTypes[kind]}}
}

func latticeConflict(kind, identifier, message string) *fault {
	return &fault{kind: "conflict", code: "ConflictException", message: message,
		fields: map[string]any{"resourceId": identifier, "resourceType": latticeTypes[kind]}}
}

// latticeCheckListener checks the target group of a new listener's forward
// action and then its port. The request path selects a listener by service and
// port. Check the effective port in the creation transaction, after defaults
// and client-token replay.
func latticeCheckListener(tx querier, r row) error {
	if err := latticeCheckForward(tx, r); err != nil {
		return err
	}
	listeners, err := list(tx, latticeModel, r.Region, r.Kind, r.Parent)
	if err != nil {
		return err
	}
	port, ok := Number(r.Document["port"])
	if !ok {
		return Failure("ValidationException", "The listener needs a port.")
	}
	for _, listener := range listeners {
		if n, ok := Number(listener.Document["port"]); ok && n == port {
			return latticeConflict("listener", listener.ID, "A listener is already using this port on the service.")
		}
	}
	return nil
}

// latticeARN returns the ARN an identifier names: the ARN itself, or the ARN
// of that ID in the request's Region and the simulator account.
func (q *request) latticeARN(kind, identifier string) string {
	if strings.HasPrefix(identifier, "arn:") {
		return identifier
	}
	return "arn:aws:vpc-lattice:" + q.region + ":" + q.e.cfg.Account + ":" + latticeTypes[kind] + "/" + identifier
}

// latticeRow loads the row of one kind that an ARN names in the request's
// Region. An ARN of another Region, account or kind is a missing resource.
func (q *request) latticeRow(db querier, kind, arn, identifier string) (row, error) {
	return latticeFind(db, q.region, kind, arn, identifier)
}

func latticeFind(db querier, region, kind, arn, identifier string) (row, error) {
	r, err := findARN(db, latticeModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != region) {
		return row{}, latticeMissing(kind, identifier)
	}
	return r, err
}

// latticeFault gives a failure of a generic operation the members the model
// marks required on ResourceNotFoundException, ConflictException and
// ServiceQuotaExceededException. Native handlers set them themselves.
func (q *request) latticeFault(err error) error {
	var f *fault
	if !errors.As(err, &f) || f.fields != nil {
		return err
	}
	identifier, kind := q.identifier(), q.op.Resource
	switch {
	case q.op.Kind == Tag || q.op.Kind == Untag || q.op.Kind == ListTags:
		identifier, _ = q.input[q.op.Lookup].(string)
		kind = ""
	case q.op.Kind == Create:
		identifier, _ = q.input["name"].(string)
	case q.op.Kind == Native:
		// A native failure without members of its own (the catalog budget, for
		// example) names the resource the request addressed.
		kind = latticeAssociationKind(q.op.Name)
		if strings.HasSuffix(q.op.Name, "Targets") {
			kind = "targetGroup"
		}
		for _, member := range []string{"serviceNetworkServiceAssociationIdentifier", "serviceNetworkVpcAssociationIdentifier", "resourceIdentifier", "serviceNetworkIdentifier", "targetGroupIdentifier"} {
			if value, ok := q.input[member].(string); ok {
				identifier = value
				break
			}
		}
		if strings.HasSuffix(q.op.Name, "AuthPolicy") {
			kind, _ = q.latticePolicyTarget(identifier)
		}
	}
	resourceType := latticeTypes[kind]
	if kind == "" {
		// A tagged ARN names its own type: service/<id>/listener/<id> is a listener.
		_, resource, _ := strings.Cut(identifier, ":"+q.e.cfg.Account+":")
		parts := strings.Split(resource, "/")
		resourceType = parts[0]
		if len(parts) == 4 {
			resourceType = parts[2]
		}
	}
	decorated := *f
	decorated.fields = map[string]any{"resourceId": identifier, "resourceType": resourceType}
	return &decorated
}

// latticeErrorMembers selects the members of a modeled exception. A
// validation failure reports the modeled reason; the quota code of a
// ServiceQuotaExceededException is not known to the simulator and is left out.
func latticeErrorMembers(shape *Shape, f *fault) map[string]any {
	out := map[string]any{}
	for name, value := range f.fields {
		if _, ok := shape.Members[name]; ok {
			out[name] = value
		}
	}
	if _, ok := shape.Members["reason"]; ok {
		out["reason"] = "other"
		if f.kind == "validation" && f.code == "" {
			out["reason"] = "fieldValidationFailed"
		}
	}
	if _, ok := shape.Members["serviceCode"]; ok {
		out["serviceCode"] = latticeModel
	}
	return out
}

// latticeNameRule applies the name pattern of the pinned model, which uses
// lookaheads the engine cannot compile: lowercase letters, digits and
// hyphens, no hyphen first, last or doubled, and not the ID prefix of the kind.
func latticeNameRule(prefix string, next func(map[string]any) error) func(map[string]any) error {
	return func(input map[string]any) error {
		name, _ := input["name"].(string)
		valid := name != "" && !strings.HasPrefix(name, "-") && !strings.HasSuffix(name, "-") && !strings.Contains(name, "--") &&
			(prefix == "" || !strings.HasPrefix(name, prefix))
		for _, c := range name {
			valid = valid && (c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-')
		}
		if !valid {
			return Failure("ValidationException", "The name must use a-z, 0-9 and hyphens, must not start or end with a hyphen or hold two hyphens in a row, and must not start with the identifier prefix of its resource type.")
		}
		if err := latticeText(input); err != nil {
			return err
		}
		if next != nil {
			return next(input)
		}
		return nil
	}
}

// latticeText refuses control characters in the free-text members a request
// stores and applies the documented tag rules, which the model states only
// in prose: no key that begins with aws:, and Unicode letters, digits, white
// space and _ . : / = + - @ in keys and values.
func latticeText(input map[string]any) error {
	for _, member := range []string{"clientToken", "customDomainName"} {
		text, _ := input[member].(string)
		if strings.IndexFunc(text, unicode.IsControl) >= 0 {
			return Failure("ValidationException", member+" must not contain control characters.")
		}
	}
	tags, _ := input["tags"].(map[string]any)
	for key, value := range tags {
		text, _ := value.(string)
		if strings.HasPrefix(key, "aws:") || !latticeTagText(key) || !latticeTagText(text) {
			return Failure("ValidationException", "Tag keys and values use Unicode letters, digits, white space and _ . : / = + - @, and a key must not begin with aws:.")
		}
	}
	return nil
}

func latticeTagText(text string) bool {
	for _, c := range text {
		if !(unicode.IsLetter(c) || unicode.IsDigit(c) || c == ' ' || !unicode.IsControl(c) && unicode.IsSpace(c) || strings.ContainsRune("_.:/=+-@", c)) {
			return false
		}
	}
	return true
}

// latticeDomainSuffix ends the local DNS name of every service of a Region.
// AWS assigns <name>-<id>.<hash>.vpc-lattice-svcs.<region>.on.aws; the
// simulator has no such zone and uses a name under the reserved invalid TLD.
func latticeDomainSuffix(region string) string {
	return ".vpc-lattice-svcs." + region + ".simulator.invalid"
}

func latticeDomain(name, id, region string) string {
	return name + "-" + strings.TrimPrefix(id, "svc-") + latticeDomainSuffix(region)
}

// latticeOutput adds the computed DNS entry to the service responses whose
// official shape has one, so services stored before the entry existed
// report it as well, and the services that forward to a target group to the
// target group responses.
func (q *request) latticeOutput(out map[string]any) error {
	if q.op.Resource == "targetGroup" {
		return q.latticeServiceArns(out)
	}
	if q.op.Resource != "service" {
		return nil
	}
	add := func(service map[string]any) {
		name, named := service["name"].(string)
		id, identified := service["id"].(string)
		if named && identified {
			service["dnsEntry"] = map[string]any{"domainName": latticeDomain(name, id, q.region)}
		}
	}
	if _, ok := q.b.model.shape(q.official.Output).Members["dnsEntry"]; ok {
		add(out)
	}
	items, _ := out["items"].([]any)
	for _, item := range items {
		if service, ok := item.(map[string]any); ok {
			add(service)
		}
	}
	return nil
}

// latticeNetworkInUse refuses DeleteServiceNetwork while an association
// names the network: "You can only delete the service network if there is no
// service or VPC associated with it."
func latticeNetworkInUse(_ *request, db querier, r row) error {
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind IN (?,?) AND parent=?",
		latticeModel, r.Region, latticeServiceAssociation, latticeVpcAssociation, r.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return latticeConflict("serviceNetwork", r.ID, "The service network "+r.ID+" still has service or VPC associations; delete them first.")
	}
	return nil
}

// latticeServiceInUse refuses DeleteService while the service is associated
// with a service network.
func latticeServiceInUse(_ *request, db querier, r row) error {
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND name=?",
		latticeModel, r.Region, latticeServiceAssociation, r.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return latticeConflict("service", r.ID, "The service "+r.ID+" is still associated with a service network; delete the association first.")
	}
	return nil
}

func (q *request) latticeProject(shape string, value map[string]any) (map[string]any, error) {
	if shape == "" {
		return map[string]any{}, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(shape, normalized, 0)
	if !ok {
		return nil, errors.New("VPC Lattice output is not representable")
	}
	return projected.(map[string]any), nil
}

// latticeAssociationView is the stored association with the DNS entry of its
// service, which is computed like the service's own.
func latticeAssociationView(r row) map[string]any {
	view := map[string]any{}
	for key, value := range r.Document {
		view[key] = value
	}
	if r.Kind == latticeServiceAssociation {
		name, _ := view["serviceName"].(string)
		id, _ := view["serviceId"].(string)
		view["dnsEntry"] = map[string]any{"domainName": latticeDomain(name, id, r.Region)}
	}
	return view
}

func latticeAssociationKind(operation string) string {
	if strings.Contains(operation, "VpcAssociation") {
		return latticeVpcAssociation
	}
	return latticeServiceAssociation
}

// latticeRecount stores how many associations of one kind a service network
// has, counted in the transaction that changed them.
func latticeRecount(tx *sql.Tx, network row, kind string) error {
	n, err := countKind(tx, latticeModel, network.Region, kind, network.ID)
	if err != nil {
		return err
	}
	member := "numberOfAssociatedServices"
	if kind == latticeVpcAssociation {
		member = "numberOfAssociatedVPCs"
	}
	network.Document[member] = n
	return updateRow(tx, network)
}

// latticeReplay returns the association a client token already created, or
// refuses the token for a different request.
func (q *request) latticeReplay(tx *sql.Tx, kind string) (row, bool, error) {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return row{}, false, nil
	}
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		latticeModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	if err != nil {
		return row{}, false, err
	}
	if previous != fingerprint(q.input, "clientToken") {
		return row{}, false, latticeConflict(kind, token, "The client token was already used with different parameters.")
	}
	existing, err := findARN(tx, latticeModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, latticeConflict(kind, token, "The association created with this client token no longer exists.")
	}
	return existing, err == nil, err
}

func (q *request) latticeRemember(tx *sql.Tx, arn string) error {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return &fault{kind: "limit", message: "The simulator client-token budget is exhausted.", fields: map[string]any{"resourceType": "clienttoken"}}
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		latticeModel, q.region, q.op.Name, token, fingerprint(q.input, "clientToken"), arn, q.now().Unix()))
}

// latticeAssociationCheck validates what only the request shows of an
// association: text, tags and the private DNS members, which belong to
// resource configurations and are not simulated.
func latticeAssociationCheck(input map[string]any) error {
	if _, sent := input["dnsOptions"]; sent {
		return Failure("ValidationException", "dnsOptions is not supported: the simulator has no resource configurations and provisions no private hosted zone.")
	}
	if enabled, _ := input["privateDnsEnabled"].(bool); enabled {
		return Failure("ValidationException", "privateDnsEnabled true is not supported: the simulator has no resource configurations and provisions no private hosted zone.")
	}
	if err := latticeSecurityGroups(input); err != nil {
		return err
	}
	return latticeText(input)
}

// latticeSecurityGroups refuses a security group list that names one group
// twice. The model does not say what AWS does with a repeated ID; the
// simulator neither stores the list as sent nor drops the repetition.
func latticeSecurityGroups(input map[string]any) error {
	groups, _ := input["securityGroupIds"].([]any)
	seen := map[string]bool{}
	for _, group := range groups {
		id, _ := group.(string)
		if seen[id] {
			return invalid("The security group %s is named more than once in securityGroupIds.", id)
		}
		seen[id] = true
	}
	return nil
}

// latticeAssociate implements CreateServiceNetworkServiceAssociation and
// CreateServiceNetworkVpcAssociation. Authorization uses only the ARNs the
// request names, before anything is read; existence, uniqueness and the
// quota are decided inside the writing transaction.
func latticeAssociate(q *request) (map[string]any, error) {
	kind := latticeAssociationKind(q.op.Name)
	networkID, _ := q.input["serviceNetworkIdentifier"].(string)
	networkARN := q.latticeARN("serviceNetwork", networkID)
	serviceID, _ := q.input["serviceIdentifier"].(string)
	serviceARN := q.latticeARN("service", serviceID)
	vpc, _ := q.input["vpcIdentifier"].(string)
	tags := map[string]string{}
	if raw, ok := q.input["tags"].(map[string]any); ok {
		for key, value := range raw {
			tags[key], _ = value.(string)
		}
	}
	if len(tags) > maxTagsPerResource {
		return nil, invalid("At most %d tags are supported per resource.", maxTagsPerResource)
	}
	id, err := newID(latticeIDs[kind], "")
	if err != nil {
		return nil, err
	}
	arn := q.latticeARN(kind, id)
	targets := []string{networkARN, arn}
	if kind == latticeServiceAssociation {
		targets = []string{networkARN, serviceARN, arn}
	}
	for _, target := range targets {
		if err := q.authorize(target); err != nil {
			return nil, err
		}
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("vpc-lattice:TagResource", arn); err != nil {
			return nil, err
		}
	}
	var created row
	err = q.commit(func(tx *sql.Tx) error {
		existing, replayed, err := q.latticeReplay(tx, kind)
		if err != nil || replayed {
			created = existing
			return err
		}
		network, err := q.latticeRow(tx, "serviceNetwork", networkARN, networkID)
		if err != nil {
			return err
		}
		now := q.now().Format(time.RFC3339Nano)
		document := map[string]any{"id": id, "arn": arn, "status": "ACTIVE", "createdBy": q.e.cfg.Account, "createdAt": now,
			"serviceNetworkId": network.ID, "serviceNetworkName": network.Name, "serviceNetworkArn": network.ARN}
		name := vpc
		if kind == latticeServiceAssociation {
			service, err := q.latticeRow(tx, "service", serviceARN, serviceID)
			if err != nil {
				return err
			}
			name = service.ID
			document["serviceId"], document["serviceName"], document["serviceArn"] = service.ID, service.Name, service.ARN
			if domain, ok := service.Document["customDomainName"]; ok {
				document["customDomainName"] = domain
			}
			if taken, err := nameTaken(tx, latticeModel, q.region, kind, network.ID, name); err != nil {
				return err
			} else if taken {
				return latticeConflict(kind, name, "The service "+name+" is already associated with the service network "+network.ID+".")
			}
		} else {
			document["vpcId"], document["lastUpdatedAt"] = vpc, now
			if groups, ok := q.input["securityGroupIds"]; ok {
				document["securityGroupIds"] = groups
			}
			if enabled, ok := q.input["privateDnsEnabled"]; ok {
				document["privateDnsEnabled"] = enabled
			}
			// "You can connect a VPC to only one service network through an association."
			var n int
			if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND name=?", latticeModel, q.region, kind, name).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return latticeConflict(kind, name, "The VPC "+name+" is already associated with a service network.")
			}
		}
		count, err := countKind(tx, latticeModel, q.region, kind, network.ID)
		if err != nil {
			return err
		}
		if count >= latticeAssociationsPerNetwork {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "The service network already has the maximum number of associations of this type.",
				fields: map[string]any{"resourceId": network.ID, "resourceType": latticeTypes[kind]}}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		created = row{Service: latticeModel, Region: q.region, Kind: kind, Parent: network.ID, ID: id, Name: name, ARN: arn, Document: document, Tags: tags, Seq: seq}
		if err := insertRow(tx, created); err != nil {
			return err
		}
		if err := latticeRecount(tx, network, kind); err != nil {
			return err
		}
		return q.latticeRemember(tx, arn)
	})
	if err != nil {
		return nil, err
	}
	return q.latticeProject(q.official.Output, latticeAssociationView(created))
}

// latticeAssociation implements the Get, Update and Delete operations of
// both association kinds. The association is named by its ID or ARN only.
func latticeAssociation(q *request) (map[string]any, error) {
	kind := latticeAssociationKind(q.op.Name)
	member := "serviceNetworkServiceAssociationIdentifier"
	if kind == latticeVpcAssociation {
		member = "serviceNetworkVpcAssociationIdentifier"
	}
	identifier, _ := q.input[member].(string)
	arn := q.latticeARN(kind, identifier)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if strings.HasPrefix(q.op.Name, "Get") {
		r, err := q.latticeRow(q.e.store.db, kind, arn, identifier)
		if err != nil {
			return nil, err
		}
		return q.latticeProject(q.official.Output, latticeAssociationView(r))
	}
	var changed row
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.latticeRow(tx, kind, arn, identifier)
		if err != nil {
			return err
		}
		changed = r
		if strings.HasPrefix(q.op.Name, "Update") {
			changed.Document["securityGroupIds"], changed.Document["lastUpdatedAt"] = q.input["securityGroupIds"], q.now().Format(time.RFC3339Nano)
			return updateRow(tx, changed)
		}
		if err := deleteRow(tx, r); err != nil {
			return err
		}
		network, err := findBy(tx, latticeModel, r.Region, "serviceNetwork", "", r.Parent, "id")
		if err != nil {
			return err
		}
		changed.Document["status"] = "DELETE_IN_PROGRESS"
		return latticeRecount(tx, network, kind)
	})
	if err != nil {
		return nil, err
	}
	return q.latticeProject(q.official.Output, latticeAssociationView(changed))
}

// latticeListID turns a list filter into the stored ID it selects. An ARN of
// another Region or account selects nothing.
func (q *request) latticeListID(kind, identifier string) string {
	if !strings.HasPrefix(identifier, "arn:") {
		return identifier
	}
	if id, ok := strings.CutPrefix(identifier, q.latticeARN(kind, "")); ok {
		return id
	}
	return "\x00"
}

// latticeAssociations implements both list operations. The API requires the
// service network or the other side of the association as a filter; both may
// be sent. Pages follow creation order.
func latticeAssociations(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	kind := latticeAssociationKind(q.op.Name)
	network, hasNetwork := q.input["serviceNetworkIdentifier"].(string)
	other, hasOther := q.input["serviceIdentifier"].(string)
	otherKind := "service"
	if kind == latticeVpcAssociation {
		other, hasOther = q.input["vpcIdentifier"].(string)
		otherKind = ""
	}
	if !hasNetwork && !hasOther {
		return nil, Failure("ValidationException", "Provide the service network identifier or the identifier of the associated service or VPC.")
	}
	scope := network + "\x00" + other
	limit := latticePageSize
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, Failure("ValidationException", "The nextToken is not valid for this request.")
		}
	}
	query := "SELECT " + columns + " FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND seq>?"
	args := []any{latticeModel, q.region, kind, after}
	if hasNetwork {
		query, args = query+" AND parent=?", append(args, q.latticeListID("serviceNetwork", network))
	}
	if hasOther {
		id := other
		if otherKind != "" {
			id = q.latticeListID(otherKind, other)
		}
		query, args = query+" AND name=?", append(args, id)
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, query+" ORDER BY seq LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, next := []any{}, ""
	var last int64
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		if len(items) == limit {
			next = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		items, last = append(items, latticeAssociationView(r)), r.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"items": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.latticeProject(q.official.Output, out)
}
