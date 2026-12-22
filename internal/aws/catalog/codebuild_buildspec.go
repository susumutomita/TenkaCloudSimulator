package catalog

import (
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The CodeBuild build fixture. A build starts no container and no shell: the
// simulator itself interprets an inline buildspec that uses only the three
// commands below, whose whole effect is an exit status or elapsed time.
// Everything else in a buildspec is refused when the build is started.

// Simulator limits of the fixture. None of them is an AWS quota.
const (
	// cbMaxBuildspec bounds the inline buildspec, in bytes.
	cbMaxBuildspec = 16 << 10
	// cbMaxCommands bounds the commands of one buildspec phase.
	cbMaxCommands = 100
)

// cbBuildspecPhases are the buildspec phase names in the order CodeBuild runs
// them, and cbPhaseTypes the BuildPhaseType each one is reported as.
var (
	cbBuildspecPhases = [4]string{"install", "pre_build", "build", "post_build"}
	cbPhaseTypes      = [4]string{"INSTALL", "PRE_BUILD", "BUILD", "POST_BUILD"}
	// cbSleep is `sleep` with whole seconds of at most six digits.
	cbSleep = regexp.MustCompile(`^sleep ([0-9]{1,6})$`)
)

// cbPhase is what one buildspec phase does: it takes Seconds of the engine
// clock and then succeeds, or fails on the command named by Failed.
type cbPhase struct {
	Seconds     int64  `json:"seconds"`
	Failed      string `json:"failed,omitempty"`
	SourceError string `json:"sourceError,omitempty"`
}

// cbPlan is the stored outcome of interpreting a buildspec, one entry per
// buildspec phase in running order.
type cbPlan [4]cbPhase

// cbParseBuildspec interprets an inline buildspec. Any key, value or command
// outside the fixture is an error that names it.
func cbParseBuildspec(text string) (cbPlan, error) {
	return cbSourceBuildspec(text, nil)
}
func cbSourceBuildspec(text string, files cbSourceFiles) (cbPlan, error) {
	var plan cbPlan
	if strings.TrimSpace(text) == "" {
		return plan, errors.New("a NO_SOURCE build needs an inline buildspec")
	}
	if len(text) > cbMaxBuildspec {
		return plan, errors.New("the inline buildspec is longer than the simulator limit of " + strconv.Itoa(cbMaxBuildspec) + " bytes")
	}
	// The project's buildspec is stored as given, so it is checked here, like
	// buildspecOverride: YAML reads some controls (U+0085) as white space.
	if cbControl(text, true) {
		return plan, errors.New("the buildspec must not contain control characters other than line breaks and tabs")
	}
	decoder := yaml.NewDecoder(strings.NewReader(text))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return plan, errors.New("the buildspec is not an inline YAML buildspec")
	}
	var second yaml.Node
	if err := decoder.Decode(&second); !errors.Is(err, io.EOF) {
		return plan, errors.New("the buildspec must be one YAML document")
	}
	root := document.Content[0]
	keys, err := cbMapping(root, "the buildspec")
	if err != nil {
		return plan, err
	}
	sawVersion, sawPhases := false, false
	for i, key := range keys {
		value := root.Content[2*i+1]
		switch key {
		case "version":
			if value.Kind != yaml.ScalarNode || value.Value != "0.2" {
				return plan, errors.New("the buildspec version must be 0.2")
			}
			sawVersion = true
		case "phases":
			if plan, err = cbParsePhases(value, files); err != nil {
				return plan, err
			}
			sawPhases = true
		default:
			return plan, errors.New("the buildspec key " + strconv.Quote(key) + " is not run by the simulator")
		}
	}
	if !sawVersion || !sawPhases {
		return plan, errors.New("the buildspec needs version and phases")
	}
	return plan, nil
}

// cbMapping returns the keys of a plain mapping without aliases, anchors or
// repeated keys.
func cbMapping(node *yaml.Node, what string) ([]string, error) {
	if node.Kind != yaml.MappingNode || node.Anchor != "" {
		return nil, errors.New(what + " must be a plain YAML mapping")
	}
	keys := make([]string, 0, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Kind != yaml.ScalarNode || key.Anchor != "" {
			return nil, errors.New(what + " must have plain scalar keys")
		}
		for _, seen := range keys {
			if seen == key.Value {
				return nil, errors.New(what + " repeats the key " + strconv.Quote(key.Value))
			}
		}
		keys = append(keys, key.Value)
	}
	return keys, nil
}

func cbParsePhases(node *yaml.Node, files cbSourceFiles) (cbPlan, error) {
	var plan cbPlan
	names, err := cbMapping(node, "phases")
	if err != nil {
		return plan, err
	}
	// YAML mappings have no order. Select the runtime before interpreting
	// the commands of any phase, even if build appears before install.
	if files != nil {
		for i, name := range names {
			if name != "install" {
				continue
			}
			install := node.Content[2*i+1]
			keys, err := cbMapping(install, "phases/install")
			if err != nil {
				return plan, err
			}
			for j, key := range keys {
				if key == "runtime-versions" && install.Content[2*j+1].Kind == yaml.MappingNode {
					return plan, errBuildRuntime
				}
			}
		}
	}
	for i, name := range names {
		index := -1
		for j, known := range cbBuildspecPhases {
			if name == known {
				index = j
			}
		}
		if index < 0 {
			return plan, errors.New("the buildspec phase " + strconv.Quote(name) + " is not a build phase")
		}
		phase := node.Content[2*i+1]
		keys, err := cbMapping(phase, "phases/"+name)
		if err != nil {
			return plan, err
		}
		if len(keys) != 1 || keys[0] != "commands" {
			return plan, errors.New("phases/" + name + " may hold only commands in the simulator")
		}
		commands := phase.Content[1]
		if commands.Kind != yaml.SequenceNode || commands.Anchor != "" {
			return plan, errors.New("phases/" + name + "/commands must be a YAML sequence")
		}
		if len(commands.Content) > cbMaxCommands {
			return plan, errors.New("phases/" + name + "/commands holds more than the simulator limit of " + strconv.Itoa(cbMaxCommands) + " commands")
		}
		for _, command := range commands.Content {
			if command.Kind != yaml.ScalarNode || command.Anchor != "" {
				return plan, errors.New("phases/" + name + "/commands must hold plain scalars")
			}
			seconds, failed, err := files.command(command.Value)
			if err != nil {
				return plan, err
			}
			// Validate skipped commands too, without adding their duration.
			if plan[index].Failed != "" {
				continue
			}
			plan[index].Seconds += seconds
			if failed {
				plan[index].Failed = strings.Trim(command.Value, " ")
			}
		}
	}
	return plan, nil
}

// cbCommand interprets one command: the seconds it takes and whether it
// exits with a status other than zero.
func cbCommand(text string) (int64, bool, error) {
	// Only ASCII spaces around a command are dropped; any other white space
	// (a tab, a no-break space) leaves a command the simulator does not run.
	command := strings.Trim(text, " ")
	switch {
	case command == "true":
		return 0, false, nil
	case command == "false":
		return 0, true, nil
	}
	if m := cbSleep.FindStringSubmatch(command); m != nil {
		seconds, _ := strconv.ParseInt(m[1], 10, 64)
		return seconds, false, nil
	}
	return 0, false, errors.New("the simulator runs only the commands true, false and sleep <whole seconds up to 999999>, not " + strconv.Quote(command))
}

// cbPhaseView is one reported build phase at a point in time.
type cbPhaseView struct {
	kind, status string
	start, end   int64
	// failed is the command that failed the phase.
	failed string
	// code and message are the reported context of a container build's phase.
	code, message string
}

// cbView is a build as it reads at one instant of the engine clock.
type cbView struct {
	status   string
	complete bool
	// end is when the build ended; meaningful only when complete.
	end     int64
	current string
	// phases are the phases that ended, then the one in progress if any.
	phases []cbPhaseView
}

// cbNaturalEnd is when the build ends unless it is stopped: the end of its
// last phase, or the build timeout when that comes first.
func cbNaturalEnd(start int64, plan cbPlan, timeoutMinutes int64) int64 {
	schedule, _ := cbSchedule(start, plan)
	end := schedule[len(schedule)-1].end
	if deadline := start + timeoutMinutes*60000; end > deadline {
		return deadline
	}
	return end
}

// cbSchedule lays the phases out as they run when nothing interrupts them,
// following the "Build phase transitions" diagram of the user guide: a failed
// INSTALL or PRE_BUILD ends the buildspec phases, a failed BUILD still runs
// POST_BUILD.
func cbSchedule(start int64, plan cbPlan) ([]cbPhaseView, bool) {
	schedule := []cbPhaseView{{kind: "SUBMITTED", status: "SUCCEEDED", start: start, end: start}}
	at, failed := start, false
	for i, phase := range plan {
		view := cbPhaseView{kind: cbPhaseTypes[i], status: "SUCCEEDED", start: at, end: at + phase.Seconds*1000, failed: phase.Failed}
		if phase.Failed != "" {
			view.status, failed = "FAILED", true
		}
		schedule = append(schedule, view)
		at = view.end
		if phase.Failed != "" && i < 2 {
			break
		}
	}
	return schedule, failed
}

// cbTimeline evaluates a build at now. stop is the time StopBuild was
// accepted, or a negative number.
func cbTimeline(start int64, plan cbPlan, timeoutMinutes, stop, now int64) cbView {
	// A build never reads earlier than its own start: an engine clock that
	// stepped back behind it sees the build as it was when it started, so a
	// build that ended at its start (it takes no time) stays ended.
	now = max(now, start)
	schedule, failed := cbSchedule(start, plan)
	end, cut := schedule[len(schedule)-1].end, ""
	if deadline := start + timeoutMinutes*60000; end > deadline {
		end, cut = deadline, "TIMED_OUT"
	}
	if stop >= 0 && stop < end {
		end, cut = stop, "STOPPED"
	}
	if cut == "STOPPED" {
		// A recorded stop is final: an engine clock that stepped back
		// behind the stop still reads the build as stopped.
		now = max(now, stop)
	}
	view := cbView{complete: now >= end, end: end, status: "IN_PROGRESS", current: "COMPLETED"}
	limit := min(now, end)
	for _, phase := range schedule {
		if phase.end <= limit {
			view.phases = append(view.phases, phase)
			continue
		}
		// The first phase still running at limit: in progress, or the one
		// the stop or the timeout interrupted.
		phase.failed = ""
		if view.complete {
			phase.status, phase.end = cut, end
		} else {
			phase.status, view.current = "IN_PROGRESS", phase.kind
		}
		view.phases = append(view.phases, phase)
		break
	}
	if view.complete {
		switch {
		case cut != "":
			view.status = cut
		case failed:
			view.status = "FAILED"
		default:
			view.status = "SUCCEEDED"
		}
	}
	return view
}
