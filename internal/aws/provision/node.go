package provision

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"errors"
	"strings"
)

// The emulator runs Node.js functions in a runtime that lacks some of the
// Node.js APIs. A layer adds them before the function's own code loads.
const (
	NodeCompatName = "tenka-node-compat"
	nodeCompatFile = "nodejs/tenka-compat.cjs"
	nodePreload    = "--require=/opt/" + nodeCompatFile
	nodeOptions    = "NODE_OPTIONS"
	maxLayers      = 5
)

//go:embed node_compat.cjs
var nodeCompat []byte

// NodeCompat returns the layer archive. Its bytes depend only on this version
// of the simulator.
func NodeCompat() ([]byte, error) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.CreateHeader(&zip.FileHeader{Name: nodeCompatFile, Method: zip.Deflate})
	if err != nil {
		return nil, err
	}
	_, err = file.Write(nodeCompat)
	if err = errors.Join(err, writer.Close()); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

func nodeRuntime(properties map[string]any) bool {
	runtime, _ := properties["Runtime"].(string)
	return strings.HasPrefix(runtime, "nodejs")
}

// NodeFunctions reports a function that loads NodeCompat.
func (t *Template) NodeFunctions(selected []string) bool {
	found := false
	_ = t.each(selected, func(_, kind string, _, properties map[string]any) error {
		found = found || kind == functionType && nodeRuntime(properties)
		return nil
	})
	return found
}

// loadCompat adds the layer and the option that loads its file. It leaves a
// function whose layers or environment a template function computes.
func loadCompat(properties map[string]any, layer string) bool {
	layers, ok := properties["Layers"].([]any)
	if !ok && properties["Layers"] != nil || len(layers) >= maxLayers {
		return false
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
