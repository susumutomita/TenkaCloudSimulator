package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode"
)

// Amazon WorkSpaces Applications (model appstream). Fleets are catalog rows
// that always stay STOPPED: the simulator has no images and no streaming
// instances, so only ELASTIC fleets, which need no image, can be created and
// every start fails. No operation writes another fleet state, a streaming URL
// or a session. Fleet-stack and user-stack associations and the user pool live
// in service tables that go with the rows they reference.
const appStreamSchema = `
CREATE TABLE IF NOT EXISTS aws_appstream_fleet_stacks(
 fleet TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 stack TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 PRIMARY KEY(fleet, stack));
CREATE INDEX IF NOT EXISTS aws_appstream_fleet_stacks_stack ON aws_appstream_fleet_stacks(stack);
CREATE TABLE IF NOT EXISTS aws_appstream_users(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, name TEXT NOT NULL, first TEXT, last TEXT,
 enabled INTEGER NOT NULL CHECK(enabled IN (0,1)), created TEXT NOT NULL,
 UNIQUE(region, name));
CREATE TABLE IF NOT EXISTS aws_appstream_user_stacks(
 user INTEGER NOT NULL REFERENCES aws_appstream_users(seq) ON DELETE CASCADE,
 stack TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 PRIMARY KEY(user, stack));
CREATE INDEX IF NOT EXISTS aws_appstream_user_stacks_stack ON aws_appstream_user_stacks(stack);
`

// appStreamElasticSessions is the documented "Max concurrent sessions for
// Elastic fleets" quota per instance type; the keys are the instance types
// CreateFleet documents for Elastic fleets.
var appStreamElasticSessions = map[string]int64{
	"stream.standard.small": 10, "stream.standard.medium": 10, "stream.standard.large": 5,
	"stream.standard.xlarge": 2, "stream.standard.2xlarge": 2,
}

// The pinned model's Platform enum members that CreateFleet documents as
// supported for Elastic fleets.
var appStreamElasticPlatforms = map[string]bool{"WINDOWS_SERVER_2019": true, "AMAZON_LINUX2": true}

// appStreamNotProvisioned is the FleetErrors value StartFleet leaves on the
// fleet, which stays STOPPED: DescribeFleets is where the official service
// reports why the instances of a started fleet could not be provisioned.
var appStreamNotProvisioned = []any{map[string]any{
	"ErrorCode":    "FLEET_INSTANCE_PROVISIONING_FAILURE",
	"ErrorMessage": "The simulator runs no streaming instances, so the fleet was not started and stays STOPPED.",
}}

var appStreamTagChars = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)

func appStreamCombination(message string) error {
	return Failure("InvalidParameterCombinationException", message)
}

// appStreamText refuses control characters other than tab and line breaks in
// every stored string and map key.
func appStreamText(value any) error {
	switch v := value.(type) {
	case string:
		if strings.IndexFunc(v, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r' }) >= 0 {
			return appStreamCombination("Text members must not contain control characters.")
		}
	case map[string]any:
		for k, item := range v {
			if err := appStreamText(k); err != nil {
				return err
			}
			if err := appStreamText(item); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := appStreamText(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// appStreamTags restores the TagKey pattern ^(?!aws:).[\p{L}\p{Z}\p{N}_.:/=+\-@]*
// whose lookahead Go cannot compile, so the catalog decoder drops it.
func appStreamTags(input map[string]any) error {
	if err := appStreamText(input); err != nil {
		return err
	}
	tags, _ := input["Tags"].(map[string]any)
	for key := range tags {
		rest := []rune(key)
		if strings.HasPrefix(key, "aws:") || len(rest) == 0 || !appStreamTagChars.MatchString(string(rest[1:])) {
			return Failure("InvalidParameterCombinationException", "Tag keys must not start with aws: and may contain only letters, numbers, spaces and _ . : / = + - @.")
		}
	}
	return nil
}

func appStreamInt(input map[string]any, name string) (int64, bool) {
	n, ok := input[name].(int64)
	return n, ok
}

// appStreamFleetRules checks the documented Elastic fleet rules on the merged
// fleet description of a create or an update.
func appStreamFleetRules(fleet map[string]any) error {
	if _, ok := fleet["ImageName"]; ok {
		return Failure("ResourceNotFoundException", "The simulator has no images; Elastic fleets use app blocks and take no image.")
	}
	if _, ok := fleet["ImageArn"]; ok {
		return Failure("ResourceNotFoundException", "The simulator has no images; Elastic fleets use app blocks and take no image.")
	}
	if fleet["FleetType"] != "ELASTIC" {
		return appStreamCombination("The simulator has no images, so it creates only ELASTIC fleets; ALWAYS_ON and ON_DEMAND fleets need an image.")
	}
	for _, member := range []string{"ComputeCapacity", "DomainJoinInfo"} {
		if _, ok := fleet[member]; ok {
			return appStreamCombination(member + " is not allowed for Elastic fleets.")
		}
	}
	quota, ok := appStreamElasticSessions[dataText(fleet["InstanceType"])]
	if !ok {
		return appStreamCombination("Elastic fleets use stream.standard.small, medium, large, xlarge or 2xlarge instances.")
	}
	if platform, _ := fleet["Platform"].(string); !appStreamElasticPlatforms[platform] {
		return appStreamCombination("Elastic fleets need Platform WINDOWS_SERVER_2019 or AMAZON_LINUX2.")
	}
	sessions, ok := appStreamInt(fleet, "MaxConcurrentSessions")
	if !ok || sessions < 1 {
		return appStreamCombination("MaxConcurrentSessions is required for Elastic fleets and must be at least 1.")
	}
	if sessions > quota {
		return Failure("LimitExceededException", "MaxConcurrentSessions exceeds the Elastic fleet quota for this instance type.")
	}
	vpc, _ := fleet["VpcConfig"].(map[string]any)
	subnets, _ := vpc["SubnetIds"].([]any)
	distinct := map[string]bool{}
	for _, s := range subnets {
		distinct[dataText(s)] = true
	}
	if len(distinct) < 2 {
		return appStreamCombination("Elastic fleets require a VpcConfig with at least two subnets.")
	}
	for _, r := range [][3]any{{"MaxUserDurationInSeconds", int64(600), int64(432000)}, {"DisconnectTimeoutInSeconds", int64(60), int64(36000)}} {
		if n, ok := appStreamInt(fleet, r[0].(string)); ok && (n < r[1].(int64) || n > r[2].(int64)) {
			return appStreamCombination(r[0].(string) + " is out of its documented range.")
		}
	}
	if n, ok := appStreamInt(fleet, "IdleDisconnectTimeoutInSeconds"); ok && n != 0 && (n < 60 || n > 36000) {
		return appStreamCombination("IdleDisconnectTimeoutInSeconds must be 0 or between 60 and 36000.")
	}
	if volume, ok := fleet["RootVolumeConfig"].(map[string]any); ok {
		if n, ok := appStreamInt(volume, "VolumeSizeInGb"); ok && (n < 200 || n > 500) {
			return appStreamCombination("VolumeSizeInGb must be between 200 and 500.")
		}
	}
	return nil
}

func appStreamCreateFleet(input map[string]any) error {
	if err := appStreamTags(input); err != nil {
		return err
	}
	return appStreamFleetRules(input)
}

// appStreamPassRole checks iam:PassRole on the fleet role, the dependent
// action the service authorization reference lists for CreateFleet and
// UpdateFleet.
func (q *request) appStreamPassRole() error {
	if role, ok := q.input["IamRoleArn"].(string); ok {
		return q.authorizeAction("iam:PassRole", role)
	}
	return nil
}

func appStreamCreateFleetOp(q *request) (map[string]any, error) {
	if err := q.appStreamPassRole(); err != nil {
		return nil, err
	}
	return q.executeKind()
}

func (q *request) appStreamARN(kind, name string) string {
	return "arn:aws:appstream:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + name
}

// appStreamRow reads a fleet or stack of this Region by its name.
func (q *request) appStreamRow(tx querier, kind, name string) (row, error) {
	r, err := findARN(tx, "appstream", q.appStreamARN(kind, name))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != map[string]string{"fleet": "fleet", "stack": "stack"}[kind] || r.Region != q.region) {
		return row{}, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The " + kind + " " + name + " does not exist."}
	}
	return r, err
}

// appStreamAuthorizePair authorizes the fleet and the stack a request names,
// before either is read.
func (q *request) appStreamAuthorizePair() error {
	if err := q.authorize(q.appStreamARN("fleet", dataText(q.input["FleetName"]))); err != nil {
		return err
	}
	return q.authorize(q.appStreamARN("stack", dataText(q.input["StackName"])))
}

// appStreamPair reads the fleet and the stack a request names.
func (q *request) appStreamPair(tx querier) (fleet, stack row, err error) {
	if fleet, err = q.appStreamRow(tx, "fleet", dataText(q.input["FleetName"])); err == nil {
		stack, err = q.appStreamRow(tx, "stack", dataText(q.input["StackName"]))
	}
	return fleet, stack, err
}

var appStreamFleetDeletes = map[string][]string{
	"VPC_CONFIGURATION_SECURITY_GROUP_IDS": {"VpcConfig", "SecurityGroupIds"},
	"DOMAIN_JOIN_INFO":                     {"DomainJoinInfo"},
	"IAM_ROLE_ARN":                         {"IamRoleArn"},
	"USB_DEVICE_FILTER_STRINGS":            {"UsbDeviceFilterStrings"},
	"SESSION_SCRIPT_S3_LOCATION":           {"SessionScriptS3Location"},
	"MAX_SESSIONS_PER_INSTANCE":            {"MaxSessionsPerInstance"},
	"VOLUME_CONFIGURATION":                 {"RootVolumeConfig"},
}

// appStreamUpdateFleet applies an update to a STOPPED fleet: "If the fleet is
// in the STOPPED state, you can update any attribute except the fleet name."
func appStreamUpdateFleet(q *request) (map[string]any, error) {
	if err := appStreamText(q.input); err != nil {
		return nil, err
	}
	name, ok := q.input["Name"].(string)
	if !ok {
		return nil, appStreamCombination("Name is required.")
	}
	if q.input["DeleteVpcConfig"] == true {
		return nil, appStreamCombination("DeleteVpcConfig is deprecated, and Elastic fleets require a VpcConfig.")
	}
	deletes, _ := q.input["AttributesToDelete"].([]any)
	for _, attribute := range deletes {
		if attribute == "VPC_CONFIGURATION" {
			return nil, appStreamCombination("Elastic fleets require a VpcConfig, so VPC_CONFIGURATION cannot be deleted.")
		}
	}
	if err := q.authorize(q.appStreamARN("fleet", name)); err != nil {
		return nil, err
	}
	if err := q.appStreamPassRole(); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.appStreamRow(tx, "fleet", name)
		if err != nil {
			return err
		}
		fleet := map[string]any{}
		for k, v := range r.Document {
			fleet[k] = v
		}
		for _, attribute := range deletes {
			path := appStreamFleetDeletes[dataText(attribute)]
			if len(path) == 1 {
				delete(fleet, path[0])
			} else if vpc, ok := fleet[path[0]].(map[string]any); ok {
				copied := map[string]any{}
				for k, v := range vpc {
					copied[k] = v
				}
				delete(copied, path[1])
				fleet[path[0]] = copied
			}
		}
		for k, v := range q.input {
			switch k {
			case "Name", "AttributesToDelete", "DeleteVpcConfig":
			default:
				fleet[k] = v
			}
		}
		if err := appStreamFleetRules(normalizeJSON(fleet)); err != nil {
			return err
		}
		r.Document = fleet
		if err := updateRow(tx, r); err != nil {
			return err
		}
		out = map[string]any{"Fleet": fleet}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.appStreamProject(out)
}

// normalizeJSON turns stored json.Number values into the int64 the input
// decoder produces, so the same rules check stored and new members.
func normalizeJSON(value map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range value {
		switch n := v.(type) {
		case json.Number:
			if i, err := n.Int64(); err == nil {
				out[k] = i
				continue
			}
		case map[string]any:
			out[k] = normalizeJSON(n)
			continue
		}
		out[k] = v
	}
	return out
}

// appStreamProject passes a native result through the official output shape.
func (q *request) appStreamProject(output map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(output)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid appstream output")
	}
	return value.(map[string]any), nil
}

// appStreamNotAssociated refuses deleting a fleet or stack that is still
// associated. It runs in the delete's write transaction.
func appStreamNotAssociated(tx querier, r row) error {
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM aws_appstream_fleet_stacks WHERE fleet=? OR stack=?", r.ARN, r.ARN).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return &fault{kind: "dependents", code: "ResourceInUseException", message: "The " + r.Kind + " " + r.Name + " is associated; disassociate the fleet and stack first."}
	}
	return nil
}

// appStreamAssociation serves AssociateFleet and DisassociateFleet.
func appStreamAssociation(q *request) (map[string]any, error) {
	if err := q.appStreamAuthorizePair(); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		fleet, stack, err := q.appStreamPair(tx)
		if err != nil {
			return err
		}
		if q.op.Name == "AssociateFleet" {
			_, err = tx.Exec("INSERT INTO aws_appstream_fleet_stacks(fleet,stack) VALUES(?,?) ON CONFLICT DO NOTHING", fleet.ARN, stack.ARN)
		} else {
			_, err = tx.Exec("DELETE FROM aws_appstream_fleet_stacks WHERE fleet=? AND stack=?", fleet.ARN, stack.ARN)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// appStreamListAssociated serves ListAssociatedStacks and ListAssociatedFleets.
// A Region holds at most 10 fleets and 10 stacks, so one page holds every name.
func appStreamListAssociated(q *request) (map[string]any, error) {
	if _, ok := q.input["NextToken"]; ok {
		return nil, invalid("The simulator returns every associated name in one page and issues no pagination token.")
	}
	kind, other, member, column, otherColumn := "fleet", "stack", "FleetName", "fleet", "stack"
	if q.op.Name == "ListAssociatedFleets" {
		kind, other, member, column, otherColumn = "stack", "fleet", "StackName", "stack", "fleet"
	}
	arn := q.appStreamARN(kind, dataText(q.input[member]))
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT r.name FROM aws_appstream_fleet_stacks a JOIN aws_catalog_resources r ON r.arn=a."+otherColumn+
		" WHERE a."+column+"=? AND r.service='appstream' AND r.kind=? ORDER BY r.name", arn, other)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []any{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"Names": names}, nil
}

// appStreamDescribeSessions describes the streaming sessions of a stack and
// fleet. The simulator never creates a streaming session, so the list is
// always empty; it is not a statement about any real desktop.
func appStreamDescribeSessions(q *request) (map[string]any, error) {
	if _, ok := q.input["UserId"]; ok && q.input["AuthenticationType"] == nil {
		return nil, appStreamCombination("If you specify a user ID, you must also specify the authentication type.")
	}
	if n, ok := appStreamInt(q.input, "Limit"); ok && (n < 1 || n > 50) {
		return nil, appStreamCombination("Limit must be between 1 and 50.")
	}
	if _, ok := q.input["NextToken"]; ok {
		return nil, appStreamCombination("The simulator has no streaming sessions and issues no pagination token.")
	}
	if err := q.appStreamAuthorizePair(); err != nil {
		return nil, err
	}
	return map[string]any{"Sessions": []any{}}, nil
}

func appStreamStreamingURLInput(input map[string]any) error {
	if n, ok := appStreamInt(input, "Validity"); ok && (n < 1 || n > 604800) {
		return appStreamCombination("Validity must be between 1 and 604800 seconds.")
	}
	return appStreamText(input)
}

// appStreamStreamingURL serves CreateStreamingURL, which needs a RUNNING fleet.
// No fleet runs, so a valid request is refused too: a URL would lead nowhere.
func appStreamStreamingURL(q *request) (map[string]any, error) {
	if err := q.appStreamAuthorizePair(); err != nil {
		return nil, err
	}
	fleet, stack, err := q.appStreamPair(q.e.store.db)
	if err != nil {
		return nil, err
	}
	var associated bool
	if err := q.e.store.db.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_appstream_fleet_stacks WHERE fleet=? AND stack=?)", fleet.ARN, stack.ARN).Scan(&associated); err != nil {
		return nil, err
	}
	if !associated {
		return nil, appStreamCombination("The fleet " + fleet.Name + " is not associated with the stack " + stack.Name + ".")
	}
	return nil, Failure("ResourceNotAvailableException", "The fleet "+fleet.Name+" is not RUNNING, and the simulator runs no streaming instance that a streaming URL could open.")
}

// appStreamExpireSession serves ExpireSession. The service authorization
// reference lists no resource type for it, and no session ever exists.
func appStreamExpireSession(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return nil, &fault{kind: "notfound", message: "The streaming session does not exist: the simulator creates no streaming session."}
}

func appStreamInputText(input map[string]any) error { return appStreamText(input) }

// appStreamAppBlock adds the tag rules to the app block script rules.
func appStreamAppBlock(input map[string]any) error {
	if err := appStreamTags(input); err != nil {
		return err
	}
	return appStreamSetupScript(input)
}
