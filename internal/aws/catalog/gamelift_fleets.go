package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Members of CreateFleet that configure managed EC2 hosting, Realtime scripts
// or the GameLift Agent. An Anywhere fleet of the simulator has none of them.
var glEC2Members = []string{"BuildId", "ScriptId", "ServerLaunchPath", "ServerLaunchParameters", "LogPaths", "EC2InstanceType",
	"EC2InboundPermissions", "RuntimeConfiguration", "PeerVpcAwsAccountId", "PeerVpcId", "FleetType", "InstanceRoleArn", "InstanceRoleCredentialsProvider"}

// glPolicy checks the documented quotas of a resource creation limit policy.
func glPolicy(input map[string]any) error {
	policy, ok := input["ResourceCreationLimitPolicy"].(map[string]any)
	if !ok {
		return nil
	}
	if n, ok := Number(policy["NewGameSessionsPerCreator"]); ok && n > glMaxSessionsCreator {
		return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("NewGameSessionsPerCreator is at most %d.", glMaxSessionsCreator)}
	}
	if n, ok := Number(policy["PolicyPeriodInMinutes"]); ok && n > glMaxPolicyPeriod {
		return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("PolicyPeriodInMinutes is at most %d.", glMaxPolicyPeriod)}
	}
	return nil
}

// glFleetMembers copies the mutable fleet attributes a request supplies.
func glFleetMembers(input, document map[string]any) {
	for _, member := range []string{"Name", "Description", "NewGameSessionProtectionPolicy", "ResourceCreationLimitPolicy", "MetricGroups", "AnywhereConfiguration"} {
		if value, ok := input[member]; ok {
			document[member] = value
		}
	}
}

func gameLiftCreateFleet(q *request) (map[string]any, error) {
	if compute, _ := q.input["ComputeType"].(string); compute != glAnywhereComputeType {
		return nil, Failure("InvalidRequestException", "Only Anywhere fleets (ComputeType ANYWHERE) are supported: the simulator launches no Amazon EC2 instance.")
	}
	if err := glRefuse(q.input, "it configures managed EC2 hosting, a Realtime script or the GameLift Agent, which the simulator does not run.", glEC2Members...); err != nil {
		return nil, err
	}
	if certificate, ok := q.input["CertificateConfiguration"].(map[string]any); ok && certificate["CertificateType"] != "DISABLED" {
		return nil, Failure("InvalidRequestException", "CertificateConfiguration GENERATED is not supported: the simulator issues no TLS certificate.")
	}
	if err := glTexts(q.input, "Name", "Description"); err != nil {
		return nil, err
	}
	if err := glPolicy(q.input); err != nil {
		return nil, err
	}
	var locations []any
	seen := map[string]bool{}
	items, _ := q.input["Locations"].([]any)
	for _, item := range items {
		name, _ := item.(map[string]any)["Location"].(string)
		if seen[name] {
			return nil, Failure("InvalidRequestException", "Location "+name+" is listed twice.")
		}
		if !strings.HasPrefix(name, "custom-") {
			return nil, Failure("InvalidRequestException", "An Anywhere fleet location must be a custom location; "+name+" is not.")
		}
		seen[name] = true
		locations = append(locations, name)
	}
	if len(locations) == 0 {
		return nil, Failure("InvalidRequestException", "An Anywhere fleet needs Locations with at least one custom location.")
	}
	if len(locations) > glFleetLocationLimit {
		return nil, &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("A fleet has at most %d locations.", glFleetLocationLimit)}
	}
	tags, err := q.glTags()
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	id = "fleet-" + id
	arn := q.glARN("fleet", id)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	// The service authorization reference lists iam:PassRole and
	// gamelift:TagResource as dependent actions of CreateFleet. The only role
	// a fleet passes is InstanceRoleArn, which is refused above.
	if err := q.glAuthorizeTags(tags, arn); err != nil {
		return nil, err
	}
	document := map[string]any{"FleetId": id, "FleetArn": arn, "ComputeType": glAnywhereComputeType, "Status": "ACTIVE",
		"CreationTime": q.now().Format(time.RFC3339Nano), "NewGameSessionProtectionPolicy": "NoProtection",
		"CertificateConfiguration": map[string]any{"CertificateType": "DISABLED"}, "Locations": locations}
	glFleetMembers(q.input, document)
	name, _ := document["Name"].(string)
	r := row{Service: glModel, Region: q.region, Kind: "fleet", ID: id, Name: name, ARN: arn, Document: document, Tags: tags}
	err = q.commit(func(tx *sql.Tx) error {
		for _, location := range locations {
			if _, err := findBy(tx, glModel, q.region, "location", "", location.(string), "name"); errors.Is(err, sql.ErrNoRows) {
				return glNotFound("Custom location", location.(string))
			} else if err != nil {
				return err
			}
		}
		n, err := countKind(tx, glModel, q.region, "fleet", "")
		if err != nil {
			return err
		}
		if n >= glAnywhereFleetLimit {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("A Region holds at most %d Anywhere fleets.", glAnywhereFleetLimit)}
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"FleetAttributes": document, "LocationStates": glLocationStates(r)}), nil
}

func glLocationStates(fleet row) []any {
	states := []any{}
	for _, name := range glFleetLocations(fleet) {
		states = append(states, map[string]any{"Location": name, "Status": "ACTIVE"})
	}
	return states
}

// glFleetTarget authorizes the identified fleet and reads it.
func (q *request) glFleetTarget() (row, error) {
	id, err := q.glAuthorized("fleet", "FleetId", "Fleet")
	if err != nil {
		return row{}, err
	}
	return q.glRead(q.e.store.db, "fleet", id, "Fleet")
}

func gameLiftDescribeFleetAttributes(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if ids, ok := q.input["FleetIds"].([]any); ok {
		// Limit and NextToken are ignored with fleet IDs, as documented, and
		// attributes are returned only for fleets that exist.
		attributes := []any{}
		for _, item := range ids {
			id, _, ok := q.glIdentity("fleet", item.(string))
			if !ok {
				continue
			}
			r, err := glRow(q.e.store.db, q.region, "fleet", id)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			attributes = append(attributes, r.Document)
		}
		out["FleetAttributes"] = attributes
		return q.glOutput(out), nil
	}
	rows, err := list(q.e.store.db, glModel, q.region, "fleet", "")
	if err != nil {
		return nil, err
	}
	page, next, err := q.glPage(rows, "")
	if err != nil {
		return nil, err
	}
	attributes := make([]any, 0, len(page))
	for _, r := range page {
		attributes = append(attributes, r.Document)
	}
	out["FleetAttributes"] = attributes
	if next != "" {
		out["NextToken"] = next
	}
	return q.glOutput(out), nil
}

func gameLiftListFleets(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, glModel, q.region, "fleet", "")
	if err != nil {
		return nil, err
	}
	filter := ""
	// Only Anywhere fleets exist, and they deploy no build or script, so a
	// build or script filter matches no fleet.
	for _, member := range []string{"BuildId", "ScriptId"} {
		if value, ok := q.input[member].(string); ok {
			filter, rows = member+"="+value, nil
		}
	}
	page, next, err := q.glPage(rows, filter)
	if err != nil {
		return nil, err
	}
	ids := make([]any, 0, len(page))
	for _, r := range page {
		ids = append(ids, r.ID)
	}
	out := map[string]any{"FleetIds": ids}
	if next != "" {
		out["NextToken"] = next
	}
	return q.glOutput(out), nil
}

func gameLiftUpdateFleetAttributes(q *request) (map[string]any, error) {
	if err := glTexts(q.input, "Name", "Description"); err != nil {
		return nil, err
	}
	if err := glPolicy(q.input); err != nil {
		return nil, err
	}
	id, err := q.glAuthorized("fleet", "FleetId", "Fleet")
	if err != nil {
		return nil, err
	}
	var target row
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.glRead(tx, "fleet", id, "Fleet")
		if err != nil {
			return err
		}
		target = r
		glFleetMembers(q.input, r.Document)
		if name, ok := q.input["Name"].(string); ok {
			if _, err := tx.Exec("UPDATE aws_catalog_resources SET name=? WHERE service=? AND arn=?", name, glModel, r.ARN); err != nil {
				return err
			}
		}
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"FleetId": target.ID, "FleetArn": target.ARN}), nil
}

func gameLiftDeleteFleet(q *request) (map[string]any, error) {
	id, err := q.glAuthorized("fleet", "FleetId", "Fleet")
	if err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := q.glRead(tx, "fleet", id, "Fleet")
		if err != nil {
			return err
		}
		// Game sessions, their processes and registered computes go with their fleet.
		for _, statement := range []string{
			"DELETE FROM aws_gamelift_sessions WHERE region=? AND fleet_id=?",
			"DELETE FROM aws_gamelift_processes WHERE compute IN (SELECT seq FROM aws_gamelift_computes WHERE region=? AND fleet_id=?)",
			"DELETE FROM aws_gamelift_computes WHERE region=? AND fleet_id=?",
		} {
			if _, err := tx.Exec(statement, q.region, r.ID); err != nil {
				return err
			}
		}
		return deleteRow(tx, r)
	})
}

func gameLiftDescribeFleetLocationAttributes(q *request) (map[string]any, error) {
	target, err := q.glFleetTarget()
	if err != nil {
		return nil, err
	}
	filter := map[string]bool{}
	wanted, _ := q.input["Locations"].([]any)
	for _, item := range wanted {
		filter[item.(string)] = true
	}
	states := []row{}
	for i, name := range glFleetLocations(target) {
		if len(filter) == 0 || filter[name] {
			// Page positions are 1-based location indexes.
			states = append(states, row{Seq: int64(i + 1), Name: name})
		}
	}
	keys := make([]string, 0, len(filter))
	for name := range filter {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	key := strings.Join(keys, ",")
	page, next, err := q.glPage(states, target.ID+"|"+key)
	if err != nil {
		return nil, err
	}
	attributes := make([]any, 0, len(page))
	for _, state := range page {
		attributes = append(attributes, map[string]any{"LocationState": map[string]any{"Location": state.Name, "Status": "ACTIVE"}})
	}
	out := map[string]any{"FleetId": target.ID, "FleetArn": target.ARN, "LocationAttributes": attributes}
	if next != "" {
		out["NextToken"] = next
	}
	return q.glOutput(out), nil
}

// --- Computes ---------------------------------------------------------------

type glCompute struct {
	seq                                  int64
	fleet, name, location, ip, dns, cert string
	created                              int64
}

func (q *request) glComputeDocument(fleet row, c glCompute) map[string]any {
	document := map[string]any{"FleetId": fleet.ID, "FleetArn": fleet.ARN, "ComputeName": c.name,
		"ComputeArn":    "arn:aws:gamelift:" + q.region + ":" + q.e.cfg.Account + ":compute/" + c.name,
		"ComputeStatus": glComputeActive, "Location": c.location, "IpAddress": c.ip,
		"CreationTime": time.UnixMilli(c.created).UTC().Format(time.RFC3339Nano)}
	if c.dns != "" {
		document["DnsName"] = c.dns
	}
	return document
}

// glComputeName resolves a compute name or compute ARN of this Region.
func (q *request) glComputeName() (string, bool) {
	value, _ := q.input["ComputeName"].(string)
	if !strings.HasPrefix(value, "arn:") {
		return value, true
	}
	name, ok := strings.CutPrefix(value, "arn:aws:gamelift:"+q.region+":"+q.e.cfg.Account+":compute/")
	return name, ok && name != ""
}

func glScanCompute(s scanner) (glCompute, error) {
	var c glCompute
	err := s.Scan(&c.seq, &c.fleet, &c.name, &c.location, &c.ip, &c.dns, &c.cert, &c.created)
	return c, err
}

const glComputeColumns = "seq, fleet_id, name, location, ip, dns, certificate, created_ms"

func gameLiftRegisterCompute(q *request) (map[string]any, error) {
	if err := glTexts(q.input, "ComputeName", "CertificatePath", "DnsName", "IpAddress", "Location"); err != nil {
		return nil, err
	}
	name, _ := q.input["ComputeName"].(string)
	ip, _ := q.input["IpAddress"].(string)
	location, _ := q.input["Location"].(string)
	dns, _ := q.input["DnsName"].(string)
	cert, _ := q.input["CertificatePath"].(string)
	if ip == "" {
		return nil, Failure("InvalidRequestException", "IpAddress is required when registering a compute with an Anywhere fleet.")
	}
	if location == "" {
		return nil, Failure("InvalidRequestException", "Location is required when registering a compute with an Anywhere fleet.")
	}
	id, err := q.glAuthorized("fleet", "FleetId", "Fleet")
	if err != nil {
		return nil, err
	}
	compute := glCompute{fleet: id, name: name, location: location, ip: ip, dns: dns, cert: cert, created: q.now().UnixMilli()}
	var fleet row
	err = q.commit(func(tx *sql.Tx) error {
		if fleet, err = q.glRead(tx, "fleet", id, "Fleet"); err != nil {
			return err
		}
		found := false
		for _, candidate := range glFleetLocations(fleet) {
			found = found || candidate == location
		}
		if !found {
			return Failure("InvalidRequestException", fmt.Sprintf("Location %s is not a location of fleet %s.", location, fleet.ID))
		}
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM aws_gamelift_computes WHERE region=? AND fleet_id=?", q.region, fleet.ID).Scan(&n); err != nil {
			return err
		}
		if n >= glComputeLimit {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("An Anywhere fleet registers at most %d computes.", glComputeLimit)}
		}
		_, err := tx.Exec("INSERT INTO aws_gamelift_computes(region, fleet_id, name, location, ip, dns, certificate, created_ms) VALUES(?,?,?,?,?,?,?,?)",
			q.region, fleet.ID, name, location, ip, dns, cert, compute.created)
		if err != nil && strings.Contains(err.Error(), "UNIQUE") {
			return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("Compute %s is already registered with fleet %s.", name, fleet.ID)}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"Compute": q.glComputeDocument(fleet, compute)}), nil
}

// glComputeTarget authorizes the fleet and reads one of its computes.
func (q *request) glComputeTarget() (row, glCompute, error) {
	fleet, err := q.glFleetTarget()
	if err != nil {
		return row{}, glCompute{}, err
	}
	name, ok := q.glComputeName()
	if !ok {
		value, _ := q.input["ComputeName"].(string)
		return row{}, glCompute{}, glNotFound("Compute", value)
	}
	c, err := glScanCompute(q.e.store.db.QueryRow("SELECT "+glComputeColumns+" FROM aws_gamelift_computes WHERE region=? AND fleet_id=? AND name=?", q.region, fleet.ID, name))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, glCompute{}, glNotFound("Compute", name)
	}
	return fleet, c, err
}

func gameLiftDescribeCompute(q *request) (map[string]any, error) {
	fleet, c, err := q.glComputeTarget()
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"Compute": q.glComputeDocument(fleet, c)}), nil
}

func gameLiftDeregisterCompute(q *request) (map[string]any, error) {
	id, err := q.glAuthorized("fleet", "FleetId", "Fleet")
	if err != nil {
		return nil, err
	}
	name, ok := q.glComputeName()
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if _, err := q.glRead(tx, "fleet", id, "Fleet"); err != nil {
			return err
		}
		// "Deregistered computes can no longer host game sessions."
		if err := q.glEndProcesses(tx, "compute IN (SELECT seq FROM aws_gamelift_computes WHERE region=? AND fleet_id=? AND name=?)", q.region, id, name); err != nil {
			return err
		}
		result, err := tx.Exec("DELETE FROM aws_gamelift_computes WHERE region=? AND fleet_id=? AND name=?", q.region, id, name)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if !ok || n == 0 {
			value, _ := q.input["ComputeName"].(string)
			return glNotFound("Compute", value)
		}
		return nil
	})
}

func gameLiftListCompute(q *request) (map[string]any, error) {
	if err := glRefuse(q.input, "it applies to managed container fleets, which the simulator does not run.", "ContainerGroupDefinitionName", "ComputeStatus"); err != nil {
		return nil, err
	}
	fleet, err := q.glFleetTarget()
	if err != nil {
		return nil, err
	}
	location, _ := q.input["Location"].(string)
	rows, err := q.e.store.db.Query("SELECT "+glComputeColumns+" FROM aws_gamelift_computes WHERE region=? AND fleet_id=? AND (?='' OR location=?) ORDER BY seq", q.region, fleet.ID, location, location)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []row
	computes := map[int64]glCompute{}
	for rows.Next() {
		c, err := glScanCompute(rows)
		if err != nil {
			return nil, err
		}
		computes[c.seq] = c
		all = append(all, row{Seq: c.seq})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page, next, err := q.glPage(all, fleet.ID+"|"+location)
	if err != nil {
		return nil, err
	}
	list := make([]any, 0, len(page))
	for _, r := range page {
		list = append(list, q.glComputeDocument(fleet, computes[r.Seq]))
	}
	out := map[string]any{"ComputeList": list}
	if next != "" {
		out["NextToken"] = next
	}
	return q.glOutput(out), nil
}
