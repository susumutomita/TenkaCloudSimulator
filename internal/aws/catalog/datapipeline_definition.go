package catalog

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The Data Pipeline definition this simulator can run: exactly one Default
// object, two S3DataNode objects and one CopyActivity that copies the first
// node's object to the second node's key. Every other object type, field and
// value is reported as a validation error rather than ignored.

const (
	dpMaxObjects      = 100   // documented quota: objects per pipeline
	dpMaxFields       = 50    // documented quota: fields per object
	dpMaxObjectBytes  = 15360 // documented quota: UTF-8 bytes per object
	dpWorkerGroup     = "local-copy"
	dpMaxKeyBytes     = 1024
	dpMaxIdentifier   = 256     // documented quota: bytes per identifier
	dpMaxCopyBytes    = 8 << 20 // the local S3 object limit
	dpDefaultObjectID = "Default"
)

// dpField is one key-value property of an object: exactly one of String and
// Ref is set.
type dpField struct {
	Key    string  `json:"key"`
	String *string `json:"stringValue,omitempty"`
	Ref    *string `json:"refValue,omitempty"`
}

type dpObject struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Fields []dpField `json:"fields"`
}

// dpIssue lists the messages of one object. An empty ID is a pipeline-level
// message, returned without an object identifier.
type dpIssue struct {
	ID       string
	Messages []string
}

// dpPlan is the one copy a valid definition describes.
type dpPlan struct {
	Role                    string
	Activity                string
	InputBucket, InputKey   string
	OutputBucket, OutputKey string
}

var dpS3Path = regexp.MustCompile(`^s3://([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])/(.+)$`)

func (f dpField) value() string {
	if f.String != nil {
		return *f.String
	}
	if f.Ref != nil {
		return *f.Ref
	}
	return ""
}

// parseDPObjects converts the decoded pipelineObjects list. The shape decoder
// has already enforced member types, lengths and required members. A field
// that holds both or neither of its values is refused outright. The cases
// the PutPipelineDefinition reference lists as validation errors that keep
// the definition from being saved (an empty string value, more objects than
// the quota) come back as blocking issues: the caller reports them with
// errored=true and stores nothing.
func parseDPObjects(value any) ([]dpObject, []dpIssue, error) {
	list, _ := value.([]any)
	if len(list) > dpMaxObjects {
		return nil, []dpIssue{{Messages: []string{fmt.Sprintf("A pipeline can hold at most %d objects.", dpMaxObjects)}}}, nil
	}
	var blocking []dpIssue
	objects := make([]dpObject, 0, len(list))
	for _, item := range list {
		m, _ := item.(map[string]any)
		object := dpObject{ID: dataText(m["id"]), Name: dataText(m["name"]), Fields: []dpField{}}
		fields, _ := m["fields"].([]any)
		for _, raw := range fields {
			fm, _ := raw.(map[string]any)
			field := dpField{Key: dataText(fm["key"])}
			s, hasString := fm["stringValue"].(string)
			r, hasRef := fm["refValue"].(string)
			switch {
			case hasString && hasRef:
				return nil, nil, invalid("Field %q of object %q sets both stringValue and refValue; use one.", field.Key, object.ID)
			case !hasString && !hasRef:
				return nil, nil, invalid("Field %q of object %q has no stringValue or refValue.", field.Key, object.ID)
			case hasString:
				if s == "" {
					blocking = append(blocking, dpIssue{ID: object.ID, Messages: []string{fmt.Sprintf("Field %q has an empty string value.", field.Key)}})
				}
				field.String = &s
			default:
				field.Ref = &r
			}
			object.Fields = append(object.Fields, field)
		}
		objects = append(objects, object)
	}
	return objects, blocking, nil
}

func dpObjectJSONBytes(o dpObject) int {
	n := len(o.ID) + len(o.Name)
	for _, f := range o.Fields {
		n += len(f.Key) + len(f.value())
	}
	return n
}

// dpCheckStructure reports every problem of the definition that does not
// depend on the IAM role, and the plan when there is none.
func dpCheckStructure(objects []dpObject) ([]dpIssue, *dpPlan) {
	var issues []dpIssue
	add := func(id, format string, args ...any) {
		message := fmt.Sprintf(format, args...)
		for i := range issues {
			if issues[i].ID == id {
				issues[i].Messages = append(issues[i].Messages, message)
				return
			}
		}
		issues = append(issues, dpIssue{ID: id, Messages: []string{message}})
	}
	if len(objects) == 0 {
		add("", "The pipeline definition has no objects.")
		return issues, nil
	}
	byID := map[string]dpObject{}
	for _, o := range objects {
		if _, dup := byID[o.ID]; dup {
			add(o.ID, "Object id %q is used more than once.", o.ID)
			continue
		}
		byID[o.ID] = o
	}
	plan := &dpPlan{}
	var nodes, activities []dpObject
	hasDefault := false
	for _, o := range objects {
		if len(o.ID) > dpMaxIdentifier || len(o.Name) > dpMaxIdentifier {
			add(o.ID, "An object id and name can be at most %d bytes.", dpMaxIdentifier)
		}
		if len(o.Fields) > dpMaxFields {
			add(o.ID, "An object can hold at most %d fields.", dpMaxFields)
		}
		if dpObjectJSONBytes(o) > dpMaxObjectBytes {
			add(o.ID, "An object can hold at most %d UTF-8 bytes.", dpMaxObjectBytes)
		}
		seen := map[string]bool{}
		for _, f := range o.Fields {
			if seen[f.Key] {
				add(o.ID, "Field %q is set more than once; this simulator accepts one value per field.", f.Key)
			}
			seen[f.Key] = true
		}
		get := func(key string) (dpField, bool) {
			for _, f := range o.Fields {
				if f.Key == key {
					return f, true
				}
			}
			return dpField{}, false
		}
		str := func(key string) (string, bool) {
			f, ok := get(key)
			if !ok {
				return "", false
			}
			if f.String == nil {
				add(o.ID, "Field %q must be a string value, not a reference.", key)
				return "", false
			}
			return *f.String, true
		}
		allow := func(keys ...string) {
			for _, f := range o.Fields {
				known := false
				for _, k := range keys {
					known = known || f.Key == k
				}
				if !known {
					add(o.ID, "Field %q is not supported on this object by the local simulator.", f.Key)
				}
			}
		}
		parent := func() {
			if f, ok := get("parent"); ok && (f.Ref == nil || *f.Ref != dpDefaultObjectID) {
				add(o.ID, "Field \"parent\" must be a reference to the %s object.", dpDefaultObjectID)
			}
		}
		if o.ID == dpDefaultObjectID {
			hasDefault = true
			if o.Name != dpDefaultObjectID {
				add(o.ID, "The %s object must be named %q.", dpDefaultObjectID, dpDefaultObjectID)
			}
			allow("scheduleType", "role")
			if v, ok := str("scheduleType"); !ok || v != "ondemand" {
				add(o.ID, "Field \"scheduleType\" must be the string \"ondemand\".")
			}
			if v, ok := str("role"); !ok {
				add(o.ID, "Field \"role\" must name a local IAM role.")
			} else {
				plan.Role = v
			}
			continue
		}
		typeName, ok := str("type")
		if !ok {
			add(o.ID, "Field \"type\" is required: only S3DataNode and CopyActivity objects are supported.")
			continue
		}
		switch typeName {
		case "S3DataNode":
			nodes = append(nodes, o)
			allow("type", "filePath", "s3EncryptionType", "compression", "parent")
			parent()
			if v, ok := str("s3EncryptionType"); !ok || v != "NONE" {
				add(o.ID, "Field \"s3EncryptionType\" must be the string \"NONE\": the local S3 does not encrypt.")
			}
			if v, ok := str("compression"); ok && v != "none" {
				add(o.ID, "Field \"compression\" can only be \"none\" or omitted.")
			}
			path, ok := str("filePath")
			match := dpS3Path.FindStringSubmatch(path)
			switch {
			case !ok:
				add(o.ID, "Field \"filePath\" is required.")
			case match == nil || strings.HasSuffix(match[2], "/") || len(match[2]) > dpMaxKeyBytes || !utf8.ValidString(match[2]):
				add(o.ID, "Field \"filePath\" must be s3://bucket/key naming one object.")
			}
		case "CopyActivity":
			activities = append(activities, o)
			allow("type", "input", "output", "workerGroup", "parent")
			parent()
			if v, ok := str("workerGroup"); !ok || v != dpWorkerGroup {
				add(o.ID, "Field \"workerGroup\" must be the string %q: the local worker serves only that group.", dpWorkerGroup)
			}
			for _, key := range []string{"input", "output"} {
				f, ok := get(key)
				switch {
				case !ok:
					add(o.ID, "Field %q is required.", key)
				case f.Ref == nil:
					add(o.ID, "Field %q must be a reference to an S3DataNode.", key)
				default:
					if target, found := byID[*f.Ref]; !found {
						add(o.ID, "Field %q refers to the unknown object %q.", key, *f.Ref)
					} else if kind, _ := dpType(target); kind != "S3DataNode" {
						add(o.ID, "Field %q must refer to an S3DataNode; %q is not one.", key, *f.Ref)
					}
				}
			}
		default:
			add(o.ID, "Object type %q is not supported: only S3DataNode and CopyActivity are.", typeName)
		}
	}
	if !hasDefault {
		add("", "The pipeline definition has no %s object.", dpDefaultObjectID)
	}
	if len(nodes) != 2 {
		add("", "The pipeline needs exactly two S3DataNode objects; it has %d.", len(nodes))
	}
	if len(activities) != 1 {
		add("", "The pipeline needs exactly one CopyActivity object; it has %d.", len(activities))
	}
	if len(issues) != 0 || len(activities) != 1 {
		return issues, nil
	}
	activity := activities[0]
	in, out := dpRef(activity, "input"), dpRef(activity, "output")
	switch {
	case in == out:
		add(activity.ID, "Fields \"input\" and \"output\" must refer to different S3DataNode objects.")
	default:
		for _, node := range nodes {
			if node.ID != in && node.ID != out {
				add(node.ID, "The S3DataNode is not referenced by the CopyActivity.")
			}
		}
	}
	if len(issues) != 0 {
		return issues, nil
	}
	input, output := dpFilePath(byID[in]), dpFilePath(byID[out])
	if input == output {
		add(activity.ID, "The input and output paths must differ.")
		return issues, nil
	}
	im, om := dpS3Path.FindStringSubmatch(input), dpS3Path.FindStringSubmatch(output)
	plan.Activity = activity.ID
	plan.InputBucket, plan.InputKey, plan.OutputBucket, plan.OutputKey = im[1], im[2], om[1], om[2]
	return nil, plan
}

func dpType(o dpObject) (string, bool) {
	for _, f := range o.Fields {
		if f.Key == "type" && f.String != nil {
			return *f.String, true
		}
	}
	return "", false
}

func dpRef(o dpObject, key string) string {
	for _, f := range o.Fields {
		if f.Key == key && f.Ref != nil {
			return *f.Ref
		}
	}
	return ""
}

func dpFilePath(o dpObject) string {
	for _, f := range o.Fields {
		if f.Key == "filePath" && f.String != nil {
			return *f.String
		}
	}
	return ""
}

// dpPlanOf rebuilds the plan of a stored valid definition.
func dpPlanOf(objects []dpObject) (*dpPlan, bool) {
	issues, plan := dpCheckStructure(objects)
	return plan, len(issues) == 0 && plan != nil
}
