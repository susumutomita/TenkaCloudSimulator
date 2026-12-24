package catalog

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A run is a catalog row of kind "run" under its project. The simulator has
// no device, so a run waits as PENDING_DEVICE for dfRunWait and then ends as
// COMPLETED with result ERRORED: it never starts, has no job and reports no
// test, and no code path writes the result PASSED.
const (
	// "Device Farm starts the run as soon as devices are available, typically
	// within a few minutes." The length of the wait is a simulator choice.
	dfRunWait = 5 * time.Minute

	dfRunWaiting  = "Waiting for a device. The simulator has none, so no test will run."
	dfRunNoDevice = "The simulator has no device: the run never started and no test ran."
	dfRunStopped  = "Stopped by StopRun while waiting for a device: no test ran."
)

// dfRunGenerated is what a scheduled run reports: nothing has happened yet.
var dfRunGenerated = map[string]any{"created": "$now", "status": "PENDING_DEVICE", "result": "PENDING", "message": dfRunWaiting,
	"totalJobs": 0, "completedJobs": 0, "billingMethod": "METERED", "jobTimeoutMinutes": 150,
	"counters":      map[string]any{"total": 0, "passed": 0, "failed": 0, "warned": 0, "errored": 0, "stopped": 0, "skipped": 0},
	"deviceMinutes": map[string]any{"total": 0, "metered": 0, "unmetered": 0}}

// dfRunAt ends a run that no device took.
func dfRunAt(run map[string]any, now time.Time) {
	if end := gsTime(run, "created").Add(dfRunWait); run["status"] == "PENDING_DEVICE" && !now.Before(end) {
		run["status"], run["result"], run["message"], run["stopped"] = "COMPLETED", "ERRORED", dfRunNoDevice, end.Format(time.RFC3339Nano)
	}
}

func dfRunEnded(run map[string]any) bool { return run["status"] == "COMPLETED" }

// dfRunRequest checks what a ScheduleRun request says by itself.
func dfRunRequest(in map[string]any) error {
	test, _ := in["test"].(map[string]any)
	configuration, _ := in["configuration"].(map[string]any)
	kind := dataText(test["type"])
	web, fuzz := strings.HasPrefix(kind, "APPIUM_WEB_"), kind == "BUILTIN_FUZZ"
	switch {
	case (in["devicePoolArn"] == nil) == (in["deviceSelectionConfiguration"] == nil):
		return dfArgument("Exactly one of devicePoolArn and deviceSelectionConfiguration is required.")
	case web && in["appArn"] != nil:
		return dfArgument("A %s test opens a web site and takes no appArn.", kind)
	case !web && in["appArn"] == nil:
		return dfArgument("A %s test needs the appArn of an uploaded app.", kind)
	case fuzz && (test["testPackageArn"] != nil || test["filter"] != nil):
		return dfArgument("A BUILTIN_FUZZ test takes no testPackageArn and no filter.")
	case !fuzz && test["testPackageArn"] == nil:
		return dfArgument("A %s test needs a testPackageArn.", kind)
	case test["testSpecArn"] != nil && (fuzz || kind == "XCTEST"):
		return dfArgument("A %s test takes no testSpecArn.", kind)
	case configuration["networkProfileArn"] != nil:
		return dfArgument("networkProfileArn is reserved for internal use.")
	}
	if err := dfText("name", dataText(in["name"]), false); err != nil {
		return err
	}
	if _, _, err := dfFuzz(kind, test); err != nil {
		return err
	}
	for _, name := range refValues(configuration, "environmentVariables[].name") {
		if strings.HasPrefix(name, "DEVICEFARM_") {
			return dfArgument("Environment variable names that start with DEVICEFARM_ are reserved.")
		}
	}
	if minutes, ok := Number(lookupPath(in, "executionConfiguration.jobTimeoutMinutes")); ok && (minutes < 1 || minutes > 150) {
		return dfArgument("jobTimeoutMinutes must be between 1 and 150.")
	}
	return dfSelection(in["deviceSelectionConfiguration"])
}

// dfFuzz reads the documented parameters of a fuzz test: nil when absent.
func dfFuzz(kind string, test map[string]any) (events, seed any, err error) {
	parameters, _ := test["parameters"].(map[string]any)
	if kind != "BUILTIN_FUZZ" {
		return nil, nil, nil
	}
	number := func(name string, low, high int64) any {
		if parameters[name] == nil || err != nil {
			return nil
		}
		n, parsed := strconv.ParseInt(dataText(parameters[name]), 10, 32)
		if parsed != nil || n < low || n > high {
			err = dfArgument("The %s parameter must be a whole number between %d and %d.", name, low, high)
		}
		return n
	}
	number("throttle", 0, 1000)
	events, seed = number("event_count", 1, 10000), number("seed", 0, 1<<31-1)
	return events, seed, err
}

// dfSelection checks device filters by the operator rules that the
// DeviceSelectionConfiguration reference states.
func dfSelection(value any) error {
	selection, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	if n, _ := Number(selection["maxDevices"]); n < 1 {
		return dfArgument("maxDevices must be at least 1.")
	}
	filters, _ := selection["filters"].([]any)
	for _, item := range filters {
		filter, _ := item.(map[string]any)
		attribute, operator := dataText(filter["attribute"]), dataText(filter["operator"])
		values, _ := filter["values"].([]any)
		supported := attribute == "OS_VERSION"
		many := operator == "IN" || operator == "NOT_IN"
		switch {
		case operator == "EQUALS":
			supported = attribute != "INSTANCE_LABELS"
		case operator == "CONTAINS":
			supported = attribute == "INSTANCE_LABELS" || attribute == "MODEL"
		case many:
			supported = slices.Contains([]string{"ARN", "OS_VERSION", "MODEL", "MANUFACTURER", "INSTANCE_ARN"}, attribute)
		}
		if !supported {
			return dfArgument("The %s attribute does not support the %s operator in a device filter.", attribute, operator)
		}
		if len(values) == 0 || len(values) > 1 && !many {
			return dfArgument("The %s operator needs one value; only IN and NOT_IN take more.", operator)
		}
	}
	return nil
}

// dfSchedule resolves what the request names, in the transaction that stores
// the run, and writes the settings the run reports.
func dfSchedule(q *request, tx *sql.Tx, r *row) error {
	test, _ := q.input["test"].(map[string]any)
	configuration, _ := r.Document["configuration"].(map[string]any)
	kind := dataText(test["type"])
	apps := []string{"ANDROID_APP", "IOS_APP"}
	switch kind {
	case "BUILTIN_FUZZ", "INSTRUMENTATION":
		apps = apps[:1]
	case "XCTEST", "XCTEST_UI":
		apps = apps[1:]
	}
	// check requires a processed upload of this project of one of the types.
	check := func(path string, types ...string) (used string, err error) {
		for _, arn := range refValues(q.input, path) {
			upload, err := q.dfUpload(tx, arn)
			if err != nil {
				return "", err
			}
			used = dataText(upload.Document["type"])
			if upload.Parent != r.Parent || upload.Document["status"] != "SUCCEEDED" || !slices.Contains(types, used) {
				return "", dfArgument("%s must name a SUCCEEDED upload of this project of type %s; %s is %v, %v.", path, strings.Join(types, " or "), arn, upload.Document["type"], upload.Document["status"])
			}
		}
		return used, nil
	}
	app, err := check("appArn", apps...)
	if err != nil {
		return err
	}
	if app != "" {
		apps = []string{app}
		r.Document["platform"] = strings.TrimSuffix(app, "_APP")
	}
	for _, named := range []struct {
		path  string
		types []string
	}{{"test.testPackageArn", []string{kind + "_TEST_PACKAGE"}}, {"test.testSpecArn", []string{kind + "_TEST_SPEC"}},
		{"configuration.extraDataPackageArn", []string{"EXTERNAL_DATA"}}, {"configuration.auxiliaryApps[]", apps}} {
		if _, err := check(named.path, named.types...); err != nil {
			return err
		}
	}
	if arn := dataText(q.input["devicePoolArn"]); arn != "" {
		pool, err := q.dfPool(tx, arn)
		if err != nil {
			return err
		}
		if pool.Parent != r.Parent {
			return dfArgument("devicePoolArn must name a device pool of this project.")
		}
	}
	for _, arn := range refValues(q.input, "configuration.vpceConfigurationArns[]") {
		if _, err := q.dfFind(tx, "vpceConfiguration", "VPC endpoint configuration", arn); err != nil {
			return err
		}
	}
	if role := dataText(configuration["executionRoleArn"]); role != "" && !strings.HasPrefix(role, "arn:aws:iam::"+q.e.cfg.Account+":role/") {
		return dfArgument("executionRoleArn must name a role of this account.")
	}
	project, err := findBy(tx, r.Service, r.Region, "project", "", r.Parent, "id")
	if err != nil {
		return err
	}
	set := func(from map[string]any, members ...string) {
		for _, member := range members {
			if value := from[member]; value != nil {
				r.Document[member] = value
			}
		}
	}
	// The settings of the run supersede those of its project.
	events, seed, _ := dfFuzz(kind, test)
	set(map[string]any{"type": kind, "jobTimeoutMinutes": project.Document["defaultJobTimeoutMinutes"], "eventCount": events, "seed": seed}, "type", "jobTimeoutMinutes", "eventCount", "seed")
	set(project.Document, "vpcConfig", "executionRoleArn", "environmentVariables")
	set(configuration, "executionRoleArn", "environmentVariables", "billingMethod", "locale", "location", "radios", "deviceProxy", "customerArtifactPaths")
	set(test, "testSpecArn")
	if execution, ok := r.Document["executionConfiguration"].(map[string]any); ok {
		set(execution, "jobTimeoutMinutes", "skipAppResign")
	}
	if selection, ok := r.Document["deviceSelectionConfiguration"].(map[string]any); ok {
		r.Document["deviceSelectionResult"] = map[string]any{"filters": selection["filters"], "maxDevices": selection["maxDevices"], "matchedDevicesCount": 0}
	}
	return nil
}

// dfStoppable refuses StopRun once the run has ended, so an ended run keeps
// its result.
func dfStoppable(previous, _ map[string]any) error {
	if dfRunEnded(previous) {
		return dfArgument("The run already ended with result %v.", previous["result"])
	}
	return nil
}

func dfDeleteRun(_ *request, _ querier, run row) error {
	if !dfRunEnded(run.Document) {
		return dfArgument("An active run cannot be deleted; stop it first.")
	}
	return nil
}

func dfDeleteProject(q *request, tx querier, project row) error {
	runs, err := list(tx, project.Service, project.Region, "run", project.ID)
	if err != nil {
		return err
	}
	for _, run := range q.current(q.b.spec.resource("run"), runs) {
		if !dfRunEnded(run.Document) {
			return dfArgument("A project with an active run cannot be deleted; stop %s first.", run.ARN)
		}
	}
	return nil
}

// dfListJobs answers for a run that exists. A run has one job per device, and
// no device ever takes one.
func (q *request) dfListJobs() (map[string]any, error) {
	arn := dataText(q.input["arn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if _, err := q.dfFind(q.e.store.db, "run", "run", arn); err != nil {
		return nil, err
	}
	if q.input["nextToken"] != nil {
		return nil, dfArgument("The nextToken is not valid for this request.")
	}
	return map[string]any{"jobs": []any{}}, nil
}
