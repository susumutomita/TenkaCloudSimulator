package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AWS Cloud WAN (Network Manager core networks): core networks of a global
// network, versioned core network policies with change sets, VPC
// attachments of native simulator VPCs and the routes a LIVE policy gives a
// segment at an edge location. Core networks, policy versions and
// attachments keep their own tables; global networks stay generic catalog
// rows. Nothing creates a network edge, tunnel or route on any host: the
// route tables are computed from the LIVE policy, the attachments and the
// stored CIDR of each attached VPC when they are read.

const cwanSchema = `
CREATE TABLE IF NOT EXISTS aws_cwan_core_networks(
 id TEXT PRIMARY KEY, global_network TEXT NOT NULL, description TEXT NOT NULL,
 created_ms INTEGER NOT NULL, tags TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 live INTEGER, versions INTEGER NOT NULL CHECK(versions>=0), generation INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_cwan_policy_versions(
 core TEXT NOT NULL REFERENCES aws_cwan_core_networks(id) ON DELETE CASCADE,
 version INTEGER NOT NULL CHECK(version>=1), document TEXT NOT NULL, description TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('READY_TO_EXECUTE','EXECUTION_SUCCEEDED','OUT_OF_DATE')),
 PRIMARY KEY(core, version));
CREATE TABLE IF NOT EXISTS aws_cwan_attachments(
 id TEXT PRIMARY KEY, core TEXT NOT NULL REFERENCES aws_cwan_core_networks(id),
 vpc_arn TEXT NOT NULL, subnets TEXT NOT NULL, edge TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('PENDING_ATTACHMENT_ACCEPTANCE','AVAILABLE','REJECTED')),
 segment TEXT NOT NULL, rule INTEGER NOT NULL, options TEXT NOT NULL, tags TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE);
CREATE INDEX IF NOT EXISTS aws_cwan_attachments_core ON aws_cwan_attachments(core, seq);`

const (
	cwanModel = "networkmanager"
	// Documented quotas of the "AWS Cloud WAN Quotas" page.
	cwanCoresPerGlobalNetwork = 1
	cwanMaxAttachmentsPerVPC  = 5
	// The simulator's page size when MaxResults is omitted; AWS documents none.
	cwanDefaultPage = 100
)

// Documented quotas that tests lower to reach them without creating
// thousands of rows.
var (
	cwanMaxPolicyVersions = 10000
	cwanMaxAttachments    = 5000
)

var (
	cwanCoreID       = regexp.MustCompile(`^core-network-[0-9a-f]{8,17}$`)
	cwanAttachmentID = regexp.MustCompile(`^attachment-[0-9a-f]{8,17}$`)
	cwanVPCARN       = regexp.MustCompile(`^arn:aws:ec2:([a-z0-9-]+):([0-9]{12}):vpc/(vpc-[0-9a-f]{8,17})$`)
	cwanSubnetARN    = regexp.MustCompile(`^arn:aws:ec2:([a-z0-9-]+):([0-9]{12}):subnet/(subnet-[0-9a-f]{8,17})$`)
)

type cwanCore struct {
	ID, GlobalNetwork, Description string
	CreatedMS, Seq, Versions       int64
	Generation                     int64
	Live                           sql.NullInt64
	Tags                           map[string]string
}

type cwanVersion struct {
	Version              int64
	Document, Descriptor string
	CreatedMS            int64
	State                string
}

type cwanAttachment struct {
	ID, Core, VPCARN, Edge, State, Segment string
	Subnets                                []string
	Rule, CreatedMS, UpdatedMS, Seq        int64
	Options                                map[string]any
	Tags                                   map[string]string
}

// ----- errors -----

func cwanNotFound(resourceType, id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The %s %s does not exist.", resourceType, id),
		fields: map[string]any{"ResourceId": id, "ResourceType": resourceType}}
}

func cwanConflict(resourceType, id, format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"ResourceId": id, "ResourceType": resourceType}}
}

func cwanInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...), fields: map[string]any{"Reason": "FieldValidationFailed"}}
}

func cwanQuota(limitCode, format string, args ...any) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"LimitCode": limitCode, "ServiceCode": cwanModel}}
}

// ----- identifiers -----

func (q *request) cwanARN(kind, id string) string {
	return "arn:aws:networkmanager::" + q.e.cfg.Account + ":" + kind + "/" + id
}

func cwanText(value any) (string, error) {
	text := dataText(value)
	if strings.ContainsFunc(text, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return "", cwanInvalid("Text members must not contain control characters.")
	}
	return text, nil
}

// cwanAnyList converts a string list for the output projection.
func cwanAnyList(items []string) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

func cwanMS(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// cwanTagsIn reads a Tags list and applies the documented tag limits: keys of
// 1 to 128 and values of up to 256 characters (the Tag shape documentation),
// at most 50 tags, no control characters and no aws: prefix.
func cwanTagsIn(value any) (map[string]string, error) {
	tags := map[string]string{}
	items, _ := value.([]any)
	for _, item := range items {
		pair, _ := item.(map[string]any)
		key, _ := pair["Key"].(string)
		text, _ := pair["Value"].(string)
		if err := cwanCheckTag(key, text); err != nil {
			return nil, err
		}
		tags[key] = text
	}
	if len(tags) > maxTagsPerResource {
		return nil, cwanInvalid("A resource has at most %d tags.", maxTagsPerResource)
	}
	return tags, nil
}

func cwanCheckTag(key, value string) error {
	control := func(c rune) bool { return c < 0x20 || c == 0x7f }
	switch {
	case len([]rune(key)) < 1 || len([]rune(key)) > 128:
		return cwanInvalid("A tag key has 1 to 128 characters.")
	case len([]rune(value)) > 256:
		return cwanInvalid("A tag value has at most 256 characters.")
	case strings.ContainsFunc(key, control) || strings.ContainsFunc(value, control):
		return cwanInvalid("Tags must not contain control characters.")
	case strings.HasPrefix(strings.ToLower(key), "aws:"):
		return cwanInvalid("Tag keys starting with aws: are reserved.")
	}
	return nil
}

func cwanTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"Key": k, "Value": tags[k]})
	}
	return out
}

// ----- storage -----

const cwanCoreColumns = "id,global_network,description,created_ms,tags,seq,live,versions,generation"

func cwanScanCore(s scanner) (cwanCore, error) {
	var c cwanCore
	var tags string
	if err := s.Scan(&c.ID, &c.GlobalNetwork, &c.Description, &c.CreatedMS, &tags, &c.Seq, &c.Live, &c.Versions, &c.Generation); err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(tags), &c.Tags); err != nil || c.Tags == nil {
		return c, errors.New("stored core network has invalid tags")
	}
	return c, nil
}

func cwanLoadCore(db querier, id string) (cwanCore, error) {
	c, err := cwanScanCore(db.QueryRow("SELECT "+cwanCoreColumns+" FROM aws_cwan_core_networks WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, cwanNotFound("core-network", id)
	}
	return c, err
}

const cwanAttachmentColumns = "id,core,vpc_arn,subnets,edge,state,segment,rule,options,tags,created_ms,updated_ms,seq"

func cwanScanAttachment(s scanner) (cwanAttachment, error) {
	var a cwanAttachment
	var subnets, options, tags string
	if err := s.Scan(&a.ID, &a.Core, &a.VPCARN, &subnets, &a.Edge, &a.State, &a.Segment, &a.Rule, &options, &tags, &a.CreatedMS, &a.UpdatedMS, &a.Seq); err != nil {
		return a, err
	}
	if json.Unmarshal([]byte(subnets), &a.Subnets) != nil || json.Unmarshal([]byte(options), &a.Options) != nil || json.Unmarshal([]byte(tags), &a.Tags) != nil || a.Tags == nil || a.Options == nil {
		return a, errors.New("stored attachment is damaged")
	}
	return a, nil
}

func cwanLoadAttachment(db querier, id string) (cwanAttachment, error) {
	a, err := cwanScanAttachment(db.QueryRow("SELECT "+cwanAttachmentColumns+" FROM aws_cwan_attachments WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, cwanNotFound("attachment", id)
	}
	return a, err
}

func cwanLoadVersion(db querier, core string, version int64) (cwanVersion, error) {
	var v cwanVersion
	err := db.QueryRow("SELECT version,document,description,created_ms,state FROM aws_cwan_policy_versions WHERE core=? AND version=?", core, version).
		Scan(&v.Version, &v.Document, &v.Descriptor, &v.CreatedMS, &v.State)
	if errors.Is(err, sql.ErrNoRows) {
		return v, cwanNotFound("core-network-policy", fmt.Sprintf("%s/%d", core, version))
	}
	return v, err
}

// cwanLivePolicy parses the LIVE policy of a core network, or nil when no
// version was executed. A stored document that no longer parses is damage.
func cwanLivePolicy(db querier, c cwanCore) (*cwanPolicy, error) {
	if !c.Live.Valid {
		return nil, nil
	}
	v, err := cwanLoadVersion(db, c.ID, c.Live.Int64)
	if err != nil {
		var f *fault
		if errors.As(err, &f) {
			return nil, errors.New("the LIVE policy version of a core network is missing")
		}
		return nil, err
	}
	p, problems := cwanParsePolicy(v.Document)
	if problems != nil {
		return nil, errors.New("the stored LIVE policy of a core network is damaged")
	}
	return p, nil
}

// ----- outputs -----

func (q *request) cwanCoreOutput(db querier, c cwanCore, state string) (map[string]any, error) {
	out := map[string]any{"GlobalNetworkId": c.GlobalNetwork, "CoreNetworkId": c.ID, "CoreNetworkArn": q.cwanARN("core-network", c.ID),
		"CreatedAt": cwanMS(c.CreatedMS), "State": state, "Tags": cwanTagList(c.Tags), "Segments": []any{}, "Edges": []any{}}
	if c.Description != "" {
		out["Description"] = c.Description
	}
	live, err := cwanLivePolicy(db, c)
	if err != nil || live == nil {
		return out, err
	}
	shares := live.shares()
	segments := []any{}
	for i := range live.Segments {
		s := &live.Segments[i]
		segment := map[string]any{"Name": s.Name, "EdgeLocations": cwanAnyList(live.segmentEdges(s))}
		if shared := shares[s.Name]; len(shared) > 0 {
			segment["SharedSegments"] = cwanAnyList(shared)
		}
		segments = append(segments, segment)
	}
	edges := []any{}
	for _, e := range live.Edges {
		edges = append(edges, map[string]any{"EdgeLocation": e.Location, "Asn": e.ASN})
	}
	out["Segments"], out["Edges"] = segments, edges
	return out, nil
}

func (q *request) cwanPolicyOutput(c cwanCore, v cwanVersion, withDocument bool) map[string]any {
	out := map[string]any{"CoreNetworkId": c.ID, "PolicyVersionId": v.Version, "CreatedAt": cwanMS(v.CreatedMS), "ChangeSetState": v.State}
	// Alias is one value on the wire; the LIVE version reports LIVE even when
	// it is also the most recent one.
	switch {
	case c.Live.Valid && c.Live.Int64 == v.Version:
		out["Alias"] = "LIVE"
	case v.Version == c.Versions:
		out["Alias"] = "LATEST"
	}
	if v.Descriptor != "" {
		out["Description"] = v.Descriptor
	}
	if withDocument {
		out["PolicyDocument"] = v.Document
	}
	return out
}

func (q *request) cwanAttachmentOutput(a cwanAttachment, state string) map[string]any {
	out := map[string]any{"CoreNetworkId": a.Core, "CoreNetworkArn": q.cwanARN("core-network", a.Core), "AttachmentId": a.ID,
		"OwnerAccountId": q.e.cfg.Account, "AttachmentType": "VPC", "State": state, "EdgeLocation": a.Edge, "ResourceArn": a.VPCARN,
		"Tags": cwanTagList(a.Tags), "CreatedAt": cwanMS(a.CreatedMS), "UpdatedAt": cwanMS(a.UpdatedMS)}
	if a.Segment != "" {
		out["SegmentName"], out["AttachmentPolicyRuleNumber"] = a.Segment, a.Rule
	}
	return out
}

func (q *request) cwanVPCAttachmentOutput(a cwanAttachment, state string) map[string]any {
	subnets := make([]any, len(a.Subnets))
	for i, s := range a.Subnets {
		subnets[i] = s
	}
	return map[string]any{"Attachment": q.cwanAttachmentOutput(a, state), "SubnetArns": subnets, "Options": a.Options}
}

// ----- dispatch -----

// cloudWAN serves every Cloud WAN operation bound to a native handler and
// projects the result through the official output shape.
func (q *request) cloudWAN() (map[string]any, error) {
	handlers := map[string]func() (map[string]any, error){
		"CreateCoreNetwork": q.cwanCreateCore, "GetCoreNetwork": q.cwanGetCore, "ListCoreNetworks": q.cwanListCores,
		"UpdateCoreNetwork": q.cwanUpdateCore, "DeleteCoreNetwork": q.cwanDeleteCore,
		"PutCoreNetworkPolicy": q.cwanPutPolicy, "RestoreCoreNetworkPolicyVersion": q.cwanPutPolicy,
		"GetCoreNetworkPolicy": q.cwanGetPolicy, "ListCoreNetworkPolicyVersions": q.cwanListVersions,
		"DeleteCoreNetworkPolicyVersion": q.cwanDeleteVersion, "GetCoreNetworkChangeSet": q.cwanChangeSet,
		"ExecuteCoreNetworkChangeSet": q.cwanExecute, "CreateVpcAttachment": q.cwanCreateAttachment,
		"GetVpcAttachment": q.cwanGetAttachment, "AcceptAttachment": q.cwanDecideAttachment, "RejectAttachment": q.cwanDecideAttachment,
		"DeleteAttachment": q.cwanDeleteAttachment, "ListAttachments": q.cwanListAttachments, "GetNetworkRoutes": q.cwanRoutes,
	}
	out, err := handlers[q.op.Name]()
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode Cloud WAN output")
	}
	return raw.(map[string]any), nil
}

// cwanPage reads MaxResults and NextToken; the token is bound to the
// operation and its scope.
func (q *request) cwanPage(scope string) (int, int64, error) {
	limit := cwanDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		// No Cloud WAN list holds more than an int32 of entries, so a larger
		// offset was not issued by the simulator.
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid || after > math.MaxInt32 {
			return 0, 0, cwanInvalid("The NextToken is not valid for this request.")
		}
	}
	return limit, after, nil
}

func (q *request) cwanReplay(tx *sql.Tx) (string, bool, error) {
	token := dataText(q.input["ClientToken"])
	if token == "" {
		return "", false, nil
	}
	var previous, key string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		cwanModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if previous != fingerprint(q.input, "ClientToken") {
		return "", false, cwanConflict("client-token", token, "The client token was already used with different parameters.")
	}
	return key, true, nil
}

func (q *request) cwanRemember(tx *sql.Tx, key string) error {
	token := dataText(q.input["ClientToken"])
	if token == "" {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		cwanModel, q.region, q.op.Name, token, fingerprint(q.input, "ClientToken"), key, q.now().Unix()))
}

func cwanReplayGone(token string, err error) error {
	return missingAs(err, cwanConflict("client-token", token, "The resource created with this client token no longer exists."))
}

// ----- core networks -----

func (q *request) cwanCoreTarget() (string, error) {
	id := dataText(q.input["CoreNetworkId"])
	if err := q.authorize(q.cwanARN("core-network", id)); err != nil {
		return "", err
	}
	return id, nil
}

func (q *request) cwanCreateCore() (map[string]any, error) {
	global := dataText(q.input["GlobalNetworkId"])
	description, err := cwanText(q.input["Description"])
	if err != nil {
		return nil, err
	}
	tags, err := cwanTagsIn(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.cwanARN("global-network", global)); err != nil {
		return nil, err
	}
	document, hasPolicy := q.input["PolicyDocument"].(string)
	if hasPolicy {
		if _, problems := cwanParsePolicy(document); problems != nil {
			return nil, problems.fault()
		}
	}
	id := newID("hex:17:core-network-", "")
	if len(tags) > 0 {
		if err := q.authorizeAction(cwanModel+":TagResource", q.cwanARN("core-network", id)); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.cwanReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			c, err := cwanLoadCore(tx, previous)
			if err != nil {
				return cwanReplayGone(dataText(q.input["ClientToken"]), err)
			}
			out, err = q.cwanCoreOutput(tx, c, "AVAILABLE")
			return err
		}
		var exists int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='globalNetwork' AND id=?", cwanModel, q.region, global).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return cwanNotFound("global-network", global)
		}
		var cores int
		if err := tx.QueryRow("SELECT count(*) FROM aws_cwan_core_networks WHERE global_network=?", global).Scan(&cores); err != nil {
			return err
		}
		if cores >= cwanCoresPerGlobalNetwork {
			return cwanQuota("core-networks-per-global-network", "A global network has at most %d core network (the documented quota).", cwanCoresPerGlobalNetwork)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		c := cwanCore{ID: id, GlobalNetwork: global, Description: description, CreatedMS: q.now().UnixMilli(), Tags: tags, Seq: seq, Generation: 1}
		if hasPolicy {
			c.Versions = 1
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_cwan_core_networks("+cwanCoreColumns+") VALUES(?,?,?,?,?,?,NULL,?,1)",
			c.ID, c.GlobalNetwork, c.Description, c.CreatedMS, jsonMarshalTags(tags), c.Seq, c.Versions)); err != nil {
			return err
		}
		if hasPolicy {
			// "Deploying a new policy version never occurs automatically."
			if err := exactlyOne(tx.Exec("INSERT INTO aws_cwan_policy_versions VALUES(?,1,?,'',?,'READY_TO_EXECUTE')", c.ID, document, c.CreatedMS)); err != nil {
				return err
			}
		}
		if err := q.cwanRemember(tx, c.ID); err != nil {
			return err
		}
		out, err = q.cwanCoreOutput(tx, c, "AVAILABLE")
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"CoreNetwork": out}, nil
}

func (q *request) cwanGetCore() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	c, err := cwanLoadCore(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	out, err := q.cwanCoreOutput(q.e.store.db, c, "AVAILABLE")
	return map[string]any{"CoreNetwork": out}, err
}

func (q *request) cwanListCores() (map[string]any, error) {
	limit, after, err := q.cwanPage("")
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.Query("SELECT "+cwanCoreColumns+" FROM aws_cwan_core_networks WHERE seq>? ORDER BY seq LIMIT ?", after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	summaries := []any{}
	var last int64
	token := ""
	for rows.Next() {
		c, err := cwanScanCore(rows)
		if err != nil {
			return nil, err
		}
		if len(summaries) == limit {
			token = pageToken(q.op.Name, q.region, "", last)
			break
		}
		summary := map[string]any{"CoreNetworkId": c.ID, "CoreNetworkArn": q.cwanARN("core-network", c.ID), "GlobalNetworkId": c.GlobalNetwork,
			"OwnerAccountId": q.e.cfg.Account, "State": "AVAILABLE", "Tags": cwanTagList(c.Tags)}
		if c.Description != "" {
			summary["Description"] = c.Description
		}
		summaries = append(summaries, summary)
		last = c.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"CoreNetworks": summaries}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

func (q *request) cwanUpdateCore() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	description, err := cwanText(q.input["Description"])
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		c, err := cwanLoadCore(tx, id)
		if err != nil {
			return err
		}
		if _, sent := q.input["Description"]; sent {
			c.Description = description
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_cwan_core_networks SET description=?, generation=generation+1 WHERE id=? AND generation=?", c.Description, c.ID, c.Generation)); err != nil {
			return err
		}
		out, err = q.cwanCoreOutput(tx, c, "AVAILABLE")
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"CoreNetwork": out}, nil
}

func (q *request) cwanDeleteCore() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		c, err := cwanLoadCore(tx, id)
		if err != nil {
			return err
		}
		var attachments int
		if err := tx.QueryRow("SELECT count(*) FROM aws_cwan_attachments WHERE core=?", id).Scan(&attachments); err != nil {
			return err
		}
		// DeleteCoreNetwork: "This can only be done if there are no attachments on a core network."
		if attachments > 0 {
			return cwanConflict("core-network", id, "The core network still has %d attachments; delete them first.", attachments)
		}
		if out, err = q.cwanCoreOutput(tx, c, "DELETING"); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_cwan_core_networks WHERE id=? AND generation=?", id, c.Generation))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"CoreNetwork": out}, nil
}

// cwanGlobalInUse refuses deleting a global network that a core network
// belongs to.
func cwanGlobalInUse(_ *request, tx querier, global row) error {
	var cores int
	if err := tx.QueryRow("SELECT count(*) FROM aws_cwan_core_networks WHERE global_network=?", global.ID).Scan(&cores); err != nil {
		return err
	}
	if cores > 0 {
		return cwanConflict("global-network", global.ID, "The global network has a core network; delete the core network first.")
	}
	return nil
}

// ----- policy versions -----

func (q *request) cwanPutPolicy() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	restore := q.op.Name == "RestoreCoreNetworkPolicyVersion"
	document, _ := q.input["PolicyDocument"].(string)
	description, err := cwanText(q.input["Description"])
	if err != nil {
		return nil, err
	}
	if !restore {
		if _, problems := cwanParsePolicy(document); problems != nil {
			return nil, problems.fault()
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if !restore {
			if previous, replay, err := q.cwanReplay(tx); err != nil || replay {
				if err != nil {
					return err
				}
				core, version, _ := strings.Cut(previous, "#")
				n, _ := strconv.ParseInt(version, 10, 64)
				c, err := cwanLoadCore(tx, core)
				if err != nil {
					return cwanReplayGone(dataText(q.input["ClientToken"]), err)
				}
				v, err := cwanLoadVersion(tx, core, n)
				if err != nil {
					return cwanReplayGone(dataText(q.input["ClientToken"]), err)
				}
				out = q.cwanPolicyOutput(c, v, true)
				return nil
			}
		}
		c, err := cwanLoadCore(tx, id)
		if err != nil {
			return err
		}
		if latest, sent := q.input["LatestVersionId"].(int64); sent && latest != c.Versions {
			return cwanConflict("core-network-policy", id, "LatestVersionId %d is not the latest policy version %d.", latest, c.Versions)
		}
		if restore {
			from, err := cwanLoadVersion(tx, id, q.input["PolicyVersionId"].(int64))
			if err != nil {
				return err
			}
			document, description = from.Document, from.Descriptor
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_cwan_policy_versions WHERE core=?", id).Scan(&count); err != nil {
			return err
		}
		if count >= cwanMaxPolicyVersions {
			return cwanInvalid("A core network keeps at most %d policy versions (the documented quota); delete old versions first.", cwanMaxPolicyVersions)
		}
		v := cwanVersion{Version: c.Versions + 1, Document: document, Descriptor: description, CreatedMS: q.now().UnixMilli(), State: "READY_TO_EXECUTE"}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_cwan_policy_versions VALUES(?,?,?,?,?,?)", id, v.Version, v.Document, v.Descriptor, v.CreatedMS, v.State)); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_cwan_core_networks SET versions=?, generation=generation+1 WHERE id=? AND generation=?", v.Version, id, c.Generation)); err != nil {
			return err
		}
		c.Versions = v.Version
		if !restore {
			if err := q.cwanRemember(tx, fmt.Sprintf("%s#%d", id, v.Version)); err != nil {
				return err
			}
		}
		out = q.cwanPolicyOutput(c, v, true)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"CoreNetworkPolicy": out}, nil
}

func (q *request) cwanGetPolicy() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	version, byVersion := q.input["PolicyVersionId"].(int64)
	alias, byAlias := q.input["Alias"].(string)
	if byVersion && byAlias {
		return nil, cwanInvalid("Send PolicyVersionId or Alias, not both.")
	}
	c, err := cwanLoadCore(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	if !byVersion {
		// Without PolicyVersionId or Alias the simulator returns the LIVE policy.
		switch {
		case alias == "LATEST" && c.Versions > 0:
			version = c.Versions
		case alias != "LATEST" && c.Live.Valid:
			version = c.Live.Int64
		default:
			if alias == "" {
				alias = "LIVE"
			}
			return nil, cwanNotFound("core-network-policy", id+"/"+alias)
		}
	}
	v, err := cwanLoadVersion(q.e.store.db, id, version)
	if err != nil {
		return nil, err
	}
	return map[string]any{"CoreNetworkPolicy": q.cwanPolicyOutput(c, v, true)}, nil
}

func (q *request) cwanListVersions() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	limit, after, err := q.cwanPage(id)
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	c, err := cwanLoadCore(tx, id)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT version,document,description,created_ms,state FROM aws_cwan_policy_versions WHERE core=? AND version>? ORDER BY version LIMIT ?", id, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := []any{}
	token := ""
	var last int64
	for rows.Next() {
		var v cwanVersion
		if err := rows.Scan(&v.Version, &v.Document, &v.Descriptor, &v.CreatedMS, &v.State); err != nil {
			return nil, err
		}
		if len(versions) == limit {
			token = pageToken(q.op.Name, q.region, id, last)
			break
		}
		versions = append(versions, q.cwanPolicyOutput(c, v, false))
		last = v.Version
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"CoreNetworkPolicyVersions": versions}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

func (q *request) cwanDeleteVersion() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	version := q.input["PolicyVersionId"].(int64)
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		c, err := cwanLoadCore(tx, id)
		if err != nil {
			return err
		}
		v, err := cwanLoadVersion(tx, id, version)
		if err != nil {
			return err
		}
		// "Any policy except your current LIVE policy can be deleted."
		if c.Live.Valid && c.Live.Int64 == version {
			return cwanConflict("core-network-policy", fmt.Sprintf("%s/%d", id, version), "The LIVE policy version cannot be deleted.")
		}
		out = q.cwanPolicyOutput(c, v, true)
		return exactlyOne(tx.Exec("DELETE FROM aws_cwan_policy_versions WHERE core=? AND version=?", id, version))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"CoreNetworkPolicy": out}, nil
}

// cwanRouteKey names one static route of a segment.
type cwanRouteKey struct{ Segment, CIDR string }

func cwanStaticRoutes(p *cwanPolicy) map[cwanRouteKey]string {
	out := map[cwanRouteKey]string{}
	for _, a := range p.Actions {
		if a.Action != "create-route" {
			continue
		}
		destination := "blackhole"
		if !a.Blackhole {
			destination = strings.Join(a.Destinations, ",")
		}
		for _, cidr := range a.CIDRs {
			out[cwanRouteKey{a.Segment, cidr}] = destination
		}
	}
	return out
}

// cwanChanges lists what executing next would change against live: segments,
// edges and static routes, each ADD, REMOVE or MODIFY.
func cwanChanges(live, next *cwanPolicy) []map[string]any {
	changes := []map[string]any{}
	segmentValues := func(p *cwanPolicy, name string) map[string]any {
		s := p.segment(name)
		values := map[string]any{"SegmentName": name, "EdgeLocations": cwanAnyList(p.segmentEdges(s))}
		if shared := p.shares()[name]; len(shared) > 0 {
			values["SharedSegments"] = cwanAnyList(shared)
		}
		return values
	}
	names := map[string]bool{}
	empty := &cwanPolicy{}
	if live == nil {
		live = empty
	}
	for _, p := range []*cwanPolicy{live, next} {
		for _, s := range p.Segments {
			names[s.Name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		before, after := live.segment(name), next.segment(name)
		change := map[string]any{"Type": "CORE_NETWORK_SEGMENT", "Identifier": name, "IdentifierPath": "CORE_NETWORK_SEGMENT/" + name}
		switch {
		case before == nil:
			change["Action"], change["NewValues"] = "ADD", segmentValues(next, name)
		case after == nil:
			change["Action"], change["PreviousValues"] = "REMOVE", segmentValues(live, name)
		default:
			old, new := segmentValues(live, name), segmentValues(next, name)
			if fmt.Sprint(old) == fmt.Sprint(new) {
				continue
			}
			change["Action"], change["PreviousValues"], change["NewValues"] = "MODIFY", old, new
		}
		changes = append(changes, change)
	}
	edges := func(p *cwanPolicy) map[string]int64 {
		out := map[string]int64{}
		for _, e := range p.Edges {
			out[e.Location] = e.ASN
		}
		return out
	}
	oldEdges, newEdges := edges(live), edges(next)
	union := maps.Clone(newEdges)
	maps.Copy(union, oldEdges)
	for _, location := range slices.Sorted(maps.Keys(union)) {
		before, had := oldEdges[location]
		after, has := newEdges[location]
		change := map[string]any{"Type": "CORE_NETWORK_EDGE", "Identifier": location, "IdentifierPath": "CORE_NETWORK_EDGE/" + location}
		switch {
		case !had:
			change["Action"], change["NewValues"] = "ADD", map[string]any{"EdgeLocations": []any{location}, "Asn": after}
		case !has:
			change["Action"], change["PreviousValues"] = "REMOVE", map[string]any{"EdgeLocations": []any{location}, "Asn": before}
		case before != after:
			change["Action"] = "MODIFY"
			change["PreviousValues"], change["NewValues"] = map[string]any{"EdgeLocations": []any{location}, "Asn": before}, map[string]any{"EdgeLocations": []any{location}, "Asn": after}
		default:
			continue
		}
		changes = append(changes, change)
	}
	oldRoutes, newRoutes := cwanStaticRoutes(live), cwanStaticRoutes(next)
	keys := []cwanRouteKey{}
	for k := range oldRoutes {
		keys = append(keys, k)
	}
	for k := range newRoutes {
		if _, both := oldRoutes[k]; !both {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].Segment < keys[j].Segment || keys[i].Segment == keys[j].Segment && keys[i].CIDR < keys[j].CIDR
	})
	for _, k := range keys {
		before, had := oldRoutes[k]
		after, has := newRoutes[k]
		values := func(destination string) map[string]any {
			return map[string]any{"SegmentName": k.Segment, "Cidr": k.CIDR, "DestinationIdentifier": destination}
		}
		change := map[string]any{"Type": "ATTACHMENT_ROUTE_STATIC", "Identifier": k.CIDR, "IdentifierPath": "ATTACHMENT_ROUTE_STATIC/" + k.Segment + "/" + k.CIDR}
		switch {
		case !had:
			change["Action"], change["NewValues"] = "ADD", values(after)
		case !has:
			change["Action"], change["PreviousValues"] = "REMOVE", values(before)
		case before != after:
			change["Action"], change["PreviousValues"], change["NewValues"] = "MODIFY", values(before), values(after)
		default:
			continue
		}
		changes = append(changes, change)
	}
	return changes
}

func (q *request) cwanChangeSet() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	version := q.input["PolicyVersionId"].(int64)
	limit, after, err := q.cwanPage(fmt.Sprintf("%s#%d", id, version))
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	c, err := cwanLoadCore(tx, id)
	if err != nil {
		return nil, err
	}
	v, err := cwanLoadVersion(tx, id, version)
	if err != nil {
		return nil, err
	}
	live, err := cwanLivePolicy(tx, c)
	if err != nil {
		return nil, err
	}
	next, problems := cwanParsePolicy(v.Document)
	if problems != nil {
		return nil, errors.New("a stored core network policy version is damaged")
	}
	changes := cwanChanges(live, next)
	// A token names an offset inside this change set; one past its end was
	// not issued for it.
	if after > int64(len(changes)) {
		return nil, cwanInvalid("The NextToken does not belong to this change set.")
	}
	out := map[string]any{}
	page := []any{}
	for i, change := range changes {
		if int64(i) >= after && len(page) < limit {
			page = append(page, change)
		}
	}
	if end := after + int64(len(page)); end < int64(len(changes)) {
		out["NextToken"] = pageToken(q.op.Name, q.region, fmt.Sprintf("%s#%d", id, version), end)
	}
	out["CoreNetworkChanges"] = page
	return out, nil
}

func (q *request) cwanExecute() (map[string]any, error) {
	id, err := q.cwanCoreTarget()
	if err != nil {
		return nil, err
	}
	version := q.input["PolicyVersionId"].(int64)
	err = q.commit(func(tx *sql.Tx) error {
		c, err := cwanLoadCore(tx, id)
		if err != nil {
			return err
		}
		v, err := cwanLoadVersion(tx, id, version)
		if err != nil {
			return err
		}
		if v.State != "READY_TO_EXECUTE" {
			return cwanConflict("core-network-policy", fmt.Sprintf("%s/%d", id, version), "Policy version %d is %s; only a READY_TO_EXECUTE change set can be executed.", version, v.State)
		}
		next, problems := cwanParsePolicy(v.Document)
		if problems != nil {
			return errors.New("a stored core network policy version is damaged")
		}
		attachments, err := cwanAttachmentsOf(tx, id, "")
		if err != nil {
			return err
		}
		edges := next.edgeNames()
		for _, a := range attachments {
			// "Regions can't be removed until the associated attachments are deleted."
			if !slices.Contains(edges, a.Edge) {
				return cwanConflict("core-network-policy", fmt.Sprintf("%s/%d", id, version), "Edge location %s still has attachment %s; delete it before removing the edge location.", a.Edge, a.ID)
			}
			if a.Segment != "" && next.segment(a.Segment) == nil {
				return cwanConflict("core-network-policy", fmt.Sprintf("%s/%d", id, version), "Segment %s still has attachment %s; delete it before removing the segment.", a.Segment, a.ID)
			}
		}
		if _, err := tx.Exec("UPDATE aws_cwan_policy_versions SET state='OUT_OF_DATE' WHERE core=? AND state='READY_TO_EXECUTE' AND version<>?", id, version); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_cwan_policy_versions SET state='EXECUTION_SUCCEEDED' WHERE core=? AND version=? AND state='READY_TO_EXECUTE'", id, version)); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_cwan_core_networks SET live=?, generation=generation+1 WHERE id=? AND generation=?", version, id, c.Generation))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// ----- attachments -----

func cwanAttachmentsOf(db querier, core, filter string, args ...any) ([]cwanAttachment, error) {
	rows, err := db.Query("SELECT "+cwanAttachmentColumns+" FROM aws_cwan_attachments WHERE core=? "+filter+" ORDER BY seq", append([]any{core}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cwanAttachment
	for rows.Next() {
		a, err := cwanScanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// cwanEC2 is one native EC2 network resource: a VPC or a subnet. Blocks is every
// IPv4 block of a VPC, and CIDR its first one.
type cwanEC2 struct {
	Kind, StackID, VPCID, CIDR, AvailabilityZone string
	Tags                                         map[string]string
	Blocks                                       []netip.Prefix `json:"-"`
}

// cwanReadEC2 reads a VPC or subnet of the native EC2 network store. A store
// that does not exist holds no resource.
func cwanReadEC2(db querier, region, id string) (cwanEC2, bool, error) {
	var tables int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='aws_ec2_network_resources'").Scan(&tables); err != nil || tables == 0 {
		return cwanEC2{}, false, err
	}
	var document string
	err := db.QueryRow("SELECT document FROM aws_ec2_network_resources WHERE region=? AND id=?", region, id).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return cwanEC2{}, false, nil
	}
	if err != nil {
		return cwanEC2{}, false, err
	}
	var r cwanEC2
	if err := json.Unmarshal([]byte(document), &r); err != nil {
		return cwanEC2{}, false, errors.New("a stored EC2 network resource is damaged")
	}
	if first, invalid := netip.ParsePrefix(r.CIDR); invalid == nil && r.Kind == "AWS::EC2::VPC" {
		r.Blocks, err = EC2VPCBlocks(db, region, id, first)
	}
	return r, true, err
}

func (q *request) cwanRegionKnown(region string) bool {
	return slices.Contains(q.e.cfg.Regions, region)
}

func (q *request) cwanCreateAttachment() (map[string]any, error) {
	if _, sent := q.input["RoutingPolicyLabel"]; sent {
		return nil, cwanInvalid("RoutingPolicyLabel is not supported: the simulator evaluates no routing policies.")
	}
	core := dataText(q.input["CoreNetworkId"])
	vpcARN := dataText(q.input["VpcArn"])
	match := cwanVPCARN.FindStringSubmatch(vpcARN)
	if match == nil || match[2] != q.e.cfg.Account || !q.cwanRegionKnown(match[1]) {
		return nil, cwanInvalid("VpcArn must name a VPC of this account in a Region of the simulator.")
	}
	region, vpcID := match[1], match[3]
	rawSubnets, _ := q.input["SubnetArns"].([]any)
	subnets := []string{}
	subnetIDs := []string{}
	for _, item := range rawSubnets {
		arn := dataText(item)
		m := cwanSubnetARN.FindStringSubmatch(arn)
		if m == nil || m[1] != region || m[2] != q.e.cfg.Account {
			return nil, cwanInvalid("SubnetArns must name subnets of the VPC's account and Region.")
		}
		if slices.Contains(subnets, arn) {
			return nil, cwanInvalid("SubnetArns lists %s twice.", arn)
		}
		subnets, subnetIDs = append(subnets, arn), append(subnetIDs, m[3])
	}
	if len(subnets) == 0 {
		return nil, cwanInvalid("SubnetArns needs at least one subnet.")
	}
	// VpcOptions: SecurityGroupReferencingSupport defaults to true (model
	// documentation); the other options are recorded only when sent.
	options := map[string]any{"SecurityGroupReferencingSupport": true}
	if given, ok := q.input["Options"].(map[string]any); ok {
		for key, value := range given {
			options[key] = value
		}
	}
	if options["Ipv6Support"] == true {
		return nil, cwanInvalid("Ipv6Support is not supported: the simulator evaluates no IPv6 routes.")
	}
	tags, err := cwanTagsIn(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.cwanARN("core-network", core)); err != nil {
		return nil, err
	}
	id := newID("hex:17:attachment-", "")
	if len(tags) > 0 {
		if err := q.authorizeAction(cwanModel+":TagResource", q.cwanARN("attachment", id)); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.cwanReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			a, err := cwanLoadAttachment(tx, previous)
			if err != nil {
				return cwanReplayGone(dataText(q.input["ClientToken"]), err)
			}
			out = q.cwanVPCAttachmentOutput(a, a.State)
			return nil
		}
		c, err := cwanLoadCore(tx, core)
		if err != nil {
			return err
		}
		live, err := cwanLivePolicy(tx, c)
		if err != nil {
			return err
		}
		if live == nil {
			return cwanInvalid("The core network has no LIVE policy, so it has no edge location to attach to; execute a policy version first.")
		}
		if !slices.Contains(live.edgeNames(), region) {
			return cwanInvalid("The LIVE policy has no edge location in %s, the Region of the VPC.", region)
		}
		vpc, found, err := cwanReadEC2(tx, region, vpcID)
		if err != nil {
			return err
		}
		if !found || vpc.Kind != "AWS::EC2::VPC" {
			return cwanInvalid("The VPC %s does not exist in %s.", vpcID, region)
		}
		zones := map[string]bool{}
		for _, subnetID := range subnetIDs {
			subnet, found, err := cwanReadEC2(tx, region, subnetID)
			if err != nil {
				return err
			}
			if !found || subnet.Kind != "AWS::EC2::Subnet" || subnet.VPCID != vpcID {
				return cwanInvalid("The subnet %s does not exist in VPC %s.", subnetID, vpcID)
			}
			if zones[subnet.AvailabilityZone] {
				return cwanInvalid("Two subnets are in Availability Zone %s; an attachment uses one subnet per Availability Zone.", subnet.AvailabilityZone)
			}
			zones[subnet.AvailabilityZone] = true
		}
		var perVPC, perCore int
		if err := tx.QueryRow("SELECT count(*) FROM aws_cwan_attachments WHERE vpc_arn=?", vpcARN).Scan(&perVPC); err != nil {
			return err
		}
		if perVPC >= cwanMaxAttachmentsPerVPC {
			return cwanInvalid("A VPC has at most %d core network attachments (the documented quota).", cwanMaxAttachmentsPerVPC)
		}
		if err := tx.QueryRow("SELECT count(*) FROM aws_cwan_attachments WHERE core=?", core).Scan(&perCore); err != nil {
			return err
		}
		if perCore >= cwanMaxAttachments {
			return cwanInvalid("A core network has at most %d attachments (the documented quota).", cwanMaxAttachments)
		}
		mapping := live.mapAttachment(cwanAttachmentFacts{ResourceID: vpcID, Region: region, Account: q.e.cfg.Account, Tags: tags})
		state := "AVAILABLE"
		if mapping.Segment != "" && mapping.RequireAccepting {
			state = "PENDING_ATTACHMENT_ACCEPTANCE"
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		a := cwanAttachment{ID: id, Core: core, VPCARN: vpcARN, Subnets: subnets, Edge: region, State: state, Segment: mapping.Segment,
			Rule: int64(mapping.Rule), Options: options, Tags: tags, CreatedMS: now, UpdatedMS: now, Seq: seq}
		subnetsJSON, _ := json.Marshal(a.Subnets)
		optionsJSON, _ := json.Marshal(a.Options)
		if err := exactlyOne(tx.Exec("INSERT INTO aws_cwan_attachments("+cwanAttachmentColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
			a.ID, a.Core, a.VPCARN, string(subnetsJSON), a.Edge, a.State, a.Segment, a.Rule, string(optionsJSON), jsonMarshalTags(tags), a.CreatedMS, a.UpdatedMS, a.Seq)); err != nil {
			return err
		}
		if err := q.cwanRemember(tx, a.ID); err != nil {
			return err
		}
		out = q.cwanVPCAttachmentOutput(a, a.State)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"VpcAttachment": out}, nil
}

func (q *request) cwanAttachmentTarget() (string, error) {
	id := dataText(q.input["AttachmentId"])
	if err := q.authorize(q.cwanARN("attachment", id)); err != nil {
		return "", err
	}
	return id, nil
}

func (q *request) cwanGetAttachment() (map[string]any, error) {
	id, err := q.cwanAttachmentTarget()
	if err != nil {
		return nil, err
	}
	a, err := cwanLoadAttachment(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"VpcAttachment": q.cwanVPCAttachmentOutput(a, a.State)}, nil
}

// cwanDecideAttachment accepts or rejects an attachment that waits for
// acceptance. The guide: Accept moves it through Creating to Available
// (immediately here), Reject to Rejected.
func (q *request) cwanDecideAttachment() (map[string]any, error) {
	id, err := q.cwanAttachmentTarget()
	if err != nil {
		return nil, err
	}
	next := "AVAILABLE"
	if q.op.Name == "RejectAttachment" {
		next = "REJECTED"
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		a, err := cwanLoadAttachment(tx, id)
		if err != nil {
			return err
		}
		if a.State != "PENDING_ATTACHMENT_ACCEPTANCE" {
			return cwanConflict("attachment", id, "The attachment is %s; only an attachment in PENDING_ATTACHMENT_ACCEPTANCE can be accepted or rejected.", a.State)
		}
		a.State, a.UpdatedMS = next, q.now().UnixMilli()
		if err := exactlyOne(tx.Exec("UPDATE aws_cwan_attachments SET state=?, updated_ms=? WHERE id=? AND state='PENDING_ATTACHMENT_ACCEPTANCE'", a.State, a.UpdatedMS, id)); err != nil {
			return err
		}
		out = q.cwanAttachmentOutput(a, a.State)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"Attachment": out}, nil
}

func (q *request) cwanDeleteAttachment() (map[string]any, error) {
	id, err := q.cwanAttachmentTarget()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		a, err := cwanLoadAttachment(tx, id)
		if err != nil {
			return err
		}
		out = q.cwanAttachmentOutput(a, "DELETING")
		return exactlyOne(tx.Exec("DELETE FROM aws_cwan_attachments WHERE id=?", id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"Attachment": out}, nil
}

func (q *request) cwanListAttachments() (map[string]any, error) {
	core := dataText(q.input["CoreNetworkId"])
	limit, after, err := q.cwanPage(fingerprint(q.input, "MaxResults", "NextToken"))
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.cwanARN("attachment", "*")); err != nil {
		return nil, err
	}
	where, args := "seq>?", []any{after}
	if core != "" {
		where, args = where+" AND core=?", append(args, core)
	}
	if edge, ok := q.input["EdgeLocation"].(string); ok {
		where, args = where+" AND edge=?", append(args, edge)
	}
	if state, ok := q.input["State"].(string); ok {
		where, args = where+" AND state=?", append(args, state)
	}
	if kind, ok := q.input["AttachmentType"].(string); ok && kind != "VPC" {
		where += " AND 0"
	}
	rows, err := q.e.store.db.Query("SELECT "+cwanAttachmentColumns+" FROM aws_cwan_attachments WHERE "+where+" ORDER BY seq LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	attachments := []any{}
	token := ""
	var last int64
	for rows.Next() {
		a, err := cwanScanAttachment(rows)
		if err != nil {
			return nil, err
		}
		if len(attachments) == limit {
			token = pageToken(q.op.Name, q.region, fingerprint(q.input, "MaxResults", "NextToken"), last)
			break
		}
		attachments = append(attachments, q.cwanAttachmentOutput(a, a.State))
		last = a.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Attachments": attachments}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

// ----- routes -----

type cwanRoute struct {
	Prefix       netip.Prefix
	Type, State  string
	Destinations []map[string]any
}

// cwanSegmentRoutes computes the route table of one segment at one edge
// location from the LIVE policy, the AVAILABLE attachments and the CIDR of
// each attached VPC:
//   - the segment's own attachments, unless it isolates attachments;
//   - the attachments of segments shared with it by share actions, after
//     its allow-filter or deny-filter;
//   - its create-route static routes, to AVAILABLE attachments of the
//     segment or to a blackhole.
//
// Segments are global, so attachments of every edge location contribute.
func cwanSegmentRoutes(db querier, p *cwanPolicy, core string, segment *cwanSegment) ([]cwanRoute, error) {
	attachments, err := cwanAttachmentsOf(db, core, "AND state='AVAILABLE' AND segment<>''")
	if err != nil {
		return nil, err
	}
	bySegment := map[string][]cwanAttachment{}
	for _, a := range attachments {
		bySegment[a.Segment] = append(bySegment[a.Segment], a)
	}
	routes := map[string]*cwanRoute{}
	destination := func(a cwanAttachment) (map[string]any, []netip.Prefix, error) {
		match := cwanVPCARN.FindStringSubmatch(a.VPCARN)
		vpc, found, err := cwanReadEC2(db, a.Edge, match[3])
		if err != nil || !found {
			return nil, nil, err
		}
		return map[string]any{"CoreNetworkAttachmentId": a.ID, "EdgeLocation": a.Edge, "ResourceType": "vpc", "ResourceId": match[3], "SegmentName": a.Segment}, vpc.Blocks, nil
	}
	add := func(kind, state string, prefix netip.Prefix, dest map[string]any) {
		key := kind + "|" + prefix.String()
		r := routes[key]
		if r == nil {
			r = &cwanRoute{Prefix: prefix, Type: kind, State: state}
			routes[key] = r
		}
		if dest != nil {
			r.Destinations = append(r.Destinations, dest)
		}
	}
	sources := slices.Clone(p.shares()[segment.Name])
	if !segment.Isolate {
		sources = append(sources, segment.Name)
	}
	for _, from := range sources {
		for _, a := range bySegment[from] {
			dest, blocks, err := destination(a)
			if err != nil {
				return nil, err
			}
			for _, block := range blocks {
				add("PROPAGATED", "ACTIVE", block.Masked(), dest)
			}
		}
	}
	for _, action := range p.Actions {
		if action.Action != "create-route" || action.Segment != segment.Name {
			continue
		}
		for _, cidr := range action.CIDRs {
			prefix := netip.MustParsePrefix(cidr)
			if action.Blackhole {
				add("STATIC", "BLACKHOLE", prefix, nil)
				continue
			}
			for _, a := range bySegment[segment.Name] {
				if !slices.Contains(action.Destinations, a.ID) {
					continue
				}
				dest, blocks, err := destination(a)
				if err != nil {
					return nil, err
				}
				if len(blocks) > 0 {
					add("STATIC", "ACTIVE", prefix, dest)
				}
			}
		}
	}
	out := make([]cwanRoute, 0, len(routes))
	for _, r := range routes {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := out[i].Prefix.String(), out[j].Prefix.String(); a != b {
			return a < b
		}
		return out[i].Type < out[j].Type
	})
	return out, nil
}

func cwanPrefixes(value any) ([]netip.Prefix, error) {
	items, _ := value.([]any)
	out := []netip.Prefix{}
	for _, item := range items {
		prefix, err := netip.ParsePrefix(dataText(item))
		if err != nil {
			return nil, cwanInvalid("%q is not a CIDR block.", dataText(item))
		}
		out = append(out, prefix.Masked())
	}
	return out, nil
}

// cwanFilterRoutes applies the GetNetworkRoutes filters the simulator
// supports. Every filter that is present must hold.
func (q *request) cwanFilterRoutes(routes []cwanRoute) ([]cwanRoute, error) {
	exact, err := cwanPrefixes(q.input["ExactCidrMatches"])
	if err != nil {
		return nil, err
	}
	subnetOf, err := cwanPrefixes(q.input["SubnetOfMatches"])
	if err != nil {
		return nil, err
	}
	supernetOf, err := cwanPrefixes(q.input["SupernetOfMatches"])
	if err != nil {
		return nil, err
	}
	longest, err := cwanPrefixes(q.input["LongestPrefixMatches"])
	if err != nil {
		return nil, err
	}
	states, _ := q.input["States"].([]any)
	types, _ := q.input["Types"].([]any)
	within := func(inner, outer netip.Prefix) bool {
		return inner.Bits() >= outer.Bits() && outer.Contains(inner.Addr())
	}
	var out []cwanRoute
	for _, r := range routes {
		switch {
		case len(exact) > 0 && !slices.Contains(exact, r.Prefix),
			len(subnetOf) > 0 && !slices.ContainsFunc(subnetOf, func(p netip.Prefix) bool { return within(r.Prefix, p) }),
			len(supernetOf) > 0 && !slices.ContainsFunc(supernetOf, func(p netip.Prefix) bool { return within(p, r.Prefix) }),
			len(states) > 0 && !slices.Contains(states, any(r.State)),
			len(types) > 0 && !slices.Contains(types, any(r.Type)):
			continue
		}
		out = append(out, r)
	}
	if len(longest) > 0 {
		var kept []cwanRoute
		for _, target := range longest {
			best := -1
			for _, r := range out {
				if within(target, r.Prefix) && r.Prefix.Bits() > best {
					best = r.Prefix.Bits()
				}
			}
			for _, r := range out {
				if within(target, r.Prefix) && r.Prefix.Bits() == best && !slices.ContainsFunc(kept, func(k cwanRoute) bool { return k.Prefix == r.Prefix && k.Type == r.Type }) {
					kept = append(kept, r)
				}
			}
		}
		out = kept
	}
	return out, nil
}

func (q *request) cwanRoutes() (map[string]any, error) {
	global := dataText(q.input["GlobalNetworkId"])
	for _, member := range []string{"PrefixListIds", "DestinationFilters"} {
		if _, sent := q.input[member]; sent {
			return nil, cwanInvalid("%s is not supported by the simulator.", member)
		}
	}
	identifier, _ := q.input["RouteTableIdentifier"].(map[string]any)
	edgeRef, _ := identifier["CoreNetworkSegmentEdge"].(map[string]any)
	if len(identifier) != 1 || edgeRef == nil {
		return nil, cwanInvalid("RouteTableIdentifier must name a CoreNetworkSegmentEdge; transit gateway route tables and network function groups are not supported.")
	}
	core, segmentName, edge := dataText(edgeRef["CoreNetworkId"]), dataText(edgeRef["SegmentName"]), dataText(edgeRef["EdgeLocation"])
	if core == "" || segmentName == "" || edge == "" {
		return nil, cwanInvalid("CoreNetworkSegmentEdge needs CoreNetworkId, SegmentName and EdgeLocation.")
	}
	if err := q.authorize(q.cwanARN("global-network", global)); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	c, err := cwanLoadCore(tx, core)
	if err != nil {
		return nil, err
	}
	if c.GlobalNetwork != global {
		return nil, cwanNotFound("core-network", core)
	}
	live, err := cwanLivePolicy(tx, c)
	if err != nil {
		return nil, err
	}
	var segment *cwanSegment
	if live != nil {
		segment = live.segment(segmentName)
	}
	if segment == nil {
		return nil, cwanNotFound("segment", segmentName)
	}
	if !slices.Contains(live.segmentEdges(segment), edge) {
		return nil, cwanNotFound("edge-location", edge)
	}
	routes, err := cwanSegmentRoutes(tx, live, core, segment)
	if err != nil {
		return nil, err
	}
	if routes, err = q.cwanFilterRoutes(routes); err != nil {
		return nil, err
	}
	list := []any{}
	for _, r := range routes {
		route := map[string]any{"DestinationCidrBlock": r.Prefix.String(), "Type": r.Type, "State": r.State}
		if len(r.Destinations) > 0 {
			destinations := make([]any, len(r.Destinations))
			for i, d := range r.Destinations {
				destinations[i] = d
			}
			route["Destinations"] = destinations
		}
		list = append(list, route)
	}
	return map[string]any{"CoreNetworkSegmentEdge": map[string]any{"CoreNetworkId": core, "SegmentName": segmentName, "EdgeLocation": edge},
		"RouteTableType": "CORE_NETWORK_SEGMENT", "RouteTableTimestamp": q.now().Format(time.RFC3339Nano), "NetworkRoutes": list}, nil
}

// ----- tags -----

// cwanTagHandler serves TagResource, UntagResource and ListTagsForResource for
// core networks and attachments from their own tables, and leaves every
// other ARN (global networks, sites, devices) to the generic catalog.
func (q *request) cwanTagHandler() (map[string]any, error) {
	arn := dataText(q.input["ResourceArn"])
	prefix := "arn:aws:networkmanager::" + q.e.cfg.Account + ":"
	rest, ours := strings.CutPrefix(arn, prefix)
	kind, id, _ := strings.Cut(rest, "/")
	if !ours || kind != "core-network" && kind != "attachment" {
		return q.executeKind()
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	table := map[string]string{"core-network": "aws_cwan_core_networks", "attachment": "aws_cwan_attachments"}[kind]
	read := func(db querier) (map[string]string, error) {
		var text string
		err := db.QueryRow("SELECT tags FROM "+table+" WHERE id=?", id).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, cwanNotFound(kind, id)
		}
		if err != nil {
			return nil, err
		}
		tags := map[string]string{}
		if err := json.Unmarshal([]byte(text), &tags); err != nil {
			return nil, errors.New("stored tags are damaged")
		}
		return tags, nil
	}
	if q.op.Name == "ListTagsForResource" {
		tags, err := read(q.e.store.db)
		if err != nil {
			return nil, err
		}
		return map[string]any{"TagList": cwanTagList(tags)}, nil
	}
	var added map[string]string
	if q.op.Name == "TagResource" {
		var err error
		if added, err = cwanTagsIn(q.input["Tags"]); err != nil {
			return nil, err
		}
	}
	err := q.commit(func(tx *sql.Tx) error {
		tags, err := read(tx)
		if err != nil {
			return err
		}
		if q.op.Name == "TagResource" {
			for k, v := range added {
				tags[k] = v
			}
		} else {
			keys, _ := q.input["TagKeys"].([]any)
			for _, key := range keys {
				delete(tags, dataText(key))
			}
		}
		if len(tags) > maxTagsPerResource {
			return cwanInvalid("A resource has at most %d tags.", maxTagsPerResource)
		}
		return exactlyOne(tx.Exec("UPDATE "+table+" SET tags=? WHERE id=?", jsonMarshalTags(tags), id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
