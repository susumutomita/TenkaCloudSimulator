package catalog

import (
	"errors"
	"strings"
	"testing"
)

// dlYAMLStep is a valid step body for templates written in YAML.
const dlYAMLStep = "script: {actions: {onRun: {command: run}}}"

func dlCompileYAML(t *testing.T, text string, supplied map[string]any) (dlTemplate, map[string]dlValue, error) {
	t.Helper()
	root, err := dlParseTemplate(text, "YAML")
	if err != nil {
		return dlTemplate{}, nil, err
	}
	return dlCompile(root, supplied)
}

func TestDeadlineTemplateRulesRefuseEachViolation(t *testing.T) {
	head := "specificationVersion: jobtemplate-2023-09\nname: j\n"
	step := func(body string) string { return head + "steps:\n- name: S\n  " + dlYAMLStep + "\n" + body }
	cases := map[string]string{
		"empty":                    "  ",
		"not a mapping":            "- a\n- b\n",
		"bad yaml":                 "a: [",
		"schema not text":          head + "$schema: 1\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"empty job environments":   head + "jobEnvironments: []\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"empty job description":    head + "description: ''\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"long job description":     head + "description: " + strings.Repeat("d", 2049) + "\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"name not text":            "specificationVersion: jobtemplate-2023-09\nname: 5\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"multi-line name":          "specificationVersion: jobtemplate-2023-09\nname: \"a\\nb\"\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"steps not a list":         head + "steps: {}\n",
		"step not a mapping":       head + "steps: [x]\n",
		"unknown step member":      step("  timeout: 5\n"),
		"long step name":           head + "steps:\n- name: " + strings.Repeat("s", 65) + "\n  " + dlYAMLStep + "\n",
		"empty step description":   step("  description: ''\n"),
		"empty step environments":  step("  stepEnvironments: []\n"),
		"empty dependencies":       step("  dependencies: []\n"),
		"dependency shape":         step("  dependencies: [{dependsOn: T, extra: 1}]\n"),
		"dependency twice":         head + "steps:\n- name: T\n  " + dlYAMLStep + "\n- name: S\n  " + dlYAMLStep + "\n  dependencies: [{dependsOn: T}, {dependsOn: T}]\n",
		"host requirements list":   step("  hostRequirements: []\n"),
		"host requirement kind":    step("  hostRequirements: {other: []}\n"),
		"host requirement name":    step("  hostRequirements: {amounts: [{min: 1}]}\n"),
		"long host requirement":    step("  hostRequirements: {amounts: [{name: " + strings.Repeat("a", 101) + "}]}\n"),
		"attribute without values": step("  hostRequirements: {attributes: [{name: attr.x, anyOf: []}]}\n"),
		"attribute value":          step("  hostRequirements: {attributes: [{name: attr.x, anyOf: [1]}]}\n"),
		"amount member":            step("  hostRequirements: {amounts: [{name: amount.x, anyOf: [a]}]}\n"),
		"amount not a number":      step("  hostRequirements: {amounts: [{name: amount.x, max: many}]}\n"),
		"space not a mapping":      step("  parameterSpace: []\n"),
		"space member":             step("  parameterSpace: {other: 1}\n"),
		"no task parameters":       step("  parameterSpace: {taskParameterDefinitions: []}\n"),
		"too many task parameters": step("  parameterSpace: {taskParameterDefinitions: [" + strings.Repeat("{name: P, type: INT, range: [1]},", 16) + "{name: Q, type: INT, range: [1]}]}\n"),
		"task parameter twice":     step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: INT, range: [1]}, {name: P, type: INT, range: [2]}]}\n"),
		"task parameter shape":     step("  parameterSpace: {taskParameterDefinitions: [x]}\n"),
		"task parameter member":    step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: INT, range: [1], unit: s}]}\n"),
		"task parameter name":      step("  parameterSpace: {taskParameterDefinitions: [{name: 1P, type: INT, range: [1]}]}\n"),
		"task parameter type":      step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: BOOL, range: [1]}]}\n"),
		"no range":                 step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: INT}]}\n"),
		"empty range list":         step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: INT, range: []}]}\n"),
		"range list value":         step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: INT, range: [1.5]}]}\n"),
		"range list mapping":       step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: STRING, range: [{a: 1}]}]}\n"),
		"same float":               step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: FLOAT, range: [1, '1.0']}]}\n"),
		"signed zero":              step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: FLOAT, range: ['-0', 0]}]}\n"),
		"same resolved value":      head + "parameterDefinitions: [{name: X, type: STRING, default: hello}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n  parameterSpace: {taskParameterDefinitions: [{name: P, type: STRING, range: [hello, '{{Param.X}}']}]}\n",
		"float range":              step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: FLOAT, range: [x]}]}\n"),
		"empty string value":       step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: STRING, range: ['']}]}\n"),
		"range expression ref":     step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: INT, range: '{{Param.X}}'}]}\n"),
		"list value ref":           step("  parameterSpace: {taskParameterDefinitions: [{name: P, type: STRING, range: ['{{Param.X}}']}]}\n"),
		"parameters not a list":    head + "parameterDefinitions: {}\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"parameter shape":          head + "parameterDefinitions: [x]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"parameter twice":          head + "parameterDefinitions: [{name: P, type: INT, default: 1}, {name: P, type: INT, default: 2}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"parameter member":         head + "parameterDefinitions: [{name: P, type: INT, default: 1, step: 2}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"bad default":              head + "parameterDefinitions: [{name: P, type: INT, default: x}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"default below minimum":    head + "parameterDefinitions: [{name: P, type: INT, default: 0, minValue: 1}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"minValue not a number":    head + "parameterDefinitions: [{name: P, type: INT, default: 1, minValue: x}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"NaN bound":                head + "parameterDefinitions: [{name: P, type: FLOAT, default: 1, minValue: 'NaN'}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"infinite bound":           head + "parameterDefinitions: [{name: P, type: FLOAT, default: 1, maxValue: '+Inf'}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"minLength not a number":   head + "parameterDefinitions: [{name: P, type: STRING, default: a, minLength: x}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"empty allowedValues":      head + "parameterDefinitions: [{name: P, type: STRING, default: a, allowedValues: []}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
		"long default":             head + "parameterDefinitions: [{name: P, type: STRING, default: " + strings.Repeat("v", 1025) + "}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n",
	}
	for name, text := range cases {
		if _, _, err := dlCompileYAML(t, text, nil); err == nil {
			t.Errorf("%s: accepted", name)
		} else if f := (*fault)(nil); !errors.As(err, &f) || f.kind != "validation" {
			t.Errorf("%s: %v is not a validation fault", name, err)
		}
	}
	if _, err := dlParseTemplate("{}", "XML"); err == nil {
		t.Fatal("an unknown templateType was accepted")
	}
	// Supplied values: a mapping with one member of the defined type.
	valid := head + "parameterDefinitions: [{name: P, type: STRING, default: a}]\nsteps:\n- name: S\n  " + dlYAMLStep + "\n"
	for name, supplied := range map[string]any{
		"not a mapping": "x",
		"NUL":           map[string]any{"string": "a\x00b"},
	} {
		if _, _, err := dlCompileYAML(t, valid, map[string]any{"P": supplied}); err == nil {
			t.Errorf("supplied %s accepted", name)
		}
	}
}

func TestDeadlineTemplateAcceptsEveryDocumentedForm(t *testing.T) {
	text := `$schema: https://example.invalid/schema.json
specificationVersion: jobtemplate-2023-09
name: Bake
description: lighting bake
jobEnvironments:
- {name: Env, script: {actions: {onEnter: {command: setup}}}}
parameterDefinitions:
- {name: Root, type: PATH, default: /data, description: where, userInterface: {control: CHOOSE_DIRECTORY}, objectType: DIRECTORY, dataFlow: IN}
- {name: Gain, type: FLOAT, default: 1.5, minValue: "0.5", maxValue: 2}
steps:
- name: Bake
  description: bake each layer
  stepEnvironments:
  - {name: StepEnv, script: {actions: {onEnter: {command: warm}}}}
  hostRequirements:
    amounts: [{name: amount.worker.memory, min: 1024, max: 2048.5}]
    attributes: [{name: attr.worker.os.family, allOf: [linux]}]
  parameterSpace:
    taskParameterDefinitions:
    - {name: Layer, type: INT, range: [3, "4", 5]}
    - {name: Exposure, type: FLOAT, range: [0.5, "1e1"]}
    - {name: Out, type: PATH, range: ["{{Param.Root}}/out"]}
  ` + dlYAMLStep + "\n"
	compiled, values, err := dlCompileYAML(t, text, map[string]any{"Gain": map[string]any{"float": "2"}})
	if err != nil {
		t.Fatal(err)
	}
	if compiled.Description != "lighting bake" || values["Gain"].Text != "2" || values["Root"].Text != "/data" {
		t.Fatalf("compiled %+v values %v", compiled, values)
	}
	step := compiled.Steps[0]
	if step.Description != "bake each layer" || len(dlTasks(step)) != 6 {
		t.Fatalf("step %+v", step)
	}
	if got := strings.Join(step.Parameters[1].Values, ","); got != "0.5,10" {
		t.Fatalf("float values %s", got)
	}
	if got := step.Parameters[2].Values[0]; got != "/data/out" {
		t.Fatalf("path value %s", got)
	}
	amount := step.Capabilities["amounts"].([]any)[0].(map[string]any)
	if amount["max"] != 2048.5 || step.Capabilities["attributes"].([]any)[0].(map[string]any)["allOf"].([]any)[0] != "linux" {
		t.Fatalf("capabilities %v", step.Capabilities)
	}
	// The same JSON template compiles to the same tasks.
	json := `{"specificationVersion":"jobtemplate-2023-09","name":"Bake","steps":[{"name":"Bake","script":{"actions":{"onRun":{"command":"run"}}},
 "parameterSpace":{"taskParameterDefinitions":[{"name":"Layer","type":"INT","range":[3,4,5]},{"name":"Exposure","type":"FLOAT","range":[0.5,10]}]}}]}`
	root, err := dlParseTemplate(json, "JSON")
	if err != nil {
		t.Fatal(err)
	}
	fromJSON, _, err := dlCompile(root, nil)
	if err != nil || len(dlTasks(fromJSON.Steps[0])) != 6 || fromJSON.Steps[0].Parameters[1].Values[1] != "10" {
		t.Fatalf("json %+v %v", fromJSON, err)
	}
	// FLOAT and INT parameters compare against their bounds numerically.
	for value, ok := range map[string]bool{"0.5": true, "0.49": false, "2": true, "2.01": false} {
		_, _, err := dlCompileYAML(t, text, map[string]any{"Gain": map[string]any{"float": value}})
		if (err == nil) != ok {
			t.Errorf("Gain %s: %v", value, err)
		}
	}
}

func TestDeadlineTemplateCycleDetection(t *testing.T) {
	steps := func(pairs ...string) []dlStep {
		var out []dlStep
		for i := 0; i < len(pairs); i += 2 {
			step := dlStep{Name: pairs[i]}
			if pairs[i+1] != "" {
				step.DependsOn = strings.Split(pairs[i+1], ",")
			}
			out = append(out, step)
		}
		return out
	}
	if dlCycle(steps("A", "", "B", "A", "C", "A,B")) {
		t.Fatal("a diamond is not a cycle")
	}
	if !dlCycle(steps("A", "C", "B", "A", "C", "B")) {
		t.Fatal("a three-step cycle was missed")
	}
}
