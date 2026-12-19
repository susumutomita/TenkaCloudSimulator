package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
)

var agcTaggedARN = regexp.MustCompile(`^arn:aws:bedrock-agentcore:([a-z0-9-]+):([0-9]{12}):runtime/([^/]+)(?:/runtime-endpoint/([^/]+))?$`)

// agcTags serves TagResource, UntagResource and ListTagsForResource for agent
// runtimes and runtime endpoints; every other ARN keeps the catalog's
// workload identity and token vault tagging.
func (q *request) agcTags() (map[string]any, error) {
	arn, _ := q.input["resourceArn"].(string)
	m := agcTaggedARN.FindStringSubmatch(arn)
	if m == nil {
		return q.executeKind()
	}
	add := agcTagMap(q.input["tags"])
	if err := q.authorizeAction("bedrock-agentcore:"+q.op.Name, arn); err != nil {
		return nil, err
	}
	missing := agcNotFound("No agent runtime or runtime endpoint has the ARN %s in this Region.", arn)
	if m[1] != q.region || m[2] != q.e.cfg.Account {
		return nil, missing
	}
	runtime, endpoint := m[3], m[4]
	read := func(db querier) (map[string]string, error) {
		var text string
		var err error
		if endpoint == "" {
			err = db.QueryRow("SELECT tags FROM aws_agentcore_runtimes WHERE region=? AND id=?", q.region, runtime).Scan(&text)
		} else {
			err = db.QueryRow("SELECT tags FROM aws_agentcore_endpoints WHERE region=? AND runtime=? AND name=?", q.region, runtime, endpoint).Scan(&text)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, missing
		}
		if err != nil {
			return nil, err
		}
		tags := map[string]string{}
		if err := json.Unmarshal([]byte(text), &tags); err != nil {
			return nil, err
		}
		return tags, nil
	}
	if q.op.Name == "ListTagsForResource" {
		tags, err := read(mskReader{q.ctx, q.e.store.db})
		if err != nil {
			return nil, err
		}
		out := map[string]any{}
		for k, v := range tags {
			out[k] = v
		}
		return map[string]any{"tags": out}, nil
	}
	err := q.commit(func(tx *sql.Tx) error {
		tags, err := read(tx)
		if err != nil {
			return err
		}
		for k, v := range add {
			tags[k] = v
		}
		if keys, ok := q.input["tagKeys"].([]any); ok {
			for _, k := range keys {
				delete(tags, k.(string))
			}
		}
		if len(tags) > 50 {
			return invalid("A resource holds at most 50 tags.")
		}
		text, _ := json.Marshal(tags)
		if endpoint == "" {
			_, err = tx.Exec("UPDATE aws_agentcore_runtimes SET tags=? WHERE region=? AND id=?", string(text), q.region, runtime)
		} else {
			_, err = tx.Exec("UPDATE aws_agentcore_endpoints SET tags=? WHERE region=? AND runtime=? AND name=?", string(text), q.region, runtime, endpoint)
		}
		return err
	})
	return map[string]any{}, err
}
