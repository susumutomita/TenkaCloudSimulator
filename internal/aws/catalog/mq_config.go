package catalog

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/xml"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

func base64Strict(text string) ([]byte, error) { return base64.StdEncoding.Strict().DecodeString(text) }

func validUTF8NoNUL(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsRune(text, 0)
}

func mqValidateXML(text string) error {
	d := xml.NewDecoder(strings.NewReader(text))
	d.Strict = true
	depth, root := 0, false
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return invalid("Data is not well-formed XML.")
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				if root || t.Name.Local != "broker" || t.Name.Space != mqActiveMQSchema {
					return invalid("The ActiveMQ document must have one <broker> root in the %s namespace.", mqActiveMQSchema)
				}
				root = true
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return invalid("Text outside the <broker> root is not accepted.")
			}
		case xml.Directive:
			return invalid("XML directives such as DOCTYPE are not accepted.")
		}
	}
	if !root {
		return invalid("The ActiveMQ document has no <broker> root.")
	}
	return nil
}

type mqConfig struct {
	Name                   string `json:"Name"`
	Id                     string `json:"Id"`
	Arn                    string `json:"Arn"`
	Created                string `json:"Created"`
	AuthenticationStrategy string `json:"AuthenticationStrategy"`
	EngineType             string `json:"EngineType"`
	EngineVersion          string `json:"EngineVersion"`
	Description            string `json:"Description"`
	LatestRevision         struct {
		Created     string `json:"Created"`
		Revision    int64  `json:"Revision"`
		Description string `json:"Description"`
	} `json:"LatestRevision"`
}

func (q *request) mqConfigOf(r row) (mqConfig, error) {
	var c mqConfig
	if err := decodeDoc(r.Document, &c); err != nil || c.LatestRevision.Revision < 1 {
		return c, errInvalidMQ("configuration")
	}
	return c, nil
}

func errInvalidMQ(what string) error {
	return &fault{kind: "internal", message: "stored Amazon MQ " + what + " is invalid"}
}

func (c mqConfig) revision(created, description string, n int64) map[string]any {
	out := map[string]any{"Revision": n, "Created": created}
	if description != "" {
		out["Description"] = description
	}
	return out
}

func (c mqConfig) latest() map[string]any {
	return c.revision(c.LatestRevision.Created, c.LatestRevision.Description, c.LatestRevision.Revision)
}

func (q *request) mqConfigDescription(r row, c mqConfig) map[string]any {
	out := map[string]any{"Arn": r.ARN, "Created": c.Created, "EngineType": c.EngineType, "Id": c.Id, "Name": c.Name,
		"AuthenticationStrategy": c.AuthenticationStrategy, "LatestRevision": c.latest(), "Tags": mqTagMap(r.Tags)}
	if c.EngineVersion != "" {
		out["EngineVersion"] = c.EngineVersion
	}
	if c.LatestRevision.Description != "" {
		out["Description"] = c.LatestRevision.Description
	}
	return out
}

func mqTagMap(tags map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range tags {
		out[k] = v
	}
	return out
}

// mqConfigTarget authorizes against the configuration ARN, which the id
// alone determines, and only then reports whether it exists.
func (q *request) mqConfigTarget() (row, mqConfig, error) {
	id, _ := q.input["ConfigurationId"].(string)
	if err := q.authorize(q.mqARN("configuration", id, "")); err != nil {
		return row{}, mqConfig{}, err
	}
	r, found, err := q.mqRowByID(q.e.store.db, "configuration", id)
	if err != nil {
		return row{}, mqConfig{}, err
	}
	if !found {
		return row{}, mqConfig{}, mqNotFound("Configuration " + id)
	}
	c, err := q.mqConfigOf(r)
	return r, c, err
}

func mqCreateConfiguration(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	name, _ := q.input["Name"].(string)
	if !mqConfigName.MatchString(name) {
		return nil, invalid("Name must be 1-150 characters of letters, digits, dashes, periods, underscores and tildes.")
	}
	version, _ := q.input["EngineVersion"].(string)
	if version != "" && len(version) > 32 {
		return nil, invalid("EngineVersion is too long.")
	}
	tags := mqTagsOf(q.input["Tags"])
	if err := mqCheckTags(tags); err != nil {
		return nil, err
	}
	strategy, _ := q.input["AuthenticationStrategy"].(string)
	if strategy == "" {
		strategy = "SIMPLE"
	} else if strategy != "SIMPLE" {
		return nil, &fault{kind: "unsupported", message: "Only the SIMPLE authentication strategy is supported."}
	}
	engine, _ := q.input["EngineType"].(string)
	now := q.now().Format(time.RFC3339Nano)
	id, err := newID("hex:32:c-", "")
	if err != nil {
		return nil, err
	}
	r := row{Service: "mq", Region: q.region, Kind: "configuration", ID: id, Name: name, ARN: q.mqARN("configuration", id, ""), Tags: tags}
	r.Document = map[string]any{"Name": name, "Id": id, "Arn": r.ARN, "Created": now, "EngineType": engine,
		"AuthenticationStrategy": strategy, "LatestRevision": map[string]any{"Created": now, "Revision": 1}}
	if version != "" {
		r.Document["EngineVersion"] = version
	}
	err = q.commit(func(tx *sql.Tx) error {
		n, err := countKind(tx, "mq", q.region, "configuration", "")
		if err != nil {
			return err
		}
		if n >= mqMaxConfigs {
			return &fault{kind: "limit", message: "The simulator supports at most 100 configurations per Region."}
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	c, _ := q.mqConfigOf(r)
	return q.mqOutput(map[string]any{"Arn": r.ARN, "AuthenticationStrategy": strategy, "Created": now, "Id": id, "Name": name, "LatestRevision": c.latest()})
}

func mqDescribeConfiguration(q *request) (map[string]any, error) {
	r, c, err := q.mqConfigTarget()
	if err != nil {
		return nil, err
	}
	return q.mqOutput(q.mqConfigDescription(r, c))
}

func mqListConfigurations(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, after, err := q.mqPage("")
	if err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, "mq", q.region, "configuration", "")
	if err != nil {
		return nil, err
	}
	items, more, last := []any{}, false, int64(0)
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(items) == limit {
			more = true
			break
		}
		c, err := q.mqConfigOf(r)
		if err != nil {
			return nil, err
		}
		items, last = append(items, q.mqConfigDescription(r, c)), r.Seq
	}
	out := map[string]any{"Configurations": items, "MaxResults": limit}
	q.mqNext("", more, last, out)
	return q.mqOutput(out)
}

// mqRevisions lists revision 1 (created with the configuration, which stores
// no document) followed by the revisions written by UpdateConfiguration.
func (q *request) mqRevisions(db querier, r row, c mqConfig) ([]map[string]any, error) {
	out := []map[string]any{c.revision(c.Created, "", 1)}
	if c.LatestRevision.Revision == 1 {
		out[0] = c.latest()
	}
	rows, err := db.Query("SELECT revision, description, created FROM aws_mq_revisions WHERE config=? ORDER BY revision", r.ARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		var description, created string
		if err := rows.Scan(&n, &description, &created); err != nil {
			return nil, err
		}
		out = append(out, c.revision(created, description, n))
	}
	return out, rows.Err()
}

func mqListConfigurationRevisions(q *request) (map[string]any, error) {
	r, c, err := q.mqConfigTarget()
	if err != nil {
		return nil, err
	}
	limit, after, err := q.mqPage(r.ID)
	if err != nil {
		return nil, err
	}
	revisions, err := q.mqRevisions(q.e.store.db, r, c)
	if err != nil {
		return nil, err
	}
	items, more, last := []any{}, false, int64(0)
	for _, rev := range revisions {
		n := rev["Revision"].(int64)
		if n <= after {
			continue
		}
		if len(items) == limit {
			more = true
			break
		}
		items, last = append(items, rev), n
	}
	out := map[string]any{"ConfigurationId": r.ID, "Revisions": items, "MaxResults": limit}
	q.mqNext(r.ID, more, last, out)
	return q.mqOutput(out)
}

func mqDescribeConfigurationRevision(q *request) (map[string]any, error) {
	r, c, err := q.mqConfigTarget()
	if err != nil {
		return nil, err
	}
	n, err := mqRevisionNumber(q.input["ConfigurationRevision"].(string))
	if err != nil {
		return nil, err
	}
	if n == 1 {
		return nil, invalid("Revision 1 was created with the configuration; this simulator stores no document for it and refuses to invent one.")
	}
	var description, data, created string
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT description, data, created FROM aws_mq_revisions WHERE config=? AND revision=?", r.ARN, n).Scan(&description, &data, &created)
	if err == sql.ErrNoRows {
		return nil, mqNotFound("Revision " + q.input["ConfigurationRevision"].(string))
	}
	if err != nil {
		return nil, err
	}
	_ = c
	out := map[string]any{"ConfigurationId": r.ID, "Created": created, "Data": data}
	if description != "" {
		out["Description"] = description
	}
	return q.mqOutput(out)
}

func mqUpdateConfiguration(q *request) (map[string]any, error) {
	r, c, err := q.mqConfigTarget()
	if err != nil {
		return nil, err
	}
	data := q.input["Data"].(string)
	if err := mqValidateData(c.EngineType, data); err != nil {
		return nil, err
	}
	description, _ := q.input["Description"].(string)
	next := c.LatestRevision.Revision + 1
	if next > mqMaxRevisions {
		return nil, &fault{kind: "limit", message: "The simulator supports at most 100 revisions per configuration."}
	}
	now := q.now().Format(time.RFC3339Nano)
	r.Document["LatestRevision"] = map[string]any{"Created": now, "Revision": next, "Description": description}
	if description == "" {
		r.Document["LatestRevision"] = map[string]any{"Created": now, "Revision": next}
	}
	err = q.commit(func(tx *sql.Tx) error {
		// The generation check comes first: of several concurrent updates only
		// one wins and the others answer ConflictException before any insert.
		if err := updateRow(tx, r); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_mq_revisions(config,revision,description,data,created) VALUES(?,?,?,?,?)", r.ARN, next, description, data, now))
	})
	if err != nil {
		return nil, err
	}
	c.LatestRevision.Revision, c.LatestRevision.Created, c.LatestRevision.Description = next, now, description
	return q.mqOutput(map[string]any{"Arn": r.ARN, "Created": c.Created, "Id": c.Id, "Name": c.Name, "LatestRevision": c.latest()})
}

func mqDeleteConfiguration(q *request) (map[string]any, error) {
	r, _, err := q.mqConfigTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		brokers, err := list(tx, "mq", q.region, "broker", "")
		if err != nil {
			return err
		}
		for _, br := range brokers {
			b, err := q.mqBrokerOf(br)
			if err != nil {
				return err
			}
			if _, gone := b.state(q.now()); gone {
				continue
			}
			if b.Current != nil && b.Current.Id == r.ID || b.PendingConfig != nil && b.PendingConfig.Id == r.ID {
				return mqConflict("The configuration is in use by broker %s.", br.ID)
			}
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.mqOutput(map[string]any{"ConfigurationId": r.ID})
}
