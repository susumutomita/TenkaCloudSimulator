package catalog

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// StartImport reads an inventory CSV from the native S3 store of the
// request's Region and creates or updates source servers, applications and
// waves, as the MGN user guide's "Inventory Import parameters" page describes.
// The import runs to completion inside the request.

const (
	// mgnImportBytes bounds the CSV object the simulator reads.
	mgnImportBytes = 256 << 10
	// mgnImportRows bounds the data rows of one import.
	mgnImportRows = 1000
	// mgnImportErrors bounds the stored errors of one import.
	mgnImportErrors = 200
	// mgnImports bounds the import tasks kept per Region.
	mgnImports = 100
)

var (
	mgnAppID  = regexp.MustCompile(`^app-[0-9a-zA-Z]{17}$`)
	mgnWaveID = regexp.MustCompile(`^wave-[0-9a-zA-Z]{17}$`)
)

// mgnLaunchColumns map supported mgn:launch: columns to LaunchConfiguration.
var mgnLaunchColumns = map[string]string{
	"mgn:launch:boot-mode":                  "bootMode",
	"mgn:launch:copy-private-ip":            "copyPrivateIp",
	"mgn:launch:map-tagging":                "enableMapAutoTagging",
	"mgn:launch:map-tag-value":              "mapAutoTaggingMpeID",
	"mgn:launch:operating-system-licensing": "licensing",
	"mgn:launch:start-instance":             "launchDisposition",
	"mgn:launch:transfer-server-tags":       "copyTags",
}

// mgnReplicationColumns map supported mgn:replication: columns to
// ReplicationConfiguration.
var mgnReplicationColumns = map[string]string{
	"mgn:replication:associate-default-security-group": "associateDefaultSecurityGroup",
	"mgn:replication:bandwidth-throttling":             "bandwidthThrottling",
	"mgn:replication:create-public-ip":                 "createPublicIP",
	"mgn:replication:data-replication-routing":         "dataPlaneRouting",
	"mgn:replication:default-large-staging-disk-type":  "defaultLargeStagingDiskType",
	"mgn:replication:ebs-encryption":                   "ebsEncryption",
	"mgn:replication:ebs-encryption-key-arn":           "ebsEncryptionKeyArn",
	"mgn:replication:replication-server-instance-type": "replicationServerInstanceType",
	"mgn:replication:staging-area-subnet-id":           "stagingAreaSubnetId",
	"mgn:replication:use-dedicated-replication-server": "useDedicatedReplicationServer",
	"mgn:replication:use-fips-endpoint":                "useFipsEndpoint",
}

var mgnPlainColumns = []string{"mgn:account-id", "mgn:region", "mgn:server:id", "mgn:server:user-provided-id", "mgn:server:fqdn-for-action-framework",
	"mgn:app:id", "mgn:app:name", "mgn:app:description", "mgn:wave:id", "mgn:wave:name", "mgn:wave:description"}

var (
	mgnTagColumn           = regexp.MustCompile(`^mgn:(server|app|wave):tag:(.+)$`)
	mgnSecurityGroupColumn = regexp.MustCompile(`^mgn:replication:security-group-id:([0-9]+)$`)
	mgnStagingTagColumn    = regexp.MustCompile(`^mgn:replication:staging-area-tag:(.+)$`)
	mgnBucket              = regexp.MustCompile(`^[a-zA-Z0-9.\-_]{1,255}$`)
	mgnSubnetValue         = regexp.MustCompile(`^subnet-[0-9a-fA-F]{8,}$`)
	mgnGroupValue          = regexp.MustCompile(`^sg-[0-9a-fA-F]{8,}$`)
	mgnKMSValue            = regexp.MustCompile(`^arn:aws:kms:[a-z0-9-]+:[0-9]{12}:(key|alias)/.+$`)
	mgnInstanceType        = regexp.MustCompile(`^[a-z0-9]+[a-z0-9.-]*\.[a-z0-9]+$`)
)

// mgnColumnSupported reports whether the simulator applies a column.
func mgnColumnSupported(name string) bool {
	if slices.Contains(mgnPlainColumns, name) || mgnLaunchColumns[name] != "" || mgnReplicationColumns[name] != "" {
		return true
	}
	return mgnTagColumn.MatchString(name) || mgnSecurityGroupColumn.MatchString(name) || mgnStagingTagColumn.MatchString(name)
}

// mgnImportRow is one parsed data row: its 1-based file row and its
// non-empty cells.
type mgnImportRow struct {
	number int
	cells  map[string]string
}

// mgnParseImport reads the header and the data rows. A file the simulator
// cannot read at all is a ValidationException; a row it cannot apply is an
// import error.
func mgnParseImport(data []byte) ([]mgnImportRow, error) {
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\ufeff"))))
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		return nil, invalid("The import file must be a CSV file with a header row.")
	}
	for i := range header {
		header[i] = strings.TrimSpace(header[i])
		if !strings.HasPrefix(header[i], "mgn:") {
			return nil, invalid("The import file column %q is not an MGN import parameter.", header[i])
		}
		if slices.Contains(header[:i], header[i]) {
			return nil, invalid("The import file names the column %q twice.", header[i])
		}
	}
	rows := []mgnImportRow{}
	for number := 2; ; number++ {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return nil, invalid("The import file is not valid CSV at row %d.", number)
		}
		if len(record) > len(header) {
			return nil, invalid("Row %d has more cells than the header.", number)
		}
		cells := map[string]string{}
		for i, cell := range record {
			if cell = strings.TrimSpace(cell); cell != "" {
				cells[header[i]] = cell
			}
		}
		if len(cells) == 0 {
			continue
		}
		if len(rows) == mgnImportRows {
			return nil, invalid("The import file has more than %d data rows.", mgnImportRows)
		}
		rows = append(rows, mgnImportRow{number: number, cells: cells})
	}
}

// mgnImporter applies the rows of one import inside its transaction.
type mgnImporter struct {
	q       *request
	tx      *sql.Tx
	decide  func(action, resource string) string
	summary map[string]map[string]int64
	errors  []any
	failed  int
	// seen records the values this import set, per resource ARN and member,
	// so two rows cannot set conflicting values.
	seen map[string]map[string]string
	// pending holds the values of the row being applied; they join seen
	// only when the row is released, so a refused row constrains nothing.
	pending map[string]string
	// created names the IDs the row being applied created; an error of a
	// refused row does not name them, because they were rolled back.
	created map[string]bool
}

func (m *mgnImporter) count(kind, which string) {
	m.summary[kind][which]++
}

// apply runs one row inside a savepoint; a refused row leaves nothing.
func (m *mgnImporter) apply(r mgnImportRow) error {
	if _, err := m.tx.ExecContext(m.q.ctx, "SAVEPOINT mgn_row"); err != nil {
		return err
	}
	m.pending, m.created = map[string]string{}, map[string]bool{}
	ids, counts, err := m.row(r)
	if err == nil {
		if _, err := m.tx.ExecContext(m.q.ctx, "RELEASE mgn_row"); err != nil {
			return err
		}
		for key, value := range m.pending {
			arn, member, _ := strings.Cut(key, "\x00")
			if m.seen[arn] == nil {
				m.seen[arn] = map[string]string{}
			}
			m.seen[arn][member] = value
		}
		for _, c := range counts {
			m.count(c[0], c[1])
		}
		return nil
	}
	var f *fault
	if !errors.As(err, &f) {
		return err
	}
	if _, err := m.tx.ExecContext(m.q.ctx, "ROLLBACK TO mgn_row"); err != nil {
		return err
	}
	if _, err := m.tx.ExecContext(m.q.ctx, "RELEASE mgn_row"); err != nil {
		return err
	}
	m.failed++
	if len(m.errors) < mgnImportErrors {
		data := map[string]any{"rowNumber": int64(r.number), "rawError": f.message}
		for k, v := range ids {
			if !m.created[dataText(v)] {
				data[k] = v
			}
		}
		m.errors = append(m.errors, map[string]any{"errorDateTime": mgnTime(m.q), "errorType": "VALIDATION_ERROR", "errorData": data})
	}
	return nil
}

func mgnTime(q *request) string {
	return q.now().Format("2006-01-02T15:04:05.000Z")
}

// row applies one row: its wave, then its application, then its server.
func (m *mgnImporter) row(r mgnImportRow) (map[string]any, [][2]string, error) {
	ids := map[string]any{}
	counts := [][2]string{}
	for name := range r.cells {
		if !mgnColumnSupported(name) {
			return ids, nil, invalid("The column %s is not supported by the simulator.", name)
		}
	}
	if account := r.cells["mgn:account-id"]; account != "" && account != m.q.e.cfg.Account {
		return ids, nil, invalid("mgn:account-id must be the simulator account %s.", m.q.e.cfg.Account)
	}
	if region := r.cells["mgn:region"]; region != "" && region != m.q.region {
		return ids, nil, invalid("mgn:region must be the Region of the import, %s.", m.q.region)
	}
	has := func(prefix string) bool {
		for name := range r.cells {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		}
		return false
	}
	server := has("mgn:server:") || has("mgn:launch:") || has("mgn:replication:")
	app, wave := has("mgn:app:"), has("mgn:wave:")
	if server && wave && !app {
		return ids, nil, invalid("A source server joins a wave through an application; the row names a wave and a server but no application.")
	}
	waveID := ""
	if wave {
		w, created, err := m.container(r, "wave", "wave", mgnWaveID, ids)
		if err != nil {
			return ids, nil, err
		}
		waveID = w.ID
		counts = append(counts, [2]string{"waves", map[bool]string{true: "createdCount", false: "modifiedCount"}[created]})
	}
	appID := ""
	if app {
		a, created, err := m.container(r, "application", "app", mgnAppID, ids)
		if err != nil {
			return ids, nil, err
		}
		appID = a.ID
		if waveID != "" {
			if err := m.join(a, "waveID", waveID, mgnApplicationsOfWave); err != nil {
				return ids, nil, err
			}
		}
		counts = append(counts, [2]string{"applications", map[bool]string{true: "createdCount", false: "modifiedCount"}[created]})
	}
	if server {
		s, created, err := m.server(r, ids)
		if err != nil {
			return ids, nil, err
		}
		if appID != "" {
			if err := m.join(s, "applicationID", appID, mgnServersOfApplication); err != nil {
				return ids, nil, err
			}
		}
		counts = append(counts, [2]string{"servers", map[bool]string{true: "createdCount", false: "modifiedCount"}[created]})
	}
	return ids, counts, nil
}

// mgnFindBy looks up a server by user-provided ID or a container by name.
// The user-provided ID of a source server is compared case insensitively.
// Lookups read the document, which every rename updates, never the name
// column, which document updates leave as created.
func mgnFindBy(tx *sql.Tx, region, kind, value string) (row, error) {
	if kind != "sourceServer" {
		return scanRow(tx.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND json_extract(document,'$.name')=? ORDER BY seq LIMIT 1", mgnModel, region, kind, value))
	}
	// SQLite lower() only folds ASCII. Compare the current ID, including
	// non-ASCII letters, without loading every server document into Go.
	rows, err := tx.Query("SELECT arn, json_extract(document,'$.userProvidedID') FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? ORDER BY seq", mgnModel, region, kind)
	if err != nil {
		return row{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var arn string
		var id sql.NullString
		if err := rows.Scan(&arn, &id); err != nil {
			return row{}, err
		}
		if id.Valid && strings.EqualFold(id.String, value) {
			if err := rows.Close(); err != nil {
				return row{}, err
			}
			return findARN(tx, mgnModel, arn)
		}
	}
	if err := rows.Err(); err != nil {
		return row{}, err
	}
	return row{}, sql.ErrNoRows
}

// remember refuses a value that conflicts with what an earlier row of this
// import set for the same resource member.
func (m *mgnImporter) remember(arn, member, value string) error {
	if previous, ok := m.pending[arn+"\x00"+member]; ok && previous != value {
		return invalid("The row sets conflicting values of %s for the same resource.", member)
	}
	if previous, ok := m.seen[arn][member]; ok && previous != value {
		return invalid("Two rows set conflicting values of %s for the same resource.", member)
	}
	m.pending[arn+"\x00"+member] = value
	return nil
}

// join puts a member row into a container, refusing a move from another.
func (m *mgnImporter) join(r row, member, ownerID string, a mgnAssociation) error {
	stored, err := findARN(m.tx, mgnModel, r.ARN)
	if err != nil {
		return err
	}
	switch current := dataText(stored.Document[member]); current {
	case ownerID:
		return nil
	case "":
	default:
		return invalid("The %s %s already belongs to %s %s.", a.memberARN, r.ID, a.owner, current)
	}
	stored.Document[member] = ownerID
	if err := updateRow(m.tx, stored); err != nil {
		return err
	}
	n, err := mgnMembers(m.tx, m.q.region, a, ownerID)
	if err != nil {
		return err
	}
	if n > a.limit {
		return invalid("The %s quota of %d would be exceeded.", a.quotaName, a.limit)
	}
	return nil
}

// CSV tags follow the same character limits as tags in API requests.
func (m *mgnImporter) checkTag(key, value string) error {
	if mgnReservedKey(key) {
		return invalid("Tag keys starting with aws: are reserved.")
	}
	if err := stringRules(m.q.b.model.shape("TagKey"), key, "Tag key"); err != nil {
		return err
	}
	return stringRules(m.q.b.model.shape("TagValue"), value, "Tag value")
}

// tags applies the prefix:tag:<key> cells to tags after authorizing
// mgn:TagResource on the resource, which the service authorization reference
// lists as a dependent action of StartImport.
func (m *mgnImporter) tags(r mgnImportRow, prefix, arn string, tags map[string]string) (bool, error) {
	changed := false
	for name, value := range r.cells {
		match := mgnTagColumn.FindStringSubmatch(name)
		if match == nil || match[1] != prefix {
			continue
		}
		key := match[2]
		if err := m.checkTag(key, value); err != nil {
			return false, err
		}
		if err := m.remember(arn, "tag:"+key, value); err != nil {
			return false, err
		}
		if tags[key] != value {
			tags[key] = value
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	if len(tags) > 50 {
		return false, invalid("A resource has at most 50 tags.")
	}
	if decision := m.decide("mgn:TagResource", arn); decision != "allowed" {
		return false, invalid("mgn:TagResource on %s was not allowed (IAM evaluation: %s).", arn, decision)
	}
	return true, nil
}

// container finds or creates the wave or application of a row.
func (m *mgnImporter) container(r mgnImportRow, kind, column string, pattern *regexp.Regexp, ids map[string]any) (row, bool, error) {
	q := m.q
	arnKind := kind
	id, name := r.cells["mgn:"+column+":id"], r.cells["mgn:"+column+":name"]
	res := q.b.spec.resource(kind)
	if name != "" {
		shape := q.b.model.shape(res.Shape).Members["name"].Shape
		if err := stringRules(q.b.model.shape(shape), name, "mgn:"+column+":name"); err != nil {
			return row{}, false, err
		}
	}
	var stored row
	var err error
	switch {
	case id != "":
		if !pattern.MatchString(id) {
			return row{}, false, invalid("mgn:%s:id must match %s.", column, pattern.String())
		}
		stored, err = mgnRow(q, m.tx, kind, arnKind, id)
		if err != nil {
			return row{}, false, invalid("The %s %s named by mgn:%s:id does not exist.", kind, id, column)
		}
	case name != "":
		stored, err = mgnFindBy(m.tx, q.region, kind, name)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return row{}, false, err
		}
	default:
		return row{}, false, invalid("A row that sets %s properties must name mgn:%s:id or mgn:%s:name.", kind, column, column)
	}
	created := stored.ARN == ""
	if created {
		var n int
		if err := m.tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=?", mgnModel, q.region, kind).Scan(&n); err != nil {
			return row{}, false, err
		}
		if n >= res.Limit {
			return row{}, false, invalid("The simulator keeps at most %d %ss per Region.", res.Limit, kind)
		}
		newID, err := newID(res.ID, "")
		if err != nil {
			return row{}, false, err
		}
		seq, err := nextSeq(m.tx)
		if err != nil {
			return row{}, false, err
		}
		now := q.now().Format("2006-01-02T15:04:05Z07:00")
		stored = row{Service: mgnModel, Region: q.region, Kind: kind, ID: newID, Name: name, ARN: mgnARN(q, arnKind, newID), Seq: seq, Tags: map[string]string{},
			Document: map[string]any{res.IDMember: newID, "arn": mgnARN(q, arnKind, newID), "name": name, "isArchived": false, "creationDateTime": now, "lastModifiedDateTime": now}}
		if err := insertRow(m.tx, stored); err != nil {
			return row{}, false, err
		}
		stored, err = findARN(m.tx, mgnModel, stored.ARN)
		if err != nil {
			return row{}, false, err
		}
		m.created[stored.ID] = true
	}
	// Record the resolved identity even when a later field conflicts. The
	// row rollback filters out IDs that did not exist before this row.
	ids[res.IDMember] = stored.ID
	if archived, _ := stored.Document["isArchived"].(bool); archived {
		return row{}, false, invalid("The %s %s is archived.", kind, stored.ID)
	}
	changed := false
	if name != "" && id != "" {
		if err := m.remember(stored.ARN, "name", name); err != nil {
			return row{}, false, err
		}
		if dataText(stored.Document["name"]) != name {
			stored.Document["name"], changed = name, true
		}
	}
	if description, ok := r.cells["mgn:"+column+":description"]; ok {
		shape := q.b.model.shape(res.Shape).Members["description"].Shape
		if err := stringRules(q.b.model.shape(shape), description, "mgn:"+column+":description"); err != nil {
			return row{}, false, err
		}
		if err := m.remember(stored.ARN, "description", description); err != nil {
			return row{}, false, err
		}
		if dataText(stored.Document["description"]) != description {
			stored.Document["description"], changed = description, true
		}
	}
	tagged, err := m.tags(r, column, stored.ARN, stored.Tags)
	if err != nil {
		return row{}, false, err
	}
	if changed || tagged {
		if !created {
			stored.Document["lastModifiedDateTime"] = q.now().Format("2006-01-02T15:04:05Z07:00")
		}
		if err := updateRow(m.tx, stored); err != nil {
			return row{}, false, err
		}
	}
	return stored, created, nil
}

// server finds the row's source server by mgn:server:id or, case
// insensitively, by mgn:server:user-provided-id, or creates it.
func (m *mgnImporter) server(r mgnImportRow, ids map[string]any) (row, bool, error) {
	q := m.q
	id, provided := r.cells["mgn:server:id"], r.cells["mgn:server:user-provided-id"]
	var stored row
	var err error
	switch {
	case id != "":
		if !mgnServerIDPattern.MatchString(id) {
			return row{}, false, invalid("mgn:server:id must match s-[0-9a-zA-Z]{17}.")
		}
		if stored, err = mgnServer(q, m.tx, id); err != nil {
			return row{}, false, invalid("The source server %s named by mgn:server:id does not exist.", id)
		}
	case provided != "":
		stored, err = mgnFindBy(m.tx, q.region, "sourceServer", provided)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return row{}, false, err
		}
	default:
		return row{}, false, invalid("A row that sets source server properties must name mgn:server:id or mgn:server:user-provided-id.")
	}
	if err := stringRules(q.b.model.shape("BoundedString"), provided, "mgn:server:user-provided-id"); err != nil {
		return row{}, false, err
	}
	created := stored.ARN == ""
	if created {
		var n int
		if err := m.tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='sourceServer' AND json_extract(document,'$.isArchived')=0", mgnModel, q.region).Scan(&n); err != nil {
			return row{}, false, err
		}
		if n >= mgnServerQuota {
			return row{}, false, invalid("The Max non-archived source servers quota of %d would be exceeded.", mgnServerQuota)
		}
		newID, err := newID("alnum:17:s-", "")
		if err != nil {
			return row{}, false, err
		}
		seq, err := nextSeq(m.tx)
		if err != nil {
			return row{}, false, err
		}
		stored = row{Service: mgnModel, Region: q.region, Kind: "sourceServer", ID: newID, Name: strings.ToLower(provided), ARN: mgnARN(q, "source-server", newID), Seq: seq, Tags: map[string]string{},
			Document: map[string]any{"isArchived": false, "replicationType": "AGENT_BASED", "userProvidedID": provided,
				"lifeCycle": map[string]any{"state": "PENDING_INSTALLATION", "addedToServiceDateTime": mgnTime(q)}}}
		if err := insertRow(m.tx, stored); err != nil {
			return row{}, false, err
		}
		if stored, err = findARN(m.tx, mgnModel, stored.ARN); err != nil {
			return row{}, false, err
		}
		m.created[stored.ID] = true
	}
	ids["sourceServerID"] = stored.ID
	if mgnArchived(stored) {
		return row{}, false, invalid("The source server %s is archived.", stored.ID)
	}
	changed := false
	set := func(member, value string) error {
		if err := m.remember(stored.ARN, member, value); err != nil {
			return err
		}
		if dataText(stored.Document[member]) != value {
			stored.Document[member], changed = value, true
		}
		return nil
	}
	if provided != "" && id != "" {
		if other, err := mgnFindBy(m.tx, q.region, "sourceServer", provided); err == nil && other.ID != stored.ID {
			return row{}, false, invalid("Another source server already has the user-provided ID %s.", provided)
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return row{}, false, err
		}
		if err := set("userProvidedID", provided); err != nil {
			return row{}, false, err
		}
		stored.Name = strings.ToLower(provided)
	}
	if fqdn, ok := r.cells["mgn:server:fqdn-for-action-framework"]; ok {
		if err := stringRules(q.b.model.shape("BoundedString"), fqdn, "mgn:server:fqdn-for-action-framework"); err != nil {
			return row{}, false, err
		}
		if err := set("fqdnForActionFramework", fqdn); err != nil {
			return row{}, false, err
		}
	}
	for _, part := range []struct {
		key     string
		columns map[string]string
	}{{"launchConfiguration", mgnLaunchColumns}, {"replicationConfiguration", mgnReplicationColumns}} {
		config, _ := stored.Document[part.key].(map[string]any)
		if config == nil {
			config = map[string]any{}
		}
		before := fmt.Sprint(config)
		for name, value := range r.cells {
			member := part.columns[name]
			if member == "" {
				continue
			}
			if err := m.remember(stored.ARN, member, value); err != nil {
				return row{}, false, err
			}
			converted, err := m.mgnColumnValue(name, member, value)
			if err != nil {
				return row{}, false, err
			}
			config[member] = converted
		}
		if part.key == "replicationConfiguration" {
			if err := mgnReplicationLists(m, r, stored.ARN, config); err != nil {
				return row{}, false, err
			}
			_, keySupplied := r.cells["mgn:replication:ebs-encryption-key-arn"]
			if err := mgnReplicationEncryption(config, keySupplied); err != nil {
				return row{}, false, err
			}
		}
		if fmt.Sprint(config) != before {
			stored.Document[part.key], changed = config, true
		}
	}
	tagged, err := m.tags(r, "server", stored.ARN, stored.Tags)
	if err != nil {
		return row{}, false, err
	}
	if changed || tagged {
		if err := updateRow(m.tx, stored); err != nil {
			return row{}, false, err
		}
	}
	return stored, created, nil
}

// mgnReplicationLists applies the indexed security group and staging area
// tag columns.
func mgnReplicationLists(m *mgnImporter, r mgnImportRow, arn string, config map[string]any) error {
	groups := map[int]string{}
	stagingTags, _ := config["stagingAreaTags"].(map[string]any)
	if stagingTags == nil {
		stagingTags = map[string]any{}
	}
	staged := false
	for name, value := range r.cells {
		if match := mgnSecurityGroupColumn.FindStringSubmatch(name); match != nil {
			index, err := strconv.Atoi(match[1])
			if err != nil || index > 31 {
				return invalid("%s names an index the simulator does not accept.", name)
			}
			if !mgnGroupValue.MatchString(value) {
				return invalid("%s must be a security group ID.", name)
			}
			groups[index] = value
		}
		if match := mgnStagingTagColumn.FindStringSubmatch(name); match != nil {
			if err := m.checkTag(match[1], value); err != nil {
				return err
			}
			if err := m.remember(arn, "staging:"+match[1], value); err != nil {
				return err
			}
			stagingTags[match[1]] = value
			staged = true
		}
	}
	if len(groups) > 0 {
		list := make([]any, 0, len(groups))
		for i := 0; i < len(groups); i++ {
			group, ok := groups[i]
			if !ok {
				return invalid("mgn:replication:security-group-id columns must be numbered from 0 without gaps.")
			}
			list = append(list, group)
		}
		if err := m.remember(arn, "replicationServersSecurityGroupsIDs", fmt.Sprint(list)); err != nil {
			return err
		}
		config["replicationServersSecurityGroupsIDs"] = list
	}
	if staged {
		if len(stagingTags) > 50 {
			return invalid("At most 50 staging area tags are allowed.")
		}
		config["stagingAreaTags"] = stagingTags
	}
	return nil
}

// mgnColumnValue converts one launch or replication cell to its model value.
func (m *mgnImporter) mgnColumnValue(column, member, value string) (any, error) {
	boolean := func() (any, error) {
		switch value {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return nil, invalid("%s must be true or false.", column)
	}
	oneOf := func(values ...string) (any, error) {
		if slices.Contains(values, value) {
			return value, nil
		}
		return nil, invalid("%s must be one of %s.", column, strings.Join(values, ", "))
	}
	switch member {
	case "copyPrivateIp", "enableMapAutoTagging", "copyTags", "associateDefaultSecurityGroup", "createPublicIP", "useDedicatedReplicationServer", "useFipsEndpoint":
		return boolean()
	case "launchDisposition":
		started, err := boolean()
		if err != nil {
			return nil, err
		}
		return map[bool]string{true: "STARTED", false: "STOPPED"}[started.(bool)], nil
	case "licensing":
		switch value {
		case "BYOL":
			return map[string]any{"osByol": true}, nil
		case "LI":
			return map[string]any{"osByol": false}, nil
		}
		return nil, invalid("%s must be BYOL or LI.", column)
	case "bootMode":
		return oneOf("LEGACY_BIOS", "UEFI", "USE_SOURCE")
	case "dataPlaneRouting":
		return oneOf("PRIVATE_IP", "PUBLIC_IP")
	case "defaultLargeStagingDiskType":
		return oneOf("GP2", "GP3", "ST1")
	case "ebsEncryption":
		return oneOf("DEFAULT", "CUSTOM")
	case "bandwidthThrottling":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 0 || n > 10000 {
			return nil, invalid("%s must be an integer from 0 to 10000.", column)
		}
		return n, nil
	case "mapAutoTaggingMpeID":
		return value, stringRules(m.q.b.model.shape("TagValue"), value, column)
	case "ebsEncryptionKeyArn":
		if !mgnKMSValue.MatchString(value) || len(value) > 2048 {
			return nil, invalid("%s must be a KMS key ARN.", column)
		}
		return value, nil
	case "stagingAreaSubnetId":
		if !mgnSubnetValue.MatchString(value) {
			return nil, invalid("%s must be a subnet ID.", column)
		}
		return value, nil
	case "replicationServerInstanceType":
		if !mgnInstanceType.MatchString(value) || len(value) > 255 {
			return nil, invalid("%s must be an EC2 instance type.", column)
		}
		return value, nil
	}
	return nil, fmt.Errorf("mgn import column %s has no conversion", column)
}

// mgnStartImport serves StartImport. mgn:StartImport, then s3:GetObject on the
// object ARN, are evaluated before the object is read, as the import page of
// the user guide requires the caller to be able to read the object.
func mgnStartImport(q *request) (map[string]any, error) {
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("an MGN import requires a policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("an MGN import requires a nonempty policy evaluator")
	}
	if err := q.checkDecision(decide("mgn:StartImport", "*")); err != nil {
		return nil, err
	}
	source, _ := q.input["s3BucketSource"].(map[string]any)
	bucket, key := dataText(source["s3Bucket"]), dataText(source["s3Key"])
	if !mgnBucket.MatchString(bucket) || !strings.HasSuffix(key, ".csv") || len(key) < 5 || len(key) > 1024 || strings.ContainsRune(key, 0) {
		return nil, invalid("s3BucketSource must name a bucket and a .csv object key of at most 1024 characters.")
	}
	if owner := dataText(source["s3BucketOwner"]); owner != "" && owner != q.e.cfg.Account {
		return nil, invalid("s3BucketSource.s3BucketOwner must be the simulator account %s.", q.e.cfg.Account)
	}
	if err := q.checkDecision(decide("s3:GetObject", "arn:aws:s3:::"+bucket+"/"+key)); err != nil {
		return nil, err
	}
	if q.e.cfg.DiscoveryImportObject == nil {
		return nil, invalid("This provider has no S3 store to import from.")
	}
	token, _ := q.input["clientToken"].(string)
	request := fingerprint(q.input, "clientToken")
	var out row
	err = q.commit(func(tx *sql.Tx) error {
		if token != "" {
			var previous, arn string
			err := tx.QueryRowContext(q.ctx, "SELECT fingerprint,arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?", mgnModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
			if err == nil {
				if previous != request {
					return mgnConflict("The client token was already used with different parameters.")
				}
				out, err = findARN(tx, mgnModel, arn)
				return err
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var imports int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='import'", mgnModel, q.region).Scan(&imports); err != nil {
			return err
		}
		if imports >= mgnImports {
			return mgnQuota("The simulator keeps at most %d imports per Region.", mgnImports)
		}
		data, err := q.e.cfg.DiscoveryImportObject(q.ctx, tx, q.region, bucket, key, mgnImportBytes)
		if errors.Is(err, sql.ErrNoRows) {
			return mgnNotFound("S3 object", "s3://"+bucket+"/"+key+" (a same-Region object of at most 256 KiB)")
		}
		if err != nil {
			return err
		}
		rows, err := mgnParseImport(data)
		if err != nil {
			return err
		}
		im := &mgnImporter{q: q, tx: tx, decide: decide, seen: map[string]map[string]string{}, summary: map[string]map[string]int64{
			"servers": {"createdCount": 0, "modifiedCount": 0}, "applications": {"createdCount": 0, "modifiedCount": 0}, "waves": {"createdCount": 0, "modifiedCount": 0}}}
		for _, r := range rows {
			if err := im.apply(r); err != nil {
				return err
			}
		}
		id, err := newID("alnum:17:import-", "")
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		status := "SUCCEEDED"
		if im.failed > 0 && im.failed == len(rows) {
			status = "FAILED"
		}
		summary := map[string]any{}
		for kind, counts := range im.summary {
			summary[kind] = map[string]any{"createdCount": counts["createdCount"], "modifiedCount": counts["modifiedCount"]}
		}
		stored := map[string]any{"bucket": bucket, "key": key, "owner": q.e.cfg.Account}
		out = row{Service: mgnModel, Region: q.region, Kind: "import", ID: id, ARN: mgnARN(q, "import", id), Seq: seq, Tags: map[string]string{},
			Document: map[string]any{"importID": id, "s3BucketSource": map[string]any{"s3Bucket": stored["bucket"], "s3Key": stored["key"], "s3BucketOwner": stored["owner"]},
				"status": status, "progressPercentage": float64(100), "creationDateTime": mgnTime(q), "endDateTime": mgnTime(q), "summary": summary,
				"errors": []any{}, "errorCount": int64(im.failed)}}
		if err := im.storeErrors(out.Document); err != nil {
			return err
		}
		if err := insertRow(tx, out); err != nil {
			return err
		}
		if token != "" {
			if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
				return err
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", mgnModel, q.region, q.op.Name, token, request, out.ARN, q.now().Unix())); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.mqOutput(map[string]any{"importTask": mgnImportOutput(out)})
}

// storeErrors reserves space for every retained row number and ID before
// storing diagnostic text. Count JSON bytes including escaping and separators
// so a large error list cannot roll back the successful rows of an import.
func (m *mgnImporter) storeErrors(doc map[string]any) error {
	if len(m.errors) == 0 {
		return nil
	}
	base, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	limit := (maxDocumentBytes-len(base))/len(m.errors) - 1
	for _, item := range m.errors {
		data := item.(map[string]any)["errorData"].(map[string]any)
		message := data["rawError"].(string)
		for {
			encoded, err := json.Marshal(item)
			if err != nil {
				return err
			}
			if len(encoded) <= limit || len(message) == 0 {
				break
			}
			message = message[:len(message)/2]
			data["rawError"] = strings.ToValidUTF8(message, "") + "..."
		}
	}
	doc["errors"] = m.errors
	return nil
}

func mgnImportOutput(r row) map[string]any {
	out := map[string]any{}
	for _, member := range []string{"importID", "s3BucketSource", "status", "progressPercentage", "creationDateTime", "endDateTime", "summary"} {
		if value, ok := r.Document[member]; ok {
			out[member] = value
		}
	}
	return out
}

// mgnListImports serves ListImports in creation order, filtered by importIDs.
func mgnListImports(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filters, _ := q.input["filters"].(map[string]any)
	ids := mgnStrings(filters["importIDs"])
	limit, after, err := mgnPage(q, "imports")
	if err != nil {
		return nil, err
	}
	rows, err := list(mskReader{q.ctx, q.e.store.db}, mgnModel, q.region, "import", "")
	if err != nil {
		return nil, err
	}
	items := []any{}
	next := ""
	for _, r := range rows {
		if r.Seq <= after || len(ids) > 0 && !slices.Contains(ids, r.ID) {
			continue
		}
		if len(items) == limit {
			next = pageToken(q.op.Name, q.region, "imports", after)
			break
		}
		items = append(items, mgnImportOutput(r))
		after = r.Seq
	}
	out := map[string]any{"items": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.mqOutput(out)
}

// mgnListImportErrors serves ListImportErrors, authorized on the import ARN
// before the import is read. Pages count stored errors.
func mgnListImportErrors(q *request) (map[string]any, error) {
	id := dataText(q.input["importID"])
	if err := q.authorize(mgnARN(q, "import", id)); err != nil {
		return nil, err
	}
	r, err := mgnRow(q, mskReader{q.ctx, q.e.store.db}, "import", "import", id)
	if err != nil {
		var f *fault
		if errors.As(err, &f) {
			return nil, invalid("The import %s does not exist.", id)
		}
		return nil, err
	}
	limit, after, err := mgnPage(q, "errors:"+id)
	if err != nil {
		return nil, err
	}
	all, _ := r.Document["errors"].([]any)
	all = append([]any{}, all...)
	// The token offset is never converted to int: the first index at or
	// past it is found by widening each index instead.
	start := len(all)
	for i := range all {
		if int64(i) >= after {
			start = i
			break
		}
	}
	end := min(start+limit, len(all))
	out := map[string]any{"items": all[start:end]}
	if end < len(all) {
		out["nextToken"] = pageToken(q.op.Name, q.region, "errors:"+id, int64(end))
	}
	return q.mqOutput(out)
}
