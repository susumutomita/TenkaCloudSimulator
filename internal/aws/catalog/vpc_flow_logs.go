package catalog

import (
	"database/sql"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Flow logs: the setting that a VPC, subnet or network interface publishes
// records of its traffic. The simulator carries no traffic, so it writes no record
// and never reports a delivery.
// https://docs.aws.amazon.com/vpc/latest/userguide/flow-logs.html
const (
	flowLogKind = "flowLog"
	// flowLogsEach is the AWS bound: "a maximum of 250 subscriptions per resource
	// per account".
	flowLogsEach    = 250
	flowLogDefaults = "version account-id interface-id srcaddr dstaddr srcport dstport protocol packets bytes start end action log-status"
	// flowLogFields are the other fields of a custom format, without the ones for
	// tags, which need a member that the API model of the simulator does not have.
	flowLogFields = flowLogDefaults + " vpc-id subnet-id instance-id tcp-flags type pkt-srcaddr pkt-dstaddr region az-id sublocation-type sublocation-id" +
		" pkt-src-aws-service pkt-dst-aws-service flow-direction traffic-path ecs-cluster-arn ecs-cluster-name ecs-container-instance-arn ecs-container-instance-id" +
		" ecs-container-id ecs-second-container-id ecs-service-name ecs-task-definition-arn ecs-task-arn ecs-task-id reject-reason resource-id encryption-status" +
		" interface-type next-hop-interface-id next-hop-subnet-id next-hop-az-id next-hop-vpc-id next-hop-interface-type"
)

// flowLogTargets are the resource types, with their kind in the native store, the
// one in an ARN and the code for a missing one.
var flowLogTargets = map[string][3]string{
	"VPC":              {"VPC", "vpc", "InvalidVpcID.NotFound"},
	"Subnet":           {"Subnet", "subnet", "InvalidSubnetID.NotFound"},
	"NetworkInterface": {"", "network-interface", "InvalidNetworkInterfaceID.NotFound"},
}

var (
	flowLogGroup  = regexp.MustCompile(`^[\w./#-]{1,512}$`)
	flowLogBucket = regexp.MustCompile(`^arn:aws:s3:::[a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/[^\s]*)?$`)
	flowLogStream = regexp.MustCompile(`^[\w.-]{1,64}$`)
	flowLogRole   = regexp.MustCompile(`^role/[\w+=,.@/-]{1,512}$`)
)

var flowLogResources = []*Resource{{
	Kind: flowLogKind, Shape: "FlowLog", ID: "hex:17:fl-", IDMember: "FlowLogId",
	ARN: "arn:{partition}:ec2:{region}:{account}:vpc-flow-log/{id}", Missing: "InvalidFlowLogId.NotFound",
	Limit: 1000, LimitCode: "FlowLogsLimitExceeded", TagOnCreate: "CreateTags",
	Generate: map[string]any{"CreationTime": "$now", "FlowLogStatus": "ACTIVE"},
}}

var flowLogOps = []Op{
	{Name: "CreateFlowLogs", Kind: Create, Resource: flowLogKind, Handle: (*request).flowLogCreate, PassRoles: []string{"DeliverLogsPermissionArn"}},
	ec2Describe("DescribeFlowLogs", flowLogKind, "FlowLogIds", map[string]string{
		"flow-log-id": "FlowLogId", "log-destination-type": "LogDestinationType", "log-group-name": "LogGroupName", "resource-id": "ResourceId", "traffic-type": "TrafficType"}),
	{Name: "DeleteFlowLogs", Kind: Delete, Resource: flowLogKind, Lookup: "FlowLogIds", Handle: func(q *request) (map[string]any, error) {
		if err := q.plAuthorize(q.ec2KindARNs("vpc-flow-log", crStrings(q.input["FlowLogIds"])...)); err != nil {
			return nil, err
		}
		return q.ec2Each("FlowLogIds", q.resource(), deleteRow)
	}},
}

var flowLogBounds = []string{
	"A flow log is the setting of a VPC or subnet that EC2 created, or of a network interface. The simulator carries no traffic, so no record is written to the destination, DeliverLogsStatus is never in an answer, and neither the destination nor the role has to exist. A resource has at most 250, as in AWS, a Region 1,000 and a request 25 resources. Deleting the resource deletes its flow logs. Transit gateways, regional NAT gateways, delivery to another account and the fields for tags and Amazon EKS are refused.",
}

// flowLogInput is the document that the flow logs of a request share.
func (q *request) flowLogInput() (map[string]any, error) {
	in := q.input
	if err := refuseMembers(in, "UnsupportedOperation", "the simulator has no other account.", "DeliverCrossAccountRole"); err != nil {
		return nil, err
	}
	if in["TrafficType"] == nil {
		return nil, ec2Refusal("MissingParameter", "The request must contain the parameter TrafficType.")
	}
	log := map[string]any{"TrafficType": in["TrafficType"], "LogDestinationType": "cloud-watch-logs", "MaxAggregationInterval": int64(600), "LogFormat": "${" + strings.ReplaceAll(flowLogDefaults, " ", "} ${") + "}"}
	for _, member := range []string{"LogDestinationType", "MaxAggregationInterval", "LogFormat", "LogDestination", "LogGroupName", "DeliverLogsPermissionArn"} {
		if value, sent := in[member]; sent {
			log[member] = value
		}
	}
	if interval, _ := Number(log["MaxAggregationInterval"]); interval != 60 && interval != 600 {
		return nil, invalid("MaxAggregationInterval must be 60 or 600.")
	}
	known := strings.Fields(flowLogFields)
	for _, field := range strings.Split(dataText(log["LogFormat"]), " ") {
		if name, opened := strings.CutPrefix(field, "${"); !opened || !strings.HasSuffix(name, "}") || !slices.Contains(known, strings.TrimSuffix(name, "}")) {
			return nil, invalid("LogFormat has the unknown field %s. Name the fields as ${srcaddr}, with one space between two.", clip(field))
		}
	}
	return log, q.flowLogDestination(log)
}

func (q *request) flowLogDestination(log map[string]any) error {
	kind, destination, group := dataText(log["LogDestinationType"]), dataText(log["LogDestination"]), dataText(log["LogGroupName"])
	role, sent := log["DeliverLogsPermissionArn"]
	own := func(prefix string) (string, bool) { return strings.CutPrefix(destination, prefix) }
	if options, given := q.input["DestinationOptions"].(map[string]any); kind == "s3" {
		log["DestinationOptions"] = map[string]any{"FileFormat": "plain-text", "HiveCompatiblePartitions": false, "PerHourPartition": false}
		maps.Copy(log["DestinationOptions"].(map[string]any), options)
	} else if given {
		return invalid("DestinationOptions is valid only for the destination type s3.")
	}
	if kind == "cloud-watch-logs" {
		if (group == "") == (destination == "") {
			return ec2Refusal("InvalidParameterCombination", "Send either LogGroupName or LogDestination.")
		}
		if destination != "" {
			name, found := own("arn:aws:logs:" + q.region + ":" + q.e.cfg.Account + ":log-group:")
			if group = strings.TrimSuffix(name, ":*"); !found {
				return invalid("LogDestination must be the ARN of a log group of this account and Region.")
			}
			log["LogGroupName"] = group
		}
		if name, found := strings.CutPrefix(dataText(role), "arn:aws:iam::"+q.e.cfg.Account+":"); !found || !flowLogRole.MatchString(name) {
			return invalid("DeliverLogsPermissionArn must be the ARN of an IAM role of this account for the destination type cloud-watch-logs.")
		}
		if !flowLogGroup.MatchString(group) {
			return invalid("The name of the log group is not valid.")
		}
		return nil
	}
	if group != "" || sent {
		return invalid("LogGroupName and DeliverLogsPermissionArn are not valid for the destination type %s in this account.", kind)
	}
	if kind == "s3" {
		if !flowLogBucket.MatchString(destination) || slices.Contains(strings.Split(destination, "/"), "AWSLogs") {
			return invalid("LogDestination must be the ARN of an S3 bucket, with an optional folder that does not use the reserved name AWSLogs.")
		}
		return nil
	}
	if name, found := own("arn:aws:firehose:" + q.region + ":" + q.e.cfg.Account + ":deliverystream/"); !found || !flowLogStream.MatchString(name) {
		return invalid("LogDestination must be the ARN of a Firehose stream of this account and Region.")
	}
	return nil
}

// flowLogCreate makes one flow log for each resource. As documented, a resource
// that cannot have it is reported in Unsuccessful.
func (q *request) flowLogCreate() (map[string]any, error) {
	ids, res := crStrings(q.input["ResourceIds"]), q.resource()
	target, known := flowLogTargets[dataText(q.input["ResourceType"])]
	if !known {
		return nil, ec2Refusal("UnsupportedOperation", "The simulator has flow logs only for VPC, Subnet and NetworkInterface.")
	}
	if err := q.plAuthorize(append(q.ec2KindARNs("vpc-flow-log", "*"), q.ec2KindARNs(target[1], ids...)...)); err != nil {
		return nil, err
	}
	tags, err := q.ec2NewTags(res)
	if err != nil {
		return nil, err
	}
	log, err := q.flowLogInput()
	if err != nil {
		return nil, err
	}
	token, request := dataText(q.input["ClientToken"]), fingerprint(q.input, "ClientToken")
	made, unsuccessful := []any{}, []any{}
	err = q.commit(func(tx *sql.Tx) error {
		have, err := listRegion(tx, ec2Model, q.region, flowLogKind)
		if err != nil {
			return err
		}
		for _, other := range have {
			if token == "" || other.Document["ClientToken"] != token {
				continue
			}
			if other.Document["Request"] != request {
				return &fault{kind: "mismatch", message: "The client token was already used with different parameters."}
			}
			made = append(made, other.ID)
		}
		if len(made) > 0 {
			return nil // the flow logs that the first request made
		}
		unsuccessful, err = ec2EachID("ResourceIds", ids, func(id string) error {
			if err := q.flowLogResource(tx, target, id); err != nil {
				return err
			}
			r := q.ec2NewRow(res, log)
			r.Document["ResourceId"], r.Tags = id, tags
			// Neither is a member of FlowLog, so no answer has them.
			r.Document["ClientToken"], r.Document["Request"] = token, request
			if err := flowLogAdmitted(have, r); err != nil {
				return err
			}
			if err := insertNewResource(tx, res, &r, nil); err != nil {
				return err
			}
			have, made = append(have, r), append(made, r.ID)
			return nil
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"FlowLogIds": made, "Unsuccessful": unsuccessful}
	if token != "" {
		out["ClientToken"] = token
	}
	return q.ec2Answer(out), nil
}

func (q *request) flowLogResource(tx *sql.Tx, target [3]string, id string) error {
	if target[0] == "" {
		_, err := eniFind(tx, q.region, id)
		return err
	}
	_, err := ec2Native(tx, q.region, target[0], id, target[2])
	return err
}

func flowLogAdmitted(have []row, r row) error {
	same := 0
	for _, other := range have {
		if other.Document["ResourceId"] != r.Document["ResourceId"] {
			continue
		}
		same++
		if !slices.ContainsFunc([]string{"TrafficType", "LogDestinationType", "LogDestination", "LogGroupName"}, func(member string) bool {
			return other.Document[member] != r.Document[member]
		}) {
			return ec2Refusal("FlowLogAlreadyExists", "Error. There is an existing Flow Log with the same configuration and log destination: %s.", other.ID)
		}
	}
	if same >= flowLogsEach {
		return &fault{kind: "limit", code: "FlowLogsLimitExceeded", message: fmt.Sprintf("A resource has at most %d flow logs.", flowLogsEach)}
	}
	return nil
}

// forgetFlowLogs removes the flow logs of a resource that is deleted.
func forgetFlowLogs(tx *sql.Tx, region, resource string) error {
	rows, err := listRegion(tx, ec2Model, region, flowLogKind)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Document["ResourceId"] == resource {
			if err := deleteRow(tx, r); err != nil {
				return err
			}
		}
	}
	return nil
}
