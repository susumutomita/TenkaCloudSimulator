package catalog

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path"
	"slices"
	"sort"
	"strings"
)

// HealthOmics workflows and runs. A workflow records what the simulator can
// check of a definition: which file of the ZIP archive is the main one, the
// engine it is written for and the parameter template. There is no WDL,
// Nextflow or CWL engine, so nothing in the archive is parsed or run, and a
// run whose request is valid is stored as FAILED: with that reason, or with the
// documented one when HealthOmics couldn't assume its role.

const (
	omicsWorkflowKind = "workflow"
	omicsRunKind      = "run"
	omicsArchiveFiles = 1000 // simulator bound
	omicsRunStorage   = 1200 // "The default run storage capacity is 1200 GiB."
	// A run's failureReason is a name of the simulator: no reason of the user
	// guide's list says that the service has no engine.
	omicsNoEngine     = "SIMULATOR_HAS_NO_WORKFLOW_ENGINE"
	omicsNoEngineText = "The simulator has no WDL, Nextflow or CWL engine: no task of this run was started and no output was written."
	omicsWorkflowText = "The definition was not parsed or linted, and every run of it ends FAILED: the simulator has no WDL, Nextflow or CWL engine."
	omicsNoTemplate   = " No parameterTemplate was sent and none was derived from the definition, so a run can't have parameters."
)

// The engine of each definition file extension the user guide names.
var omicsEngines = map[string]string{".wdl": "WDL", ".nf": "NEXTFLOW", ".cwl": "CWL"}

// omicsPrivate refuses the Ready2Run workflows of AWS partners by the type
// member of a request; the simulator has none of them.
func omicsPrivate(member string) func(map[string]any) error {
	return func(input map[string]any) error {
		if input[member] == "READY2RUN" {
			return omicsInvalid("%s: the simulator has no Ready2Run workflows.", member)
		}
		return nil
	}
}

// omicsWorkflow checks a CreateWorkflow request and replaces the archive with
// what the simulator found in it. An archive in which no main definition file
// can be told makes a FAILED workflow with the message the user guide gives.
func omicsWorkflow(input map[string]any) error {
	if err := refuseMembers(input, "ValidationException", "the simulator does not serve this member.", "containerRegistryMap", "readmePath"); err != nil {
		return err
	}
	archive, ok := input["definitionZip"].([]byte)
	if !ok {
		return omicsInvalid("definitionZip is required: the simulator takes a workflow definition only from the request.")
	}
	if err := omicsStorage(input, input); err != nil {
		return err
	}
	engine, main, failure, err := omicsDefinition(archive, dataText(input["engine"]), dataText(input["main"]))
	if err != nil {
		return err
	}
	delete(input, "definitionZip")
	sum := sha256.Sum256(archive)
	input["digest"], input["status"], input["statusMessage"] = hex.EncodeToString(sum[:]), "FAILED", failure
	if failure == "" {
		input["engine"], input["main"], input["status"], input["statusMessage"] = engine, main, "ACTIVE", omicsWorkflowText
		if input["parameterTemplate"] == nil {
			input["statusMessage"] = omicsWorkflowText + omicsNoTemplate
		}
	}
	return omicsIdentity("CreateWorkflow", "requestId")(input)
}

// omicsStorage keeps a default storage capacity off a workflow whose default
// storage type is DYNAMIC: a request can't set one, and a change to DYNAMIC
// drops the one stored.
func omicsStorage(document, supplied map[string]any) error {
	if document["storageType"] != "DYNAMIC" {
		return nil
	}
	if supplied["storageCapacity"] != nil {
		return omicsInvalid("storageCapacity can't be set for a workflow whose storageType is DYNAMIC.")
	}
	delete(document, "storageCapacity")
	return nil
}

// omicsDefinition finds the main definition file by the rules of "Package and
// supply a HealthOmics workflow definition". Only the file list of the archive
// is read. failure is the status message of a workflow that can't be resolved:
// the two with "multiple" are in that guide, the other two are the simulator's.
func omicsDefinition(archive []byte, engine, main string) (foundEngine, foundMain, failure string, err error) {
	files, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return "", "", "", omicsInvalid("definitionZip is not a readable ZIP archive.")
	}
	if len(files.File) > omicsArchiveFiles {
		return "", "", "", omicsInvalid("definitionZip holds more than %d entries.", omicsArchiveFiles)
	}
	var found []string
	clean := func(name string) string { return strings.TrimPrefix(path.Clean("/"+name), "/") }
	depth := func(name string) int { return strings.Count(name, "/") }
	for _, file := range files.File {
		name := clean(file.Name)
		kind := omicsEngines[path.Ext(name)]
		if kind == "" || file.FileInfo().IsDir() || strings.HasPrefix(name, ".") || strings.Contains(name, "/.") {
			continue
		}
		if engine == "" && foundEngine != "" && foundEngine != kind {
			return "", "", "Zip file contains multiple workflow definition types", nil
		}
		if engine == "" || kind == strings.TrimSuffix(engine, "_LENIENT") {
			foundEngine = kind
			found = append(found, name)
		}
	}
	if len(found) == 0 {
		return "", "", "Zip file contains no usable workflow definition file", nil
	}
	if engine != "" {
		foundEngine = engine
	}
	if main != "" {
		if !slices.Contains(found, clean(main)) {
			return "", "", "Zip file does not contain the main definition file", nil
		}
		return foundEngine, main, "", nil
	}
	sort.SliceStable(found, func(i, j int) bool { return depth(found[i]) < depth(found[j]) })
	var top, named []string
	for _, name := range found {
		if depth(name) == depth(found[0]) {
			top = append(top, name)
			if strings.TrimSuffix(path.Base(name), path.Ext(name)) == "main" {
				named = append(named, name)
			}
		}
	}
	if len(top) > 1 {
		top = named
	}
	if len(top) != 1 {
		return "", "", "Zip file contains multiple top-level workflow definition files", nil
	}
	return foundEngine, top[0], "", nil
}

// ---- Runs ----

func omicsRun(input map[string]any) error {
	if err := refuseMembers(input, "ValidationException", "the simulator does not serve this member.", "runId", "workflowOwnerId", "workflowVersionName"); err != nil {
		return err
	}
	if err := omicsPrivate("workflowType")(input); err != nil {
		return err
	}
	if input["retentionMode"] == "REMOVE" {
		return omicsInvalid("retentionMode REMOVE is not supported: the simulator never removes a run by itself.")
	}
	if input["workflowId"] == nil {
		return omicsInvalid("workflowId is required.")
	}
	if err := omicsLocation("outputUri")(input); err != nil {
		return err
	}
	return omicsIdentity("StartRun", "requestId")(input)
}

// omicsRunTargets are the ARNs StartRun is authorized on: the run and what the
// request names, the resource types the service authorization reference lists.
func omicsRunTargets(q *request) []string {
	var arns []string
	for _, target := range [][2]string{{omicsRunKind, "id"}, {omicsWorkflowKind, "workflowId"}, {"runGroup", "runGroupId"}, {"runCache", "cacheId"}} {
		if id := dataText(q.input[target[1]]); id != "" {
			arns = append(arns, q.formatARN(q.b.spec.resource(target[0]), id, id, nil))
		}
	}
	return arns
}

// omicsRunRole records why the run failed when HealthOmics couldn't assume its
// role, which comes before the missing engine.
func omicsRunRole(q *request, tx *sql.Tx, run *row) error {
	role, err := q.omicsRole()
	if err != nil {
		return err
	}
	if q.e.cfg.OmicsRole == nil {
		return omicsInvalid("This simulator has no local IAM store attached.")
	}
	err = q.e.cfg.OmicsRole(q.ctx, tx, role)
	var problem *OmicsProblem
	if errors.As(err, &problem) {
		run.Document["failureReason"], run.Document["statusMessage"] = "ASSUME_ROLE_FAILED", problem.Message
		return nil
	}
	return err
}

// omicsRunReference checks a new run against the workflow it names and takes
// over the defaults of the workflow and the run cache.
func omicsRunReference(_, _ string, run map[string]any, target row) error {
	fallback := func(member string, values ...any) {
		for _, value := range values {
			if run[member] == nil && value != nil {
				run[member] = value
			}
		}
	}
	switch target.Kind {
	case "runCache":
		fallback("cacheBehavior", target.Document["cacheBehavior"])
	case omicsWorkflowKind:
		if target.Document["status"] != "ACTIVE" {
			return omicsConflict("A run can be started only from an ACTIVE workflow.")
		}
		if err := omicsParameters(run["parameters"], target.Document["parameterTemplate"]); err != nil {
			return err
		}
		run["digest"], run["workflowUuid"] = target.Document["digest"], target.Document["uuid"]
		fallback("accelerators", target.Document["accelerators"])
		fallback("storageType", target.Document["storageType"])
		if run["storageType"] == "DYNAMIC" {
			// The API reference: "the system ignores any value that you enter".
			delete(run, "storageCapacity")
		} else {
			fallback("storageCapacity", target.Document["storageCapacity"], int64(omicsRunStorage))
		}
	}
	return nil
}

// omicsParameters checks the names of the run parameters against the template.
func omicsParameters(given, declared any) error {
	template, _ := declared.(map[string]any)
	parameters, ok := given.(map[string]any)
	if given != nil && !ok {
		return omicsInvalid("parameters must be a JSON object.")
	}
	for _, name := range sortedKeys(parameters) {
		if _, ok := template[name]; !ok {
			return omicsInvalid("The parameter %s is not in the parameterTemplate of the workflow.", name)
		}
	}
	for _, name := range sortedKeys(template) {
		entry, _ := template[name].(map[string]any)
		if _, ok := parameters[name]; !ok && entry["optional"] != true {
			return omicsInvalid("The required parameter %s is missing.", name)
		}
	}
	return nil
}
