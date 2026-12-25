package catalog

import (
	"cmp"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// AWS IoT Wireless (AWS IoT Core for LoRaWAN) control plane: destinations,
// LoRaWAN device and service profiles, wireless gateways and wireless devices
// are catalog rows; TestWirelessDevice routes the documented synthetic uplink
// payload "Hello" from a device to the AWS IoT rule or MQTT topic of its
// destination and records it in aws_iotwireless_uplinks, one row per device. No
// radio or network server exists; see docs/aws-iot-wireless.md.
const iwModel = "iotwireless"

const iwSchema = `CREATE TABLE IF NOT EXISTS aws_iotwireless_uplinks(
 device_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, device_seq INTEGER NOT NULL, received_ms INTEGER NOT NULL,
 destination TEXT NOT NULL, expression_type TEXT NOT NULL, expression TEXT NOT NULL,
 payload TEXT NOT NULL)`

// iwTestPayload is the uplink payload TestWirelessDevice documents.
const iwTestPayload = "Hello"

// iwNameRefused are the characters the API reference does not accept in a
// wireless gateway or wireless device name.
const iwNameRefused = "<>^#~$"

func iwFault(kind, code, format string, args ...any) error {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

func iwNotFound(what, id string) error {
	return iwFault("notfound", "ResourceNotFoundException", "The %s %s does not exist.", what, id)
}

// iwText refuses control characters in a stored text member, which the
// model's length-only constraints accept.
func iwText(member string, value any) error {
	text, _ := value.(string)
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return Failure("ValidationException", member+" must not contain control characters.")
		}
	}
	return nil
}

func iwName(value any) error {
	if err := iwText("Name", value); err != nil {
		return err
	}
	if name, _ := value.(string); strings.ContainsAny(name, iwNameRefused) {
		return Failure("ValidationException", "Name must not contain any of the characters "+iwNameRefused+".")
	}
	return nil
}

// iwEUI is the comparable form of a gateway or device EUI: the hexadecimal
// digits without separators, in lower case.
func iwEUI(value string) string {
	return strings.ToLower(strings.NewReplacer("-", "", ":", "", " ", "", "\t", "", "\n", "", "\r", "", "\f", "", "\v", "").Replace(value))
}

func iwPositioning(input map[string]any) error {
	if input["Positioning"] == "Enabled" {
		return Failure("ValidationException", "The Device Location feature is not supported by the simulator; Positioning must be Disabled.")
	}
	if _, ok := input["Sidewalk"]; ok {
		return Failure("ValidationException", "Amazon Sidewalk devices are not supported by the simulator.")
	}
	lora, _ := input["LoRaWAN"].(map[string]any)
	if ports, ok := lora["FPorts"].(map[string]any); ok {
		for _, member := range []string{"Positioning", "Applications"} {
			if _, ok := ports[member]; ok {
				return Failure("ValidationException", "LoRaWAN FPorts "+member+" configure the Device Location feature, which the simulator does not support.")
			}
		}
	}
	return nil
}

// iwTags refuses tag keys with the reserved aws: prefix (any case). The
// model's TagKey has no pattern; AWS reserves the prefix for its own tags.
func iwTags(input map[string]any) error {
	tags, _ := input["Tags"].([]any)
	for _, tag := range tags {
		key, _ := tag.(map[string]any)["Key"].(string)
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return Failure("ValidationException", "Tag keys must not start with the reserved prefix aws:.")
		}
	}
	return nil
}

// iwProfileInput validates CreateDeviceProfile and CreateServiceProfile.
func iwProfileInput(input map[string]any) error {
	if err := wirelessNoSidewalk(input); err != nil {
		return err
	}
	return iwTags(input)
}

// iwGatewayInput validates a CreateWirelessGateway or UpdateWirelessGateway request.
func iwGatewayInput(input map[string]any) error {
	if err := iwName(input["Name"]); err != nil {
		return err
	}
	if err := iwTags(input); err != nil {
		return err
	}
	return iwText("Description", input["Description"])
}

// iwDeviceInput validates a CreateWirelessDevice request.
func iwDeviceInput(input map[string]any) error {
	if input["Type"] == "Sidewalk" {
		return Failure("ValidationException", "Amazon Sidewalk devices are not supported by the simulator.")
	}
	if err := iwName(input["Name"]); err != nil {
		return err
	}
	if err := iwText("Description", input["Description"]); err != nil {
		return err
	}
	if err := iwTags(input); err != nil {
		return err
	}
	return iwPositioning(input)
}

// iwDestinationRole checks iam:PassRole on the destination's role, the
// dependent action the service authorization reference lists for
// CreateDestination and UpdateDestination, then runs the generic operation.
func iwDestinationRole(q *request) (map[string]any, error) {
	if err := iwTags(q.input); err != nil {
		return nil, err
	}
	for _, member := range []string{"Name", "Description", "Expression"} {
		if err := iwText(member, q.input[member]); err != nil {
			return nil, err
		}
	}
	if role, ok := q.input["RoleArn"].(string); ok {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	return q.executeKind()
}

// iwRefs resolves the destination and profiles a device names, in the
// transaction that writes the device.
func iwRefs(db querier, region string, document map[string]any) error {
	if name, ok := document["DestinationName"].(string); ok {
		if _, err := findBy(db, iwModel, region, "destination", "", name, "name"); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return iwNotFound("destination", name)
			}
			return err
		}
	}
	lora, _ := document["LoRaWAN"].(map[string]any)
	for member, kind := range map[string]string{"DeviceProfileId": "deviceProfile", "ServiceProfileId": "serviceProfile"} {
		id, ok := lora[member].(string)
		if !ok {
			continue
		}
		if _, err := findBy(db, iwModel, region, kind, "", id, "id"); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return iwNotFound(map[string]string{"deviceProfile": "device profile", "serviceProfile": "service profile"}[kind], id)
			}
			return err
		}
	}
	return nil
}

// iwEUITaken reports whether another live row of kind in the Region holds
// the EUI at path (LoRaWAN.GatewayEui or LoRaWAN.DevEui).
func iwEUITaken(db querier, region, kind, member, eui, exceptARN string) (bool, error) {
	rows, err := list(db, iwModel, region, kind, "")
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		lora, _ := r.Document["LoRaWAN"].(map[string]any)
		if other, ok := lora[member].(string); ok && r.ARN != exceptARN && iwEUI(other) == iwEUI(eui) {
			return true, nil
		}
	}
	return false, nil
}

func iwCheckGateway(tx querier, r row) error {
	lora, _ := r.Document["LoRaWAN"].(map[string]any)
	eui, ok := lora["GatewayEui"].(string)
	if !ok {
		return nil
	}
	taken, err := iwEUITaken(tx, r.Region, "wirelessGateway", "GatewayEui", eui, r.ARN)
	if err == nil && taken {
		err = iwFault("conflict", "ConflictException", "A wireless gateway with GatewayEui %s already exists.", eui)
	}
	return err
}

func iwCheckDevice(tx querier, r row) error {
	if err := iwRefs(tx, r.Region, r.Document); err != nil {
		return err
	}
	lora, _ := r.Document["LoRaWAN"].(map[string]any)
	eui, ok := lora["DevEui"].(string)
	if !ok {
		return nil
	}
	taken, err := iwEUITaken(tx, r.Region, "wirelessDevice", "DevEui", eui, r.ARN)
	if err == nil && taken {
		err = iwFault("conflict", "ConflictException", "A wireless device with DevEui %s already exists.", eui)
	}
	return err
}

// iwARN is the ARN of a resource of kind with the given identifier in the
// request's Region; authorization uses it before anything is read.
func (q *request) iwARN(kind, id string) string {
	res := q.b.spec.resource(kind)
	return q.formatARN(res, id, id, nil)
}

func (q *request) iwDestinationARN() string {
	return q.iwARN("destination", dataText(q.input["DestinationName"]))
}

// iwCreateDevice authorizes CreateWirelessDevice on every resource the
// service authorization reference lists for it (the destination and the
// device and service profiles the request names), then creates the row.
func iwCreateDevice(q *request) (map[string]any, error) {
	lora, _ := q.input["LoRaWAN"].(map[string]any)
	for member, kind := range map[string]string{"DeviceProfileId": "deviceProfile", "ServiceProfileId": "serviceProfile"} {
		if id, ok := lora[member].(string); ok {
			if err := q.authorizeAction(iwModel+":"+q.op.action(), q.iwARN(kind, id)); err != nil {
				return nil, err
			}
		}
	}
	return q.executeKind()
}

func iwCreateAuthorization(q *request, own string) string {
	if q.op.Name == "CreateWirelessDevice" {
		return q.iwDestinationARN()
	}
	// The service authorization reference lists no resource type for the
	// other create operations, so they are authorized on "*".
	return "*"
}

// iwRead returns the row of kind with id in the request's Region.
func (q *request) iwRead(db querier, kind, id string) (row, error) {
	r, err := findBy(db, iwModel, q.region, kind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, iwNotFound(map[string]string{"wirelessGateway": "wireless gateway", "wirelessDevice": "wireless device"}[kind], id)
	}
	return r, err
}

func (q *request) iwProject(shape string, value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(shape, value, 0)
	if !ok {
		return nil, errors.New("invalid IoT Wireless output")
	}
	return out.(map[string]any), nil
}

// iwGet serves GetWirelessGateway and GetWirelessDevice for every documented
// identifier type.
func iwGet(q *request) (map[string]any, error) {
	kind, euiType, euiMember := "wirelessGateway", "GatewayEui", "GatewayEui"
	idType := "WirelessGatewayId"
	if q.op.Name == "GetWirelessDevice" {
		kind, euiType, euiMember, idType = "wirelessDevice", "DevEui", "DevEui", "WirelessDeviceId"
	}
	identifier, identifierType := dataText(q.input["Identifier"]), dataText(q.input["IdentifierType"])
	var found row
	var err error
	switch identifierType {
	case idType:
		if err := q.authorize(q.iwARN(kind, identifier)); err != nil {
			return nil, err
		}
		found, err = q.iwRead(q.e.store.db, kind, identifier)
		if err != nil {
			return nil, err
		}
	case euiType:
		rows, err := list(q.e.store.db, iwModel, q.region, kind, "")
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			lora, _ := r.Document["LoRaWAN"].(map[string]any)
			if eui, ok := lora[euiMember].(string); ok && iwEUI(eui) == iwEUI(identifier) {
				found = r
				break
			}
		}
		if found.ARN == "" {
			// Authorize the kind's wildcard before answering not found.
			if err := q.authorize(q.iwARN(kind, "*")); err != nil {
				return nil, err
			}
			return nil, iwNotFound(euiType, identifier)
		}
		if err := q.authorize(found.ARN); err != nil {
			return nil, err
		}
	default:
		// ThingName and SidewalkManufacturingSn: no thing association or
		// Sidewalk device exists in the simulator.
		if err := q.authorize(q.iwARN(kind, "*")); err != nil {
			return nil, err
		}
		return nil, iwNotFound(identifierType, identifier)
	}
	res := q.b.spec.resource(kind)
	return q.iwProject(q.official.Output, q.responseDocument(res, found, res.Shape))
}

// iwUpdateGateway applies UpdateWirelessGateway: Name and Description at the
// top level, JoinEuiFilters, NetIdFilters and MaxEirp inside LoRaWAN.
func iwUpdateGateway(q *request) (map[string]any, error) {
	if err := iwGatewayInput(q.input); err != nil {
		return nil, err
	}
	id := dataText(q.input["Id"])
	if err := q.authorize(q.iwARN("wirelessGateway", id)); err != nil {
		return nil, err
	}
	return nil, q.commit(func(tx *sql.Tx) error {
		r, err := q.iwRead(tx, "wirelessGateway", id)
		if err != nil {
			return err
		}
		document := cloneDocument(r.Document)
		for _, member := range []string{"Name", "Description"} {
			if value, ok := q.input[member]; ok {
				document[member] = stored(value)
			}
		}
		lora := map[string]any{}
		if old, ok := document["LoRaWAN"].(map[string]any); ok {
			lora = cloneDocument(old)
		}
		changed := false
		for _, member := range []string{"JoinEuiFilters", "NetIdFilters", "MaxEirp"} {
			if value, ok := q.input[member]; ok {
				lora[member], changed = stored(value), true
			}
		}
		if changed {
			document["LoRaWAN"] = lora
		}
		r.Document = document
		return updateRow(tx, r)
	})
}

// iwUpdateDevice applies UpdateWirelessDevice. It authorizes the device and
// every destination or profile the request names, as the service
// authorization reference lists them, before anything is read.
func iwUpdateDevice(q *request) (map[string]any, error) {
	for _, member := range []string{"Name", "Description"} {
		check := iwText
		if member == "Name" {
			check = func(_ string, value any) error { return iwName(value) }
		}
		if err := check(member, q.input[member]); err != nil {
			return nil, err
		}
	}
	if err := iwPositioning(q.input); err != nil {
		return nil, err
	}
	id := dataText(q.input["Id"])
	targets := []string{q.iwARN("wirelessDevice", id)}
	if _, ok := q.input["DestinationName"]; ok {
		targets = append(targets, q.iwDestinationARN())
	}
	lora, _ := q.input["LoRaWAN"].(map[string]any)
	for _, pair := range [][2]string{{"DeviceProfileId", "deviceProfile"}, {"ServiceProfileId", "serviceProfile"}} {
		if value, ok := lora[pair[0]].(string); ok {
			targets = append(targets, q.iwARN(pair[1], value))
		}
	}
	for _, target := range targets {
		if err := q.authorize(target); err != nil {
			return nil, err
		}
	}
	return nil, q.commit(func(tx *sql.Tx) error {
		r, err := q.iwRead(tx, "wirelessDevice", id)
		if err != nil {
			return err
		}
		document := cloneDocument(r.Document)
		for _, member := range []string{"DestinationName", "Name", "Description", "Positioning"} {
			if value, ok := q.input[member]; ok {
				document[member] = stored(value)
			}
		}
		if len(lora) > 0 {
			current := map[string]any{}
			if old, ok := document["LoRaWAN"].(map[string]any); ok {
				current = cloneDocument(old)
			}
			for _, member := range []string{"DeviceProfileId", "ServiceProfileId"} {
				if value, ok := lora[member]; ok {
					current[member] = stored(value)
				}
			}
			for _, member := range []string{"AbpV1_1", "AbpV1_0_x"} {
				update, ok := lora[member].(map[string]any)
				if !ok {
					continue
				}
				abp, ok := current[member].(map[string]any)
				if !ok {
					return Failure("ValidationException", fmt.Sprintf("The wireless device %s does not use %s activation.", id, member))
				}
				abp = cloneDocument(abp)
				if value, ok := update["FCntStart"]; ok {
					abp["FCntStart"] = stored(value)
				}
				current[member] = abp
			}
			document["LoRaWAN"] = current
		}
		if err := iwRefs(tx, q.region, document); err != nil {
			return err
		}
		r.Document = document
		return updateRow(tx, r)
	})
}

// iwUplink is the last uplink a device routed to its destination.
type iwUplink struct {
	received    int64
	destination string
}

// iwDeviceWithUplink reads a device and its last uplink in one query, so a
// concurrent delete answers not found rather than a partial result.
func (q *request) iwDeviceWithUplink(id string) (row, *iwUplink, error) {
	var received sql.NullInt64
	var destination sql.NullString
	var document, tags string
	var r row
	err := q.e.store.db.QueryRowContext(q.ctx, `SELECT r.service,r.region,r.kind,r.parent,r.id,r.name,r.arn,r.document,r.tags,r.seq,r.generation,u.received_ms,u.destination
 FROM aws_catalog_resources r LEFT JOIN aws_iotwireless_uplinks u ON u.device_arn=r.arn AND u.device_seq=r.seq
 WHERE r.service=? AND r.region=? AND r.kind='wirelessDevice' AND r.parent='' AND r.id=?`, iwModel, q.region, id).Scan(
		&r.Service, &r.Region, &r.Kind, &r.Parent, &r.ID, &r.Name, &r.ARN, &document, &tags, &r.Seq, &r.Generation, &received, &destination)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, nil, iwNotFound("wireless device", id)
	}
	if err != nil {
		return row{}, nil, err
	}
	if r.Document, err = iwDocument(document); err != nil {
		return row{}, nil, err
	}
	if err := json.Unmarshal([]byte(tags), &r.Tags); err != nil {
		return row{}, nil, errors.New("catalog resource tags are corrupt; preserved for explicit repair")
	}
	if !received.Valid {
		return r, nil, nil
	}
	return r, &iwUplink{received: received.Int64, destination: destination.String}, nil
}

// iwDocument decodes a stored document as scanRow does, keeping numbers exact.
func iwDocument(text string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil || document == nil {
		return nil, errors.New("catalog resource document is corrupt; preserved for explicit repair")
	}
	return document, nil
}

// cloneDocument copies a stored document deeply enough for a nested change.
func cloneDocument(document map[string]any) map[string]any {
	raw, _ := json.Marshal(document)
	out, _ := iwDocument(string(raw))
	return out
}

func iwTime(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }

// iwStatistics serves GetWirelessDeviceStatistics and
// GetWirelessGatewayStatistics from stored state.
func iwStatistics(q *request) (map[string]any, error) {
	if q.op.Name == "GetWirelessGatewayStatistics" {
		id := dataText(q.input["WirelessGatewayId"])
		if err := q.authorize(q.iwARN("wirelessGateway", id)); err != nil {
			return nil, err
		}
		if _, err := q.iwRead(q.e.store.db, "wirelessGateway", id); err != nil {
			return nil, err
		}
		// No gateway can connect to the simulator.
		return map[string]any{"WirelessGatewayId": id, "ConnectionStatus": "Disconnected"}, nil
	}
	id := dataText(q.input["WirelessDeviceId"])
	if err := q.authorize(q.iwARN("wirelessDevice", id)); err != nil {
		return nil, err
	}
	r, uplink, err := q.iwDeviceWithUplink(id)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"WirelessDeviceId": id}
	if uplink != nil {
		at := iwTime(uplink.received)
		out["LastUplinkReceivedAt"] = at
		lora := map[string]any{"Timestamp": at}
		if device, ok := r.Document["LoRaWAN"].(map[string]any); ok && device["DevEui"] != nil {
			lora["DevEui"] = device["DevEui"]
		}
		out["LoRaWAN"] = lora
	}
	return q.iwProject(q.official.Output, out)
}

// iwUplinkMessage is the documented message of a LoRaWAN uplink with the parts
// that exist here. Nothing measured a radio signal, so none of its data is given.
func iwUplinkMessage(device row, received time.Time) []byte {
	lora := map[string]any{"Timestamp": received.Format("2006-01-02T15:04:05Z")}
	if eui := lookupPath(device.Document, "LoRaWAN.DevEui"); eui != nil {
		lora["DevEui"] = eui
	}
	return iotJSON(map[string]any{"WirelessDeviceId": device.ID, "PayloadData": base64.StdEncoding.EncodeToString([]byte(iwTestPayload)),
		"WirelessMetadata": map[string]any{"LoRaWAN": lora}})
}

// iwForward hands an uplink to the rule or the topic of a destination, with
// what the role of the destination allows.
func (q *request) iwForward(tx *sql.Tx, destination row, m *iotMessage) (missed string, err error) {
	if q.e.cfg.IoTRules == nil {
		return "", iotActionRefusal("This simulator process runs no AWS IoT rule.")
	}
	topic, role := dataText(destination.Document["Expression"]), dataText(destination.Document["RoleArn"])
	if m.topic = topic; destination.Document["ExpressionType"] == "RuleName" {
		// The documentation names no resource; this one is that of Basic Ingest,
		// which also reaches a rule without the message broker.
		m.topic, m.rule, topic = "", topic, iotBasicIngest+topic
	} else if err := iotTopicName(topic); err != nil {
		return "", iotActionRefusal("%s", err.Error())
	}
	allowed, err := q.e.cfg.IoTRules.Role(q.ctx, tx, role, "iotwireless.amazonaws.com")
	if err != nil {
		return "", err
	}
	if resource := q.iotNamedARN("topic", topic); !allowed("iot:Publish", resource) {
		return "", iotActionRefusal("The role %s is not allowed to perform iot:Publish on %s.", role, resource)
	}
	return q.e.iotTrigger(tx, q.region, *m)
}

// iwTestDevice routes the documented "Hello" uplink from a device to its
// destination and records it as the device's last uplink, also when the
// destination cannot take it. Every call is a new uplink.
func iwTestDevice(q *request) (map[string]any, error) {
	id := dataText(q.input["Id"])
	if err := q.authorize(q.iwARN("wirelessDevice", id)); err != nil {
		return nil, err
	}
	var result, refused, missed string
	var message iotMessage
	err := q.commit(func(tx *sql.Tx) error {
		device, err := q.iwRead(tx, "wirelessDevice", id)
		if err != nil {
			return err
		}
		name := dataText(device.Document["DestinationName"])
		destination, err := findBy(tx, iwModel, q.region, "destination", "", name, "name")
		if errors.Is(err, sql.ErrNoRows) {
			return iwNotFound("destination", name)
		}
		if err != nil {
			return err
		}
		kind, expression := dataText(destination.Document["ExpressionType"]), dataText(destination.Document["Expression"])
		if kind == "" || expression == "" {
			return Failure("ValidationException", "The destination "+name+" has no expression to route the uplink to.")
		}
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_iotwireless_uplinks(device_arn,region,device_seq,received_ms,destination,expression_type,expression,payload)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(device_arn) DO UPDATE SET device_seq=excluded.device_seq,received_ms=excluded.received_ms,
 destination=excluded.destination,expression_type=excluded.expression_type,expression=excluded.expression,payload=excluded.payload`,
			device.ARN, q.region, device.Seq, q.now().UnixMilli(), name, kind, expression, base64.StdEncoding.EncodeToString([]byte(iwTestPayload))); err != nil {
			return err
		}
		message.payload = iwUplinkMessage(device, q.now())
		refused, err = attemptDelivery(q.ctx, tx, func() (err error) {
			missed, err = q.iwForward(tx, destination, &message)
			return err
		})
		if message.rule != "" {
			refused = cmp.Or(refused, missed) // nothing else gets the message
		}
		result = fmt.Sprintf("Uplink payload %s from wireless device %s was routed to destination %s (%s %s). ", iwTestPayload, id, name, kind, expression)
		return err
	})
	switch {
	case err != nil:
		return nil, err
	case refused != "":
		result += "Nothing was delivered: " + refused
	case message.rule != "":
		result += "The rule accepted the message."
	default:
		q.e.mqtt.deliver(q.region, message)
		result += "The message was published to the topic."
		if missed != "" {
			result += " A rule did not take it: " + missed
		}
	}
	return map[string]any{"Result": result}, nil
}

// iwListDevices serves ListWirelessDevices with its filters, the last uplink
// time and sequence-bound page tokens.
func iwListDevices(q *request) (map[string]any, error) {
	for _, member := range []string{"FuotaTaskId", "MulticastGroupId"} {
		if _, ok := q.input[member]; ok {
			return nil, Failure("ValidationException", member+" is not supported: no FUOTA task or multicast group exists in the simulator.")
		}
	}
	limit := 100
	if n, ok := q.input["MaxResults"].(int64); ok {
		if n < 1 {
			return nil, invalid("MaxResults must be at least 1.")
		}
		if n < int64(limit) {
			limit = int(n)
		}
	}
	filters := map[string]string{}
	for _, member := range []string{"DestinationName", "DeviceProfileId", "ServiceProfileId", "WirelessDeviceType"} {
		if value, ok := q.input[member].(string); ok {
			filters[member] = value
		}
	}
	scope := fmt.Sprintf("%q|%q|%q|%q", filters["DestinationName"], filters["DeviceProfileId"], filters["ServiceProfileId"], filters["WirelessDeviceType"])
	after := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, iwFault("token", "ValidationException", "The NextToken is not valid for this request.")
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT r.document, r.seq, u.received_ms FROM aws_catalog_resources r
 LEFT JOIN aws_iotwireless_uplinks u ON u.device_arn=r.arn AND u.device_seq=r.seq
 WHERE r.service=? AND r.region=? AND r.kind='wirelessDevice' AND r.parent='' AND r.seq>? ORDER BY r.seq`, iwModel, q.region, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	next := ""
	for rows.Next() {
		var text string
		var seq int64
		var received sql.NullInt64
		if err := rows.Scan(&text, &seq, &received); err != nil {
			return nil, err
		}
		document, err := iwDocument(text)
		if err != nil {
			return nil, err
		}
		lora, _ := document["LoRaWAN"].(map[string]any)
		values := map[string]any{"DestinationName": document["DestinationName"], "DeviceProfileId": lora["DeviceProfileId"],
			"ServiceProfileId": lora["ServiceProfileId"], "WirelessDeviceType": document["Type"]}
		keep := true
		for member, want := range filters {
			if got, _ := values[member].(string); got != want {
				keep = false
			}
		}
		if !keep {
			continue
		}
		if len(items) == limit {
			next = pageToken(q.op.Name, q.region, scope, seq-1)
			break
		}
		item := document
		if received.Valid {
			item["LastUplinkReceivedAt"] = iwTime(received.Int64)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"WirelessDeviceList": items}
	if next != "" {
		out["NextToken"] = next
	}
	return q.iwProject(q.official.Output, out)
}

// iwInUse refuses deleting a destination or profile that a wireless device
// still names; the delete operations model ConflictException.
func iwInUse(q *request, tx querier, r row) error {
	path := map[string]string{"destination": "$.DestinationName", "deviceProfile": "$.LoRaWAN.DeviceProfileId", "serviceProfile": "$.LoRaWAN.ServiceProfileId"}[r.Kind]
	value := r.ID
	if r.Kind == "destination" {
		value = r.Name
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='wirelessDevice' AND json_extract(document,?)=?`,
		iwModel, r.Region, path, value).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return iwFault("dependents", "ConflictException", "The %s %s is still used by %d wireless device(s).", r.Kind, value, n)
	}
	return nil
}
