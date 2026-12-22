package provision

import (
	"archive/zip"
	"bytes"
	_ "embed"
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

	// EgressLayer is the Node.js layer for functions that send selected
	// requests through Tenka. It takes the place of NodeLayer.
	EgressLayer = "tenka-node-egress"
	// NodeLayer is the layer that CompatLayers names for Node.js.
	NodeLayer  = nodeCompatName
	egressFile = "nodejs/tenka-egress.cjs"
	loadEgress = "require(\"./tenka-egress.cjs\");\n"
	streamFile = "nodejs/tenka-stream.cjs"
	loadStream = "require(\"./tenka-stream.cjs\");\n"
)

//go:embed node_compat.cjs
var nodeCompat []byte

//go:embed node_egress.cjs
var nodeEgress []byte

//go:embed node_stream.cjs
var nodeStream []byte

type layerFile struct {
	path    string
	content []byte
}

// nodeLayer returns the files of a Node.js layer. NODE_OPTIONS loads the first
// one, which loads the others.
func nodeLayer(load string) []layerFile {
	files := []layerFile{{nodeCompatFile, slices.Concat(nodeCompat, []byte(loadStream+load))}, {streamFile, nodeStream}}
	// The runtime has no module stream/consumers and looks for it, under both of
	// its names, among the packages of the layers. Node.js never does.
	for _, name := range []string{"stream", "node:stream"} {
		folder := "nodejs/node_modules/" + name + "/"
		files = append(files,
			layerFile{folder + "package.json", []byte(`{"exports":{"./consumers":{"import":"./consumers.mjs","require":"./consumers.cjs"}}}` + "\n")},
			layerFile{folder + "consumers.cjs", []byte("module.exports = require(\"../../tenka-stream.cjs\").consumers;\n")},
			layerFile{folder + "consumers.mjs", []byte("import consumers from \"./consumers.cjs\";\nexport default consumers;\nexport const {arrayBuffer, blob, buffer, bytes, json, text} = consumers;\n")})
	}
	return files
}

// CompatLayer returns the archive of EgressLayer or of a layer that
// CompatLayers names, or nil for another name. Its bytes depend only on this
// version of the simulator.
func CompatLayer(name string) ([]byte, error) {
	var files []layerFile
	switch name {
	case nodeCompatName:
		files = nodeLayer("")
	case EgressLayer:
		files = append(nodeLayer(loadEgress), layerFile{egressFile, nodeEgress})
	case pythonCompatName:
		files = []layerFile{{pythonCompatFile, pythonCompat}}
	default:
		return nil, nil
	}
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, file := range files {
		entry, err := writer.CreateHeader(&zip.FileHeader{Name: file.path, Method: zip.Deflate})
		if err != nil {
			return nil, err
		}
		if _, err = entry.Write(file.content); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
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
		if name := compatLayer(properties); kind == functionType && name != "" && takesCompat(properties) {
			found[name] = true
		}
		return nil
	})
	return slices.Sorted(maps.Keys(found))
}

// takesCompat refuses a function that has no room for a layer, or whose layers
// or environment a template function computes.
func takesCompat(properties map[string]any) bool {
	layers, ok := properties["Layers"].([]any)
	if !ok && properties["Layers"] != nil || len(layers) >= maxLayers {
		return false
	}
	if compatLayer(properties) == pythonCompatName || properties["Environment"] == nil {
		return true
	}
	environment := fields(properties["Environment"])
	if environment == nil || computed(environment) {
		return false
	}
	variables := fields(environment["Variables"])
	return environment["Variables"] == nil || variables != nil && !computed(variables)
}

// loadCompat adds the layer, and for Node.js the option that loads its file.
// Python finds its module by name, because layers precede the standard library.
func loadCompat(properties map[string]any, layer string) bool {
	if !takesCompat(properties) {
		return false
	}
	layers, _ := properties["Layers"].([]any)
	properties["Layers"] = append(layers, layer)
	if compatLayer(properties) == pythonCompatName {
		return true
	}
	if properties["Environment"] == nil {
		properties["Environment"] = map[string]any{}
	}
	environment := fields(properties["Environment"])
	if environment["Variables"] == nil {
		environment["Variables"] = map[string]any{}
	}
	variables := fields(environment["Variables"])
	if own := variables[nodeOptions]; own == nil {
		variables[nodeOptions] = nodePreload
	} else {
		variables[nodeOptions] = map[string]any{"Fn::Join": []any{" ", []any{nodePreload, own}}}
	}
	return true
}
