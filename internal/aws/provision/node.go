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
	nodeCryptoFile   = "nodejs/tenka-crypto.cjs" // nodeCompat loads it at the first use.
	nodePreload      = "--require=/opt/" + nodeCompatFile
	nodeOptions      = "NODE_OPTIONS"
	pythonCompatName = "tenka-python-compat"
	pythonCompatFile = "python/pkgutil.py"
	pythonPackage    = "tenka_python"
	maxLayers        = 5

	// EgressLayer is the Node.js layer for functions that send selected
	// requests through Tenka. It takes the place of NodeLayer.
	EgressLayer = "tenka-node-egress"
	// NodeLayer is the layer that CompatLayers names for Node.js.
	NodeLayer  = nodeCompatName
	streamFile = "nodejs/tenka-stream.cjs"
	webFile    = "nodejs/tenka-web-streams.cjs"
	fetchFile  = "nodejs/tenka-fetch.cjs"
	egressFile = "nodejs/tenka-egress.cjs"
	loadParts  = "require(\"./tenka-stream.cjs\");\nrequire(\"./tenka-web-streams.cjs\");\nrequire(\"./tenka-fetch.cjs\");\n"
	loadEgress = "require(\"./tenka-egress.cjs\");\n"

	// The classes of the module node:stream/web that webFile adds. A runtime
	// that has the module does not look for the files of a layer. The emulator
	// reads a layer with the rules of require, also for an import, and finds no
	// names in the file then. An ES module here would only break require.
	webClasses = "{ReadableStream, ReadableStreamDefaultReader, ReadableStreamDefaultController, CountQueuingStrategy, ByteLengthQueuingStrategy}"
)

//go:embed node_compat.cjs
var nodeCompat []byte

//go:embed node_crypto.cjs
var nodeCrypto []byte

//go:embed node_stream.cjs
var nodeStream []byte

//go:embed node_web_streams.cjs
var nodeWebStreams []byte

//go:embed node_fetch.cjs
var nodeFetch []byte

//go:embed node_egress.cjs
var nodeEgress []byte

type layerFile struct {
	path    string
	content []byte
}

// nodeFiles returns the files of both Node.js layers. The first one loads the
// others, and ends with the text of more.
func nodeFiles(more string) []layerFile {
	files := []layerFile{{nodeCompatFile, slices.Concat(nodeCompat, []byte(loadParts+more))}, {nodeCryptoFile, nodeCrypto}, {streamFile, nodeStream}, {webFile, nodeWebStreams}, {fetchFile, nodeFetch}}
	// The runtime has neither stream/web nor stream/consumers and looks for them,
	// under both names of stream, among the packages of the layers. Node.js never
	// does.
	for _, name := range []string{"node:stream", "stream"} {
		folder := "nodejs/node_modules/" + name
		files = append(files,
			layerFile{folder + "/package.json", []byte(`{"exports":{"./web":"./web.cjs","./consumers":"./consumers.cjs"}}`)},
			layerFile{folder + "/web.cjs", []byte("const " + webClasses + " = globalThis;\nmodule.exports = " + webClasses + ";\n")},
			layerFile{folder + "/consumers.cjs", []byte("module.exports = require(\"../../tenka-stream.cjs\").consumers;\n")})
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
		files = nodeFiles("")
	case EgressLayer:
		files = append(nodeFiles(loadEgress), layerFile{egressFile, nodeEgress})
	case pythonCompatName:
		files = []layerFile{{pythonCompatFile, pythonCompat}, {"python/" + pythonPackage + "/__init__.py", pythonRuntime}}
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
// Python finds pkgutil by name, because layers precede the standard library. The
// handler names the package that is loaded before the module of the function.
func loadCompat(properties map[string]any, layer string) bool {
	if !takesCompat(properties) {
		return false
	}
	layers, _ := properties["Layers"].([]any)
	properties["Layers"] = append(layers, layer)
	if compatLayer(properties) == pythonCompatName {
		if handler, ok := properties["Handler"].(string); ok && handler != "" {
			properties["Handler"] = pythonPackage + "/" + handler
		}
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
