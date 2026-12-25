package functions

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

//go:embed guest.py
var guest []byte

// The module of the simulator in the package of an app.
const (
	guestFile    = "_tcsim_azure_functions.py"
	guestHandler = "_tcsim_azure_functions.handle"
)

// The bounds of a package follow those of the interpreter and leave room for
// guest.py. maxConfig is for one host.json or function.json.
const (
	maxPackage  = pythonruntime.MaxCodeBytes
	maxEntries  = 128
	maxModules  = 62
	maxExpanded = pythonruntime.MaxExpandedBytes - 32<<10
	maxConfig   = 32 << 10
	packages    = ".python_packages/lib/site-packages/"
	mainModule  = "function_app.py"
)

// invalid is a package, a setting or a host that Azure Functions could not
// start with here. Its text is for the owner of the app.
type invalid struct{ why string }

func (i *invalid) Error() string { return i.why }

func wrong(format string, args ...any) error { return &invalid{fmt.Sprintf(format, args...)} }

// bundle is a package that was read.
type bundle struct {
	code      []byte // a ZIP of its Python files
	host      host
	functions []*function // of function.json files; nil when function_app.py declares them
}

// host has what the simulator follows of a host.json.
type host struct {
	Prefix  string   // before the route of an HTTP function
	Seconds int      // the time limit of a run, 0 for that of the simulator
	Only    []string // the functions to load, or none for all
	Hidden  int      // seconds until a failed queue message is tried again
	Tries   int      // of a queue message
	Plain   bool     // queue messages are not base64
}

// ignored are files that a deployment tool can leave in a package and that
// no function reads.
var ignored = map[string]bool{".funcignore": true, ".gitignore": true}

// open reads a deployment package.
func open(data []byte) (*bundle, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, wrong("The package is not a readable ZIP file.")
	}
	files, left := map[string][]byte{}, int64(maxExpanded)
	for _, entry := range z.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		name := entry.Name
		top, _, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(name, packages), ".py"), "/")
		base := path.Base(name)
		config := name == "host.json" || base == "function.json" && strings.Count(name, "/") == 1
		switch _, again := files[name]; {
		case len(name) > 512 || !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") || !entry.Mode().IsRegular() || again:
			return nil, wrong("The package has a file that is not a regular one with a safe path of its own: %.200q.", name)
		case len(files) == maxEntries:
			return nil, wrong("The package has more than %d files.", maxEntries)
		case ignored[name]:
			continue
		case base == "local.settings.json":
			return nil, wrong("The package has local.settings.json. That file is for one computer and can hold secrets. Leave it out, and set the app settings through Azure Resource Manager.")
		case strings.HasPrefix(top, "_tcsim") || top == "azure" || top == "__app__":
			return nil, wrong("The package has a module %.200q. The simulator provides azure.functions, and no other part of the Azure SDK works without a network. Leave it out.", top)
		case !config && !strings.HasSuffix(name, ".py") && !pythonruntime.PackageMetadata(name):
			return nil, wrong("The package has the file %.200q. The simulator takes only Python files, host.json, function.json and requirements.txt.", name)
		}
		content, err := entry.Open()
		if err != nil {
			return nil, wrong("The package is not a readable ZIP file.")
		}
		limit := left
		if config {
			limit = min(left, maxConfig)
		}
		read, err := io.ReadAll(io.LimitReader(content, limit+1))
		_ = content.Close()
		if err != nil {
			return nil, wrong("The package is not a readable ZIP file.")
		}
		if left -= int64(len(read)); int64(len(read)) > limit {
			return nil, wrong("The files of the package are larger than the limits of the simulator: %d bytes together, and %d bytes for one JSON file.", maxExpanded, maxConfig)
		}
		files[name] = read
	}
	if files["host.json"] == nil {
		return nil, wrong("The package has no host.json at its root. Put the content of the project folder into the ZIP file, not the folder itself.")
	}
	b := &bundle{}
	if b.host, err = readHost(files["host.json"]); err != nil {
		return nil, err
	}
	if err := checkRequirements(files); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		directory, file, _ := strings.Cut(name, "/")
		if file != "function.json" {
			continue
		}
		f, err := readFunction(directory, files[name], files)
		if err != nil {
			return nil, err
		}
		b.functions = append(b.functions, f)
	}
	switch declared := files[mainModule] != nil; {
	case declared && len(b.functions) > 0:
		return nil, wrong("The package has %s and function.json files. Azure Functions does not load both.", mainModule)
	case !declared && len(b.functions) == 0:
		return nil, wrong("The package has no function: there is no %s and no function.json in a folder of the root.", mainModule)
	}
	b.code, err = pack(files)
	return b, err
}

// pack returns the Python files, and tries whether they fit into the
// interpreter together with guest.py.
func pack(files map[string][]byte) ([]byte, error) {
	var packed bytes.Buffer
	z, modules := zip.NewWriter(&packed), 0
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasSuffix(name, ".py") {
			continue
		}
		if modules++; modules > maxModules {
			return nil, wrong("The package has more than %d Python files.", maxModules)
		}
		f, err := z.Create(name)
		if err == nil {
			_, err = f.Write(files[name])
		}
		if err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	if _, err := runnable(packed.Bytes()); err != nil {
		return nil, wrong("The package does not fit into the interpreter of the simulator: %v.", err)
	}
	return packed.Bytes(), nil
}

// runnable adds guest.py to the Python files of a package.
func runnable(code []byte) ([]byte, error) {
	return pythonruntime.WithModule(code, guestFile, guest, guestHandler)
}

var requirement = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)\s*(\[[^\]]*\]\s*)?([<>=!~;].*)?$`)

// checkRequirements refuses a package that nobody would install. What the
// package brings along counts.
func checkRequirements(files map[string][]byte) error {
	for line := range strings.Lines(string(files["requirements.txt"])) {
		line, _, _ = strings.Cut(line, "#")
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		name := ""
		if parts := requirement.FindStringSubmatch(line); parts != nil {
			name = strings.ToLower(strings.NewReplacer("-", "_", ".", "_").Replace(parts[1]))
		}
		brought := slices.ContainsFunc(slices.Collect(maps.Keys(files)), func(file string) bool {
			info, found := strings.CutPrefix(strings.ToLower(file), packages+name+"-")
			directory, _, _ := strings.Cut(info, "/")
			return found && strings.HasSuffix(directory, ".dist-info")
		})
		if name == "" || name != "azure_functions" && !brought {
			return wrong("requirements.txt: the simulator installs no packages, so it cannot serve %.200q. It provides a part of azure-functions. Put a package in pure Python into %s.", line, packages)
		}
	}
	return nil
}

// decode reads a JSON file of a package. Its error names the member that the
// simulator does not have.
func decode(name string, data []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	err := d.Decode(target)
	if err == nil {
		if _, end := d.Token(); end != io.EOF {
			err = errors.New("more than one value")
		}
	}
	if err != nil {
		return wrong("%s cannot be used by the simulator: %.200s.", name, strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

func readHost(data []byte) (host, error) {
	var file struct {
		Schema          string `json:"$schema"`
		Version         string
		FunctionTimeout string
		Functions       []string
		Logging         json.RawMessage // nothing collects logs besides those of the runs
		ExtensionBundle *struct{ ID, Version string }
		Extensions      struct {
			HTTP   struct{ RoutePrefix *string }
			Queues struct {
				MaxPollingInterval, VisibilityTimeout, MessageEncoding string
				BatchSize, NewBatchThreshold, MaxDequeueCount          *int
			}
		}
	}
	h := host{Prefix: "api", Tries: 5}
	if err := decode("host.json", data, &file); err != nil {
		return h, err
	}
	if file.Version != "2.0" {
		return h, wrong(`host.json must have "version": "2.0".`)
	}
	if file.ExtensionBundle != nil && file.ExtensionBundle.ID != "Microsoft.Azure.Functions.ExtensionBundle" {
		return h, wrong("host.json names an extension bundle that the simulator does not know.")
	}
	h.Only = file.Functions
	if file.FunctionTimeout != "" && file.FunctionTimeout != "-1" {
		limit, err := span(file.FunctionTimeout)
		if err != nil || limit < time.Second {
			return h, wrong("host.json: functionTimeout must be a time such as 00:05:00, of at least one second.")
		}
		h.Seconds = int(limit / time.Second)
	}
	if prefix := file.Extensions.HTTP.RoutePrefix; prefix != nil {
		h.Prefix = strings.Trim(*prefix, "/")
		if len(h.Prefix) > maxRoute || strings.ContainsAny(h.Prefix, "{}*?%") {
			return h, wrong("host.json: extensions.http.routePrefix must be a plain path.")
		}
	}
	queues := file.Extensions.Queues
	for name, value := range map[string]string{"maxPollingInterval": queues.MaxPollingInterval, "visibilityTimeout": queues.VisibilityTimeout} {
		if value == "" {
			continue
		}
		limit, err := span(value)
		if err != nil || limit > 7*24*time.Hour {
			return h, wrong("host.json: extensions.queues.%s must be a time such as 00:00:30, of at most seven days.", name)
		}
		if name == "visibilityTimeout" {
			h.Hidden = int(limit / time.Second)
		}
	}
	for name, limit := range map[string]struct {
		value     *int
		low, high int
	}{"batchSize": {queues.BatchSize, 1, 32}, "newBatchThreshold": {queues.NewBatchThreshold, 0, 1000}, "maxDequeueCount": {queues.MaxDequeueCount, 1, 1000}} {
		if limit.value != nil && (*limit.value < limit.low || *limit.value > limit.high) {
			return h, wrong("host.json: extensions.queues.%s must be from %d to %d.", name, limit.low, limit.high)
		}
	}
	if queues.MaxDequeueCount != nil {
		h.Tries = *queues.MaxDequeueCount
	}
	switch strings.ToLower(queues.MessageEncoding) {
	case "", "base64":
	case "none":
		h.Plain = true
	default:
		return h, wrong("host.json: extensions.queues.messageEncoding must be base64 or none.")
	}
	return h, nil
}

var spanForm = regexp.MustCompile(`^(?:(\d{1,4})\.)?(\d{1,2}):(\d{1,2}):(\d{1,2})(?:\.\d{1,7})?$`)

// span reads a time span of .NET, [d.]hh:mm:ss.
func span(text string) (time.Duration, error) {
	parts := spanForm.FindStringSubmatch(text)
	if parts == nil {
		return 0, errors.New("not a time span")
	}
	numbers := [4]int{}
	for i, part := range parts[1:] {
		for _, digit := range part {
			numbers[i] = numbers[i]*10 + int(digit-'0')
		}
	}
	if numbers[1] > 23 || numbers[2] > 59 || numbers[3] > 59 {
		return 0, errors.New("not a time span")
	}
	return time.Duration(((numbers[0]*24+numbers[1])*60+numbers[2])*60+numbers[3]) * time.Second, nil
}

// readFunction reads a function.json, the form of the first programming model.
func readFunction(name string, data []byte, files map[string][]byte) (*function, error) {
	at := name + "/function.json"
	var file struct {
		Schema     string `json:"$schema"`
		ScriptFile string
		EntryPoint string
		Disabled   bool
		Bindings   []map[string]any
	}
	if err := decode(at, data, &file); err != nil {
		return nil, err
	}
	if file.ScriptFile == "" {
		file.ScriptFile = "__init__.py"
	}
	if file.EntryPoint == "" {
		file.EntryPoint = "main"
	}
	script := path.Join(name, file.ScriptFile)
	if files[script] == nil || !strings.HasSuffix(script, ".py") {
		return nil, wrong("%s: the package has no script %.200q.", at, script)
	}
	module := strings.ReplaceAll(strings.TrimSuffix(strings.TrimSuffix(script, ".py"), "/__init__"), "/", ".")
	f := &function{Name: name, Module: module, Entry: file.EntryPoint, Script: script, Off: file.Disabled, Bindings: file.Bindings}
	return f, f.check()
}
