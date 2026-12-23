package catalog

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
)

// AWS IoT Greengrass core devices. On AWS the Greengrass nucleus of a device
// registers one and reports its status and components. The simulator runs no
// nucleus: every core device is a synthetic report of the simulator operator,
// kept as reported. No deployment ever reaches one or changes its report.
const ggCoreSchema = `
CREATE TABLE IF NOT EXISTS aws_gg_core_devices(
 region TEXT NOT NULL, thing TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 document TEXT NOT NULL, tags TEXT NOT NULL, reported_ms INTEGER NOT NULL,
 PRIMARY KEY(region,thing));
CREATE TABLE IF NOT EXISTS aws_gg_installed_components(
 region TEXT NOT NULL, thing TEXT NOT NULL, name TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 document TEXT NOT NULL, changed_ms INTEGER NOT NULL,
 PRIMARY KEY(region,thing,name),
 FOREIGN KEY(region,thing) REFERENCES aws_gg_core_devices(region,thing) ON DELETE CASCADE);
`

const (
	ggCoreDeviceLimit = 1000 // simulator choice: core devices kept per Region
	// ggNotDelivered is the reason of every effective deployment.
	ggNotDelivered = "The simulator runs no Greengrass nucleus: this deployment was never delivered to the core device and never ran on it."
)

// The members a device reports. The simulator sets every other member of the
// official shapes itself (times, tags) or never returns it.
var (
	ggDeviceMembers    = []string{"coreDeviceThingName", "coreVersion", "platform", "architecture", "runtime", "status"}
	ggInstalledMembers = []string{"componentName", "componentVersion", "lifecycleState", "isRoot"}
	ggCoreRuntimes     = []string{"aws_nucleus_classic", "aws_nucleus_lite"}
)

// GreengrassCoreReport is the synthetic status report of one core device.
// CoreDevice and InstalledComponents use the members of the official
// GetCoreDevice and ListInstalledComponents results.
type GreengrassCoreReport struct {
	Region              string         `json:"region"`
	CoreDevice          map[string]any `json:"coreDevice"`
	InstalledComponents []any          `json:"installedComponents"`
}

// ReportGreengrassCoreDevice registers a synthetic core device for an
// existing AWS IoT thing, or replaces its last report. It is not an AWS API;
// the server exposes it to the simulator operator only.
func (e *Engine) ReportGreengrassCoreDevice(ctx context.Context, report GreengrassCoreReport) (map[string]any, error) {
	if !slices.Contains(e.cfg.Regions, report.Region) {
		return nil, controlRefusal(http.StatusBadRequest, "Region %q is not served.", report.Region)
	}
	q := &request{e: e, region: report.Region, ctx: ctx}
	for _, b := range e.bindings {
		if b.spec.Model == ggModel {
			q.b = b
		}
	}
	out, err := q.ggReport(report)
	var f *fault
	if !errors.As(err, &f) {
		return out, err
	}
	status := http.StatusBadRequest
	switch f.kind {
	case "notfound":
		status = http.StatusNotFound
	case "limit":
		status = http.StatusConflict
	}
	return nil, controlRefusal(status, "%s", f.message)
}

// ggReportMembers accepts exactly the members a device reports, without
// control characters.
func ggReportMembers(at string, object map[string]any, required []string, optional ...string) error {
	for _, member := range required {
		if _, ok := object[member]; !ok {
			return invalid("%s.%s is required.", at, member)
		}
	}
	for member, value := range object {
		if !slices.Contains(required, member) && !slices.Contains(optional, member) {
			return invalid("%s.%s cannot be reported; the simulator sets or omits it.", at, member)
		}
		texts, ok := value.([]any)
		if !ok {
			texts = []any{value}
		}
		for _, text := range texts {
			if err := ggText(at+"."+member, dataText(text)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *request) ggReport(report GreengrassCoreReport) (map[string]any, error) {
	// The official shapes give the member names, types, lengths and enums.
	official := &decoder{model: q.b.model}
	decoded, err := official.decode("GetCoreDeviceResponse", report.CoreDevice, "coreDevice", 0)
	if err != nil {
		return nil, err
	}
	device := decoded.(map[string]any)
	if err := ggReportMembers("coreDevice", device, ggDeviceMembers); err != nil {
		return nil, err
	}
	thing := dataText(device["coreDeviceThingName"])
	if err := ggThingName(thing); err != nil {
		return nil, err
	}
	if !ggSemver.MatchString(dataText(device["coreVersion"])) || !slices.Contains(ggCoreRuntimes, dataText(device["runtime"])) {
		return nil, invalid("coreDevice.coreVersion must be a semantic version and coreDevice.runtime one of %s.", strings.Join(ggCoreRuntimes, ", "))
	}
	if decoded, err = official.decode("InstalledComponentList", report.InstalledComponents, "installedComponents", 0); err != nil {
		return nil, err
	}
	installed, names := decoded.([]any), []string{}
	for _, item := range installed {
		component := item.(map[string]any)
		if err := ggReportMembers("installedComponents", component, ggInstalledMembers, "lifecycleStateDetails", "lifecycleStatusCodes"); err != nil {
			return nil, err
		}
		name := dataText(component["componentName"])
		if strings.Contains(name, ":") || !ggSemver.MatchString(dataText(component["componentVersion"])) || slices.Contains(names, name) {
			return nil, invalid("Installed component %s needs a unique name without a colon and a semantic version.", name)
		}
		if component["lifecycleState"] == "BROKEN" && device["status"] == "HEALTHY" {
			return nil, invalid("A HEALTHY core device runs all components without issue, but component %s is BROKEN.", name)
		}
		names = append(names, name)
	}
	reported := q.now().UnixMilli()
	err = q.ggWrite(func(tx *sql.Tx) error {
		arn := iotARN(q, "thing", thing)
		if _, err := findARN(tx, "iot", arn); errors.Is(err, sql.ErrNoRows) {
			return ggFault("notfound", "thing", arn, "The AWS IoT thing %s does not exist.", arn)
		} else if err != nil {
			return err
		}
		var others int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_gg_core_devices WHERE region=? AND thing<>?", q.region, thing).Scan(&others); err != nil {
			return err
		}
		if others >= ggCoreDeviceLimit {
			return ggQuota("simulator-core-devices-per-region", "The simulator keeps at most %d core devices per Region.", ggCoreDeviceLimit)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_gg_core_devices VALUES(?,?,?,?,'{}',?) ON CONFLICT(region,thing) DO UPDATE SET document=excluded.document, reported_ms=excluded.reported_ms",
			q.region, thing, seq, ggJSON(device), reported); err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_gg_installed_components WHERE region=? AND thing=? AND name NOT IN (SELECT value FROM json_each(?))", q.region, thing, ggJSON(names)); err != nil {
			return err
		}
		for i, component := range installed {
			if seq, err = nextSeq(tx); err != nil {
				return err
			}
			// The state change time moves only when the version or state differs from the last report.
			if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_gg_installed_components VALUES(?,?,?,?,?,?) ON CONFLICT(region,thing,name) DO UPDATE SET document=excluded.document,
				changed_ms=CASE WHEN json_extract(document,'$.componentVersion')=json_extract(excluded.document,'$.componentVersion')
				 AND json_extract(document,'$.lifecycleState')=json_extract(excluded.document,'$.lifecycleState') THEN changed_ms ELSE excluded.changed_ms END`,
				q.region, thing, names[i], seq, ggJSON(component), reported); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"coreDeviceThingName": thing, "coreDeviceArn": q.ggCoreDeviceARN(thing), "lastStatusUpdateTimestamp": ggTime(reported)}, nil
}

const ggDeviceColumns = "SELECT seq,document,tags,reported_ms FROM aws_gg_core_devices WHERE region=?"

func ggScanDevice(s scanner) (int64, map[string]any, error) {
	var seq, reported int64
	var document, tags string
	if err := s.Scan(&seq, &document, &tags, &reported); err != nil {
		return 0, nil, err
	}
	device := map[string]any{"lastStatusUpdateTimestamp": ggTime(reported)}
	if err := ggDecode(document, &device); err != nil {
		return 0, nil, err
	}
	stored, err := ggTagsOf(tags)
	device["tags"] = stored
	return seq, device, err
}

// ggCoreDevice serves the core device operations.
func (q *request) ggCoreDevice() (map[string]any, error) {
	if q.op.Name == "ListCoreDevices" {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		group, status, runtime := dataText(q.input["thingGroupArn"]), dataText(q.input["status"]), dataText(q.input["runtime"])
		// thingGroupArn selects devices that successfully deployed a
		// deployment of that group; no deployment ever succeeds here.
		return q.ggPage(q.e.store.db, "coreDevices", ggJSON([]string{group, status, runtime}),
			ggDeviceColumns+" AND ?='' AND ? IN ('',json_extract(document,'$.status')) AND ? IN ('',json_extract(document,'$.runtime'))",
			[]any{q.region, group, status, runtime}, ggScanDevice)
	}
	thing := dataText(q.input["coreDeviceThingName"])
	if err := ggThingName(thing); err != nil {
		return nil, err
	}
	if err := q.authorize(q.ggCoreDeviceARN(thing)); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err := q.ggWrite(func(tx *sql.Tx) error {
		_, device, err := ggScanDevice(tx.QueryRowContext(q.ctx, ggDeviceColumns+" AND thing=?", q.region, thing))
		if errors.Is(err, sql.ErrNoRows) {
			return ggFault("notfound", ggResourceCore, thing, "The core device %s does not exist.", thing)
		}
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "GetCoreDevice":
			out = device
		case "ListInstalledComponents":
			out, err = q.ggInstalledComponents(tx, thing, device["lastStatusUpdateTimestamp"])
		case "ListEffectiveDeployments":
			out, err = q.ggEffectiveDeployments(tx, thing)
		case "DeleteCoreDevice":
			err = exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_gg_core_devices WHERE region=? AND thing=?", q.region, thing))
		}
		return err
	})
	return out, err
}

func (q *request) ggInstalledComponents(tx *sql.Tx, thing string, reported any) (map[string]any, error) {
	filter := dataText(q.input["topologyFilter"]) // ROOT is the documented default
	return q.ggPage(tx, "installedComponents", ggJSON([]string{thing, filter}),
		"SELECT seq,document,changed_ms FROM aws_gg_installed_components WHERE region=? AND thing=? AND (?='ALL' OR json_extract(document,'$.isRoot'))",
		[]any{q.region, thing, filter}, func(s scanner) (int64, map[string]any, error) {
			var seq, changed int64
			var document string
			if err := s.Scan(&seq, &document, &changed); err != nil {
				return 0, nil, err
			}
			item := map[string]any{"lastReportedTimestamp": reported, "lastStatusChangeTimestamp": ggTime(changed)}
			err := ggDecode(document, &item)
			return seq, item, err
		})
}

// ggEffectiveDeployments lists the stored deployments that target the thing
// or a thing group it is a member of now. Nothing delivers one: an ACTIVE
// deployment stays QUEUED on the device until it is canceled.
func (q *request) ggEffectiveDeployments(tx *sql.Tx, thing string) (map[string]any, error) {
	arn := iotARN(q, "thing", thing)
	return q.ggPage(tx, "effectiveDeployments", ggJSON([]string{thing}), "SELECT "+ggDeploymentColumns+` FROM aws_gg_deployments d WHERE region=? AND (target=? OR target IN (
		SELECT g.arn FROM aws_iot_group_members m
		JOIN aws_catalog_resources t ON t.service='iot' AND t.region=m.region AND t.kind='thing' AND t.parent='' AND t.id=m.thing_id
		JOIN aws_catalog_resources g ON g.service='iot' AND g.region=m.region AND g.kind='thingGroup' AND g.parent='' AND g.id=m.group_id
		WHERE m.region=d.region AND t.arn=?))`,
		[]any{q.region, arn, arn}, func(s scanner) (int64, map[string]any, error) {
			d, err := ggScanDeployment(s)
			status := "QUEUED"
			if d.status != "ACTIVE" {
				status = "CANCELED"
			}
			return d.seq, map[string]any{"deploymentId": d.id, "deploymentName": d.name.String, "targetArn": d.target,
				"coreDeviceExecutionStatus": status, "reason": ggNotDelivered,
				"creationTimestamp": ggTime(d.created), "modifiedTimestamp": ggTime(d.modified)}, err
		})
}
