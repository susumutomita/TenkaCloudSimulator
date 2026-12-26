package secretmanager

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

type parameter struct {
	Name       string          `json:"name,omitempty"`
	CreateTime *rest.Time      `json:"createTime,omitempty"`
	UpdateTime *rest.Time      `json:"updateTime,omitempty"`
	Labels     rest.Labels     `json:"labels,omitempty"`
	Format     parameterFormat `json:"format,omitempty"`
}

type parameterFormat string

func (f *parameterFormat) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "format", []string{"PARAMETER_FORMAT_UNSPECIFIED", "UNFORMATTED", "YAML", "JSON"})
	*f = parameterFormat(name)
	return err
}

type parameterVersion struct {
	Name       string            `json:"name,omitempty"`
	CreateTime *rest.Time        `json:"createTime,omitempty"`
	UpdateTime *rest.Time        `json:"updateTime,omitempty"`
	Disabled   *bool             `json:"disabled,omitempty"`
	Payload    *parameterPayload `json:"payload,omitempty"`
}

type parameterPayload struct {
	Data rest.Bytes      `json:"data"`
	Sum  *jsonwire.Int64 `json:"dataCrc32c"`
}

func payloadOf(data []byte) *parameterPayload {
	sum := sum(data)
	return &parameterPayload{data, &sum}
}

const parameterMembers = "The simulator does not have customer-managed encryption or policy members."

func parameterName(q *rest.Request, id string) string {
	return "locations/" + q.IDs[0] + "/parameters/" + id
}

// newParameterID reads the ID that a create method takes in its query.
func newParameterID(q *rest.Request, member string) (string, error) {
	id := q.Query.Get(member)
	if len(id) > 63 || !parameterID.MatchString(id) || strings.EqualFold(id, latest) {
		return "", rest.Invalid("%s must have 1 to 63 letters, digits, dashes and underscores, not begin with a dash and not be latest.", member)
	}
	return id, nil
}

func (e *Engine) parameterReply(p parameterRow) *parameter {
	reply := p.spec
	reply.Name, reply.CreateTime, reply.UpdateTime = e.full(p.name), at(p.created), at(p.updated)
	return &reply
}

func (e *Engine) changeParameter(q *rest.Request, work func(*sql.Tx) (parameterRow, error)) (any, error) {
	var reply *parameter
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		p, err := work(tx)
		reply = e.parameterReply(p)
		return err
	})
	return reply, err
}

func (e *Engine) createParameter(q *rest.Request) (any, error) {
	id, err := newParameterID(q, "parameterId")
	if err != nil {
		return nil, err
	}
	p := parameterRow{name: parameterName(q, id), created: q.Now.UnixMicro(), updated: q.Now.UnixMicro()}
	if err := q.Decode("Parameter", parameterMembers, &p.spec); err != nil {
		return nil, err
	}
	p.spec.Name, p.spec.CreateTime, p.spec.UpdateTime = "", nil, nil
	if p.spec.Format == "" || p.spec.Format == "PARAMETER_FORMAT_UNSPECIFIED" {
		p.spec.Format = "UNFORMATTED"
	}
	return e.changeParameter(q, func(tx *sql.Tx) (parameterRow, error) {
		p.seq, err = e.insertNamed(tx, "gcp_parameters", "Parameter", p.name, maxParameters, "created, updated", p.created, p.updated)
		if err != nil {
			return p, err
		}
		return p, saveParameter(tx, p)
	})
}

func (e *Engine) getParameter(q *rest.Request) (any, error) {
	return e.changeParameter(q, func(tx *sql.Tx) (parameterRow, error) { return e.parameter(tx, parameterName(q, q.IDs[1])) })
}

func (e *Engine) listParameters(q *rest.Request) (any, error) {
	var all []parameterRow
	prefix := parameterName(q, "")
	err := e.transact(q.Context, func(tx *sql.Tx) (err error) {
		all, err = e.readParameters(tx, "AND name>? AND name<? ORDER BY name", prefix, prefix+"~")
		return err
	})
	if err != nil {
		return nil, err
	}
	return list(q, "parameters", all, func(p parameterRow) string { return p.name }, e.parameterReply)
}

func (e *Engine) patchParameter(q *rest.Request) (any, error) {
	var in parameter
	if err := q.Decode("Parameter", parameterMembers, &in); err != nil {
		return nil, err
	}
	return e.changeParameter(q, func(tx *sql.Tx) (parameterRow, error) {
		p, err := e.parameter(tx, parameterName(q, q.IDs[1]))
		if err != nil {
			return p, err
		}
		mask := q.Query.Get("updateMask")
		if mask == "" { // Then the members that the body has are changed.
			if in.Format != "" && in.Format != "PARAMETER_FORMAT_UNSPECIFIED" && in.Format != p.spec.Format {
				return p, rest.Invalid("The format of a parameter cannot be changed.")
			}
			mask = "labels"
			var body struct{ Labels *json.RawMessage }
			if err := json.Unmarshal(q.Body, &body); err != nil || body.Labels == nil {
				in.Labels = p.spec.Labels
			}
		}
		var next parameter
		if err := rest.Merge(mask, []string{"labels"}, p.spec, in, &next); err != nil {
			return p, err
		}
		p.spec, p.updated = next, q.Now.UnixMicro()
		return p, saveParameter(tx, p)
	})
}

func (e *Engine) deleteParameter(q *rest.Request) (any, error) {
	return struct{}{}, e.transact(q.Context, func(tx *sql.Tx) error {
		p, err := e.parameter(tx, parameterName(q, q.IDs[1]))
		if err != nil {
			return err
		}
		versions, err := readParameterVersions(tx, p.seq, "LIMIT 1")
		if err != nil {
			return err
		}
		if len(versions) > 0 {
			return rest.FailedPrecondition("Parameter [%s] has versions. Delete them first.", e.full(p.name))
		}
		_, err = tx.Exec("DELETE FROM gcp_parameters WHERE seq=?", p.seq)
		return err
	})
}

// disabled gives the member of a reply, which leaves false out.
func disabled(set bool) *bool {
	if !set {
		return nil
	}
	return &set
}

func (e *Engine) parameterVersionReply(p parameterRow, v parameterVersionRow) *parameterVersion {
	return &parameterVersion{Name: e.full(p.name) + "/versions/" + v.id, CreateTime: at(v.created), UpdateTime: at(v.updated), Disabled: disabled(v.disabled)}
}

// reference is the place in a value where render puts a secret. The documents
// show it without quotes and with either kind, which JSON escapes.
var reference = regexp.MustCompile(`__REF__\(\\?["']?//secretmanager\.googleapis\.com/([a-zA-Z0-9/_.:-]{1,600})\\?["']?\)`)

func (e *Engine) createParameterVersion(q *rest.Request) (any, error) {
	id, err := newParameterID(q, "parameterVersionId")
	if err != nil {
		return nil, err
	}
	var in parameterVersion
	if err := q.Decode("ParameterVersion", parameterMembers, &in); err != nil {
		return nil, err
	}
	if in.Payload == nil || len(in.Payload.Data) == 0 || len(in.Payload.Data) > maxParameterValue {
		return nil, rest.Invalid("The payload of a parameter version must have 1 to %d bytes.", maxParameterValue)
	}
	data := []byte(in.Payload.Data)
	if given := in.Payload.Sum; given != nil && *given != sum(data) {
		return nil, errSum
	}
	isJSON, isYAML := json.Valid(data), yaml.Unmarshal(data, &yaml.Node{}) == nil
	references := len(reference.FindAllIndex(data, maxReferences+1))
	v := parameterVersionRow{id: id, disabled: in.Disabled != nil && *in.Disabled, created: q.Now.UnixMicro(), updated: q.Now.UnixMicro()}
	var reply *parameterVersion
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		p, err := e.parameter(tx, parameterName(q, q.IDs[1]))
		if err != nil {
			return err
		}
		if p.spec.Format == "JSON" && !isJSON || p.spec.Format == "YAML" && !isYAML {
			return rest.Invalid("The payload is not %s, which is the format of the parameter.", p.spec.Format)
		}
		if p.spec.Format != "UNFORMATTED" && references > maxReferences {
			return rest.Invalid("A parameter version has at most %d references to secrets.", maxReferences)
		}
		taken, err := readParameterVersions(tx, p.seq, "AND id=?", id)
		if err != nil {
			return err
		}
		reply = e.parameterVersionReply(p, v)
		if len(taken) > 0 {
			return rest.Exists("Parameter Version [%s] already exists.", reply.Name)
		}
		if err := room(tx, parameterValues, "gcp_parameter_versions", "parameter", p.seq, len(data)); err != nil {
			return err
		}
		if err := tx.QueryRow("INSERT INTO gcp_parameter_versions(parameter, id, disabled, created, updated) VALUES(?,?,?,?,?) RETURNING seq",
			p.seq, v.id, v.disabled, v.created, v.updated).Scan(&v.seq); err != nil {
			return err
		}
		return parameterValues.Put(tx, v.seq, data)
	})
	return reply, err
}

func (e *Engine) getParameterVersion(q *rest.Request) (any, error) {
	view, err := q.Enum("view", []string{"VIEW_UNSPECIFIED", "BASIC", "FULL"})
	if err != nil {
		return nil, err
	}
	var reply *parameterVersion
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		p, v, err := e.parameterVersion(tx, parameterName(q, q.IDs[1]), q.IDs[2])
		if err != nil {
			return err
		}
		reply = e.parameterVersionReply(p, v)
		if v.disabled || view == "BASIC" {
			return nil
		}
		data, err := parameterValues.Get(tx, v.seq)
		reply.Payload = payloadOf(data)
		return err
	})
	return reply, err
}

func (e *Engine) listParameterVersions(q *rest.Request) (any, error) {
	var p parameterRow
	var all []parameterVersionRow
	err := e.transact(q.Context, func(tx *sql.Tx) (err error) {
		if p, err = e.parameter(tx, parameterName(q, q.IDs[1])); err != nil {
			return err
		}
		all, err = readParameterVersions(tx, p.seq, "ORDER BY id")
		return err
	})
	if err != nil {
		return nil, err
	}
	return list(q, "parameterVersions", all, func(v parameterVersionRow) string { return v.id }, func(v parameterVersionRow) *parameterVersion { return e.parameterVersionReply(p, v) })
}

func (e *Engine) patchParameterVersion(q *rest.Request) (any, error) {
	var in parameterVersion
	if err := q.Decode("ParameterVersion", parameterMembers, &in); err != nil {
		return nil, err
	}
	mask := q.Query.Get("updateMask")
	if mask != "" && mask != "disabled" {
		return nil, rest.Invalid("updateMask must be disabled: nothing else of a parameter version can be changed.")
	}
	var reply *parameterVersion
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		p, v, err := e.parameterVersion(tx, parameterName(q, q.IDs[1]), q.IDs[2])
		if err != nil {
			return err
		}
		if mask == "" && in.Payload != nil {
			data, err := parameterValues.Get(tx, v.seq)
			if err != nil {
				return err
			}
			if !bytes.Equal(in.Payload.Data, data) {
				return rest.Invalid("The payload of a parameter version cannot be changed.")
			}
		}
		if in.Disabled != nil {
			v.disabled = *in.Disabled
		} else if mask != "" { // Without a mask, a body that does not set the member leaves it.
			v.disabled = false
		}
		v.updated = q.Now.UnixMicro()
		reply = e.parameterVersionReply(p, v)
		_, err = tx.Exec("UPDATE gcp_parameter_versions SET disabled=?, updated=? WHERE seq=?", v.disabled, v.updated, v.seq)
		return err
	})
	return reply, err
}

func (e *Engine) deleteParameterVersion(q *rest.Request) (any, error) {
	return struct{}{}, e.transact(q.Context, func(tx *sql.Tx) error {
		_, v, err := e.parameterVersion(tx, parameterName(q, q.IDs[1]), q.IDs[2])
		if err != nil {
			return err
		}
		_, err = tx.Exec("DELETE FROM gcp_parameter_versions WHERE seq=?", v.seq) // with its value
		return err
	})
}

// renderParameterVersion puts the values of the secrets in the place of the
// references as they are: the documents show that Google does not quote them.
func (e *Engine) renderParameterVersion(q *rest.Request) (any, error) {
	var reply map[string]any
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		p, v, err := e.parameterVersion(tx, parameterName(q, q.IDs[1]), q.IDs[2])
		if err != nil {
			return err
		}
		name := e.parameterVersionReply(p, v).Name
		if v.disabled {
			return rest.FailedPrecondition("Parameter Version [%s] is disabled.", name)
		}
		data, err := parameterValues.Get(tx, v.seq)
		if err != nil {
			return err
		}
		rendered := data
		if p.spec.Format != "UNFORMATTED" {
			if rendered, err = e.render(tx, data); err != nil {
				return err
			}
		}
		reply = map[string]any{"parameterVersion": name, "payload": payloadOf(data), "renderedPayload": rendered}
		return nil
	})
	return reply, err
}

func (e *Engine) render(tx *sql.Tx, data []byte) ([]byte, error) {
	var out bytes.Buffer
	end := 0
	for _, found := range reference.FindAllSubmatchIndex(data, maxReferences) {
		target := string(data[found[2]:found[3]])
		name, ours := strings.CutPrefix(target, "projects/"+e.config.Project+"/")
		name, id, whole := strings.Cut(name, "/versions/")
		if !ours || !whole {
			return nil, rest.Invalid("The reference to %.300q does not name a version of a secret of this project.", target)
		}
		_, value, err := e.value(tx, name, id)
		if err != nil {
			return nil, err
		}
		out.Write(data[end:found[0]])
		out.Write(value)
		end = found[1]
	}
	out.Write(data[end:])
	return out.Bytes(), nil
}
