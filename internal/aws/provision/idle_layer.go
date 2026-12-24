package provision

import (
	"maps"
	"reflect"
	"slices"
	"strings"
)

const layerType = "AWS::Lambda::LayerVersion"

// lighten takes the layers from the functions of bucket deployments. Tenka does
// the work of such a function, so nobody starts it. AWS CDK gives it a layer
// with the AWS CLI, and one more version of this layer for every deployment of
// the stack. The emulator keeps the files of all of them in memory, unpacked for
// the function. The layer versions stay, with the small code of the function as
// their content. A function or a layer version that something else names stays as
// it is.
func (t *Template) lighten(functions []string) {
	taken := map[string][]any{}
	for _, function := range functions {
		properties := fields(fields(t.resources[function])["Properties"])
		if layers, ok := properties["Layers"].([]any); ok && !t.named(function, true) {
			taken[function] = layers
			delete(properties, "Layers")
		}
	}
	for _, function := range slices.Sorted(maps.Keys(taken)) {
		properties := fields(fields(t.resources[function])["Properties"])
		code := fields(properties["Code"])
		small := map[string]any{"S3Bucket": code["S3Bucket"], "S3Key": code["S3Key"]}
		if code["S3ObjectVersion"] != nil {
			small["S3ObjectVersion"] = code["S3ObjectVersion"]
		}
		var unused, kept []any
		for _, layer := range taken[function] {
			id, _ := fields(layer)["Ref"].(string)
			if len(fields(layer)) == 1 && fields(t.resources[id])["Type"] == layerType && !t.named(id, false) {
				unused = append(unused, fields(fields(t.resources[id])["Properties"])["Content"])
				continue
			}
			kept = append(kept, layer)
		}
		if len(kept) != 0 {
			properties["Layers"] = kept
		}
		if small["S3Bucket"] == nil || small["S3Key"] == nil {
			continue
		}
		_ = t.each([]string{layerType}, func(id, _ string, _, layer map[string]any) error {
			// Somebody can use a layer version by the name that the template gives it.
			if layer["LayerName"] == nil && slices.ContainsFunc(unused, func(content any) bool { return reflect.DeepEqual(content, layer["Content"]) }) && !t.named(id, false) {
				layer["Content"] = maps.Clone(small)
			}
			return nil
		})
	}
}

// named reports whether a part of the template can use this resource. The
// record that Tenka adds to a deployment does not count if recorded is true.
func (t *Template) named(id string, recorded bool) bool {
	var found func(value any) bool
	found = func(value any) bool {
		switch v := value.(type) {
		case string:
			return strings.Contains(v, "${"+id+"}") || strings.Contains(v, "${"+id+".")
		case []any:
			return slices.ContainsFunc(v, found)
		case map[string]any:
			if name, _ := attributeOf(v); name == id || v["Ref"] == id {
				return true
			}
			for key, item := range v {
				if (!recorded || key != "TenkaFunction") && found(item) {
					return true
				}
			}
		}
		return false
	}
	return found(t.document)
}
