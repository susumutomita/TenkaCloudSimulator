package aws

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	stackDBSubnetGroup = "AWS::RDS::DBSubnetGroup"
	stackDBInstance    = "AWS::RDS::DBInstance"
	stackRDSAccount    = "000000000000"
	// stackDBHost is the address of the DB instance in the first subnet of its
	// group, after those of an instance and of a load balancer node.
	stackDBHost  = catalog.ELBNodeHost + 1
	postgresPort = 5432
)

func stackRDSKind(kind string) bool { return kind == stackDBSubnetGroup || kind == stackDBInstance }

func stackRDSAttribute(kind, field string) bool {
	return kind == stackDBInstance && slices.Contains([]string{"Endpoint.Address", "Endpoint.Port", "DBInstanceArn"}, field)
}

// stackRDSRecord is the kind of the stored record behind a stack resource.
func stackRDSRecord(kind string) string {
	if kind == stackDBInstance {
		return catalog.StackDBInstance
	}
	return catalog.StackDBSubnetGroup
}

// How a property of AWS::RDS::DBInstance becomes a member of CreateDBInstance.
// The password and the port stay in the stack: the RDS API stores neither.
var stackDBMembers = map[string]string{
	"AllocatedStorage": "number", "AutoMinorVersionUpgrade": "boolean", "BackupRetentionPeriod": "number", "CopyTagsToSnapshot": "boolean", "DBInstanceClass": "text",
	"DBInstanceIdentifier": "text", "DBName": "text", "DBSubnetGroupName": "text", "DeletionProtection": "boolean", "Engine": "text", "EngineVersion": "text",
	"MasterUsername": "text", "MasterUserPassword": "secret", "MaxAllocatedStorage": "number", "MultiAZ": "boolean", "Port": "secret", "PubliclyAccessible": "boolean",
	"StorageEncrypted": "boolean", "StorageType": "text", "Tags": "list", "VPCSecurityGroups": "list",
}

var (
	stackDBName     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,62}$`)
	stackDBPassword = regexp.MustCompile(`^[!#-.0-?A-~]{8,128}$`) // printable ASCII without space, ", / and @
	stackDBVersion  = regexp.MustCompile(`^15(\.[0-9]{1,3})?$`)
	// Names that PostgreSQL or Amazon RDS keeps for itself.
	stackDBReservedUsers     = []string{"admin", "none", "public", "rdsadmin", "rds_superuser", "user"}
	stackDBReservedDatabases = []string{"rdsadmin", "template0", "template1"}
)

// stackDatabase is what a stack tells the engine of its DB instance.
type stackDatabase struct {
	Database, Username, Password string
	Port                         int
}

// stackDBInput translates the properties and refuses what the engine in the
// virtual machine of the stack would not do.
func stackDBInput(p map[string]any) (map[string]any, stackDatabase, error) {
	input, engine := map[string]any{}, stackDatabase{Port: postgresPort}
	for name, value := range p {
		kind, supported := stackDBMembers[name]
		if !supported {
			return nil, engine, fmt.Errorf("unsupported DB instance property %q", name)
		}
		if kind == "list" {
			input[name] = value
			continue
		}
		if text, ok := value.(string); ok && strings.Contains(text, "{{resolve:") {
			return nil, engine, fmt.Errorf("%s: dynamic references are not supported here; pass the value in a parameter with NoEcho", name)
		}
		if kind == "boolean" {
			parsed, err := networkBool(p, name, false)
			if err != nil {
				return nil, engine, err
			}
			input[name] = parsed
			continue
		}
		text, ok := stackScalarText(value)
		if !ok || text == "" {
			return nil, engine, fmt.Errorf("invalid value of %s", name)
		}
		switch kind {
		case "number":
			input[name] = json.Number(text)
		case "text":
			input[name] = text
		}
	}
	if groups, named := input["VPCSecurityGroups"]; named {
		delete(input, "VPCSecurityGroups")
		input["VpcSecurityGroupIds"] = groups
	}
	engine.Database, engine.Username, engine.Password = stringValue(p["DBName"]), stringValue(p["MasterUsername"]), stringValue(p["MasterUserPassword"])
	if port, named := p["Port"]; named {
		text, _ := stackScalarText(port)
		var err error
		if engine.Port, err = strconv.Atoi(text); err != nil || engine.Port < 1150 || engine.Port > 65535 {
			return nil, engine, fmt.Errorf("Port must be from 1150 to 65535")
		}
	}
	reserved := func(name string, names []string) bool {
		return slices.Contains(names, strings.ToLower(name)) || strings.HasPrefix(strings.ToLower(name), "pg_")
	}
	version, versioned := input["EngineVersion"]
	switch {
	case input["Engine"] != "postgres":
		return nil, engine, fmt.Errorf("a DB instance of a stack supports only the engine postgres")
	case versioned && !stackDBVersion.MatchString(stringValue(version)):
		return nil, engine, fmt.Errorf("a DB instance of a stack runs PostgreSQL 15: leave EngineVersion out, or set it to 15 or a minor version of it")
	case !stackDBName.MatchString(engine.Username) || reserved(engine.Username, stackDBReservedUsers):
		return nil, engine, fmt.Errorf("MasterUsername must be 1 to 63 letters, digits or underscores, start with a letter and not be a reserved word")
	case !stackDBPassword.MatchString(engine.Password):
		return nil, engine, fmt.Errorf("MasterUserPassword must be 8 to 128 printable ASCII characters other than a space, /, \" and @")
	case engine.Database != "" && (!stackDBName.MatchString(engine.Database) || reserved(engine.Database, stackDBReservedDatabases)):
		return nil, engine, fmt.Errorf("DBName must be 1 to 63 letters, digits or underscores, start with a letter and not be a reserved word")
	case input["DBSubnetGroupName"] == nil || input["VpcSecurityGroupIds"] == nil:
		return nil, engine, fmt.Errorf("a DB instance of a stack requires DBSubnetGroupName and VPCSecurityGroups: the simulator has no default VPC")
	case input["PubliclyAccessible"] != false:
		return nil, engine, fmt.Errorf("a DB instance of a stack requires PubliclyAccessible: false: only the instance of the same stack reaches it")
	case input["MultiAZ"] == true:
		return nil, engine, fmt.Errorf("a DB instance of a stack has no standby in another Availability Zone: leave MultiAZ out or set it to false")
	case input["DeletionProtection"] == true:
		return nil, engine, fmt.Errorf("a DB instance of a stack is deleted with the stack: leave DeletionProtection out or set it to false")
	}
	return input, engine, nil
}

// stackRDSName is the generated name: parts of both names and a unique end.
func stackRDSName(stack, logical, unique string) string {
	name := strings.ToLower(stack[:min(len(stack), 24)] + "-" + logical[:min(len(logical), 24)] + "-" + unique)
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}
	return name
}

func readStackRDS(region, stackName, stackID, logical, kind string, p map[string]any) (*catalog.StackRDS, stackDatabase, error) {
	operation, member := "CreateDBSubnetGroup", "DBSubnetGroupName"
	var input map[string]any
	var engine stackDatabase
	if kind == stackDBInstance {
		var err error
		operation, member = "CreateDBInstance", "DBInstanceIdentifier"
		if input, engine, err = stackDBInput(p); err != nil {
			return nil, engine, err
		}
	} else {
		input = make(map[string]any, len(p)+1)
		for name, value := range p {
			if !slices.Contains([]string{"DBSubnetGroupDescription", "DBSubnetGroupName", "SubnetIds", "Tags"}, name) {
				return nil, engine, fmt.Errorf("unsupported DB subnet group property %q", name)
			}
			input[name] = value
		}
	}
	if _, named := input[member]; !named {
		sum := sha256.Sum256([]byte(stackID + "\x00" + logical))
		input[member] = stackRDSName(stackName, logical, hex.EncodeToString(sum[:6]))
	}
	declared, err := catalog.PrepareStackRDS(region, stackRDSAccount, operation, input)
	return declared, engine, err
}

// stackDBEndpoint has the form of a name of Amazon RDS under a domain that no
// public resolver knows. Only the instance of the stack resolves it.
func stackDBEndpoint(region, stackID, name string) string {
	sum := sha256.Sum256([]byte(stackID))
	return name + "." + hex.EncodeToString(sum[:6]) + "." + region + ".rds.simulator.invalid"
}

func compileStackRDS(region, stackName, stackID, logical, kind string, p map[string]any, attrs map[string]string) (string, error) {
	declared, engine, err := readStackRDS(region, stackName, stackID, logical, kind, p)
	if err != nil {
		return "", err
	}
	if kind == stackDBInstance {
		attrs[logical+".Endpoint.Address"] = stackDBEndpoint(region, stackID, declared.Name())
		attrs[logical+".Endpoint.Port"] = strconv.Itoa(engine.Port)
		attrs[logical+".DBInstanceArn"] = declared.ARN()
	}
	return declared.Name(), nil
}

// database returns the DB instance of the stack.
func (record *StackRecord) database() *StackResource {
	i := slices.IndexFunc(record.Resources, func(r StackResource) bool { return r.Type == stackDBInstance })
	if i < 0 {
		return nil
	}
	return &record.Resources[i]
}

// checkStackDatabase requires the instance that runs the engine: one that the
// stack declares in the VPC of the security groups of its only DB instance.
func checkStackDatabase(record StackRecord) error {
	database, instance := record.database(), record.instance()
	if database == nil {
		return nil
	}
	if instance == nil {
		return fmt.Errorf("%s needs an AWS::EC2::Instance in the same stack: in the simulator its virtual machine runs the database engine", database.LogicalID)
	}
	if slices.ContainsFunc(record.Resources, func(r StackResource) bool { return r.Type == stackDBInstance && r.LogicalID != database.LogicalID }) {
		return fmt.Errorf("only one AWS::RDS::DBInstance per stack is supported")
	}
	vpc := func(kind string, id any) string {
		for _, r := range record.Resources {
			if r.Type == kind && r.PhysicalID == stringValue(id) {
				return stringValue(r.Properties["VpcId"])
			}
		}
		return ""
	}
	home := vpc("AWS::EC2::Subnet", instance.Properties["SubnetId"])
	groups, _ := database.Properties["VPCSecurityGroups"].([]any)
	named := map[string]bool{}
	for _, id := range groups {
		if vpc(ec2SecurityGroupKind, id) == home {
			named[stringValue(id)] = true
		}
	}
	if home == "" || len(groups) == 0 || len(groups) > 5 || len(named) != len(groups) {
		return fmt.Errorf("%s needs one to five different security groups of this stack in the VPC of its instance", database.LogicalID)
	}
	return nil
}

// stackDBPlacement gives the DB instance its address in the first subnet of its
// group. All of them belong to the stack, and to the VPC of the security groups.
func stackDBPlacement(ctx context.Context, tx *sql.Tx, record StackRecord, r StackResource, name string, port int) (string, catalog.StackDBPlacement, error) {
	placement := catalog.StackDBPlacement{StackID: record.ID, Endpoint: stackDBEndpoint(record.Region, record.ID, name), Port: port}
	ids, err := catalog.StackDBSubnets(tx, record.Region, stringValue(r.Properties["DBSubnetGroupName"]))
	if errors.Is(err, sql.ErrNoRows) {
		return "", placement, ssmFailure{"ValidationError", "The DB subnet group of " + r.LogicalID + " does not exist in this Region."}
	}
	if err != nil {
		return "", placement, err
	}
	groups, _ := r.Properties["VPCSecurityGroups"].([]any)
	group, err := networkRead(ctx, tx, record.Region, stringValue(groups[0]))
	if err != nil {
		return "", placement, err
	}
	subnets, err := stackDBSubnets(ctx, tx, record, ids)
	if err != nil {
		return "", placement, err
	}
	if subnets[0].VPCID != group.VPCID {
		return "", placement, ssmFailure{"ValidationError", "The DB subnet group and the security groups of a DB instance must belong to one VPC."}
	}
	address, err := subnetAddress(subnets[0], stackDBHost)
	placement.SubnetID, placement.Address = subnets[0].ID, address.String()
	return subnets[0].AvailabilityZone, placement, err
}

// stackDBSubnets reads the subnets of a group: one VPC of this stack, and two
// Availability Zones as Amazon RDS requires.
func stackDBSubnets(ctx context.Context, tx *sql.Tx, record StackRecord, ids []string) ([]EC2NetworkResource, error) {
	subnets, zones := []EC2NetworkResource{}, map[string]bool{}
	for _, id := range ids {
		subnet, err := networkRead(ctx, tx, record.Region, id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err != nil || subnet.Kind != "AWS::EC2::Subnet" || subnet.StackID != record.ID || len(subnets) > 0 && subnet.VPCID != subnets[0].VPCID {
			return nil, ssmFailure{"ValidationError", "The subnets of a DB subnet group of a stack must be declared by the same stack, in one VPC."}
		}
		subnets, zones[subnet.AvailabilityZone] = append(subnets, subnet), true
	}
	if len(zones) < 2 {
		return nil, ssmFailure{"ValidationError", "A DB subnet group needs subnets in at least two Availability Zones."}
	}
	return subnets, nil
}

// createStackRDS stores the record. A DB instance is creating until the virtual
// machine of the stack reports its engine.
func createStackRDS(ctx context.Context, tx *sql.Tx, record StackRecord, r StackResource) error {
	declared, engine, err := readStackRDS(record.Region, record.Name, record.ID, r.LogicalID, r.Type, r.Properties)
	if err != nil {
		return ssmFailure{"ValidationError", err.Error()}
	}
	if declared.Name() != r.PhysicalID {
		return ssmFailure{"ValidationError", "The name of " + r.LogicalID + " differs from the planned one."}
	}
	zone, placement := "", catalog.StackDBPlacement{StackID: record.ID}
	if r.Type == stackDBInstance {
		if zone, placement, err = stackDBPlacement(ctx, tx, record, r, declared.Name(), engine.Port); err != nil {
			return err
		}
	} else {
		ids := []string{}
		for _, id := range r.Properties["SubnetIds"].([]any) {
			ids = append(ids, stringValue(id))
		}
		if _, err = stackDBSubnets(ctx, tx, record, ids); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
		stackResourceNamespace(record.Region, r.Type), r.Type, r.PhysicalID, record.ID); err != nil {
		return stackConflict(err, r.PhysicalID+" already belongs to a stack.")
	}
	if err = declared.Create(tx, zone, placement); err != nil {
		return ssmFailure{"ValidationError", r.LogicalID + ": " + err.Error()}
	}
	return nil
}

// stackDatabaseEvent says how the DB instance came out when its instance has
// started or failed: both start together.
func stackDatabaseEvent(tx *sql.Tx, record StackRecord) error {
	r := record.database()
	if r == nil {
		return nil
	}
	_, available, err := catalog.StackDBInstancePlacement(tx, record.Region, r.PhysicalID, record.ID)
	if err != nil {
		return err
	}
	if available {
		return appendStackEvent(tx, record, r, "CREATE_COMPLETE")
	}
	return appendStackEventReason(tx, record, r, "CREATE_FAILED", "The virtual machine of the stack reported no database engine.")
}

func deleteStackRDS(ctx context.Context, tx *sql.Tx, record StackRecord, r StackResource) error {
	return catalog.DeleteStackRDS(ctx, tx, record.Region, stackRDSRecord(r.Type), r.PhysicalID, record.ID, time.Now())
}

func stackRDSPermissions(record StackRecord, r StackResource, deleting bool, authorize func(string, string) error) error {
	declared, _, err := readStackRDS(record.Region, record.Name, record.ID, r.LogicalID, r.Type, r.Properties)
	if err != nil {
		return ssmFailure{"ValidationError", err.Error()}
	}
	if deleting {
		return authorize("rds:Delete"+strings.TrimPrefix(r.Type, "AWS::RDS::"), declared.ARN())
	}
	return declared.Authorize(authorize)
}

// stackDBReach reports whether the security groups of the DB instance let the
// instance of the stack in.
func stackDBReach(ctx context.Context, network *EC2NetworkStore, record StackRecord, placement catalog.StackDBPlacement, source EC2PrivateSource) (bool, error) {
	groups := []string{}
	for _, id := range record.database().Properties["VPCSecurityGroups"].([]any) {
		groups = append(groups, stringValue(id))
	}
	snapshot, err := network.Snapshot(ctx, record.Region, record.ID, placement.SubnetID, groups)
	return err == nil && snapshot.AllowsPrivateIngress(source, placement.Port), err
}
