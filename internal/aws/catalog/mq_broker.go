package catalog

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Amazon MQ accepts a major.minor series or a major.minor.patch release.
// The simulator checks ordering, not whether a release is offered in AWS.
func mqVersion(version string) []uint64 {
	parts := strings.Split(version, ".")
	if len(parts) != 2 && len(parts) != 3 {
		return nil
	}
	numbers := make([]uint64, len(parts))
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil || len(part) > 1 && part[0] == '0' {
			return nil
		}
		numbers[i] = n
	}
	return numbers
}

func mqUpgradeRule(b mqBroker) error {
	current := mqVersion(b.EngineVersion)
	// A broker saved before syntax validation may need a valid replacement.
	if b.EngineVersion != "" && current == nil && b.PendingEngineVersion == "" {
		return invalid("EngineVersion must be major.minor or major.minor.patch.")
	}
	versions := [][]uint64{current}
	if b.PendingEngineVersion != "" {
		next := mqVersion(b.PendingEngineVersion)
		if next == nil {
			return invalid("EngineVersion must be major.minor or major.minor.patch.")
		}
		// A series does not identify a patch. Compare only the specified parts.
		n := min(len(current), len(next))
		if slices.Compare(next[:n], current[:n]) < 0 {
			return invalid("EngineVersion cannot be lower than the current broker version.")
		}
		versions = append(versions, next)
	}
	if b.AutoMinorVersionUpgrade {
		return nil
	}
	// The switch takes effect immediately, before a pending upgrade is applied.
	if current == nil {
		return invalid("EngineVersion is required when AutoMinorVersionUpgrade is false: the simulator does not know the default latest version, which may require the upgrade.")
	}
	for _, version := range versions {
		if b.EngineType == "ACTIVEMQ" && slices.Compare(version[:2], []uint64{5, 18}) >= 0 ||
			b.EngineType == "RABBITMQ" && slices.Compare(version[:2], []uint64{3, 13}) >= 0 {
			return invalid("AutoMinorVersionUpgrade must be true for ActiveMQ 5.18 and above and RabbitMQ 3.13 and above.")
		}
	}
	return nil
}

func mqCheckLogs(value any) error {
	logs, _ := value.(map[string]any)
	for _, k := range []string{"General", "Audit"} {
		if on, _ := logs[k].(bool); on {
			return &fault{kind: "unsupported", message: "CloudWatch log delivery is not supported; Logs may only disable logging."}
		}
	}
	return nil
}

func mqCheckMaintenance(value any) (map[string]any, error) {
	m, _ := value.(map[string]any)
	zone, _ := m["TimeZone"].(string)
	if zone != "" && zone != "UTC" {
		return nil, invalid("Only the UTC time zone is supported.")
	}
	if tod, _ := m["TimeOfDay"].(string); !mqTimeOfDay.MatchString(tod) {
		return nil, invalid("TimeOfDay must use the 24-hour HH:MM format.")
	}
	return map[string]any{"DayOfWeek": m["DayOfWeek"], "TimeOfDay": m["TimeOfDay"], "TimeZone": "UTC"}, nil
}

func mqStrings(value any) []string {
	list, _ := value.([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		out = append(out, v.(string))
	}
	return out
}

func mqCheckSecurityGroups(groups []string, max int) error {
	if len(groups) < 1 || len(groups) > max {
		return invalid("SecurityGroups must hold 1 to %d groups.", max)
	}
	for _, g := range groups {
		if g == "" || len(g) > 255 {
			return invalid("A security group identifier must be 1 to 255 characters.")
		}
	}
	return nil
}

func mqCheckPassword(password string) error {
	if utf8.RuneCountInString(password) < 12 || strings.ContainsAny(password, ",:=") {
		return invalid("A password must be at least 12 characters and must not contain commas, colons or equal signs.")
	}
	unique := map[rune]bool{}
	for _, r := range password {
		unique[r] = true
	}
	if len(unique) < 4 {
		return invalid("A password must contain at least 4 unique characters.")
	}
	return nil
}

type mqUserInput struct {
	Name    string
	Console bool
	Groups  []string
}

func mqCheckUser(engine string, in map[string]any, name string) (mqUserInput, error) {
	u := mqUserInput{Name: name}
	if engine == "RABBITMQ" {
		if !mqRabbitUser.MatchString(name) || name == "guest" {
			return u, invalid("A RabbitMQ username is 2-100 letters, digits, dashes, periods or underscores and is not guest.")
		}
		if _, ok := in["ConsoleAccess"]; ok {
			return u, invalid("ConsoleAccess does not apply to RabbitMQ brokers.")
		}
		if _, ok := in["Groups"]; ok {
			return u, invalid("Groups does not apply to RabbitMQ brokers.")
		}
	} else if !mqActiveUser.MatchString(name) {
		return u, invalid("An ActiveMQ username is 2-100 letters, digits, dashes, periods, underscores or tildes.")
	}
	if pw, ok := in["Password"].(string); ok {
		if err := mqCheckPassword(pw); err != nil {
			return u, err
		}
	}
	if replication, _ := in["ReplicationUser"].(bool); replication {
		return u, &fault{kind: "unsupported", message: "Data replication users are not supported."}
	}
	u.Console, _ = in["ConsoleAccess"].(bool)
	u.Groups = mqStrings(in["Groups"])
	if len(u.Groups) > 20 {
		return u, invalid("A user belongs to at most 20 groups.")
	}
	for _, g := range u.Groups {
		if !mqActiveUser.MatchString(g) {
			return u, invalid("A group is 2-100 letters, digits, dashes, periods, underscores or tildes.")
		}
	}
	return u, nil
}

func mqRefused(q *request, members ...string) error {
	for _, m := range members {
		if _, ok := q.input[m]; ok {
			return &fault{kind: "unsupported", message: m + " is not supported by the simulator."}
		}
	}
	return nil
}

// mqResolveConfig checks a Configuration reference inside the transaction:
// it must exist in this Region, match the engine type and name an existing
// revision (the latest when none is given).
func (q *request) mqResolveConfig(db querier, value any, engine string) (*mqRevisionRef, error) {
	m, ok := value.(map[string]any)
	if !ok {
		return nil, nil
	}
	id, _ := m["Id"].(string)
	r, found, err := q.mqRowByID(db, "configuration", id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, invalid("Configuration %s was not found.", id)
	}
	c, err := q.mqConfigOf(r)
	if err != nil {
		return nil, err
	}
	if c.EngineType != engine {
		return nil, invalid("The configuration is for engine type %s.", c.EngineType)
	}
	rev := c.LatestRevision.Revision
	if n, ok := m["Revision"].(int64); ok {
		if n < 1 || n > rev {
			return nil, invalid("Revision %d does not exist.", n)
		}
		rev = n
	}
	return &mqRevisionRef{Id: id, Revision: rev}, nil
}

func (q *request) mqUsersOf(db querier, arn string) ([]string, error) {
	rows, err := db.Query("SELECT username FROM aws_mq_users WHERE broker=? ORDER BY id", arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func mqRefMap(r *mqRevisionRef) map[string]any {
	return map[string]any{"Id": r.Id, "Revision": r.Revision}
}

func mqCreateBroker(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := mqRefused(q, "LdapServerMetadata", "DataReplicationPrimaryBrokerArn"); err != nil {
		return nil, err
	}
	if err := mqNoReplication(q); err != nil {
		return nil, err
	}
	if s, _ := q.input["AuthenticationStrategy"].(string); s != "" && s != "SIMPLE" {
		return nil, &fault{kind: "unsupported", message: "Only the SIMPLE authentication strategy is supported."}
	}
	if err := mqCheckLogs(q.input["Logs"]); err != nil {
		return nil, err
	}
	name, _ := q.input["BrokerName"].(string)
	if !mqBrokerName.MatchString(name) {
		return nil, invalid("BrokerName must be 1-50 letters, digits, dashes or underscores.")
	}
	b := mqBroker{Phase: "creating", PubliclyAccessible: q.input["PubliclyAccessible"].(bool), AutoMinorVersionUpgrade: true}
	b.EngineType, _ = q.input["EngineType"].(string)
	b.DeploymentMode, _ = q.input["DeploymentMode"].(string)
	b.HostInstanceType, _ = q.input["HostInstanceType"].(string)
	if version, ok := q.input["EngineVersion"].(string); ok {
		if version == "" {
			return nil, invalid("EngineVersion is empty.")
		}
		b.EngineVersion = version
	}
	b.StorageType, _ = q.input["StorageType"].(string)
	b.CreatorRequestId, _ = q.input["CreatorRequestId"].(string)
	if b.HostInstanceType == "" || len(b.HostInstanceType) > 64 || len(b.EngineVersion) > 32 || len(b.CreatorRequestId) > 64 {
		return nil, invalid("HostInstanceType, EngineVersion or CreatorRequestId is empty or too long.")
	}
	if v, ok := q.input["AutoMinorVersionUpgrade"].(bool); ok {
		b.AutoMinorVersionUpgrade = v
	}
	if err := mqUpgradeRule(b); err != nil {
		return nil, err
	}
	if b.StorageType == "EFS" && b.EngineType == "RABBITMQ" {
		return nil, invalid("EFS storage is not supported for RabbitMQ.")
	}
	if enc, ok := q.input["EncryptionOptions"].(map[string]any); ok {
		owned := enc["UseAwsOwnedKey"].(bool)
		kms, _ := enc["KmsKeyId"].(string)
		if owned && kms != "" || !owned && kms == "" {
			return nil, invalid("EncryptionOptions needs either UseAwsOwnedKey true or a KmsKeyId.")
		}
		if kms != "" {
			return nil, &fault{kind: "unsupported", message: "Customer managed keys are not checked or used; only AWS owned keys are supported."}
		}
		b.EncryptionOwned = &owned
	}
	b.SubnetIds = mqStrings(q.input["SubnetIds"])
	if b.DeploymentMode == "CLUSTER_MULTI_AZ" && b.EngineType != "RABBITMQ" || b.DeploymentMode == "ACTIVE_STANDBY_MULTI_AZ" && b.EngineType != "ACTIVEMQ" {
		return nil, invalid("%s is a deployment mode of %s brokers only.", b.DeploymentMode, map[string]string{"CLUSTER_MULTI_AZ": "RabbitMQ", "ACTIVE_STANDBY_MULTI_AZ": "ActiveMQ"}[b.DeploymentMode])
	}
	switch {
	case b.DeploymentMode == "SINGLE_INSTANCE" && len(b.SubnetIds) != 1:
		return nil, invalid("A SINGLE_INSTANCE deployment requires one subnet.")
	case b.DeploymentMode == "ACTIVE_STANDBY_MULTI_AZ" && b.EngineType == "ACTIVEMQ" && len(b.SubnetIds) != 2:
		return nil, invalid("An ACTIVE_STANDBY_MULTI_AZ ActiveMQ deployment requires two subnets.")
	case b.DeploymentMode == "CLUSTER_MULTI_AZ" && b.EngineType == "RABBITMQ" && !b.PubliclyAccessible && len(b.SubnetIds) < 1:
		return nil, invalid("A CLUSTER_MULTI_AZ RabbitMQ deployment without public accessibility requires at least one subnet.")
	}
	if _, ok := q.input["SecurityGroups"]; ok {
		b.SecurityGroups = mqStrings(q.input["SecurityGroups"])
		if err := mqCheckSecurityGroups(b.SecurityGroups, 125); err != nil {
			return nil, err
		}
	}
	if m, ok := q.input["MaintenanceWindowStartTime"]; ok {
		var err error
		if b.Maintenance, err = mqCheckMaintenance(m); err != nil {
			return nil, err
		}
	}
	tags := mqTagsOf(q.input["Tags"])
	if err := mqCheckTags(tags); err != nil {
		return nil, err
	}
	var users []mqUserInput
	seen := map[string]bool{}
	list, _ := q.input["Users"].([]any)
	if len(list) > mqMaxUsers || b.EngineType == "RABBITMQ" && len(list) != 1 {
		return nil, invalid("An ActiveMQ broker takes at most %d users; a RabbitMQ broker takes exactly one administrative user.", mqMaxUsers)
	}
	for _, item := range list {
		in := item.(map[string]any)
		name, _ := in["Username"].(string)
		u, err := mqCheckUser(b.EngineType, in, name)
		if err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, invalid("Username %s is listed twice.", name)
		}
		seen[name] = true
		users = append(users, u)
	}
	// Passwords are left out so no digest of one is stored; a replay that
	// differs only in a password therefore returns the existing broker.
	b.Fingerprint = fingerprint(mqReplayIdentity(q.input))
	b.CreatedMS = q.now().UnixMilli()
	b.Since = b.CreatedMS
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		existing, err := list2(tx, q.region)
		if err != nil {
			return err
		}
		live := 0
		for _, r := range existing {
			old, err := q.mqBrokerOf(r)
			if err != nil {
				return err
			}
			if _, gone := old.state(q.now()); gone {
				if err := deleteRow(tx, r); err != nil {
					return err
				}
				continue
			}
			live++
			if b.CreatorRequestId != "" && old.CreatorRequestId == b.CreatorRequestId {
				if old.Fingerprint != b.Fingerprint && old.Fingerprint != mqLegacyFingerprint(q.input) && old.Fingerprint != mqZoneSentFingerprint(q.input) {
					return mqConflict("The CreatorRequestId was used with different parameters.")
				}
				out = map[string]any{"BrokerArn": r.ARN, "BrokerId": r.ID}
				return nil
			}
			if r.Name == name {
				return mqConflict("A broker named %s already exists.", name)
			}
		}
		if live >= mqMaxBrokers {
			return &fault{kind: "limit", message: "The simulator supports at most 50 brokers per Region."}
		}
		if b.Current, err = q.mqResolveConfig(tx, q.input["Configuration"], b.EngineType); err != nil {
			return err
		}
		id := newID("uuid", "")
		id = "b-" + id
		doc, err := encodeDoc(b)
		if err != nil {
			return err
		}
		r := row{Service: "mq", Region: q.region, Kind: "broker", ID: id, Name: name, ARN: q.mqARN("broker", id, name), Document: doc, Tags: tags}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		for _, u := range users {
			if err := mqInsertUser(tx, r.ARN, u); err != nil {
				return err
			}
		}
		out = map[string]any{"BrokerArn": r.ARN, "BrokerId": id}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.mqOutput(out)
}

func list2(tx *sql.Tx, region string) ([]row, error) { return list(tx, "mq", region, "broker", "") }

func mqInsertUser(tx *sql.Tx, broker string, u mqUserInput) error {
	groups, _ := encodeDoc(map[string]any{"g": u.Groups})
	raw, _ := jsonMarshal(groups["g"])
	console := 0
	if u.Console {
		console = 1
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_mq_users(broker,username,console,groups) VALUES(?,?,?,?)", broker, u.Name, console, string(raw)))
}

func (q *request) mqBrokerDescription(r row, b mqBroker) (map[string]any, error) {
	state, _ := b.state(q.now())
	users, err := q.mqUsersOf(q.e.store.db, r.ARN)
	if err != nil {
		return nil, err
	}
	summaries := make([]any, 0, len(users))
	for _, u := range users {
		summaries = append(summaries, map[string]any{"Username": u})
	}
	out := map[string]any{"AuthenticationStrategy": "SIMPLE", "AutoMinorVersionUpgrade": b.AutoMinorVersionUpgrade,
		"BrokerArn": r.ARN, "BrokerId": r.ID, "BrokerName": r.Name, "BrokerState": state,
		"Created": time.UnixMilli(b.CreatedMS).UTC().Format(time.RFC3339Nano), "DeploymentMode": b.DeploymentMode,
		"EngineType": b.EngineType, "HostInstanceType": b.HostInstanceType, "PubliclyAccessible": b.PubliclyAccessible,
		"Tags": mqTagMap(r.Tags), "Users": summaries}
	set := func(k string, v any, ok bool) {
		if ok {
			out[k] = v
		}
	}
	set("EngineVersion", b.EngineVersion, b.EngineVersion != "")
	set("StorageType", b.StorageType, b.StorageType != "")
	set("SubnetIds", b.SubnetIds, len(b.SubnetIds) > 0)
	set("SecurityGroups", b.SecurityGroups, len(b.SecurityGroups) > 0)
	set("MaintenanceWindowStartTime", b.Maintenance, b.Maintenance != nil)
	set("PendingEngineVersion", b.PendingEngineVersion, b.PendingEngineVersion != "")
	set("PendingHostInstanceType", b.PendingHostInstanceType, b.PendingHostInstanceType != "")
	set("PendingSecurityGroups", b.PendingSecurityGroups, len(b.PendingSecurityGroups) > 0)
	set("EncryptionOptions", map[string]any{"UseAwsOwnedKey": true}, b.EncryptionOwned != nil)
	if b.Current != nil || b.PendingConfig != nil || len(b.History) > 0 {
		cfg := map[string]any{}
		if b.Current != nil {
			cfg["Current"] = mqRefMap(b.Current)
		}
		if b.PendingConfig != nil {
			cfg["Pending"] = mqRefMap(b.PendingConfig)
		}
		if len(b.History) > 0 {
			history := []any{}
			for i := range b.History {
				history = append(history, mqRefMap(&b.History[i]))
			}
			cfg["History"] = history
		}
		out["Configurations"] = cfg
	}
	return out, nil
}

func mqDescribeBroker(q *request) (map[string]any, error) {
	r, b, err := q.mqTarget()
	if err != nil {
		return nil, err
	}
	out, err := q.mqBrokerDescription(r, b)
	if err != nil {
		return nil, err
	}
	return q.mqOutput(out)
}

func mqListBrokers(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, after, err := q.mqPage("")
	if err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, "mq", q.region, "broker", "")
	if err != nil {
		return nil, err
	}
	items, more, last := []any{}, false, int64(0)
	for _, r := range rows {
		b, err := q.mqBrokerOf(r)
		if err != nil {
			return nil, err
		}
		state, gone := b.state(q.now())
		if gone || r.Seq <= after {
			continue
		}
		if len(items) == limit {
			more = true
			break
		}
		items = append(items, map[string]any{"BrokerArn": r.ARN, "BrokerId": r.ID, "BrokerName": r.Name, "BrokerState": state,
			"Created": time.UnixMilli(b.CreatedMS).UTC().Format(time.RFC3339Nano), "DeploymentMode": b.DeploymentMode,
			"EngineType": b.EngineType, "HostInstanceType": b.HostInstanceType})
		last = r.Seq
	}
	out := map[string]any{"BrokerSummaries": items}
	q.mqNext("", more, last, out)
	return q.mqOutput(out)
}

func mqUpdateBroker(q *request) (map[string]any, error) {
	r, b, err := q.mqTarget()
	if err != nil {
		return nil, err
	}
	if err := mqRefused(q, "LdapServerMetadata"); err != nil {
		return nil, err
	}
	if err := mqNoReplication(q); err != nil {
		return nil, err
	}
	if s, _ := q.input["AuthenticationStrategy"].(string); s != "" && s != "SIMPLE" {
		return nil, &fault{kind: "unsupported", message: "Only the SIMPLE authentication strategy is supported."}
	}
	if err := mqCheckLogs(q.input["Logs"]); err != nil {
		return nil, err
	}
	if err := q.mqWritable(b); err != nil {
		return nil, err
	}
	out := map[string]any{"BrokerId": r.ID}
	if v, ok := q.input["EngineVersion"].(string); ok {
		if v == "" || len(v) > 32 {
			return nil, invalid("EngineVersion is empty or too long.")
		}
		b.PendingEngineVersion = v
		out["EngineVersion"] = v
	}
	if v, ok := q.input["HostInstanceType"].(string); ok {
		if v == "" || len(v) > 64 {
			return nil, invalid("HostInstanceType is empty or too long.")
		}
		b.PendingHostInstanceType = v
		out["HostInstanceType"] = v
	}
	if _, ok := q.input["SecurityGroups"]; ok {
		groups := mqStrings(q.input["SecurityGroups"])
		if err := mqCheckSecurityGroups(groups, 5); err != nil {
			return nil, err
		}
		b.PendingSecurityGroups = groups
		out["SecurityGroups"] = groups
	}
	if v, ok := q.input["AutoMinorVersionUpgrade"].(bool); ok {
		b.AutoMinorVersionUpgrade = v
		out["AutoMinorVersionUpgrade"] = v
	}
	if err := mqUpgradeRule(b); err != nil {
		return nil, err
	}
	if m, ok := q.input["MaintenanceWindowStartTime"]; ok {
		if b.Maintenance, err = mqCheckMaintenance(m); err != nil {
			return nil, err
		}
		out["MaintenanceWindowStartTime"] = b.Maintenance
	}
	err = q.commit(func(tx *sql.Tx) error {
		pending, err := q.mqResolveConfig(tx, q.input["Configuration"], b.EngineType)
		if err != nil {
			return err
		}
		if pending != nil {
			b.PendingConfig = pending
			out["Configuration"] = mqRefMap(pending)
		}
		if r.Document, err = encodeDoc(b); err != nil {
			return err
		}
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.mqOutput(out)
}

func mqRebootBroker(q *request) (map[string]any, error) {
	r, b, err := q.mqTarget()
	if err != nil {
		return nil, err
	}
	if err := q.mqWritable(b); err != nil {
		return nil, err
	}
	if b.PendingEngineVersion != "" {
		if err := mqUpgradeRule(b); err != nil {
			return nil, err
		}
		b.EngineVersion, b.PendingEngineVersion = b.PendingEngineVersion, ""
	}
	if b.PendingHostInstanceType != "" {
		b.HostInstanceType, b.PendingHostInstanceType = b.PendingHostInstanceType, ""
	}
	if b.PendingSecurityGroups != nil {
		b.SecurityGroups, b.PendingSecurityGroups = b.PendingSecurityGroups, nil
	}
	if b.PendingConfig != nil {
		if b.Current != nil {
			b.History = append(b.History, *b.Current)
		}
		b.Current, b.PendingConfig = b.PendingConfig, nil
	}
	b.Phase, b.Since = "rebooting", q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		if r.Document, err = encodeDoc(b); err != nil {
			return err
		}
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func mqDeleteBroker(q *request) (map[string]any, error) {
	r, b, err := q.mqTarget()
	if err != nil {
		return nil, err
	}
	if err := q.mqWritable(b); err != nil {
		return nil, err
	}
	b.Phase, b.Since = "deleting", q.now().UnixMilli()
	err = q.commit(func(tx *sql.Tx) error {
		if r.Document, err = encodeDoc(b); err != nil {
			return err
		}
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.mqOutput(map[string]any{"BrokerId": r.ID})
}

// mqReplayIdentity lists the CreateBroker members that identify a replay. It
// names members explicitly and copies only the non-secret parts of each user,
// so nothing derived from a password is ever hashed or stored.
//
// A value that the simulator accepts and then stores and reports exactly as
// it does an omitted member counts as omitted, so a replay that adds or drops
// it repeats the same request: AuthenticationStrategy SIMPLE and
// AutoMinorVersionUpgrade true (the defaults the model documents), a
// MaintenanceWindowStartTime TimeZone of UTC (the documented default and the
// only zone accepted) or empty, a Logs that turns no logging on, empty Tags
// and SubnetIds, DataReplicationMode NONE, and a user's ConsoleAccess false
// and empty Groups. Values that are refused never reach the comparison.
func mqReplayIdentity(input map[string]any) map[string]any {
	out := map[string]any{}
	for _, member := range []string{"BrokerName", "EngineType", "EngineVersion", "HostInstanceType", "DeploymentMode", "PubliclyAccessible",
		"AutoMinorVersionUpgrade", "AuthenticationStrategy", "StorageType", "SubnetIds", "SecurityGroups", "MaintenanceWindowStartTime",
		"Configuration", "EncryptionOptions", "Logs", "Tags", "DataReplicationMode"} {
		if v, ok := input[member]; ok {
			out[member] = v
		}
	}
	for member, omitted := range map[string]any{"AuthenticationStrategy": "SIMPLE", "AutoMinorVersionUpgrade": true, "DataReplicationMode": "NONE"} {
		if out[member] == omitted {
			delete(out, member)
		}
	}
	if logs, ok := out["Logs"].(map[string]any); ok && logs["General"] != true && logs["Audit"] != true {
		delete(out, "Logs")
	}
	if tags, ok := out["Tags"].(map[string]any); ok && len(tags) == 0 {
		delete(out, "Tags")
	}
	if subnets, ok := out["SubnetIds"].([]any); ok && len(subnets) == 0 {
		delete(out, "SubnetIds")
	}
	if window, ok := out["MaintenanceWindowStartTime"].(map[string]any); ok {
		if zone, sent := window["TimeZone"].(string); sent && (zone == "" || zone == "UTC") {
			// Copy the window: the input is still read after the identity.
			kept := map[string]any{}
			for k, v := range window {
				if k != "TimeZone" {
					kept[k] = v
				}
			}
			out["MaintenanceWindowStartTime"] = kept
		}
	}
	users := []any{}
	list, _ := input["Users"].([]any)
	for _, item := range list {
		user := item.(map[string]any)
		entry := map[string]any{"Username": user["Username"]}
		if console, _ := user["ConsoleAccess"].(bool); console {
			entry["ConsoleAccess"] = true
		}
		if groups, _ := user["Groups"].([]any); len(groups) > 0 {
			entry["Groups"] = groups
		}
		users = append(users, entry)
	}
	out["Users"] = users
	return out
}

// mqZoneSentFingerprint is the replay fingerprint a broker created before a
// UTC or empty TimeZone counted as omitted carries: the identity above with
// MaintenanceWindowStartTime as sent. Such a row keeps answering an identical
// replay with the same broker. Accepting it on a newer row widens nothing:
// this form equals a normalised identity only for a request that sends no
// such TimeZone, whose own normalised identity is the same.
func mqZoneSentFingerprint(input map[string]any) string {
	out := mqReplayIdentity(input)
	if window, ok := input["MaintenanceWindowStartTime"]; ok {
		out["MaintenanceWindowStartTime"] = window
	}
	return fingerprint(out)
}

// mqLegacyFingerprint is the replay fingerprint a broker created before the
// omitted-value rule above carries: every member as sent except
// DataReplicationMode NONE, and each user's Username, ConsoleAccess and Groups
// as sent, absent ones included. Such a row keeps answering an identical
// replay with the same broker, so this form stays as it was even when the
// members above change. Accepting this match on a newer row widens
// nothing: a request whose legacy identity equals a normalised identity sends
// no omitted-like value, so its own normalised identity is the same.
func mqLegacyFingerprint(input map[string]any) string {
	out := map[string]any{}
	for _, member := range []string{"BrokerName", "EngineType", "EngineVersion", "HostInstanceType", "DeploymentMode", "PubliclyAccessible",
		"AutoMinorVersionUpgrade", "AuthenticationStrategy", "StorageType", "SubnetIds", "SecurityGroups", "MaintenanceWindowStartTime",
		"Configuration", "EncryptionOptions", "Logs", "Tags", "DataReplicationMode"} {
		if v, ok := input[member]; ok {
			out[member] = v
		}
	}
	if out["DataReplicationMode"] == "NONE" {
		delete(out, "DataReplicationMode")
	}
	users := []any{}
	list, _ := input["Users"].([]any)
	for _, item := range list {
		user := item.(map[string]any)
		users = append(users, map[string]any{"Username": user["Username"], "ConsoleAccess": user["ConsoleAccess"], "Groups": user["Groups"]})
	}
	out["Users"] = users
	return fingerprint(out)
}

// mqNoReplication accepts DataReplicationMode NONE, which stores nothing, and
// refuses CRDR. The model documents no default for the member.
func mqNoReplication(q *request) error {
	if m, _ := q.input["DataReplicationMode"].(string); m != "" && m != "NONE" {
		return &fault{kind: "unsupported", message: "Data replication is not supported; only DataReplicationMode NONE is accepted."}
	}
	return nil
}
