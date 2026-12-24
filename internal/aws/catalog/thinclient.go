package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const thinClientModel = "workspaces-thin-client"

// thinClientRegions are the Regions of the workspaces-thin-client endpoints in
// the pinned botocore 1.41.6 endpoint data. The AWS General Reference
// endpoint page for the service could not be read; the simulator serves the
// intersection with its own Regions and refuses the rest.
var thinClientRegions = map[string]bool{"ap-south-1": true, "ca-central-1": true, "eu-central-1": true, "eu-west-1": true,
	"eu-west-2": true, "us-east-1": true, "us-west-2": true}

// thinClientActivationCode draws a code matching the ActivationCode pattern
// [a-z]{2}[a-z0-9]{6} of the pinned model. ThinClientRegister registers a
// synthetic device with it.
func thinClientActivationCode() string {
	const letters, alnum = "abcdefghijklmnopqrstuvwxyz", "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	// crypto/rand.Read never returns an error; it aborts the process instead.
	_, _ = rand.Read(b)
	for i := range b {
		if i < 2 {
			b[i] = letters[int(b[i])%len(letters)]
		} else {
			b[i] = alnum[int(b[i])%len(alnum)]
		}
	}
	return string(b)
}

// thinClientNameRune reports whether r may appear in an environment name.
// The model pattern is $|^[0-9\p{IsAlphabetic}+:,.@'" -][0-9\p{IsAlphabetic}+=:,.@'" -]*,
// which RE2 cannot compile because of the Java class \p{IsAlphabetic}
// (letters, letter numbers and Other_Alphabetic). '=' is allowed after the
// first character only.
func thinClientNameRune(r rune, first bool) bool {
	switch {
	case r >= '0' && r <= '9', unicode.IsLetter(r), unicode.Is(unicode.Nl, r), unicode.Is(unicode.Other_Alphabetic, r):
		return true
	case r == '=':
		return !first
	}
	return strings.ContainsRune(`+:,.@'" -`, r)
}

// thinClientTagKeyRune is the class of the DeviceCreationTagKey pattern
// (?!aws:)[A-Za-z0-9 _=@:.+-/]+, where +-/ is the range '+' to '/'
// (+ , - . /). RE2 cannot compile the lookahead, so the generic validator
// drops the whole pattern.
func thinClientTagKeyRune(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r >= '+' && r <= '/' || strings.ContainsRune(" _=@:", r)
}

// thinClientText refuses U+0000 in every string the request carries: SQLite
// text functions stop at it, and no pattern of the model asks for it.
func thinClientText(value any, at string) error {
	switch v := value.(type) {
	case string:
		if strings.ContainsRune(v, 0) {
			return Failure("ValidationException", at+" must not contain the character U+0000.")
		}
	case map[string]any:
		for k, item := range v {
			if err := thinClientText(k, at); err != nil {
				return err
			}
			if err := thinClientText(item, at+"."+k); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := thinClientText(item, at); err != nil {
				return err
			}
		}
	}
	return nil
}

// thinClientInput applies the checks the generic validator cannot express to
// any Thin Client request.
func thinClientInput(input map[string]any) error {
	for member, value := range input {
		if err := thinClientText(value, member); err != nil {
			return err
		}
	}
	if name, ok := input["name"].(string); ok {
		for i, r := range []rune(name) {
			if !thinClientNameRune(r, i == 0) {
				return Failure("ValidationException", "name does not match the official pattern: letters, digits, spaces and +:,.@'\"- (and = after the first character).")
			}
		}
	}
	// Tagging AWS Resources, "Best practices and strategies": tags that begin
	// with aws: are reserved for AWS use. The pinned TagsMap has no key
	// pattern, so the reserved prefix is checked here, as written (tag keys
	// are case sensitive). Removing such a key stays possible.
	if tags, ok := input["tags"].(map[string]any); ok {
		for key := range tags {
			if strings.HasPrefix(key, "aws:") {
				return Failure("ValidationException", "Tag keys that begin with aws: are reserved for AWS use.")
			}
		}
	}
	if tags, ok := input["deviceCreationTags"].(map[string]any); ok {
		for key := range tags {
			if strings.HasPrefix(key, "aws:") {
				return Failure("ValidationException", "deviceCreationTags keys must not start with aws:.")
			}
			for _, r := range key {
				if !thinClientTagKeyRune(r) {
					return Failure("ValidationException", "deviceCreationTags keys must match the official pattern [A-Za-z0-9 _=@:.+-/]+.")
				}
			}
		}
	}
	return nil
}

// errThinClientSoftwareSet refuses naming a software set: AWS publishes them,
// and the simulator has none.
var errThinClientSoftwareSet = Failure("ResourceNotFoundException", "No software set exists in the simulator.")

// thinClientDeviceInput checks UpdateDevice. The DeviceName pattern
// $|^[0-9\p{IsAlphabetic}+:,.@'" -]* is the environment name's without '='.
func thinClientDeviceInput(input map[string]any) error {
	if name, _ := input["name"].(string); strings.Contains(name, "=") {
		return Failure("ValidationException", "name does not match the official pattern: letters, digits, spaces and +:,.@'\"-.")
	}
	if _, ok := input["desiredSoftwareSetId"]; ok {
		return errThinClientSoftwareSet
	}
	return thinClientInput(input)
}

// thinClientTagAuthorization checks thinclient:TagResource on the
// environment when a CreateEnvironment or UpdateEnvironment request sets
// tags. The service authorization reference lists TagResource among the
// authorized actions of both operations. CreateEnvironment can set the
// resource tags and deviceCreationTags; UpdateEnvironment can set only
// deviceCreationTags, the tags of devices created later. A request that sets
// neither needs only its own action.
func (q *request) thinClientTagAuthorization(arn string) error {
	if q.b.spec.Model != thinClientModel || q.op.Name != "CreateEnvironment" && q.op.Name != "UpdateEnvironment" {
		return nil
	}
	for _, member := range []string{"tags", "deviceCreationTags"} {
		if tags, ok := q.input[member].(map[string]any); ok && len(tags) > 0 {
			return q.authorizeAction("thinclient:TagResource", arn)
		}
	}
	return nil
}

// An older simulator could create environments without a regional endpoint.
// Keep them discoverable for cleanup, with the same authorization as a normal list.
func thinClientList(q *request) (map[string]any, error) {
	out, err := q.list()
	if err == nil && !thinClientRegions[q.region] {
		items, _ := out["environments"].([]any)
		if len(items) == 0 {
			return nil, invalid("Amazon WorkSpaces Thin Client has no endpoint in %s.", q.region)
		}
	}
	return out, err
}

func thinClientConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

// thinClientOnce changes the resource that id names and records the client
// token of the request, so a retry of a request that succeeded answers success
// again instead of ResourceNotFoundException or ConflictException. The token
// is checked before the row is read.
func (q *request) thinClientOnce(change func(*sql.Tx, row) error) (map[string]any, error) {
	id, _ := q.input["id"].(string)
	res := q.resource()
	arn := q.formatARN(res, id, "", nil)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	token, _ := q.input["clientToken"].(string)
	sum := fingerprint(q.input, "clientToken")
	err := q.commit(func(tx *sql.Tx) error {
		if token != "" {
			var previous string
			err := tx.QueryRow("SELECT fingerprint FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
				thinClientModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous)
			switch {
			case err == nil && previous == sum:
				return nil
			case err == nil:
				return thinClientConflict("The client token was already used with different parameters.")
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		r, err := findARN(tx, thinClientModel, arn)
		// The ARN carries the Region and the resource type, so a row of
		// another Region or kind is never found.
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The " + res.Kind + " " + id + " does not exist."}
		}
		if err != nil {
			return err
		}
		if err := change(tx, r); err != nil {
			return err
		}
		if token == "" {
			return nil
		}
		if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND created<=?", thinClientModel, q.region, q.op.Name, q.now().Unix()-idempotencyLifetime); err != nil {
			return err
		}
		var rows int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
			return err
		}
		if rows >= maxIdempotencyRows {
			// The operations declare no quota error; the budget frees itself as
			// tokens expire, which ThrottlingException describes.
			return &fault{kind: "limit", code: "ThrottlingException", message: "The simulator client-token budget is exhausted."}
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", thinClientModel, q.region, q.op.Name, token, sum, arn, q.now().Unix()))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// thinClientDelete deletes an environment or a device, unless the operation's
// CheckDelete refuses.
func thinClientDelete(q *request) (map[string]any, error) {
	return q.thinClientOnce(func(tx *sql.Tx, r row) error {
		if err := q.op.CheckDelete(tx, r); err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}

// thinClientVacant refuses deleting an environment that still has devices.
// Administrator guide, "Deleting an environment": "First, you must deregister
// and delete all devices in an environment."
func thinClientVacant(db querier, r row) error {
	devices, err := thinClientDevices(db, r)
	if err == nil && len(devices) > 0 {
		err = thinClientConflict("The environment %s still has %d devices; deregister and delete them first.", r.ID, len(devices))
	}
	return err
}

// thinClientRetired refuses deleting a REGISTERED device. The administrator
// guide allows the deletion of a deregistering or deregistered device on one
// page and of a deregistered or archived one on another.
func thinClientRetired(_ querier, r row) error {
	if r.Document["status"] == "REGISTERED" {
		return thinClientConflict("The device %s is REGISTERED; deregister it first.", r.ID)
	}
	return nil
}

// thinClientDevices returns the devices of an environment in any status.
func thinClientDevices(db querier, environment row) ([]row, error) {
	devices, err := list(db, thinClientModel, environment.Region, "device", "")
	return slices.DeleteFunc(devices, func(r row) bool { return r.Document["environmentId"] != environment.ID }), err
}

// thinClientEnvironmentRead derives what an environment says about its devices
// from the stored devices, so the two cannot disagree. No device reports its
// software, so with registered devices the compliance status is unknown and
// the member is absent.
func thinClientEnvironmentRead(q *request) (map[string]any, error) {
	out, err := q.read()
	if err != nil {
		return nil, err
	}
	environment, _ := out["environment"].(map[string]any)
	devices, err := thinClientDevices(q.e.store.db, row{Region: q.region, ID: dataText(environment["id"])})
	if err != nil {
		return nil, err
	}
	devices = slices.DeleteFunc(devices, func(r row) bool { return r.Document["status"] != "REGISTERED" })
	if len(devices) > 0 {
		environment["registeredDevicesCount"] = len(devices)
		delete(environment, "softwareSetComplianceStatus")
	}
	return out, nil
}

// thinClientTarget is the stored member that holds the status a deregistering
// device reaches when its reset is complete. The Device shape does not have
// it, so no answer shows it.
const thinClientTarget = "targetDeviceStatus"

// thinClientDeregister starts the documented reset of a registered device. AWS
// moves the device on when the hardware has reset itself; here the operator
// reports that with ThinClientCompleteReset.
func thinClientDeregister(q *request) (map[string]any, error) {
	return q.thinClientOnce(func(tx *sql.Tx, r row) error {
		if status := dataText(r.Document["status"]); status != "REGISTERED" {
			return thinClientConflict("The device %s is %s; only a REGISTERED device can be deregistered.", r.ID, status)
		}
		target := dataText(q.input[thinClientTarget])
		if target == "" {
			target = "DEREGISTERED"
		}
		r.Document["status"], r.Document[thinClientTarget] = "DEREGISTERING", target
		r.Document["updatedAt"] = q.now().Format(time.RFC3339Nano)
		return updateRow(tx, r)
	})
}

// ThinClientRegistration is what a device sends when its user enters an
// activation code. The operator supplies it for a synthetic device.
type ThinClientRegistration struct {
	ActivationCode string `json:"activationCode"`
	SerialNumber   string `json:"serialNumber"`
	Model          string `json:"model"`
}

// ThinClientReset names a deregistering device whose reset is complete.
type ThinClientReset struct {
	DeviceID string `json:"deviceId"`
}

// ThinClientDevice is the device an operator control changed.
type ThinClientDevice struct {
	ID            string `json:"id"`
	ARN           string `json:"arn"`
	EnvironmentID string `json:"environmentId"`
	Status        string `json:"status"`
}

// thinClientHardware bounds a synthetic serial or model number; the pinned
// model gives both no pattern.
var thinClientHardware = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)

// ThinClientRegister registers a synthetic device in the environment that the
// activation code names. It is the simulator operator's stand-in for the
// hardware, not an AWS API; the server exposes it to the operator only.
func (e *Engine) ThinClientRegister(ctx context.Context, in ThinClientRegistration) (ThinClientDevice, error) {
	if !thinClientHardware.MatchString(in.SerialNumber) || in.Model != "" && !thinClientHardware.MatchString(in.Model) {
		return ThinClientDevice{}, controlRefusal(http.StatusBadRequest, "serialNumber, and model when given, must be 1 to 64 letters, digits, spaces, dots, underscores or hyphens and start with a letter or digit.")
	}
	return e.thinClientControl(ctx, func(q *request, tx *sql.Tx) (row, error) {
		environments, err := listKind(tx, thinClientModel, "environment")
		if err != nil {
			return row{}, err
		}
		at := slices.IndexFunc(environments, func(r row) bool {
			return thinClientRegions[r.Region] && r.Document["activationCode"] == in.ActivationCode
		})
		if at < 0 {
			return row{}, controlRefusal(http.StatusNotFound, "No environment has this activation code.")
		}
		devices, err := listKind(tx, thinClientModel, "device")
		if err != nil {
			return row{}, err
		}
		if slices.ContainsFunc(devices, func(r row) bool { return r.Document["serialNumber"] == in.SerialNumber }) {
			return row{}, controlRefusal(http.StatusConflict, "The device with serial number %s is already stored; delete it before it registers again.", in.SerialNumber)
		}
		res := q.resource()
		id, err := newID(res.ID, "")
		if err != nil {
			return row{}, err
		}
		q.region = environments[at].Region
		r := row{Service: thinClientModel, Region: q.region, Kind: res.Kind, ID: id, Name: id, ARN: q.formatARN(res, id, "", nil), Tags: map[string]string{},
			Document: map[string]any{"environmentId": environments[at].ID, "serialNumber": in.SerialNumber}}
		if in.Model != "" {
			r.Document["model"] = in.Model
		}
		for member, value := range res.Generate {
			r.Document[member] = q.generated(value, r, nil)
		}
		tags, _ := environments[at].Document["deviceCreationTags"].(map[string]any)
		for key, value := range tags {
			r.Tags[key] = dataText(value)
		}
		return r, insertNewResource(tx, res, &r, nil)
	})
}

// ThinClientCompleteReset reports that a deregistering device has reset
// itself, which moves it to the status DeregisterDevice asked for.
func (e *Engine) ThinClientCompleteReset(ctx context.Context, in ThinClientReset) (ThinClientDevice, error) {
	return e.thinClientControl(ctx, func(q *request, tx *sql.Tx) (row, error) {
		devices, err := listKind(tx, thinClientModel, "device")
		if err != nil {
			return row{}, err
		}
		at := slices.IndexFunc(devices, func(r row) bool { return r.ID == in.DeviceID })
		if at < 0 {
			return row{}, controlRefusal(http.StatusNotFound, "No device has this deviceId.")
		}
		r := devices[at]
		if status := dataText(r.Document["status"]); status != "DEREGISTERING" {
			return row{}, controlRefusal(http.StatusConflict, "The device %s is %s, not DEREGISTERING.", r.ID, status)
		}
		r.Document["status"] = r.Document[thinClientTarget]
		delete(r.Document, thinClientTarget)
		r.Document["updatedAt"] = q.now().Format(time.RFC3339Nano)
		return r, updateRow(tx, r)
	})
}

// thinClientControl commits one operator change of a device.
func (e *Engine) thinClientControl(ctx context.Context, change func(*request, *sql.Tx) (row, error)) (ThinClientDevice, error) {
	q := &request{e: e, b: &binding{spec: thinClient}, op: &Op{Resource: "device"}, ctx: ctx}
	var r row
	err := q.commit(func(tx *sql.Tx) (err error) {
		r, err = change(q, tx)
		return err
	})
	var f *fault
	if errors.As(err, &f) {
		err = controlRefusal(http.StatusConflict, "%s", f.message)
	}
	if err != nil {
		return ThinClientDevice{}, err
	}
	return ThinClientDevice{ID: r.ID, ARN: r.ARN, EnvironmentID: dataText(r.Document["environmentId"]), Status: dataText(r.Document["status"])}, nil
}
