package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/netip"
	"strconv"
	"strings"
)

type cloudMapInstance struct {
	id, creator, health, pending string
	due, seq                     int64
	attrs                        map[string]any
}

func (i cloudMapInstance) effective(now int64) string {
	if i.pending != "" && i.due <= now {
		return i.pending
	}
	return i.health
}
func (i cloudMapInstance) document(account string) map[string]any {
	r := map[string]any{"Id": i.id, "Attributes": i.attrs, "CreatedByAccount": account}
	if i.creator != "" {
		r["CreatorRequestId"] = i.creator
	}
	return r
}
func (c *cloudMapRequest) members(s row) ([]cloudMapInstance, error) {
	rows, err := c.tx.QueryContext(c.ctx, "SELECT id,creator,health,pending,due,seq,attributes FROM aws_cloudmap_instances WHERE region=? AND service=? ORDER BY seq", c.region, s.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []cloudMapInstance
	for rows.Next() {
		var i cloudMapInstance
		var raw []byte
		if err = rows.Scan(&i.id, &i.creator, &i.health, &i.pending, &i.due, &i.seq, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &i.attrs); err != nil || i.attrs == nil {
			return nil, errors.New("Cloud Map instance attributes are unreadable")
		}
		all = append(all, i)
	}
	return all, rows.Err()
}
func (c *cloudMapRequest) instances(s row) (map[string]any, error) {
	now := c.now().UnixMilli()
	all, err := c.members(s)
	if err != nil {
		return nil, err
	}
	id := c.arg("InstanceId")
	var found *cloudMapInstance
	for index := range all {
		if all[index].id == id {
			found = &all[index]
			break
		}
	}
	switch c.op.Name {
	case "RegisterInstance":
		return c.register(s, found, len(all))
	case "ListInstances":
		items := []any{}
		var seq []int64
		for _, i := range all {
			items = append(items, i.document(c.e.cfg.Account))
			seq = append(seq, i.seq)
		}
		out, err := c.paged(s.ID, "Instances", items, seq)
		if err != nil {
			return nil, err
		}
		out["ResourceOwner"] = c.e.cfg.Account
		return out, nil
	case "GetInstancesHealthStatus":
		wanted, _ := c.input["Instances"].([]any)
		items := []any{}
		var seq []int64
		remaining := map[string]bool{}
		for _, id := range wanted {
			remaining[id.(string)] = true
		}
		for _, i := range all {
			if len(wanted) > 0 && !remaining[i.id] {
				continue
			}
			delete(remaining, i.id)
			items = append(items, i)
			seq = append(seq, i.seq)
		}
		if len(remaining) > 0 {
			return nil, cmMissing("instance")
		}
		if len(wanted) > 0 && (c.input["NextToken"] != nil || c.input["MaxResults"] != nil) {
			return nil, cmInvalid("Explicit instance IDs cannot be combined with pagination.")
		}
		page, err := c.paged(s.ID, "items", items, seq)
		if err != nil {
			return nil, err
		}
		statuses := map[string]any{}
		for _, v := range page["items"].([]any) {
			i := v.(cloudMapInstance)
			statuses[i.id] = i.effective(now)
		}
		delete(page, "items")
		page["Status"] = statuses
		return page, nil
	}
	if found == nil {
		return nil, cmMissing("instance")
	}
	switch c.op.Name {
	case "GetInstance":
		return map[string]any{"ResourceOwner": c.e.cfg.Account, "Instance": found.document(c.e.cfg.Account)}, nil
	case "DeregisterInstance":
		if err = exactlyOne(c.tx.ExecContext(c.ctx, "DELETE FROM aws_cloudmap_instances WHERE region=? AND service=? AND id=?", c.region, s.ID, id)); err != nil {
			return nil, err
		}
		s.Document["Revision"] = cmInt(s.Document["Revision"], 1) + 1
		if err = cmCount(c.tx, s, "InstanceCount", -1); err != nil {
			return nil, err
		}
		return c.addOperation("DEREGISTER_INSTANCE", s.Parent, s.ID, id)
	case "UpdateInstanceCustomHealthStatus":
		if s.Document["HealthCheckCustomConfig"] == nil {
			return nil, Failure("CustomHealthNotFound", "This service has no custom health check.")
		}
		status := c.arg("Status")
		if status != "HEALTHY" && status != "UNHEALTHY" {
			return nil, cmInvalid("Invalid custom health status.")
		}
		current := found.effective(now)
		next := ""
		due := int64(0)
		if current != status {
			next = status
			due = now + 30000
			if found.pending == next && found.due > now {
				due = found.due
			}
		}
		return map[string]any{}, exactlyOne(c.tx.ExecContext(c.ctx, "UPDATE aws_cloudmap_instances SET health=?,pending=?,due=? WHERE region=? AND service=? AND id=?", current, next, due, c.region, s.ID, id))
	}
	return nil, errors.New("unexpected Cloud Map instance operation")
}
func (c *cloudMapRequest) register(s row, previous *cloudMapInstance, count int) (map[string]any, error) {
	id := c.arg("InstanceId")
	token := c.arg("CreatorRequestId")
	prior, err := c.receipt(s.ID, token)
	if err != nil || prior != nil {
		return prior, err
	}
	attrs, _ := c.input["Attributes"].(map[string]any)
	if attrs == nil || len(attrs) > 30 {
		return nil, cmInvalid("Up to 30 instance attributes are supported.")
	}
	health := "HEALTHY"
	if previous != nil {
		health = previous.effective(c.now().UnixMilli())
	}
	custom := s.Document["HealthCheckCustomConfig"] != nil
	if !custom {
		health = "UNKNOWN"
	}
	for key, item := range attrs {
		value, ok := item.(string)
		if !ok {
			return nil, cmInvalid("Instance attribute values must be strings.")
		}
		switch key {
		case "AWS_INIT_HEALTH_STATUS":
			if !custom || value != "HEALTHY" && value != "UNHEALTHY" {
				return nil, cmInvalid("AWS_INIT_HEALTH_STATUS requires a custom health check and HEALTHY or UNHEALTHY.")
			}
			health = value
		case "AWS_INSTANCE_IPV4", "AWS_INSTANCE_IPV6":
			ip, err := netip.ParseAddr(value)
			if err != nil || ip.Zone() != "" || ip.Is4() != (key == "AWS_INSTANCE_IPV4") {
				return nil, cmInvalid("Invalid instance IP address.")
			}
		case "AWS_INSTANCE_PORT":
			port, err := strconv.Atoi(value)
			if err != nil || port < 1 || port > 65535 {
				return nil, cmInvalid("Invalid instance port.")
			}
		default:
			if strings.HasPrefix(strings.ToUpper(key), "AWS_") {
				return nil, cmInvalid("This reserved instance attribute requires an unsupported AWS integration.")
			}
		}
	}
	raw, err := json.Marshal(attrs)
	if err != nil {
		return nil, err
	}
	if len(raw) > 8192 {
		return nil, cmInvalid("Instance attributes exceed the local 8 KiB limit.")
	}
	if previous == nil && count >= 100 {
		return nil, Failure("ResourceLimitExceeded", "At most 100 instances per service.")
	}
	seq, err := nextSeq(c.tx)
	if err != nil {
		return nil, err
	}
	pending := ""
	due := int64(0)
	if previous != nil && attrs["AWS_INIT_HEALTH_STATUS"] == nil && previous.due > c.now().UnixMilli() {
		pending = previous.pending
		due = previous.due
	}
	err = exactlyOne(c.tx.ExecContext(c.ctx, "INSERT INTO aws_cloudmap_instances(region,service,id,attributes,creator,health,pending,due,seq) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(region,service,id) DO UPDATE SET attributes=excluded.attributes,creator=excluded.creator,health=excluded.health,pending=excluded.pending,due=excluded.due,seq=excluded.seq", c.region, s.ID, id, string(raw), token, health, pending, due, seq))
	if err != nil {
		return nil, err
	}
	var size, rows int64
	if err = c.tx.QueryRowContext(c.ctx, "SELECT COALESCE(SUM(length(CAST(attributes AS BLOB))),0),count(*) FROM aws_cloudmap_instances").Scan(&size, &rows); err != nil {
		return nil, err
	}
	if size > 16<<20 || rows > 10000 {
		return nil, Failure("ResourceLimitExceeded", "The team instance limit is 10,000 records and 16 MiB of attributes.")
	}
	s.Document["Revision"] = cmInt(s.Document["Revision"], 1) + 1
	delta := 0
	if previous == nil {
		delta = 1
	}
	if err = cmCount(c.tx, s, "InstanceCount", delta); err != nil {
		return nil, err
	}
	out, err := c.addOperation("REGISTER_INSTANCE", s.Parent, s.ID, id)
	if err != nil {
		return nil, err
	}
	return out, c.saveReceipt(s.ID, token, out)
}
func (c *cloudMapRequest) discover() (map[string]any, error) {
	nsName, serviceName := c.arg("NamespaceName"), c.arg("ServiceName")
	ns, err := scanRow(c.tx.QueryRowContext(c.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='servicediscovery' AND region=? AND kind='namespace' AND json_extract(document,'$.Properties.HttpProperties.HttpName')=?", c.region, nsName))
	if errors.Is(err, sql.ErrNoRows) {
		if err = c.permit("*"); err != nil {
			return nil, err
		}
		return nil, cmMissing("namespace")
	}
	if err != nil {
		return nil, err
	}
	if err = c.permit(ns.ARN); err != nil {
		return nil, err
	}
	s, err := scanRow(c.tx.QueryRowContext(c.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='servicediscovery' AND region=? AND kind='service' AND parent=? AND name=?", c.region, ns.ID, serviceName))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cmMissing("service")
	}
	if err != nil {
		return nil, err
	}
	if err = c.permit(s.ARN); err != nil {
		return nil, err
	}
	out := map[string]any{"InstancesRevision": cmInt(s.Document["Revision"], 1)}
	if c.op.Name == "DiscoverInstancesRevision" {
		return out, nil
	}
	health := c.arg("HealthStatus")
	if health == "" {
		health = "HEALTHY"
	}
	switch health {
	case "HEALTHY", "UNHEALTHY", "ALL", "HEALTHY_OR_ELSE_ALL":
	default:
		return nil, cmInvalid("Unknown discovery health filter.")
	}
	limit := cmInt(c.input["MaxResults"], 100)
	if limit <= 0 || limit > 1000 {
		return nil, cmInvalid("MaxResults must be between 1 and 1000.")
	}
	needed, _ := c.input["QueryParameters"].(map[string]any)
	optional, _ := c.input["OptionalParameters"].(map[string]any)
	all, err := c.members(s)
	if err != nil {
		return nil, err
	}
	matches := []any{}
	preferred := []any{}
	fallback := []any{}
	fallbackPreferred := []any{}
	now := c.now().UnixMilli()
	for _, i := range all {
		if !cmMatches(i.attrs, needed) {
			continue
		}
		status := i.effective(now)
		val := map[string]any{"InstanceId": i.id, "NamespaceName": nsName, "ServiceName": serviceName, "Attributes": i.attrs, "HealthStatus": status}
		isPreferred := len(optional) > 0 && cmMatches(i.attrs, optional)
		// For a service without health checks AWS returns all matching instances
		// regardless of the request health filter.
		useHealth := s.Document["HealthCheckCustomConfig"] != nil
		if useHealth && health == "HEALTHY_OR_ELSE_ALL" && status != "HEALTHY" {
			fallback = append(fallback, val)
			if isPreferred {
				fallbackPreferred = append(fallbackPreferred, val)
			}
			continue
		}
		if useHealth && (health == "HEALTHY" || health == "UNHEALTHY") && health != status {
			continue
		}

		matches = append(matches, val)
		if isPreferred {
			preferred = append(preferred, val)
		}
	}
	if len(matches) == 0 && health == "HEALTHY_OR_ELSE_ALL" {
		matches = fallback
		preferred = fallbackPreferred
	}
	if len(preferred) > 0 {
		matches = preferred
	}
	rand.Shuffle(len(matches), func(i, j int) { matches[i], matches[j] = matches[j], matches[i] })
	out["Instances"] = matches[:min(len(matches), limit)]
	return out, nil
}
func cmMatches(attributes, filters map[string]any) bool {
	for key, value := range filters {
		if attr, found := attributes[key]; !found || attr != value {
			return false
		}
	}
	return true
}
