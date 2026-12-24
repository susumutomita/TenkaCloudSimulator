package catalog

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// AWS Elemental MediaPackage (live) origin endpoints and AWS Elemental
// MediaPackage VOD packaging configurations. Both are rows of
// aws_catalog_resources (kinds "originEndpoint" and "packagingConfiguration",
// which no generic operation serves), so the generic tag operations reach them
// by ARN. mediapackage_hls.go ingests and delivers HLS; nothing is packaged for
// VOD or encrypted.

const (
	mpModel    = "mediapackage"
	mpVODModel = "mediapackage-vod"
	// Documented quotas (AWS General Reference, "AWS Elemental MediaPackage
	// endpoints and quotas"): Channels 30, Endpoints per channel 10, Packaging
	// groups 10, Packaging configurations per packaging group 10.
	mpChannelLimit        = 30
	mpEndpointsPerChannel = 10
	mpGroupLimit          = 10
	mpConfigsPerGroup     = 10
	// simulator choice: the API reference states no default page size.
	mpDefaultPage = 100
)

// mpPackages are the four mutually exclusive packaging members.
var mpPackages = []string{"HlsPackage", "DashPackage", "MssPackage", "CmafPackage"}

func mpUnprocessable(format string, args ...any) error {
	return Failure("UnprocessableEntityException", fmt.Sprintf(format, args...))
}

// mpQuota is the documented answer to a resource quota: HTTP 429 "Your
// account has exceeded the quota allotted for the resource that you're
// creating."
func mpQuota(format string, args ...any) error {
	return &fault{kind: "limit", code: "TooManyRequestsException", message: fmt.Sprintf(format, args...)}
}

func mpNotFound(what, id string) error {
	return &fault{kind: "notfound", code: "NotFoundException", message: fmt.Sprintf("%s %s does not exist.", what, id)}
}

// mpText refuses control characters in stored text.
func mpText(member string, value any) error {
	text, _ := value.(string)
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return mpUnprocessable("%s must not contain control characters.", member)
		}
	}
	return nil
}

// mpEncryption refuses every Encryption member: content keys come from a SPEKE
// key server the simulator does not contact, and nothing is encrypted.
func mpEncryption(input map[string]any) error {
	for _, name := range mpPackages {
		if pkg, ok := input[name].(map[string]any); ok {
			if _, encrypted := pkg["Encryption"]; encrypted {
				return mpUnprocessable("%s.Encryption is not supported: the simulator contacts no SPEKE key server and encrypts no content (DRM is not available).", name)
			}
		}
	}
	return nil
}

// mpTags refuses tag keys with the reserved aws: prefix in any letter case.
func mpTags(value any) (map[string]string, error) {
	tags := map[string]string{}
	items, _ := value.(map[string]any)
	for key, item := range items {
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, mpUnprocessable("Tag keys must not start with the reserved prefix aws:.")
		}
		text, _ := item.(string)
		if err := mpText("Tags", key+text); err != nil {
			return nil, err
		}
		tags[key] = text
	}
	if len(tags) > maxTagsPerResource {
		return nil, mpUnprocessable("At most %d tags are supported per resource.", maxTagsPerResource)
	}
	return tags, nil
}

func (q *request) mpARN(service, path, id string) string {
	return "arn:aws:" + service + ":" + q.region + ":" + q.e.cfg.Account + ":" + path + "/" + id
}

// mpToken encodes a page position bound to the operation, Region and filter.
func mpToken(op, region, filter string, seq int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(op + "\x00" + region + "\x00" + filter + "\x00" + strconv.FormatInt(seq, 10)))
}

// mpPage pages rows ordered by seq with MaxResults and NextToken.
func (q *request) mpPage(rows []row, filter string) ([]row, string, error) {
	after := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		parts := strings.Split(string(raw), "\x00")
		var seq int64
		if err == nil && len(parts) == 4 && parts[0] == q.op.Name && parts[1] == q.region && parts[2] == filter {
			seq, err = strconv.ParseInt(parts[3], 10, 64)
		}
		if err != nil || seq < 1 {
			return nil, "", mpUnprocessable("NextToken is not a token of this request.")
		}
		after = seq
	}
	limit := mpDefaultPage
	if n, ok := Number(q.input["MaxResults"]); ok {
		limit = int(n)
	}
	page := []row{}
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(page) == limit {
			return page, mpToken(q.op.Name, q.region, filter, page[len(page)-1].Seq), nil
		}
		page = append(page, r)
	}
	return page, "", nil
}

func (q *request) mpOutput(value map[string]any) map[string]any {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(q.official.Output, value, 0)
	projected, _ := out.(map[string]any)
	return projected
}

// mpView is a stored document with its tags, as the API returns it.
func mpView(r row) map[string]any {
	view := map[string]any{}
	for k, v := range r.Document {
		view[k] = v
	}
	if len(r.Tags) > 0 {
		tags := map[string]any{}
		for k, v := range r.Tags {
			tags[k] = v
		}
		view["Tags"] = tags
	}
	return view
}

// mpRead reads one row of this Region by its ID.
func (q *request) mpRead(db querier, kind, id, what string) (row, error) {
	r, err := findBy(db, q.b.spec.Model, q.region, kind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, mpNotFound(what, id)
	}
	return r, err
}

// mpAuthorizeRole checks iam:PassRole on a role the request passes.
func (q *request) mpAuthorizeRole(value any) error {
	if role, ok := value.(string); ok && role != "" {
		return q.authorizeAction("iam:PassRole", role)
	}
	return nil
}

// mpAuthorization validates CDN authorization: a Secrets Manager secret ARN
// and an IAM role ARN. The secret is not read and the role is not assumed.
func mpAuthorization(input map[string]any) error {
	authorization, ok := input["Authorization"].(map[string]any)
	if !ok {
		return nil
	}
	secret, _ := authorization["CdnIdentifierSecret"].(string)
	role, _ := authorization["SecretsRoleArn"].(string)
	if !strings.HasPrefix(secret, "arn:aws:secretsmanager:") || !strings.Contains(secret, ":secret:") {
		return mpUnprocessable("CdnIdentifierSecret must be the ARN of a Secrets Manager secret.")
	}
	if !iamRoleARN.MatchString(role) {
		return mpUnprocessable("SecretsRoleArn must be an IAM role ARN.")
	}
	return nil
}

// --- Origin endpoints (live) -------------------------------------------------

// mpEndpointMembers are the modifiable members of an origin endpoint. The
// API reference says an update resets each one the request leaves out to its
// default, so mpEndpointDefaults is applied before the supplied members.
var mpEndpointMembers = []string{"Authorization", "Description", "ManifestName", "Origination", "StartoverWindowSeconds", "TimeDelaySeconds", "Whitelist",
	"HlsPackage", "DashPackage", "MssPackage", "CmafPackage"}

func mpEndpointDefaults() map[string]any {
	return map[string]any{"ManifestName": "index", "Origination": "ALLOW", "StartoverWindowSeconds": int64(0), "TimeDelaySeconds": int64(0), "Whitelist": []any{}}
}

// mpIdentifier refuses an ID the later path-addressed operations could not
// name: empty, or with a slash.
func mpIdentifier(member string, input map[string]any) error {
	if id, ok := input[member].(string); ok && (id == "" || strings.Contains(id, "/")) {
		return mpUnprocessable("%s must not be empty or contain a slash: it is used in the request path.", member)
	}
	return nil
}

func mpEndpointChecks(input map[string]any) error {
	for _, member := range []string{"Id", "ChannelId"} {
		if err := mpIdentifier(member, input); err != nil {
			return err
		}
	}
	if err := mpEncryption(input); err != nil {
		return err
	}
	if err := mpAuthorization(input); err != nil {
		return err
	}
	for _, member := range []string{"Id", "ChannelId", "Description", "ManifestName"} {
		if err := mpText(member, input[member]); err != nil {
			return err
		}
	}
	if items, ok := input["Whitelist"].([]any); ok {
		for _, item := range items {
			if err := mpText("Whitelist", item); err != nil {
				return err
			}
		}
	}
	return nil
}

func mediaPackageCreateOriginEndpoint(q *request) (map[string]any, error) {
	if err := mpEndpointChecks(q.input); err != nil {
		return nil, err
	}
	tags, err := mpTags(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	id, channel := q.input["Id"].(string), q.input["ChannelId"].(string)
	arn := q.mpARN(mpModel, "origin_endpoints", id)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("mediapackage:TagResource", arn); err != nil {
			return nil, err
		}
	}
	if err := q.mpAuthorizeRole(lookupPath(q.input, "Authorization.SecretsRoleArn")); err != nil {
		return nil, err
	}
	document := mpEndpointDefaults()
	document["Id"], document["Arn"], document["ChannelId"], document["CreatedAt"] = id, arn, channel, q.now().Format(time.RFC3339)
	for _, member := range mpEndpointMembers {
		if value, ok := q.input[member]; ok {
			document[member] = value
		}
	}
	r := row{Service: mpModel, Region: q.region, Kind: "originEndpoint", ID: id, Name: id, ARN: arn, Document: document, Tags: tags}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.mpRead(tx, "channel", channel, "Channel"); err != nil {
			return err
		}
		if _, err := findBy(tx, mpModel, q.region, "originEndpoint", "", id, "id"); err == nil {
			return mpUnprocessable("Origin endpoint %s already exists.", id)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='originEndpoint'
			AND json_extract(document,'$.ChannelId')=?`, mpModel, q.region, channel).Scan(&n); err != nil {
			return err
		}
		if n >= mpEndpointsPerChannel {
			return mpQuota("A channel has at most %d origin endpoints.", mpEndpointsPerChannel)
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.mpOutput(q.mpEndpointView(r)), nil
}

func (q *request) mpEndpointID() (string, error) {
	id, _ := q.input["Id"].(string)
	if err := q.authorize(q.mpARN(mpModel, "origin_endpoints", id)); err != nil {
		return "", err
	}
	return id, nil
}

func mediaPackageDescribeOriginEndpoint(q *request) (map[string]any, error) {
	id, err := q.mpEndpointID()
	if err != nil {
		return nil, err
	}
	r, err := q.mpRead(q.e.store.db, "originEndpoint", id, "Origin endpoint")
	if err != nil {
		return nil, err
	}
	return q.mpOutput(q.mpEndpointView(r)), nil
}

func mediaPackageListOriginEndpoints(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, mpModel, q.region, "originEndpoint", "")
	if err != nil {
		return nil, err
	}
	channel, _ := q.input["ChannelId"].(string)
	matched := []row{}
	for _, r := range rows {
		if channel == "" || r.Document["ChannelId"] == channel {
			matched = append(matched, r)
		}
	}
	page, next, err := q.mpPage(matched, channel)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, r := range page {
		items = append(items, q.mpEndpointView(r))
	}
	out := map[string]any{"OriginEndpoints": items}
	if next != "" {
		out["NextToken"] = next
	}
	return q.mpOutput(out), nil
}

func mediaPackageUpdateOriginEndpoint(q *request) (map[string]any, error) {
	if err := mpEndpointChecks(q.input); err != nil {
		return nil, err
	}
	id, err := q.mpEndpointID()
	if err != nil {
		return nil, err
	}
	if err := q.mpAuthorizeRole(lookupPath(q.input, "Authorization.SecretsRoleArn")); err != nil {
		return nil, err
	}
	var updated row
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.mpRead(tx, "originEndpoint", id, "Origin endpoint")
		if err != nil {
			return err
		}
		// Every modifiable member the request leaves out returns to its default.
		for _, member := range mpEndpointMembers {
			delete(r.Document, member)
		}
		for member, value := range mpEndpointDefaults() {
			r.Document[member] = value
		}
		for _, member := range mpEndpointMembers {
			if value, ok := q.input[member]; ok {
				r.Document[member] = value
			}
		}
		updated = r
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.mpOutput(q.mpEndpointView(updated)), nil
}

func mediaPackageDeleteOriginEndpoint(q *request) (map[string]any, error) {
	id, err := q.mpEndpointID()
	if err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := q.mpRead(tx, "originEndpoint", id, "Origin endpoint")
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}

// mpChannelInUse refuses deleting a channel that still has origin endpoints.
func mpChannelInUse(q *request, db querier, channel row) error {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='originEndpoint'
		AND json_extract(document,'$.ChannelId')=?`, mpModel, channel.Region, channel.ID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return mpUnprocessable("Channel %s still has %d origin endpoints; delete them first.", channel.ID, n)
	}
	return nil
}

// --- Packaging configurations (VOD) ------------------------------------------

func mpConfigurationChecks(input map[string]any) error {
	for _, member := range []string{"Id", "PackagingGroupId"} {
		if err := mpIdentifier(member, input); err != nil {
			return err
		}
		if err := mpText(member, input[member]); err != nil {
			return err
		}
	}
	return mpEncryption(input)
}

func mediaPackageCreatePackagingConfiguration(q *request) (map[string]any, error) {
	if err := mpConfigurationChecks(q.input); err != nil {
		return nil, err
	}
	tags, err := mpTags(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	id, group := q.input["Id"].(string), q.input["PackagingGroupId"].(string)
	arn := q.mpARN(mpVODModel, "packaging-configurations", id)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("mediapackage-vod:TagResource", arn); err != nil {
			return nil, err
		}
	}
	document := map[string]any{"Id": id, "Arn": arn, "PackagingGroupId": group, "CreatedAt": q.now().Format(time.RFC3339)}
	for _, name := range mpPackages {
		if value, ok := q.input[name]; ok {
			document[name] = value
		}
	}
	r := row{Service: mpVODModel, Region: q.region, Kind: "packagingConfiguration", ID: id, Name: id, ARN: arn, Document: document, Tags: tags}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.mpRead(tx, "packagingGroup", group, "Packaging group"); err != nil {
			return err
		}
		if _, err := findBy(tx, mpVODModel, q.region, "packagingConfiguration", "", id, "id"); err == nil {
			return mpUnprocessable("Packaging configuration %s already exists.", id)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		n, err := mpConfigurations(tx, q.region, group)
		if err != nil {
			return err
		}
		if n >= mpConfigsPerGroup {
			return mpQuota("A packaging group has at most %d packaging configurations.", mpConfigsPerGroup)
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.mpOutput(mpView(r)), nil
}

func mpConfigurations(db querier, region, group string) (int, error) {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='packagingConfiguration'
		AND json_extract(document,'$.PackagingGroupId')=?`, mpVODModel, region, group).Scan(&n)
	return n, err
}

func (q *request) mpConfigurationID() (string, error) {
	id, _ := q.input["Id"].(string)
	if err := q.authorize(q.mpARN(mpVODModel, "packaging-configurations", id)); err != nil {
		return "", err
	}
	return id, nil
}

func mediaPackageDescribePackagingConfiguration(q *request) (map[string]any, error) {
	id, err := q.mpConfigurationID()
	if err != nil {
		return nil, err
	}
	r, err := q.mpRead(q.e.store.db, "packagingConfiguration", id, "Packaging configuration")
	if err != nil {
		return nil, err
	}
	return q.mpOutput(mpView(r)), nil
}

func mediaPackageListPackagingConfigurations(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, mpVODModel, q.region, "packagingConfiguration", "")
	if err != nil {
		return nil, err
	}
	group, _ := q.input["PackagingGroupId"].(string)
	matched := []row{}
	for _, r := range rows {
		if group == "" || r.Document["PackagingGroupId"] == group {
			matched = append(matched, r)
		}
	}
	page, next, err := q.mpPage(matched, group)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, r := range page {
		items = append(items, mpView(r))
	}
	out := map[string]any{"PackagingConfigurations": items}
	if next != "" {
		out["NextToken"] = next
	}
	return q.mpOutput(out), nil
}

func mediaPackageDeletePackagingConfiguration(q *request) (map[string]any, error) {
	id, err := q.mpConfigurationID()
	if err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := q.mpRead(tx, "packagingConfiguration", id, "Packaging configuration")
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}

// mpGroupInUse refuses deleting a packaging group that still has packaging
// configurations, as the user guide requires.
func mpGroupInUse(q *request, db querier, group row) error {
	n, err := mpConfigurations(db, group.Region, group.ID)
	if err != nil {
		return err
	}
	if n > 0 {
		return mpUnprocessable("Packaging group %s still has %d packaging configurations; delete them first.", group.ID, n)
	}
	return nil
}

// mpTagCheck refuses reserved aws: tag keys on TagResource and creates.
func mpTagCheck(input map[string]any) error {
	_, err := mpTags(input["Tags"])
	return err
}
