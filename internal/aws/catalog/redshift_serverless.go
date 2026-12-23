package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Amazon Redshift Serverless namespaces and workgroups are stored
// configuration. SQL runs on a workgroup only through the redshift-data model
// (redshift_data.go); no capacity, endpoint or listener exists behind it.

const rssModel = "redshift-serverless"

// Why a Redshift record refuses a member; see redshiftOmit.
const (
	redshiftNoPassword = "is not accepted: the simulator never stores passwords, tokens or secrets. Omit it and create the record without one."
	redshiftNoListener = "configures a network address or listener. None exists in the simulator, so it is not stored."
)

// redshiftOmit refuses a request that carries one of the members, so that it
// is never accepted and dropped.
func redshiftOmit(input map[string]any, reason string, members ...string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return invalid("%s %s", member, reason)
		}
	}
	return nil
}

// redshiftLogin applies the documented naming constraints of an admin user
// and a first database, under the member names of the service.
func redshiftLogin(input map[string]any, user, database string) error {
	if name, ok := input[user].(string); ok && (!redshiftUserPattern.MatchString(name) || name == "public") {
		return invalid("%s must be 1 to 128 lowercase letters, digits or _+.@- characters, start with a letter and not be public.", user)
	}
	if name, ok := input[database].(string); ok && !redshiftDatabasePattern.MatchString(name) {
		return invalid("%s must be 1 to 64 lowercase letters or digits.", database)
	}
	return nil
}

func redshiftNamespaceSettings(input map[string]any) error {
	if err := redshiftOmit(input, redshiftNoPassword, "adminUserPassword", "manageAdminPassword", "adminPasswordSecretKmsKeyId"); err != nil {
		return err
	}
	roles := refValues(input, "iamRoles[]")
	for _, role := range roles {
		if !redshiftRolePattern.MatchString(role) {
			return invalid("iamRoles must be IAM role ARNs.")
		}
	}
	// An empty default means that the namespace has none.
	if role := dataText(input["defaultIamRoleArn"]); role != "" && !slices.Contains(roles, role) {
		return invalid("defaultIamRoleArn must be one of iamRoles.")
	}
	return nil
}

func redshiftCreateNamespace(input map[string]any) error {
	if rsdReserved[dataText(input["namespaceName"])] {
		return invalid("namespaceName must not be an Amazon Redshift reserved word.")
	}
	if err := redshiftLogin(input, "adminUsername", "dbName"); err != nil {
		return err
	}
	return redshiftNamespaceSettings(input)
}

func redshiftUpdateNamespace(input map[string]any) error {
	if err := redshiftNamespaceSettings(input); err != nil {
		return err
	}
	settings := len(input) - 1
	_, roles := input["iamRoles"]
	if _, standard := input["defaultIamRoleArn"]; standard != roles {
		return invalid("defaultIamRoleArn and iamRoles must be updated together.")
	}
	if roles {
		settings--
	}
	return redshiftOneSetting(settings)
}

// redshiftOneSetting applies the documented rule that one request updates one
// setting of a namespace or workgroup.
func redshiftOneSetting(settings int) error {
	if settings != 1 {
		return invalid("An update changes exactly one setting; send one request per setting.")
	}
	return nil
}

// redshiftWorkgroupSettings applies the documented base capacity steps.
func redshiftWorkgroupSettings(input map[string]any) error {
	if n, ok := input["baseCapacity"].(int64); ok && n != 4 && (n < 8 || n > 1024 || n%8 != 0 || n > 512 && n%32 != 0) {
		return invalid("baseCapacity must be 4, a multiple of 8 from 8 to 512, or a multiple of 32 up to 1024.")
	}
	return redshiftOmit(input, redshiftNoListener, "port")
}

func redshiftUpdateWorkgroup(input map[string]any) error {
	if err := redshiftWorkgroupSettings(input); err != nil {
		return err
	}
	return redshiftOneSetting(len(input) - 1)
}

// redshiftNamespace reads the namespace of a workgroup. It exists for every
// stored workgroup: CreateWorkgroup requires it and DeleteNamespace refuses
// to remove it.
func redshiftNamespace(db querier, workgroup row) (row, error) {
	return findBy(db, rssModel, workgroup.Region, "namespace", "", dataText(workgroup.Document["namespaceName"]), "name")
}

// redshiftWorkgroup finds a workgroup by the name or the ARN that the Data API
// accepts.
func redshiftWorkgroup(db querier, region, identifier string) (row, error) {
	if !strings.HasPrefix(identifier, "arn:") {
		return findBy(db, rssModel, region, "workgroup", "", identifier, "name")
	}
	r, err := findARN(db, rssModel, identifier)
	if err == nil && (r.Region != region || r.Kind != "workgroup") {
		err = sql.ErrNoRows
	}
	return r, err
}

func redshiftJoinNamespace(db querier, workgroup row) error {
	namespace, err := redshiftNamespace(db, workgroup)
	if errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", message: fmt.Sprintf("The namespace %v does not exist.", workgroup.Document["namespaceName"])}
	}
	if err != nil {
		return err
	}
	return redshiftFreeNamespace(db, namespace)
}

// redshiftFreeNamespace refuses a namespace that has a workgroup, both for a
// second workgroup and for deletion.
func redshiftFreeNamespace(db querier, namespace row) error {
	workgroups, err := list(db, rssModel, namespace.Region, "workgroup", "")
	for _, workgroup := range workgroups {
		if workgroup.Document["namespaceName"] == namespace.Name {
			return &fault{kind: "dependents", message: fmt.Sprintf("The namespace %s is associated with the workgroup %s.", namespace.Name, workgroup.Name)}
		}
	}
	return err
}

var redshiftServerless = &Service{
	Model: rssModel, Title: "Amazon Redshift Serverless", IAMPrefix: rssModel, Issues: []int{77},
	AccountMembers: []string{"ownerAccount"},
	Resources: []*Resource{
		{Kind: "namespace", Shape: "Namespace", ID: "uuid", ARN: "arn:{partition}:redshift-serverless:{region}:{account}:namespace/{id}",
			ARNMember: "namespaceArn", NameMember: "namespaceName", IDMember: "namespaceId", Unique: true, Limit: 25, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "AVAILABLE", "creationDate": "$now", "dbName": "dev"},
			ProjectResponse: func(document map[string]any) {
				if document["defaultIamRoleArn"] == "" {
					delete(document, "defaultIamRoleArn")
				}
			}},
		{Kind: "workgroup", Shape: "Workgroup", ID: "uuid", ARN: "arn:{partition}:redshift-serverless:{region}:{account}:workgroup/{id}",
			ARNMember: "workgroupArn", NameMember: "workgroupName", IDMember: "workgroupId", Unique: true, Limit: 25, TagOnCreate: "TagResource",
			CheckCreate: redshiftJoinNamespace,
			Generate: map[string]any{"status": "AVAILABLE", "creationDate": "$now", "baseCapacity": 128, "enhancedVpcRouting": false,
				"publiclyAccessible": false, "ipAddressType": "ipv4", "trackName": "current", "pricePerformanceTarget": map[string]any{"status": "DISABLED"}}},
	},
	Ops: []Op{
		{Name: "CreateNamespace", Kind: Create, Resource: "namespace", Check: redshiftCreateNamespace, PassRoles: []string{"iamRoles[]"}},
		{Name: "GetNamespace", Kind: Read, Resource: "namespace", Lookup: "namespaceName", By: "name"},
		{Name: "ListNamespaces", Kind: List, Resource: "namespace", ListRequiresWildcard: true},
		{Name: "UpdateNamespace", Kind: Update, Resource: "namespace", Lookup: "namespaceName", By: "name", Check: redshiftUpdateNamespace,
			Fields: []string{"defaultIamRoleArn", "iamRoles", "kmsKeyId", "logExports"}, Hide: []string{"adminUserPassword", "manageAdminPassword"}, PassRoles: []string{"iamRoles[]"}},
		{Name: "DeleteNamespace", Kind: Delete, Resource: "namespace", Lookup: "namespaceName", By: "name", CheckDelete: redshiftFreeNamespace, Set: map[string]any{"status": "DELETING"}},
		{Name: "CreateWorkgroup", Kind: Create, Resource: "workgroup", Check: redshiftWorkgroupSettings},
		{Name: "GetWorkgroup", Kind: Read, Resource: "workgroup", Lookup: "workgroupName", By: "name"},
		{Name: "ListWorkgroups", Kind: List, Resource: "workgroup", ListRequiresWildcard: true},
		{Name: "UpdateWorkgroup", Kind: Update, Resource: "workgroup", Lookup: "workgroupName", By: "name", Check: redshiftUpdateWorkgroup,
			Fields: []string{"baseCapacity", "configParameters", "enhancedVpcRouting", "ipAddressType", "maxCapacity", "pricePerformanceTarget", "publiclyAccessible", "securityGroupIds", "subnetIds"}},
		{Name: "DeleteWorkgroup", Kind: Delete, Resource: "workgroup", Lookup: "workgroupName", By: "name", Set: map[string]any{"status": "DELETING"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"No endpoint listens. A workgroup never reports an endpoint, port, VPC endpoint, network interface, patch version or workgroup version, port is refused, and no SQL client, JDBC or ODBC driver can connect. The only SQL a workgroup runs is the bounded statement form of the Redshift Data API (redshift-data, ExecuteStatement with WorkgroupName), which the simulator evaluates itself without any capacity.",
		"The simulator stores no credentials: adminUserPassword, manageAdminPassword and adminPasswordSecretKmsKeyId are refused with ValidationException in CreateNamespace and UpdateNamespace instead of being accepted and discarded, so a namespace is created without an admin password and reports no secret. adminUsername is stored as given, is not reported when it was not given and cannot be updated, because AWS updates it only together with adminUserPassword. adminUsername and dbName follow the same documented naming constraints as a cluster, and dbName is dev when it is not given.",
		"Namespaces and workgroups are stored configuration. Their status is AVAILABLE when they are created and after an update, because nothing is provisioned and changes apply at once; CREATING and MODIFYING are never reported, and a delete answers with status DELETING once the record is gone. Each namespace has at most one workgroup, as documented: a second CreateWorkgroup and a DeleteNamespace while the workgroup exists answer ConflictException, and CreateWorkgroup needs an existing namespace. Names are unique per Region, a namespace name is not a Redshift reserved word, and 25 namespaces and 25 workgroups per Region are the published default quotas.",
		"One update request changes one setting, as documented; defaultIamRoleArn and iamRoles count as one, must be sent together, and the default must be one of the roles (an empty string clears it). baseCapacity is 4, a multiple of 8 from 8 to 512 or a multiple of 32 up to 1024, and 128 when it is not given; that 1024 exists only in some Regions is not checked. KMS keys, log exports, capacities, configuration parameters, price-performance targets, routing, IP address types, subnets and security groups are stored without being resolved, and none of them changes how a statement runs, exports a log or opens an address. trackName is stored when a workgroup is created and cannot be updated, because no release is ever applied.",
		"DeleteNamespace refuses finalSnapshotName and finalSnapshotRetentionPeriod because no snapshot can be taken, CreateNamespace refuses redshiftIdcApplicationArn, and ListWorkgroups accepts only the simulator account as ownerAccount. Snapshots, recovery points, usage limits, endpoint access, custom domains, scheduled actions, reservations, resource policies, GetCredentials and every other official operation return UnknownOperationException with HTTP 501.",
		"Authorization follows the service authorization reference: every operation on its own namespace or workgroup ARN, which ends in the generated ID, and the two lists on *. CreateNamespace and UpdateNamespace also need iam:PassRole on every role in iamRoles (the condition key iam:PassedToService is not evaluated), and a create with tags also needs redshift-serverless:TagResource on the new resource.",
	},
}
