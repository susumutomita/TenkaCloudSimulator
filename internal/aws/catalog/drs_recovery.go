package catalog

import (
	"database/sql"
	"errors"
	"math"
	"slices"
)

// AWS Elastic Disaster Recovery on the shared source servers
// (source_servers.go): it keeps several points in time of each server and lets
// StartRecovery launch from any of them.

const drsModel = "drs"

// drsRegister is the document of a server that a first report introduces.
func drsRegister(q *request) map[string]any {
	return map[string]any{"lastLaunchResult": "NOT_STARTED", "replicationDirection": "FAILOVER",
		"stagingArea": map[string]any{"status": "NOT_EXTENDED", "stagingAccountID": q.e.cfg.Account},
		"lifeCycle":   map[string]any{"addedToServiceDateTime": serverTime(q)}}
}

// drsReplication holds what an operator sets for the staging area of a server.
// Only stagingAreaTags has an effect: no replication server is launched.
var drsReplication = serverSettings{key: "replicationConfiguration",
	members: []string{"associateDefaultSecurityGroup", "bandwidthThrottling", "createPublicIP", "dataPlaneRouting", "defaultLargeStagingDiskType", "ebsEncryption", "name",
		"replicationServerInstanceType", "replicationServersSecurityGroupsIDs", "stagingAreaSubnetId", "stagingAreaTags", "useDedicatedReplicationServer"},
	refused: map[string]string{
		"autoReplicateNewDisks": "a report of the team operator names all disks of the server.",
		"ebsEncryptionKeyArn":   "the EBS snapshots of the simulator are not encrypted.",
		"pitPolicy":             "a point in time exists for each of the last 10 reports of the team operator, not for a schedule.",
		"replicatedDisks":       "no staging disk exists.",
	},
	check: func(config, supplied map[string]any) error {
		if mode := dataText(config["ebsEncryption"]); mode != "" && mode != "NONE" {
			return invalid("ebsEncryption is supported only as NONE: the EBS snapshots of the simulator are not encrypted.")
		}
		staging, _ := config["stagingAreaTags"].(map[string]any)
		var refused *EBSFailure
		_, err := stagedTags(replicationRules[drsModel].tag, dataText(supplied["sourceServerID"]), staging)
		if errors.As(err, &refused) {
			return invalid("%s", refused.Message)
		}
		return err
	}}

// drsServerListed evaluates the filters of DescribeSourceServers. hardwareId is
// documented as an EC2 instance ID, a VMware UUID or a MAC address.
func drsServerListed(input, server map[string]any) bool {
	filters, _ := input["filters"].(map[string]any)
	names := func(member, value string) bool {
		wanted, _ := filters[member].([]any)
		return len(wanted) == 0 || slices.Contains(wanted, any(value))
	}
	hardware := []string{""}
	for _, hint := range []string{"awsInstanceID", "vmWareUuid"} {
		hardware = append(hardware, dataText(lookupPath(server, "sourceProperties.identificationHints."+hint)))
	}
	interfaces, _ := lookupPath(server, "sourceProperties.networkInterfaces").([]any)
	for _, entry := range interfaces {
		hardware = append(hardware, dataText(lookupPath(entry.(map[string]any), "macAddress")))
	}
	return names("sourceServerIDs", dataText(server["sourceServerID"])) && slices.Contains(hardware, dataText(filters["hardwareId"])) &&
		names("stagingAccountIDs", dataText(lookupPath(server, "stagingArea.stagingAccountID")))
}

func drsReplicationState(server row) string {
	return dataText(lookupPath(server.Document, "dataReplicationInfo.dataReplicationState"))
}

// drsEndReplication stops or disconnects a server. Both delete its points in
// time, as the API reference documents.
func drsEndReplication(state string) func(*request, *sql.Tx, *row) error {
	return func(q *request, tx *sql.Tx, r *row) error {
		if current := drsReplicationState(*r); current == state || current == replicationDisconnected {
			return serverConflict("The replication of the source server %s is already %s.", r.ID, current)
		}
		return endReplication(tx, q.now(), r, state)
	}
}

// drsStartReplication lets a stopped server receive reports again.
func drsStartReplication(_ *request, _ *sql.Tx, r *row) error {
	if state := drsReplicationState(*r); state != replicationStopped {
		return serverConflict("Only a stopped source server can start replication; %s is %s.", r.ID, state)
	}
	disks, _ := lookupPath(r.Document, "dataReplicationInfo.replicatedDisks").([]any)
	setReplication(*r, replicationStalled, disks)
	return nil
}

func drsDeletable(_ querier, r row) error {
	if state := drsReplicationState(r); state != replicationDisconnected {
		return serverConflict("The source server %s is %s. Disconnect it before you delete it.", r.ID, state)
	}
	return nil
}

// drsRecoverySnapshots serves DescribeRecoverySnapshots, newest first unless
// the request asks for ASC. The reference names no default order.
func drsRecoverySnapshots(q *request) (map[string]any, error) {
	id := dataText(q.input["sourceServerID"])
	if err := q.authorize(q.formatARN(q.b.spec.resource("sourceServer"), id, id, nil)); err != nil {
		return nil, err
	}
	within, err := filterPeriod(q.input["filters"], "fromDateTime", "toDateTime")
	if err != nil {
		return nil, err
	}
	server, err := serverRow(q, q.readStore(), "sourceServer", id)
	if err != nil {
		return nil, err
	}
	points, err := recoveryPoints(server)
	if err != nil {
		return nil, err
	}
	ascending := q.input["order"] == "ASC"
	if !ascending {
		slices.Reverse(points)
	}
	items, positions := []any{}, []int64{}
	for _, point := range points {
		if !within(point.Time) {
			continue
		}
		snapshots := []any{}
		for _, disk := range point.Disks {
			snapshots = append(snapshots, disk.Snapshot)
		}
		items = append(items, map[string]any{"snapshotID": point.ID, "sourceServerID": id, "expectedTimestamp": point.Time, "timestamp": point.Time, "ebsSnapshots": snapshots})
		if ascending {
			positions = append(positions, point.Number)
		} else {
			positions = append(positions, math.MaxInt64-point.Number)
		}
	}
	return documentPage(q, fingerprint(q.input, "maxResults", "nextToken"), items, func(i int) int64 { return positions[i] })
}

// drsStartRecovery launches a recovery or a drill, each server from the point
// in time the request names or from its newest one.
func drsStartRecovery(q *request) (map[string]any, error) {
	launch, purpose := serverLaunch{initiatedBy: "START_RECOVERY"}, "RECOVERY"
	if q.input["isDrill"] == true {
		launch.initiatedBy, purpose = "START_DRILL", "DRILL"
	}
	for _, item := range q.input["sourceServers"].([]any) {
		order := item.(map[string]any)
		launch.orders = append(launch.orders, launchOrder{dataText(order["sourceServerID"]), dataText(order["recoverySnapshotID"])})
	}
	launch.record = func(server row, started map[string]any) {
		started["type"] = purpose
		server.Document["lastLaunchResult"] = "FAILED"
		server.Document["lifeCycle"].(map[string]any)["lastLaunch"] = map[string]any{"initiated": started, "status": "FAILED"}
	}
	return launch.start(q)
}
