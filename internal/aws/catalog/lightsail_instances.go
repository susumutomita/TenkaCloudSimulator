package catalog

import (
	"database/sql"
	"fmt"
	"regexp"
)

const (
	// lightsailInstanceLimit is the documented default quota of 20 vCPUs of
	// instances per Region: every bundle served here has 2 vCPUs.
	lightsailInstanceLimit = 10
	lightsailHostDisks     = 15    // documented quota of disks per instance
	lightsailAttachedGB    = 20000 // documented quota of attached disk space per Region
	// lightsailNotRunning is the operationDetails of a launch. The operation is
	// reported as Started and never as terminal, and the instance as pending.
	lightsailNotRunning = "The simulator runs no virtual machine: the instance stays pending and never becomes running."
)

// lightsailStateCodes are the codes of the states an instance record can have.
var lightsailStateCodes = map[string]int64{"pending": 0, "stopped": 80}

var lightsailName = regexp.MustCompile(`^\w[\w\-]*\w$`)

// The blueprints and bundles are the records the AWS CLI reference shows in
// its examples of get-blueprints and get-bundles, without the marketing text.
// Every one is active, for LINUX_UNIX and without a minimum power, so each
// blueprint fits each bundle.
var lightsailBlueprints = []map[string]any{
	lightsailBlueprint("wordpress", "WordPress", "wordpress", "6.5.3-0", "B00NN8Y43U"),
	lightsailBlueprint("lamp_8_bitnami", "LAMP (PHP 8)", "lamp_8", "8.2.18-4", "prodview-6g3gzfcih6dvu"),
	lightsailBlueprint("nodejs", "Node.js", "node", "18.20.2-0", "B00NNZUAKO"),
}

var lightsailBundles = []map[string]any{
	lightsailBundle("nano", "Nano", 5, 20, 298, 0.5, 1024),
	lightsailBundle("micro", "Micro", 7, 40, 500, 1, 2048),
	lightsailBundle("small", "Small", 12, 60, 1000, 2, 3072),
}

func lightsailBlueprint(id, name, group, version, product string) map[string]any {
	url := "https://aws.amazon.com/marketplace/pp/" + product
	return map[string]any{"blueprintId": id, "name": name, "group": group, "type": "app", "isActive": true, "minPower": int64(0),
		"version": version, "versionCode": "1", "productUrl": url, "licenseUrl": url + "#pdp-usage", "platform": "LINUX_UNIX"}
}

func lightsailBundle(size, name string, price float64, disk, power int64, ram float64, transfer int64) map[string]any {
	return map[string]any{"bundleId": size + "_3_0", "name": name, "instanceType": size, "price": price, "cpuCount": int64(2), "diskSizeInGb": disk,
		"isActive": true, "power": power, "ramSizeInGb": ram, "transferPerMonthInGb": transfer, "supportedPlatforms": []any{"LINUX_UNIX"}}
}

// lightsailSupplied serves a fixed list of AWS-owned records.
func lightsailSupplied(records []map[string]any) func(*Config) []map[string]any {
	return func(*Config) []map[string]any { return records }
}

// lightsailRecord finds the record a create request names.
func lightsailRecord(records []map[string]any, member, id string) (map[string]any, error) {
	for _, record := range records {
		if record[member] == id {
			return record, nil
		}
	}
	return nil, &fault{kind: "notfound", code: "NotFoundException", message: fmt.Sprintf("The %s %s does not exist.", member, id)}
}

// lightsailFailed refuses a change the present state does not allow.
func lightsailFailed(format string, args ...any) error {
	return &fault{kind: "validation", code: "OperationFailureException", message: fmt.Sprintf(format, args...)}
}

func lightsailStateView(state string) map[string]any {
	return map[string]any{"code": lightsailStateCodes[state], "name": state}
}

// lightsailInstanceView adds to a rendered instance its state and what is
// attached to it. An address is reported only when a static IP is attached.
func lightsailInstanceView(q *request, out map[string]any, r lightsailRow, attached []lightsailRow) {
	disks := []any{}
	out["isStaticIp"] = false
	for _, other := range attached {
		if other.kind == "StaticIp" {
			out["isStaticIp"], out["publicIpAddress"] = true, other.doc["ipAddress"]
			continue
		}
		disks = append(disks, other.view(q))
	}
	hardware := map[string]any{"disks": disks}
	size, _ := r.doc["hardware"].(map[string]any)
	for member, value := range size {
		hardware[member] = value
	}
	out["state"], out["hardware"] = lightsailStateView(r.state), hardware
}

// lightsailLaunch turns the record of a change into one of a launch that has
// started and never ends.
func lightsailLaunch(operation map[string]any) map[string]any {
	operation["status"], operation["isTerminal"], operation["operationDetails"] = "Started", false, lightsailNotRunning
	return operation
}

func lightsailCreateInstances(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	location, err := q.lightsailPlacement()
	if err != nil {
		return nil, err
	}
	for _, member := range []string{"customImageName", "keyPairName", "userData"} {
		if lightsailText(q.input[member]) != "" {
			return nil, lightsailInvalid("%s is not supported by this simulator: no instance boots, no key pair is stored and custom images are discontinued.", member)
		}
	}
	addresses := lightsailText(q.input["ipAddressType"])
	switch addresses {
	case "":
		addresses = "dualstack"
	case "ipv6":
		return nil, lightsailInvalid("ipAddressType ipv6 needs an IPv6-only bundle, and this simulator lists none.")
	}
	blueprint, err := lightsailRecord(lightsailBlueprints, "blueprintId", lightsailText(q.input["blueprintId"]))
	if err != nil {
		return nil, err
	}
	bundle, err := lightsailRecord(lightsailBundles, "bundleId", lightsailText(q.input["bundleId"]))
	if err != nil {
		return nil, err
	}
	tags, err := lightsailTags(q.input["tags"], nil)
	if err != nil {
		return nil, err
	}
	names, _ := q.input["instanceNames"].([]any)
	if len(names) == 0 {
		return nil, lightsailInvalid("instanceNames needs at least one name.")
	}
	doc := map[string]any{
		"createdAt": q.now(), "location": location, "addOns": []any{}, "ipAddressType": addresses,
		"blueprintId": blueprint["blueprintId"], "blueprintName": blueprint["name"], "bundleId": bundle["bundleId"],
		"hardware":   map[string]any{"cpuCount": bundle["cpuCount"], "ramSizeInGb": bundle["ramSizeInGb"]},
		"networking": map[string]any{"monthlyTransfer": map[string]any{"gbPerMonthAllocated": bundle["transferPerMonthInGb"]}},
	}
	return q.lightsailChange(func(tx *sql.Tx) ([]any, error) {
		n, err := q.lightsailCount(tx, "Instance")
		if err != nil {
			return nil, err
		}
		if n+len(names) > lightsailInstanceLimit {
			return nil, lightsailInvalid("The Region holds at most %d instances of 2 vCPUs, the default quota of 20 vCPUs.", lightsailInstanceLimit)
		}
		var operations []any
		for _, name := range names {
			row := lightsailRow{kind: "Instance", name: lightsailText(name), doc: doc, tags: tags, state: "pending"}
			if !lightsailName.MatchString(row.name) {
				return nil, lightsailInvalid("The instance name %q must have at least 2 letters, digits, - or _ and must not start or end with -.", row.name)
			}
			operation, err := q.lightsailInsert(tx, row, "CreateInstance")
			if err != nil {
				return nil, err
			}
			operations = append(operations, lightsailLaunch(operation))
		}
		return operations, nil
	})
}

func lightsailGetState(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	row, err := q.lightsailNamed(q.e.store.db, "Instance", lightsailText(q.input["instanceName"]))
	if err != nil {
		return nil, err
	}
	return q.lightsailProject(map[string]any{"state": lightsailStateView(row.state)})
}

// lightsailSwitch starts or stops an instance record. AWS stops a running
// instance; pending, a requested start, takes that place here. force, which
// AWS accepts in every state that is left, also stops a stopped instance.
func lightsailSwitch(state string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		authorized, err := q.lightsailTarget(lightsailText(q.input["instanceName"]), "Instance")
		if err != nil {
			return nil, err
		}
		force, _ := q.input["force"].(bool)
		return q.lightsailChange(func(tx *sql.Tx) ([]any, error) {
			current, err := q.lightsailCurrent(tx, authorized)
			if err != nil {
				return nil, err
			}
			if current.state == state && !force {
				return nil, lightsailFailed("The instance %s is already %s.", current.name, state)
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_lightsail_resources SET state=? WHERE seq=?", state, current.seq)); err != nil {
				return nil, err
			}
			operation, err := q.lightsailOperation(current, q.op.Name, "")
			if err == nil && state == "pending" {
				operation = lightsailLaunch(operation)
			}
			return []any{operation}, err
		})
	}
}

// lightsailSetHost attaches a disk or a static IP to an instance, or detaches
// it, and reports the change for both resources.
func (q *request) lightsailSetHost(tx *sql.Tx, r, host lightsailRow, attach bool) ([]any, error) {
	operation, seq, path := "Detach"+r.kind, sql.NullInt64{}, sql.NullString{}
	if attach {
		operation, seq = "Attach"+r.kind, sql.NullInt64{Int64: host.seq, Valid: true}
		path.String, path.Valid = q.input["diskPath"].(string)
	}
	if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_lightsail_resources SET host=?, path=? WHERE seq=?", seq, path, r.seq)); err != nil {
		return nil, err
	}
	first, err := q.lightsailOperation(r, operation, host.name)
	if err != nil {
		return nil, err
	}
	second, err := q.lightsailOperation(host, operation, r.name)
	return []any{first, second}, err
}

// lightsailAttach attaches a disk or a static IP to an instance. The service
// authorization reference lists the instance as a resource of AttachStaticIp
// and only the disk as one of AttachDisk.
func lightsailAttach(kind, nameMember string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		authorized, err := q.lightsailTarget(lightsailText(q.input[nameMember]), kind)
		if err != nil {
			return nil, err
		}
		var instance lightsailRow
		if name := lightsailText(q.input["instanceName"]); kind == "StaticIp" {
			instance, err = q.lightsailTarget(name, "Instance")
		} else {
			instance, err = q.lightsailNamed(q.e.store.db, "Instance", name)
		}
		if err != nil {
			return nil, err
		}
		if mount, _ := q.input["autoMounting"].(bool); mount {
			return nil, lightsailInvalid("autoMounting applies to Lightsail for Research only, which this simulator does not serve.")
		}
		return q.lightsailChange(func(tx *sql.Tx) ([]any, error) {
			current, err := q.lightsailCurrent(tx, authorized)
			if err != nil {
				return nil, err
			}
			host, err := q.lightsailCurrent(tx, instance)
			if err != nil {
				return nil, err
			}
			if current.host != "" {
				return nil, lightsailFailed("The %s %s is already attached to the instance %s.", lightsailKindLabel(kind), current.name, current.host)
			}
			if err := q.lightsailRoom(tx, current, host); err != nil {
				return nil, err
			}
			return q.lightsailSetHost(tx, current, host, true)
		})
	}
}

// lightsailRoom refuses an attachment the instance or the Region has no room for.
func (q *request) lightsailRoom(tx *sql.Tx, r, host lightsailRow) error {
	attached, err := q.lightsailAttached(tx, host)
	if err != nil {
		return err
	}
	disks := 0
	for _, other := range attached {
		if other.kind != r.kind {
			continue
		}
		if r.kind == "StaticIp" {
			return lightsailFailed("The instance %s already has the static IP %s; an instance has at most one.", host.name, other.name)
		}
		if disks++; other.path == q.input["diskPath"] {
			return lightsailInvalid("The disk path %s of the instance %s is used by the disk %s.", other.path, host.name, other.name)
		}
	}
	if r.kind == "StaticIp" {
		return nil
	}
	if disks >= lightsailHostDisks {
		return lightsailInvalid("The instance %s already has %d disks, the quota per instance.", host.name, lightsailHostDisks)
	}
	if r.zone() != host.zone() {
		return lightsailInvalid("The disk %s is in %s and the instance %s in %s; both must be in the same Availability Zone.", r.name, r.zone(), host.name, host.zone())
	}
	var total int64
	if err := tx.QueryRowContext(q.ctx, `SELECT coalesce(sum(CASE WHEN json_valid(document) THEN json_extract(document,'$.sizeInGb') END),0)
		FROM aws_lightsail_resources WHERE region=? AND kind='Disk' AND (host IS NOT NULL OR seq=?)`, q.region, r.seq).Scan(&total); err != nil {
		return err
	}
	if total > lightsailAttachedGB {
		return lightsailInvalid("The Region allows %d GB of attached disk space, the documented quota.", lightsailAttachedGB)
	}
	return nil
}

// lightsailDetach detaches a disk from a stopped instance or a static IP from
// an instance in any state.
func lightsailDetach(kind, nameMember string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		authorized, err := q.lightsailTarget(lightsailText(q.input[nameMember]), kind)
		if err != nil {
			return nil, err
		}
		return q.lightsailChange(func(tx *sql.Tx) ([]any, error) {
			current, err := q.lightsailCurrent(tx, authorized)
			if err != nil {
				return nil, err
			}
			if current.host == "" {
				return nil, lightsailFailed("The %s %s is not attached.", lightsailKindLabel(kind), current.name)
			}
			host, err := q.lightsailNamed(tx, "Instance", current.host)
			if err != nil {
				return nil, err
			}
			if kind == "Disk" && host.state != "stopped" {
				return nil, lightsailFailed("The instance %s is %s; stop it before you detach the disk %s.", host.name, host.state, current.name)
			}
			return q.lightsailSetHost(tx, current, host, false)
		})
	}
}
