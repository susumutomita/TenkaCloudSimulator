package catalog

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Amazon WorkSpaces Instances (workspaces-instances), the API of WorkSpaces
// Core Managed Instances. AWS launches an EC2 instance into the customer's
// account for each WorkSpace Instance and creates EBS volumes for it. The
// simulator launches nothing: it keeps the control-plane record of each
// instance (its provisioning state, evaluated on read against the engine
// clock, and its tags) and of each volume (its Availability Zone and the
// instance and device it is associated with). docs/aws-workspaces-instances.md
// lists every rule and where it comes from.
const wsiModel = "workspaces-instances"

const wsiSchema = `
CREATE TABLE IF NOT EXISTS aws_wsi_instances(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 created_ms INTEGER NOT NULL, deleted_ms INTEGER, tags TEXT NOT NULL,
 PRIMARY KEY(region,id));
CREATE TABLE IF NOT EXISTS aws_wsi_volumes(
 region TEXT NOT NULL, id TEXT NOT NULL, zone TEXT NOT NULL, created_ms INTEGER NOT NULL,
 instance TEXT, device TEXT,
 PRIMARY KEY(region,id), UNIQUE(region,instance,device),
 CHECK((instance IS NULL) = (device IS NULL)));
CREATE TABLE IF NOT EXISTS aws_wsi_tokens(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 digest TEXT NOT NULL, resource TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,operation,token));`

const (
	// Simulator choice: how long a WorkSpace Instance stays ALLOCATING after
	// CreateWorkspaceInstance and DEALLOCATING after DeleteWorkspaceInstance.
	wsiTransition = 3 * time.Second
	// Simulator choice: how long a DEALLOCATED instance can still be read.
	wsiRetention = time.Hour
	// Simulator choice: at most this many DEALLOCATED instances are kept per
	// Region; the oldest is forgotten first.
	wsiRetained = 1000
	// Documented default quotas (Amazon WorkSpaces Instances endpoints and
	// quotas, AWS General Reference), per account and Region.
	wsiMaxInstances  = 1000
	wsiMaxAllocating = 700
	// Simulator choice: volumes per Region; no quota is documented.
	wsiMaxVolumes = 1000
	// The model's TagList holds at most 30 tags, also in ListTagsForResource.
	wsiMaxTags = 30
	// Simulator choice: the page size when MaxResults is omitted (the model's
	// maximum).
	wsiDefaultPage = 25
	// Simulator choice: how long a ClientToken is remembered.
	wsiTokenLifetime = 24 * time.Hour
)

const (
	wsiAllocating   = "ALLOCATING"
	wsiAllocated    = "ALLOCATED"
	wsiDeallocating = "DEALLOCATING"
	wsiDeallocated  = "DEALLOCATED"
)

// wsiRegions are the Regions the Amazon WorkSpaces Instances endpoints and
// quotas page of the AWS General Reference lists, in its order.
var wsiRegions = []string{"us-east-1", "us-east-2", "us-west-2", "af-south-1", "ap-east-1", "ap-southeast-5", "ap-south-1",
	"ap-northeast-2", "ap-southeast-1", "ap-southeast-2", "ap-northeast-1", "ca-central-1", "eu-central-1", "eu-west-1",
	"eu-west-2", "eu-west-3", "eu-south-2", "me-central-1", "il-central-1", "sa-east-1"}

// wsiStatus is the HTTP status the API reference's Errors sections give each
// modeled exception; the model itself carries none.
var wsiStatus = map[string]int{
	"ValidationException": http.StatusBadRequest, "AccessDeniedException": http.StatusForbidden,
	"ResourceNotFoundException": http.StatusNotFound, "ConflictException": http.StatusConflict,
	"ServiceQuotaExceededException": http.StatusPaymentRequired, "ThrottlingException": http.StatusTooManyRequests,
	"InternalServerException": http.StatusInternalServerError,
}

var wsiIDAlphabet = []byte("0123456789abcdefghijklmnopqrstuvwxyz")

func wsiValidation(format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...), fields: map[string]any{"Reason": "FIELD_VALIDATION_FAILED"}}
}

func wsiNotFound(resourceType, id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("%s %s was not found.", resourceType, id),
		fields: map[string]any{"ResourceId": id, "ResourceType": resourceType}}
}

func wsiConflict(resourceType, id, format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"ResourceId": id, "ResourceType": resourceType}}
}

func wsiQuota(resourceType, id, quota string, limit int) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException",
		message: fmt.Sprintf("The %s quota of %d in this Region is reached.", quota, limit),
		fields:  map[string]any{"ResourceId": id, "ResourceType": resourceType, "ServiceCode": wsiModel, "QuotaCode": quota}}
}

// wsiErrorMembers writes the members the model requires on its exceptions. A
// refusal from the shared input decoder carries none and is a field
// validation failure.
func wsiErrorMembers(code string, shape *Shape, f *fault) map[string]any {
	out := map[string]any{}
	for name, value := range f.fields {
		if _, ok := shape.Members[name]; ok {
			out[name] = value
		}
	}
	if code == "ValidationException" && out["Reason"] == nil {
		out["Reason"] = "OTHER"
		if f.kind == "validation" {
			out["Reason"] = "FIELD_VALIDATION_FAILED"
		}
	}
	return out
}

func wsiText(name string, value any) error {
	text, _ := value.(string)
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return wsiValidation("%s must not contain control characters.", name)
		}
	}
	return nil
}

// wsiCheckTags validates a TagList beyond its shape: a key is required, given
// once, and does not use the aws: prefix AWS reserves for its own tags.
func wsiCheckTags(list []any) (map[string]any, error) {
	// The model's TagList already refuses more than 30 tags in one request.
	tags := map[string]any{}
	for _, item := range list {
		tag, _ := item.(map[string]any)
		key, ok := tag["Key"].(string)
		if !ok {
			return nil, wsiValidation("Every tag needs a Key.")
		}
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, wsiValidation("Tag key %s uses the reserved aws: prefix.", key)
		}
		if _, dup := tags[key]; dup {
			return nil, wsiValidation("Tag key %s is given more than once.", key)
		}
		tags[key] = tag["Value"]
	}
	return tags, nil
}

// wsiCheckCreateInstance refuses every launch setting: the simulator launches
// no EC2 instance, so none of them would take effect.
func wsiCheckCreateInstance(input map[string]any) error {
	if err := wsiText("ClientToken", input["ClientToken"]); err != nil {
		return err
	}
	managed, _ := input["ManagedInstance"].(map[string]any)
	names := make([]string, 0, len(managed))
	for name := range managed {
		names = append(names, name)
	}
	if len(names) > 0 {
		sort.Strings(names)
		return wsiValidation("ManagedInstance.%s is not supported: the simulator launches no EC2 instance, so ManagedInstance must be empty.", names[0])
	}
	list, _ := input["Tags"].([]any)
	_, err := wsiCheckTags(list)
	return err
}

// wsiCheckCreateVolume refuses every volume setting except the Availability
// Zone: the simulator creates no EBS volume for it.
func wsiCheckCreateVolume(input map[string]any) error {
	if err := wsiText("ClientToken", input["ClientToken"]); err != nil {
		return err
	}
	for _, name := range []string{"Encrypted", "Iops", "KmsKeyId", "SizeInGB", "SnapshotId", "TagSpecifications", "Throughput", "VolumeType"} {
		if _, ok := input[name]; ok {
			return wsiValidation("%s is not supported: this service creates no EBS volume, so its volume has only an Availability Zone.", name)
		}
	}
	return nil
}

func wsiCheckTagResource(input map[string]any) error {
	list, _ := input["Tags"].([]any)
	_, err := wsiCheckTags(list)
	return err
}

func wsiCheckDevice(input map[string]any) error {
	if device, ok := input["Device"].(string); ok && device == "" {
		return wsiValidation("Device must name a device path.")
	}
	if err := wsiText("Device", input["Device"]); err != nil {
		return err
	}
	if input["DisassociateMode"] == "FORCE" {
		return wsiValidation("DisassociateMode FORCE is not supported: the simulator runs no instance to detach a volume from by force.")
	}
	return nil
}

func wsiNewID(prefix string) (string, error) {
	b := make([]byte, 17)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = wsiIDAlphabet[int(b[i])%len(wsiIDAlphabet)]
	}
	return prefix + string(b), nil
}

func (q *request) wsiInstanceARN(id string) string {
	return "arn:aws:workspaces-instances:" + q.region + ":" + q.e.cfg.Account + ":workspaceinstance/" + id
}

// wsiVolumeARN is the EC2 volume ARN the service authorization reference
// names for DeleteVolume.
func (q *request) wsiVolumeARN(id string) string {
	return "arn:aws:ec2:" + q.region + ":" + q.e.cfg.Account + ":volume/" + id
}

type wsiInstance struct {
	ID      string
	Seq     int64
	Created int64
	Deleted sql.NullInt64
	Tags    []any
}

// state evaluates the provisioning state at now (milliseconds).
func (i wsiInstance) state(now int64) string {
	step := wsiTransition.Milliseconds()
	if i.Deleted.Valid {
		if now < i.Deleted.Int64+step {
			return wsiDeallocating
		}
		return wsiDeallocated
	}
	if now < i.Created+step {
		return wsiAllocating
	}
	return wsiAllocated
}

// gone reports a DEALLOCATED instance past its retention.
func (i wsiInstance) gone(now int64) bool {
	return i.Deleted.Valid && now >= i.Deleted.Int64+(wsiTransition+wsiRetention).Milliseconds()
}

func wsiScanInstance(scan func(...any) error) (wsiInstance, error) {
	var i wsiInstance
	var tags string
	if err := scan(&i.ID, &i.Seq, &i.Created, &i.Deleted, &tags); err != nil {
		return i, err
	}
	if json.Unmarshal([]byte(tags), &i.Tags) != nil || i.Tags == nil {
		return i, errors.New("stored WorkSpace Instance tags are damaged")
	}
	return i, nil
}

// wsiLoad reads one instance of the request's Region that is still visible.
func (q *request) wsiLoad(db querier, id string) (wsiInstance, error) {
	i, err := wsiScanInstance(db.QueryRow("SELECT id,seq,created_ms,deleted_ms,tags FROM aws_wsi_instances WHERE region=? AND id=?", q.region, id).Scan)
	if errors.Is(err, sql.ErrNoRows) || err == nil && i.gone(q.now().UnixMilli()) {
		return i, wsiNotFound("WorkspaceInstance", id)
	}
	return i, err
}

func (q *request) wsiProject(value map[string]any) (map[string]any, error) {
	// Values are maps, slices, strings and numbers built here or decoded from
	// stored JSON, so the round trip cannot fail.
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	_ = decoder.Decode(&normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Amazon WorkSpaces Instances output")
	}
	return out.(map[string]any), nil
}

// wsi serves every bound operation of Amazon WorkSpaces Instances.
func (q *request) wsi() (map[string]any, error) {
	switch q.op.Name {
	case "CreateWorkspaceInstance", "CreateVolume":
		return q.wsiCreate()
	case "ListWorkspaceInstances":
		return q.wsiList()
	case "ListRegions":
		return q.wsiListRegions()
	case "DeleteVolume":
		id, _ := q.input["VolumeId"].(string)
		if err := q.authorize(q.wsiVolumeARN(id)); err != nil {
			return nil, err
		}
		return q.wsiDeleteVolume(id)
	}
	id, _ := q.input["WorkspaceInstanceId"].(string)
	if err := q.authorize(q.wsiInstanceARN(id)); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "GetWorkspaceInstance":
		i, err := q.wsiLoad(q.e.store.db, id)
		if err != nil {
			return nil, err
		}
		return q.wsiProject(map[string]any{"WorkspaceInstanceId": i.ID, "ProvisionState": i.state(q.now().UnixMilli())})
	case "ListTagsForResource":
		i, err := q.wsiLoad(q.e.store.db, id)
		if err != nil {
			return nil, err
		}
		return q.wsiProject(map[string]any{"Tags": i.Tags})
	case "DeleteWorkspaceInstance":
		return q.wsiDeleteInstance(id)
	case "TagResource", "UntagResource":
		return q.wsiTag(id)
	default: // AssociateVolume, DisassociateVolume
		return q.wsiVolumeLink(id)
	}
}

// wsiDigest identifies the request a ClientToken was first used with.
func (q *request) wsiDigest() string {
	members := map[string]any{}
	for name, value := range q.input {
		if name != "ClientToken" {
			members[name] = value
		}
	}
	raw, _ := json.Marshal(members)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// wsiPurge forgets ClientTokens past their lifetime and DEALLOCATED
// instances past their retention, or beyond the retained count.
func (q *request) wsiPurge(tx *sql.Tx, now int64) error {
	if _, err := tx.Exec("DELETE FROM aws_wsi_tokens WHERE region=? AND created_ms<=?", q.region, now-wsiTokenLifetime.Milliseconds()); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM aws_wsi_instances WHERE region=? AND deleted_ms<=?", q.region, now-(wsiTransition+wsiRetention).Milliseconds()); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM aws_wsi_instances WHERE region=? AND id IN (SELECT id FROM aws_wsi_instances WHERE region=? AND deleted_ms IS NOT NULL
		ORDER BY deleted_ms DESC, seq DESC LIMIT -1 OFFSET ?)`, q.region, q.region, wsiRetained)
	return err
}

// wsiCreate serves CreateWorkspaceInstance and CreateVolume. A ClientToken
// used again within its lifetime with the same request answers the first
// resource and changes nothing; with another request it is a conflict.
func (q *request) wsiCreate() (map[string]any, error) {
	instance := q.op.Name == "CreateWorkspaceInstance"
	prefix, member := "vol-", "VolumeId"
	if instance {
		prefix, member = "wsinst-", "WorkspaceInstanceId"
	}
	id, err := wsiNewID(prefix)
	if err != nil {
		return nil, err
	}
	zone, _ := q.input["AvailabilityZone"].(string)
	if !instance && !regexp.MustCompile(`^`+regexp.QuoteMeta(q.region)+`[a-z]$`).MatchString(zone) {
		return nil, wsiValidation("AvailabilityZone %q is not an Availability Zone of %s (the Region name followed by one letter).", zone, q.region)
	}
	list, _ := q.input["Tags"].([]any)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if instance && len(list) > 0 {
		// The service authorization reference lists TagResource beside
		// CreateWorkspaceInstance.
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":TagResource", q.wsiInstanceARN(id)); err != nil {
			return nil, err
		}
	}
	token, hasToken := q.input["ClientToken"].(string)
	digest := q.wsiDigest()
	err = q.commit(func(tx *sql.Tx) error {
		now := q.now().UnixMilli()
		if err := q.wsiPurge(tx, now); err != nil {
			return err
		}
		if hasToken {
			var first, resource string
			err := tx.QueryRow("SELECT digest,resource FROM aws_wsi_tokens WHERE region=? AND operation=? AND token=?", q.region, q.op.Name, token).Scan(&first, &resource)
			if err == nil {
				if first != digest {
					return wsiConflict("ClientToken", token, "ClientToken %s was already used with different parameters.", token)
				}
				id = resource
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err := exactlyOne(tx.Exec("INSERT INTO aws_wsi_tokens(region,operation,token,digest,resource,created_ms) VALUES(?,?,?,?,?,?)", q.region, q.op.Name, token, digest, id, now)); err != nil {
				return err
			}
		}
		if !instance {
			var volumes int
			if err := tx.QueryRow("SELECT count(*) FROM aws_wsi_volumes WHERE region=?", q.region).Scan(&volumes); err != nil {
				return err
			}
			if volumes >= wsiMaxVolumes {
				return wsiQuota("Volume", id, "Volumes", wsiMaxVolumes)
			}
			return exactlyOne(tx.Exec("INSERT INTO aws_wsi_volumes(region,id,zone,created_ms) VALUES(?,?,?,?)", q.region, id, zone, now))
		}
		step := wsiTransition.Milliseconds()
		var live, allocating int
		if err := tx.QueryRow(`SELECT count(*), coalesce(sum(deleted_ms IS NULL AND created_ms>?),0) FROM aws_wsi_instances
			WHERE region=? AND (deleted_ms IS NULL OR deleted_ms>?)`, now-step, q.region, now-step).Scan(&live, &allocating); err != nil {
			return err
		}
		if live >= wsiMaxInstances {
			return wsiQuota("WorkspaceInstance", id, "WorkSpaces Core Managed Instances", wsiMaxInstances)
		}
		if allocating >= wsiMaxAllocating {
			return wsiQuota("WorkspaceInstance", id, "Concurrent WorkSpaces Managed Instances in allocating state", wsiMaxAllocating)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		tags := []any{}
		for _, item := range list {
			tags = append(tags, item)
		}
		raw, _ := json.Marshal(tags)
		return exactlyOne(tx.Exec("INSERT INTO aws_wsi_instances(region,id,seq,created_ms,tags) VALUES(?,?,?,?,?)", q.region, id, seq, now, string(raw)))
	})
	if err != nil {
		return nil, err
	}
	return q.wsiProject(map[string]any{member: id})
}

// wsiDeleteInstance starts deallocating an instance; its volumes are
// disassociated at once and stay.
func (q *request) wsiDeleteInstance(id string) (map[string]any, error) {
	err := q.commit(func(tx *sql.Tx) error {
		now := q.now().UnixMilli()
		i, err := q.wsiLoad(tx, id)
		if err != nil {
			return err
		}
		if state := i.state(now); state == wsiDeallocating || state == wsiDeallocated {
			return wsiConflict("WorkspaceInstance", id, "WorkSpace Instance %s is already %s.", id, state)
		}
		if _, err := tx.Exec("UPDATE aws_wsi_volumes SET instance=NULL, device=NULL WHERE region=? AND instance=?", q.region, id); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_wsi_instances SET deleted_ms=? WHERE region=? AND id=? AND deleted_ms IS NULL", now, q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) wsiDeleteVolume(id string) (map[string]any, error) {
	err := q.commit(func(tx *sql.Tx) error {
		var instance sql.NullString
		err := tx.QueryRow("SELECT instance FROM aws_wsi_volumes WHERE region=? AND id=?", q.region, id).Scan(&instance)
		if errors.Is(err, sql.ErrNoRows) {
			return wsiNotFound("Volume", id)
		}
		if err != nil {
			return err
		}
		if instance.Valid {
			return wsiConflict("Volume", id, "Volume %s is associated with WorkSpace Instance %s; disassociate it first.", id, instance.String)
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_wsi_volumes WHERE region=? AND id=?", q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// wsiVolumeLink serves AssociateVolume and DisassociateVolume. Only an
// ALLOCATED instance takes or gives up a volume.
func (q *request) wsiVolumeLink(id string) (map[string]any, error) {
	volume, _ := q.input["VolumeId"].(string)
	device, hasDevice := q.input["Device"].(string)
	err := q.commit(func(tx *sql.Tx) error {
		i, err := q.wsiLoad(tx, id)
		if err != nil {
			return err
		}
		if state := i.state(q.now().UnixMilli()); state != wsiAllocated {
			return wsiConflict("WorkspaceInstance", id, "WorkSpace Instance %s is %s; volumes are associated and disassociated only while it is ALLOCATED.", id, state)
		}
		var instance, attached sql.NullString
		err = tx.QueryRow("SELECT instance,device FROM aws_wsi_volumes WHERE region=? AND id=?", q.region, volume).Scan(&instance, &attached)
		if errors.Is(err, sql.ErrNoRows) {
			return wsiNotFound("Volume", volume)
		}
		if err != nil {
			return err
		}
		if q.op.Name == "AssociateVolume" {
			if instance.Valid {
				return wsiConflict("Volume", volume, "Volume %s is already associated with WorkSpace Instance %s.", volume, instance.String)
			}
			var used int
			if err := tx.QueryRow("SELECT count(*) FROM aws_wsi_volumes WHERE region=? AND instance=? AND device=?", q.region, id, device).Scan(&used); err != nil {
				return err
			}
			if used > 0 {
				return wsiConflict("WorkspaceInstance", id, "Device %s of WorkSpace Instance %s is already in use.", device, id)
			}
			return exactlyOne(tx.Exec("UPDATE aws_wsi_volumes SET instance=?, device=? WHERE region=? AND id=? AND instance IS NULL", id, device, q.region, volume))
		}
		if instance.String != id {
			return wsiConflict("Volume", volume, "Volume %s is not associated with WorkSpace Instance %s.", volume, id)
		}
		if hasDevice && attached.String != device {
			return wsiConflict("Volume", volume, "Volume %s is associated as device %s, not %s.", volume, attached.String, device)
		}
		return exactlyOne(tx.Exec("UPDATE aws_wsi_volumes SET instance=NULL, device=NULL WHERE region=? AND id=? AND instance=?", q.region, volume, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) wsiTag(id string) (map[string]any, error) {
	err := q.commit(func(tx *sql.Tx) error {
		i, err := q.wsiLoad(tx, id)
		if err != nil {
			return err
		}
		tags := map[string]any{}
		order := []string{}
		for _, item := range i.Tags {
			tag, _ := item.(map[string]any)
			key, _ := tag["Key"].(string)
			if _, seen := tags[key]; !seen {
				order = append(order, key)
			}
			tags[key] = tag["Value"]
		}
		if q.op.Name == "TagResource" {
			list, _ := q.input["Tags"].([]any)
			for _, item := range list {
				tag := item.(map[string]any)
				key := tag["Key"].(string)
				if _, seen := tags[key]; !seen {
					order = append(order, key)
				}
				tags[key] = tag["Value"]
			}
			if len(order) > wsiMaxTags {
				return wsiValidation("A WorkSpace Instance holds at most %d tags.", wsiMaxTags)
			}
		} else {
			keys, _ := q.input["TagKeys"].([]any)
			for _, key := range keys {
				delete(tags, key.(string))
			}
		}
		out := []any{}
		for _, key := range order {
			value, ok := tags[key]
			if !ok {
				continue
			}
			tag := map[string]any{"Key": key}
			if value != nil {
				tag["Value"] = value
			}
			out = append(out, tag)
		}
		raw, _ := json.Marshal(out)
		return exactlyOne(tx.Exec("UPDATE aws_wsi_instances SET tags=? WHERE region=? AND id=?", string(raw), q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// wsiPageScope binds a token to the operation, Region, caller and filter.
func (q *request) wsiPageScope() string {
	states := []string{}
	list, _ := q.input["ProvisionStates"].([]any)
	for _, state := range list {
		states = append(states, state.(string))
	}
	sort.Strings(states)
	sum := sha256.Sum256([]byte(q.op.Name + "\x00" + q.region + "\x00" + q.principal + "\x00" + strings.Join(states, ",")))
	return hex.EncodeToString(sum[:8])
}

// wsiAfter reads a token of the form <scope><after>, the second part a
// fixed-width hexadecimal position.
func (q *request) wsiAfter() (int64, error) {
	token, ok := q.input["NextToken"].(string)
	if !ok {
		return 0, nil
	}
	if len(token) != 32 || token[:16] != q.wsiPageScope() {
		return 0, wsiValidation("NextToken is not valid for this request.")
	}
	after, err := strconv.ParseUint(token[16:], 16, 63)
	if err != nil || token[16:] != fmt.Sprintf("%016x", after) {
		return 0, wsiValidation("NextToken is not valid for this request.")
	}
	return int64(after), nil
}

func (q *request) wsiLimit() int {
	if n, ok := q.input["MaxResults"].(int64); ok {
		return int(n)
	}
	return wsiDefaultPage
}

func (q *request) wsiList() (map[string]any, error) {
	after, err := q.wsiAfter()
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	list, _ := q.input["ProvisionStates"].([]any)
	for _, state := range list {
		wanted[state.(string)] = true
	}
	limit := q.wsiLimit()
	now := q.now().UnixMilli()
	rows, err := q.e.store.db.Query("SELECT id,seq,created_ms,deleted_ms,tags FROM aws_wsi_instances WHERE region=? AND seq>? ORDER BY seq", q.region, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	out := map[string]any{}
	var last int64
	for rows.Next() {
		i, err := wsiScanInstance(rows.Scan)
		if err != nil {
			return nil, err
		}
		state := i.state(now)
		if i.gone(now) || len(wanted) > 0 && !wanted[state] {
			continue
		}
		if len(items) == limit {
			out["NextToken"] = q.wsiPageScope() + fmt.Sprintf("%016x", last)
			break
		}
		items = append(items, map[string]any{"WorkspaceInstanceId": i.ID, "ProvisionState": state})
		last = i.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["WorkspaceInstances"] = items
	return q.wsiProject(out)
}

func (q *request) wsiListRegions() (map[string]any, error) {
	after, err := q.wsiAfter()
	if err != nil {
		return nil, err
	}
	// The position is found among the valid ones instead of converted, so no
	// token value can index outside the list.
	start := -1
	for i := range len(wsiRegions) + 1 {
		if int64(i) == after {
			start = i
		}
	}
	if start < 0 {
		return nil, wsiValidation("NextToken is not valid for this request.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	end := min(start+q.wsiLimit(), len(wsiRegions))
	items := []any{}
	for _, name := range wsiRegions[start:end] {
		items = append(items, map[string]any{"RegionName": name})
	}
	out := map[string]any{"Regions": items}
	if end < len(wsiRegions) {
		out["NextToken"] = q.wsiPageScope() + fmt.Sprintf("%016x", end)
	}
	return q.wsiProject(out)
}

var workspacesInstances = &Service{
	Model: wsiModel, Title: "Amazon WorkSpaces Instances (WorkSpaces Core Managed Instances)", IAMPrefix: "workspaces-instances", Issues: []int{144},
	Ops: []Op{
		{Name: "CreateWorkspaceInstance", Kind: Native, Handle: (*request).wsi, Check: wsiCheckCreateInstance},
		{Name: "GetWorkspaceInstance", Kind: Native, Handle: (*request).wsi},
		{Name: "ListWorkspaceInstances", Kind: Native, Handle: (*request).wsi},
		{Name: "DeleteWorkspaceInstance", Kind: Native, Handle: (*request).wsi},
		{Name: "CreateVolume", Kind: Native, Handle: (*request).wsi, Check: wsiCheckCreateVolume},
		{Name: "DeleteVolume", Kind: Native, Handle: (*request).wsi},
		{Name: "AssociateVolume", Kind: Native, Handle: (*request).wsi, Check: wsiCheckDevice},
		{Name: "DisassociateVolume", Kind: Native, Handle: (*request).wsi, Check: wsiCheckDevice},
		{Name: "ListRegions", Kind: Native, Handle: (*request).wsi},
		{Name: "TagResource", Kind: Native, Handle: (*request).wsi, Check: wsiCheckTagResource},
		{Name: "UntagResource", Kind: Native, Handle: (*request).wsi},
		{Name: "ListTagsForResource", Kind: Native, Handle: (*request).wsi},
	},
	Bounds: []string{
		"WorkSpace Instances are control-plane records: no EC2 instance is launched, so EC2ManagedInstance, WorkspaceInstanceErrors and EC2InstanceErrors are never reported and the ERROR_ALLOCATING and ERROR_DEALLOCATING states never occur. CreateWorkspaceInstance takes ClientToken, Tags and an empty ManagedInstance; every ManagedInstance member (image, instance type, network, storage, placement and the rest) is refused with ValidationException, because none of them would take effect. A new instance is ALLOCATING for 3 seconds and then ALLOCATED; DeleteWorkspaceInstance makes it DEALLOCATING for 3 seconds and then DEALLOCATED (the durations are simulator choices, evaluated on read against the engine clock). A DEALLOCATED instance can be read for 1 hour and at most 1,000 are kept per Region, the oldest forgotten first (simulator choices); after that it is ResourceNotFoundException. Deleting a DEALLOCATING or DEALLOCATED instance is ConflictException, a simulator choice.",
		"Quotas from the Amazon WorkSpaces Instances endpoints and quotas page: 1,000 WorkSpaces Core Managed Instances per Region (ALLOCATING, ALLOCATED and DEALLOCATING instances count) and 700 instances in the ALLOCATING state, refused with ServiceQuotaExceededException (HTTP 402). The quotas are not raised. QuotaCode carries the quota's name, because the page gives no quota code; ServiceCode is workspaces-instances.",
		"Volumes are records with an Availability Zone, which must be the request's Region followed by one letter (a simulator rule); no EBS volume is created, so SizeInGB, VolumeType, Iops, Throughput, Encrypted, KmsKeyId, SnapshotId and TagSpecifications are refused with ValidationException. At most 1,000 volumes per Region (a simulator choice; no quota is documented), refused with ServiceQuotaExceededException. The API has no operation that reads a volume. AssociateVolume needs an ALLOCATED instance, a volume of the Region that is not associated and a device the instance does not use; DisassociateVolume needs the volume to be associated with that instance (and with Device, if given); otherwise ConflictException. The Availability Zone of a volume is not compared with the instance, which has none. DisassociateMode NO_FORCE is accepted and FORCE is refused with ValidationException. DeleteVolume refuses an associated volume with ConflictException; DeleteWorkspaceInstance disassociates its volumes, which stay.",
		"ClientToken of CreateWorkspaceInstance and CreateVolume is remembered for 24 hours of the engine clock (a simulator choice; the same lifetime governs the replay and the removal of the token): the same token with the same request answers the first resource again and changes nothing, and with a different request answers ConflictException. Errors carry the members the model requires: ValidationException has Reason (FIELD_VALIDATION_FAILED for input) and no FieldList; ResourceNotFoundException and ConflictException have ResourceId and ResourceType (WorkspaceInstance, Volume or ClientToken, values the simulator chose). The model carries no HTTP status, so the statuses come from the API reference's Errors sections: 400, 403, 404, 409, 402 and 500.",
		"IAM follows the service authorization reference: CreateWorkspaceInstance, CreateVolume, ListWorkspaceInstances and ListRegions on *, with workspaces-instances:TagResource on the new instance ARN arn:aws:workspaces-instances:region:account:workspaceinstance/id when Tags are given; DeleteVolume on the EC2 volume ARN arn:aws:ec2:region:account:volume/id; every other operation on the instance ARN. Authorization comes before anything is read, so a denied caller learns nothing about whether an instance or volume exists. Tags: at most 30 per instance (the model's TagList), keys given once and without the aws: prefix AWS reserves (any letter case, refused with ValidationException).",
		"ListWorkspaceInstances lists in creation order and filters by ProvisionStates; ListRegions lists the 20 Regions of the endpoints page in its order. Both return 25 entries when MaxResults is omitted (a simulator choice: the model's maximum); a NextToken is bound to the operation, Region, caller and filter, does not expire, and an altered one is ValidationException. ListInstanceTypes returns UnknownOperationException with HTTP 501: no AWS page lists the instance types WorkSpaces Instances supports.",
	},
}
