package catalog

import (
	"regexp"
	"strings"
)

// A runtime mapping may name a provider, a cross-Region inference profile, or
// an arbitrary alias. Only this operator-selected namespace enters the local
// foundation-model inventory. The local backend's name and address stay private.
var localFoundationID = regexp.MustCompile(`^local\.[a-z0-9-]{2,63}(:[a-z0-9-]{1,63}){0,2}$`)

func (q *request) bedrockFoundationModel() (map[string]any, error) {
	prefix := "arn:aws:bedrock:" + q.region + "::foundation-model/"
	id := q.identifier()
	target := "*"
	if q.op.Kind == Read {
		if strings.HasPrefix(id, "arn:") {
			if !strings.HasPrefix(id, prefix) {
				return nil, invalid("Use a foundation-model ARN in the request Region.")
			}
			id = strings.TrimPrefix(id, prefix)
		}
		target = prefix + id
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	var ids []string
	if source := q.e.cfg.BedrockModelIDs; source != nil {
		ids = source()
	}
	rows := []any{}
	for _, mapped := range ids {
		if len(mapped) > 140 || !localFoundationID.MatchString(mapped) {
			continue
		}
		row := map[string]any{"modelId": mapped, "modelArn": prefix + mapped}
		if q.op.Kind == List {
			rows = append(rows, row)
		} else if mapped == id {
			return map[string]any{"modelDetails": row}, nil
		}
	}
	if q.op.Kind == Read {
		return nil, &fault{kind: "notfound", message: "The requested foundation model is not in the local catalog."}
	}
	return map[string]any{"modelSummaries": rows}, nil
}
