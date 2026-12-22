package provision

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"errors"
	"maps"
	"slices"
	"strings"
)

// The runtimes of the emulator lack parts of the Node.js and Python runtimes of
// AWS Lambda. A layer for each language adds them.
const (
	nodeCompatName   = "tenka-node-compat"
	nodeCompatFile   = "nodejs/tenka-compat.cjs"
	nodePreload      = "--require=/opt/" + nodeCompatFile
	nodeOptions      = "NODE_OPTIONS"
	pythonCompatName = "tenka-python-compat"
	pythonCompatFile = "python/pkgutil.py"
	maxLayers        = 5
)

//go:embed node_compat.cjs
var nodeCompat []byte

// CompatLayer returns the archive of a layer that CompatLayers names, or nil
// for another name. Its bytes depend only on this version of the simulator.
func CompatLayer(name string) ([]byte, error) {
	path, content := nodeCompatFile, nodeCompat
	switch name {
	case nodeCompatName:
	case pythonCompatName:
		path, content = pythonCompatFile, pythonCompat
	default:
		return nil, nil
	}
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.CreateHeader(&zip.FileHeader{Name: path, Method: zip.Deflate})
	if err != nil {
		return nil, err
	}
	_, err = file.Write(content)
	if err = errors.Join(err, writer.Close()); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

// compatLayer names the layer that a function's runtime needs, or "".
func compatLayer(properties map[string]any) string {
	switch runtime, _ := properties["Runtime"].(string); {
	case strings.HasPrefix(runtime, "nodejs"):
		return nodeCompatName
	case strings.HasPrefix(runtime, "python"):
		return pythonCompatName
	}
	return ""
}

// CompatLayers names the layers that the functions of the template need.
func (t *Template) CompatLayers(selected []string) []string {
	found := map[string]bool{}
	_ = t.each(selected, func(_, kind string, _, properties map[string]any) error {
		if name := compatLayer(properties); kind == functionType && name != "" {
			found[name] = true
		}
		return nil
	})
	return slices.Sorted(maps.Keys(found))
}

// loadCompat adds the layer, and for Node.js the option that loads its file.
// Python finds its module by name, because layers precede the standard library.
// It leaves a function whose layers or environment a template function computes.
func loadCompat(properties map[string]any, layer string) bool {
	layers, ok := properties["Layers"].([]any)
	if !ok && properties["Layers"] != nil || len(layers) >= maxLayers {
		return false
	}
	if compatLayer(properties) == pythonCompatName {
		properties["Layers"] = append(layers, layer)
		return true
	}
	if properties["Environment"] == nil {
		properties["Environment"] = map[string]any{}
	}
	environment := fields(properties["Environment"])
	if environment != nil && environment["Variables"] == nil && !computed(environment) {
		environment["Variables"] = map[string]any{}
	}
	variables := fields(environment["Variables"])
	if variables == nil || computed(variables) {
		return false
	}
	if own := variables[nodeOptions]; own == nil {
		variables[nodeOptions] = nodePreload
	} else {
		variables[nodeOptions] = map[string]any{"Fn::Join": []any{" ", []any{nodePreload, own}}}
	}
	properties["Layers"] = append(layers, layer)
	return true
}
