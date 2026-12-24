package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
)

// A firewall writes the alerts of the requests that it filters to a local
// CloudWatch Logs log group. That is the only logging the simulator has: it does
// not know the packet and byte counts of a flow log, decrypts nothing for a TLS
// log, and has no log delivery to Amazon S3 or Amazon Data Firehose.
// https://docs.aws.amazon.com/network-firewall/latest/developerguide/firewall-logging-contents.html
// https://docs.aws.amazon.com/network-firewall/latest/developerguide/logging-cw-logs.html

// nfLogRecords bounds the alerts that a request writes for one firewall in each
// Availability Zone that it tries.
const nfLogRecords = 100

// nfLogDeliveryActions are the permissions that the caller needs "to configure
// your firewall to send logs to a CloudWatch Logs log group".
// https://docs.aws.amazon.com/network-firewall/latest/developerguide/logging-cw-logs.html#logging-cw-logs-permissions
var nfLogDeliveryActions = []string{"CreateLogDelivery", "GetLogDelivery", "UpdateLogDelivery", "DeleteLogDelivery", "ListLogDeliveries",
	"PutResourcePolicy", "DescribeResourcePolicies", "DescribeLogGroups"}

// nfAuthorizeLogs refuses a caller who may change the firewall but not the
// logs, before the log group is looked up. No action has a resource type in the
// service authorization reference, so each is evaluated on "*".
// https://docs.aws.amazon.com/service-authorization/latest/reference/list_logs.html
func (q *request) nfAuthorizeLogs() error {
	for _, action := range nfLogDeliveryActions {
		if err := q.authorizeAction("logs:"+action, "*"); err != nil {
			return err
		}
	}
	return nil
}

// nfAlertGroup is the log group for the alerts of a firewall, or "".
func nfAlertGroup(r row) string {
	return strings.Join(refValues(r.Document, "LoggingConfiguration.LogDestinationConfigs[].LogDestination.logGroup"), "")
}

func (q *request) nfDescribeLogging() (map[string]any, error) {
	arn, err := q.nfTarget()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.nfFirewall(q.readStore(), arn)
	if err != nil {
		return nil, err
	}
	return nfLogging(r), nil
}

func nfLogging(r row) map[string]any {
	configuration := r.Document["LoggingConfiguration"]
	if configuration == nil {
		configuration = map[string]any{"LogDestinationConfigs": []any{}}
	}
	return map[string]any{"FirewallArn": r.ARN, "LoggingConfiguration": configuration, "EnableMonitoringDashboard": false}
}

// nfUpdateLogging replaces the logging configuration. AWS changes one
// destination per call, which holds here because there is at most one.
func (q *request) nfUpdateLogging() (map[string]any, error) {
	if q.input["EnableMonitoringDashboard"] == true {
		return nil, nfInvalid("The simulator has no monitoring dashboard.")
	}
	configuration, _ := q.input["LoggingConfiguration"].(map[string]any)
	configs := anyList(configuration["LogDestinationConfigs"])
	if len(configs) > 1 {
		return nil, nfInvalid("The simulator writes one log: ALERT to CloudWatch Logs.")
	}
	group := ""
	for _, item := range configs {
		config := item.(map[string]any)
		destination, _ := config["LogDestination"].(map[string]any)
		if config["LogType"] != "ALERT" || config["LogDestinationType"] != "CloudWatchLogs" {
			return nil, nfInvalid("The simulator writes only the log type ALERT, and only to CloudWatchLogs: it has no packet and byte counts for FLOW, no TLS inspection, and no delivery to S3 or KinesisDataFirehose.")
		}
		if group, _ = destination["logGroup"].(string); group == "" || len(destination) != 1 {
			return nil, nfInvalid("The LogDestination of CloudWatchLogs has the one key logGroup, with the name of the log group.")
		}
		if q.e.cfg.FirewallLog == nil {
			return nil, nfInvalid("This simulator composition does not hold CloudWatch Logs, so it cannot write to a log group.")
		}
	}
	r, err := q.nfMutate(func(tx *sql.Tx, r *row) error {
		if group == "" {
			// "If you omit this setting, Network Firewall disables logging for the firewall."
			delete(r.Document, "LoggingConfiguration")
			return nil
		}
		r.Document["LoggingConfiguration"] = configuration
		err := q.e.cfg.FirewallLog(q.ctx, tx, q.region, group, "", nil)
		var refused *EventDeliveryFailure
		if errors.As(err, &refused) {
			return nfInvalid("The log group cannot take the log. " + refused.Reason)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	out := nfLogging(r)
	out["FirewallName"] = r.Name
	return out, nil
}

// nfLogAlerts writes one record for each rule that sends an alert about the
// connection: "A stateful rule sends alerts for the rule actions DROP, ALERT,
// and REJECT." It returns why they were not written, which does not change what
// happens to the request.
func (q *request) nfLogAlerts(gate nfGate, packets []nfwPacket, answer nfwAnswer) string {
	firewall := gate.endpoint.Firewall
	group := nfAlertGroup(firewall)
	matches, decided := slices.Clone(answer.Alerts), answer.DecidedBy
	stopped := answer.Verdict == "DROP" || answer.Verdict == "REJECT"
	if stopped && decided.by != nil && !decided.by.noalert && !slices.ContainsFunc(matches, func(m nfwMatch) bool { return m.by == decided.by }) {
		matches = append(matches, decided)
	}
	if group == "" || len(matches) == 0 {
		return ""
	}
	if len(matches) > nfLogRecords {
		matches = matches[:nfLogRecords]
	}
	if q.e.cfg.FirewallLog == nil {
		return "CloudWatch Logs is not held here."
	}
	now, flow := q.e.cfg.Now().UTC(), rand.Int64N(1<<52)
	messages := make([]string, 0, len(matches))
	for _, match := range matches {
		packet := packets[slices.IndexFunc(packets, func(p nfwPacket) bool { return p.name == match.Packet })]
		alert := map[string]any{"action": "allowed", "signature": match.Action, "category": "", "severity": 3}
		if stopped && match.Packet == decided.Packet {
			alert["action"] = "blocked"
		}
		resource := dataText(firewall.Document["FirewallPolicyArn"])
		if match.by != nil {
			alert["signature"], alert["signature_id"], alert["rev"], alert["severity"] = match.by.message, match.by.sid, match.by.rev, match.by.priority
			resource = match.RuleGroup
		}
		record, err := json.Marshal(map[string]any{"firewall_name": firewall.Name, "availability_zone": gate.endpoint.Zone, "event_timestamp": strconv.FormatInt(now.Unix(), 10),
			"event": map[string]any{"timestamp": now.Format("2006-01-02T15:04:05.000000-0700"), "flow_id": flow, "event_type": "alert",
				"src_ip": packet.source.Addr().String(), "src_port": packet.source.Port(), "dest_ip": packet.destination.Addr().String(), "dest_port": packet.destination.Port(),
				"proto": strings.ToUpper(packet.protocol), "alert": alert, "aws_metadata": map[string]any{"resource_arn": resource}}})
		if err != nil {
			return "The alert could not be written."
		}
		messages = append(messages, string(record))
	}
	if err := q.nfWriteLog(group, "/aws/network-firewall/alert/"+firewall.Name+"_"+now.Format("2006-01-02-15"), messages); err != nil {
		var refused *EventDeliveryFailure
		if errors.As(err, &refused) {
			return refused.Reason
		}
		return "The alert could not be written."
	}
	return ""
}

func (q *request) nfWriteLog(group, stream string, messages []string) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := q.e.cfg.FirewallLog(q.ctx, tx, q.region, group, stream, messages); err != nil {
		return err
	}
	return tx.Commit()
}
