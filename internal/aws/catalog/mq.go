package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Amazon MQ: configurations with revisions, brokers with a clock-evaluated
// lifecycle, and ActiveMQ users. Configurations and brokers are rows of
// aws_catalog_resources (so tags and Region isolation use the shared store);
// revisions beyond the first and users live in their own tables and are
// removed with the owning row. The simulator serves no broker endpoint.
const mqBOM = "\xef\xbb\xbf"

const mqSchema = `
CREATE TABLE IF NOT EXISTS aws_mq_revisions(config TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, revision INTEGER NOT NULL, description TEXT NOT NULL, data TEXT NOT NULL, created TEXT NOT NULL, PRIMARY KEY(config,revision));
CREATE TABLE IF NOT EXISTS aws_mq_users(id INTEGER PRIMARY KEY AUTOINCREMENT, broker TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, username TEXT NOT NULL, console INTEGER NOT NULL, groups TEXT NOT NULL, UNIQUE(broker,username));
`

// Simulator choices (not AWS quotas), reported in Bounds.
const (
	mqTransitionMS   = 3000 // CREATION_IN_PROGRESS, REBOOT_IN_PROGRESS and DELETION_IN_PROGRESS last this long
	mqMaxBrokers     = 50
	mqMaxConfigs     = 100
	mqMaxRevisions   = 100
	mqMaxUsers       = 100
	mqMaxDataBytes   = 32 << 10
	mqDefaultPage    = 20
	mqMinPage        = 5
	mqMaxPage        = 100
	mqActiveMQSchema = "http://activemq.apache.org/schema/core"
)

var (
	mqConfigName   = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,150}$`)
	mqBrokerName   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,50}$`)
	mqActiveUser   = regexp.MustCompile(`^[A-Za-z0-9._~-]{2,100}$`)
	mqRabbitUser   = regexp.MustCompile(`^[A-Za-z0-9._-]{2,100}$`)
	mqTimeOfDay    = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	mqCuttleKey    = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	mqRevisionText = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)
)

type mqRevisionRef struct {
	Id       string `json:"Id"`
	Revision int64  `json:"Revision"`
}

// mqBroker is the stored document of a broker row.
type mqBroker struct {
	EngineType              string          `json:"EngineType"`
	EngineVersion           string          `json:"EngineVersion,omitempty"`
	HostInstanceType        string          `json:"HostInstanceType"`
	DeploymentMode          string          `json:"DeploymentMode"`
	PubliclyAccessible      bool            `json:"PubliclyAccessible"`
	AutoMinorVersionUpgrade bool            `json:"AutoMinorVersionUpgrade"`
	StorageType             string          `json:"StorageType,omitempty"`
	EncryptionKms           string          `json:"EncryptionKms,omitempty"`
	EncryptionOwned         *bool           `json:"EncryptionOwned,omitempty"`
	SubnetIds               []string        `json:"SubnetIds,omitempty"`
	SecurityGroups          []string        `json:"SecurityGroups,omitempty"`
	Maintenance             map[string]any  `json:"Maintenance,omitempty"`
	Current                 *mqRevisionRef  `json:"Current,omitempty"`
	History                 []mqRevisionRef `json:"History,omitempty"`
	PendingConfig           *mqRevisionRef  `json:"PendingConfig,omitempty"`
	PendingEngineVersion    string          `json:"PendingEngineVersion,omitempty"`
	PendingHostInstanceType string          `json:"PendingHostInstanceType,omitempty"`
	PendingSecurityGroups   []string        `json:"PendingSecurityGroups,omitempty"`
	CreatorRequestId        string          `json:"CreatorRequestId,omitempty"`
	Fingerprint             string          `json:"Fingerprint,omitempty"`
	CreatedMS               int64           `json:"CreatedMS"`
	Phase                   string          `json:"Phase"`
	Since                   int64           `json:"Since"`
}

// state evaluates the lifecycle against the clock; gone is true once a
// deletion has completed. No timer ever writes the row.
func (b *mqBroker) state(now time.Time) (state string, gone bool) {
	done := now.UnixMilli()-b.Since >= mqTransitionMS
	switch b.Phase {
	case "creating":
		if !done {
			return "CREATION_IN_PROGRESS", false
		}
	case "rebooting":
		if !done {
			return "REBOOT_IN_PROGRESS", false
		}
	case "deleting":
		if done {
			return "", true
		}
		return "DELETION_IN_PROGRESS", false
	}
	return "RUNNING", false
}

func mqGone(q *request, _ querier, r row) (bool, error) {
	b, err := q.mqBrokerOf(r)
	if err != nil {
		return false, err
	}
	_, gone := b.state(q.now())
	return gone, nil
}

func mqNotFound(what string) error {
	return &fault{kind: "notfound", message: what + " was not found."}
}

func mqConflict(format string, args ...any) error {
	return &fault{kind: "conflict", message: fmt.Sprintf(format, args...)}
}

// A stored document is a map of JSON values and every value written here is a
// string, number, boolean, list or map, so marshalling cannot fail; only the
// decode into the typed struct can reject a damaged row.
func decodeDoc(document map[string]any, out any) error {
	raw, _ := json.Marshal(document)
	return json.Unmarshal(raw, out)
}

func encodeDoc(in any) (map[string]any, error) {
	raw, _ := json.Marshal(in)
	var out map[string]any
	err := json.Unmarshal(raw, &out)
	return out, err
}

func (q *request) mqARN(kind, id, name string) string {
	if kind == "broker" {
		return "arn:aws:mq:" + q.region + ":" + q.e.cfg.Account + ":broker:" + name + ":" + id
	}
	return "arn:aws:mq:" + q.region + ":" + q.e.cfg.Account + ":configuration:" + id
}

func (q *request) mqRowByID(db querier, kind, id string) (row, bool, error) {
	r, err := scanRow(db.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service='mq' AND region=? AND kind=? AND parent='' AND id=?", q.region, kind, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	return r, err == nil, err
}

func (q *request) mqBrokerOf(r row) (mqBroker, error) {
	var b mqBroker
	if err := decodeDoc(r.Document, &b); err != nil || b.Phase == "" {
		return b, errors.New("stored Amazon MQ broker is invalid")
	}
	return b, nil
}

// mqTarget resolves a broker by BrokerId and authorizes before disclosing
// whether it exists: an unknown id is evaluated against a wildcard-name ARN.
func (q *request) mqTarget() (row, mqBroker, error) {
	id, _ := q.input["BrokerId"].(string)
	r, found, err := q.mqRowByID(q.e.store.db, "broker", id)
	if err != nil {
		return row{}, mqBroker{}, err
	}
	target := q.mqARN("broker", id, "*")
	var b mqBroker
	if found {
		target = r.ARN
		if b, err = q.mqBrokerOf(r); err != nil {
			return row{}, b, err
		}
	}
	if err := q.authorize(target); err != nil {
		return row{}, b, err
	}
	if !found {
		return row{}, b, mqNotFound("Broker " + id)
	}
	if _, gone := b.state(q.now()); gone {
		return row{}, b, mqNotFound("Broker " + id)
	}
	return r, b, nil
}

func (q *request) mqWritable(b mqBroker) error {
	if state, _ := b.state(q.now()); state != "RUNNING" {
		return mqConflict("The broker is %s; this change requires RUNNING.", state)
	}
	return nil
}

func (q *request) mqProject(shape string, value map[string]any) (map[string]any, error) {
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	_ = json.Unmarshal(raw, &normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(shape, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Amazon MQ output")
	}
	return out.(map[string]any), nil
}

func (q *request) mqOutput(value map[string]any) (map[string]any, error) {
	return q.mqProject(q.official.Output, value)
}

// mqPage returns the page size and the cursor of a list request. The 5-100
// range and the default of 20 are stated by the official member documentation.
func (q *request) mqPage(scope string) (int, int64, error) {
	limit := mqDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		if n < mqMinPage || n > mqMaxPage {
			return 0, 0, invalid("MaxResults must be an integer from %d to %d.", mqMinPage, mqMaxPage)
		}
		limit = int(n)
	}
	after := int64(0)
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, invalid("The NextToken does not belong to this request.")
		}
	}
	return limit, after, nil
}

func (q *request) mqNext(scope string, more bool, last int64, out map[string]any) {
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
}

func mqCheckTags(tags map[string]string) error {
	if len(tags) > maxTagsPerResource {
		return &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	for k := range tags {
		if k == "" {
			return invalid("A tag key must not be empty.")
		}
	}
	return nil
}

// mqValidateData parses a configuration document for its engine type. Only
// syntax is checked; no element is sanitized or removed.
func mqValidateData(engine, data string) error {
	raw, err := base64Strict(data)
	if err != nil {
		return invalid("Data must be base64 encoded.")
	}
	if len(raw) == 0 || len(raw) > mqMaxDataBytes {
		return invalid("The decoded Data must be 1 to %d bytes.", mqMaxDataBytes)
	}
	text := strings.TrimPrefix(string(raw), mqBOM)
	if !validUTF8NoNUL(text) {
		return invalid("Data must be UTF-8 text without NUL characters.")
	}
	if engine == "RABBITMQ" {
		for n, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			key, _, ok := strings.Cut(line, "=")
			if !ok || !mqCuttleKey.MatchString(strings.TrimSpace(key)) {
				return invalid("Cuttlefish line %d is not a key = value setting.", n+1)
			}
		}
		return nil
	}
	return mqValidateXML(text)
}

func mqRevisionNumber(text string) (int64, error) {
	if !mqRevisionText.MatchString(text) {
		return 0, invalid("ConfigurationRevision must be a positive integer.")
	}
	return strconv.ParseInt(text, 10, 64)
}

func mqTagsOf(value any) map[string]string {
	out := map[string]string{}
	m, _ := value.(map[string]any)
	for k, v := range m {
		out[k], _ = v.(string)
	}
	return out
}
