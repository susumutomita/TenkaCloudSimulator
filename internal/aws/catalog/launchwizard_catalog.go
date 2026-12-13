package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Launch Wizard workloads and deployment patterns are an AWS-owned catalog:
// no operation of the API lets a caller author one. The simulator has none of
// its own. They come only from a file the operator names at start-up, and
// every workload, pattern and specification field in it is the operator's
// own local definition, not AWS content.

const (
	// Local bounds of the operator file. They are the simulator's choice.
	lwFileLimit       = 1 << 20
	lwMaxWorkloads    = 100
	lwMaxPatterns     = 100
	lwMaxAllowed      = 1000
	lwMaxText         = 2048
	lwMaxConditionals = 5   // model: SpecificationsConditionalData max 5
	lwMaxFields       = 100 // model: DeploymentSpecificationsData max 100
	lwMaxValue        = 1500
)

// LaunchWizardCondition is one DeploymentConditionalField of the file.
type LaunchWizardCondition struct {
	Name       string `json:"name"`
	Comparator string `json:"comparator"`
	Value      string `json:"value"`
}

// LaunchWizardField is one DeploymentSpecificationsField of the file.
type LaunchWizardField struct {
	Name          string                  `json:"name"`
	Description   string                  `json:"description,omitempty"`
	Required      string                  `json:"required"`
	AllowedValues []string                `json:"allowedValues,omitempty"`
	Conditionals  []LaunchWizardCondition `json:"conditionals,omitempty"`
}

// LaunchWizardPattern is one deployment pattern of a workload in the file.
type LaunchWizardPattern struct {
	DeploymentPatternName string              `json:"deploymentPatternName"`
	DisplayName           string              `json:"displayName,omitempty"`
	Description           string              `json:"description,omitempty"`
	Status                string              `json:"status"`
	StatusMessage         string              `json:"statusMessage,omitempty"`
	WorkloadVersionName   string              `json:"workloadVersionName,omitempty"`
	Specifications        []LaunchWizardField `json:"specifications"`
}

// LaunchWizardWorkload is one workload of the file.
type LaunchWizardWorkload struct {
	WorkloadName       string                `json:"workloadName"`
	DisplayName        string                `json:"displayName,omitempty"`
	Description        string                `json:"description,omitempty"`
	DocumentationURL   string                `json:"documentationUrl,omitempty"`
	IconURL            string                `json:"iconUrl,omitempty"`
	Status             string                `json:"status"`
	StatusMessage      string                `json:"statusMessage,omitempty"`
	DeploymentPatterns []LaunchWizardPattern `json:"deploymentPatterns"`
}

// LaunchWizardCatalog is the validated content of the operator file.
type LaunchWizardCatalog struct {
	Workloads []LaunchWizardWorkload `json:"workloads"`
}

var (
	// Patterns of the pinned official model (botocore 1.41.6).
	lwWorkloadName = regexp.MustCompile(`^[A-Za-z][a-zA-Z0-9-_]*$`)
	lwPatternName  = regexp.MustCompile(`^[A-Za-z0-9][a-zA-Z0-9-]*$`)
	lwVersionName  = regexp.MustCompile(`^[A-Za-z0-9][a-zA-Z0-9-]*$`)
	lwSpecKey      = regexp.MustCompile(`^[a-zA-Z0-9-:]+$`)
	// Model enum WorkloadStatus and WorkloadDeploymentPatternStatus.
	lwCatalogStatuses = []string{"ACTIVE", "INACTIVE", "DISABLED", "DELETED"}
	// DeploymentConditionalField documents Equal | NotEqual.
	lwComparators = []string{"Equal", "NotEqual"}
	// The model leaves the values of required undocumented; the file uses the
	// Yes and No of the Launch Wizard for SAP specification tables.
	lwRequiredValues = []string{"Yes", "No"}
)

// LoadLaunchWizardCatalog reads and validates the operator file. A file that
// is not a regular file, is too large or has any invalid content is refused
// whole: nothing is loaded from it.
func LoadLaunchWizardCatalog(path string) (*LaunchWizardCatalog, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("Launch Wizard workloads file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Launch Wizard workloads file must be a regular file, not a link or device")
	}
	if info.Size() > lwFileLimit {
		return nil, fmt.Errorf("Launch Wizard workloads file is larger than %d bytes", lwFileLimit)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("Launch Wizard workloads file: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, lwFileLimit+1))
	if err != nil {
		return nil, fmt.Errorf("Launch Wizard workloads file: %w", err)
	}
	return ParseLaunchWizardCatalog(data)
}

// ParseLaunchWizardCatalog validates the document of the operator file.
func ParseLaunchWizardCatalog(data []byte) (*LaunchWizardCatalog, error) {
	if len(data) > lwFileLimit {
		return nil, fmt.Errorf("Launch Wizard workloads file is larger than %d bytes", lwFileLimit)
	}
	if err := lwStrict(data); err != nil {
		return nil, fmt.Errorf("Launch Wizard workloads file is not valid: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var catalog LaunchWizardCatalog
	if err := decoder.Decode(&catalog); err != nil {
		return nil, fmt.Errorf("Launch Wizard workloads file is not valid: %w", err)
	}
	if err := catalog.validate(); err != nil {
		return nil, fmt.Errorf("Launch Wizard workloads file: %w", err)
	}
	return &catalog, nil
}

func lwText(at, member, value string) error {
	if len(value) > lwMaxText || !utf8.ValidString(value) {
		return fmt.Errorf("%s: %s must be valid UTF-8 of at most %d bytes", at, member, lwMaxText)
	}
	return nil
}

func lwName(at, member, value string, pattern *regexp.Regexp, low, high int) error {
	if len(value) < low || len(value) > high || !pattern.MatchString(value) {
		return fmt.Errorf("%s: %s %q must be %d to %d characters matching %s", at, member, value, low, high, pattern)
	}
	return nil
}

func (c *LaunchWizardCatalog) validate() error {
	if c.Workloads == nil {
		return errors.New("workloads is required")
	}
	if len(c.Workloads) > lwMaxWorkloads {
		return fmt.Errorf("at most %d workloads are supported", lwMaxWorkloads)
	}
	seen := map[string]bool{}
	for i := range c.Workloads {
		w := &c.Workloads[i]
		at := fmt.Sprintf("workloads[%d]", i)
		if err := lwName(at, "workloadName", w.WorkloadName, lwWorkloadName, 1, 100); err != nil {
			return err
		}
		if seen[w.WorkloadName] {
			return fmt.Errorf("%s: workloadName %q appears twice", at, w.WorkloadName)
		}
		seen[w.WorkloadName] = true
		if !slices.Contains(lwCatalogStatuses, w.Status) {
			return fmt.Errorf("%s: status must be one of %s", at, strings.Join(lwCatalogStatuses, ", "))
		}
		for member, value := range map[string]string{"displayName": w.DisplayName, "description": w.Description,
			"documentationUrl": w.DocumentationURL, "iconUrl": w.IconURL, "statusMessage": w.StatusMessage} {
			if err := lwText(at, member, value); err != nil {
				return err
			}
		}
		if w.DeploymentPatterns == nil {
			return fmt.Errorf("%s: deploymentPatterns is required", at)
		}
		if len(w.DeploymentPatterns) > lwMaxPatterns {
			return fmt.Errorf("%s: at most %d deployment patterns are supported", at, lwMaxPatterns)
		}
		patterns := map[string]bool{}
		for j := range w.DeploymentPatterns {
			p := &w.DeploymentPatterns[j]
			at := fmt.Sprintf("%s.deploymentPatterns[%d]", at, j)
			if err := lwName(at, "deploymentPatternName", p.DeploymentPatternName, lwPatternName, 1, 256); err != nil {
				return err
			}
			if patterns[p.DeploymentPatternName] {
				return fmt.Errorf("%s: deploymentPatternName %q appears twice", at, p.DeploymentPatternName)
			}
			patterns[p.DeploymentPatternName] = true
			if p.WorkloadVersionName != "" {
				if err := lwName(at, "workloadVersionName", p.WorkloadVersionName, lwVersionName, 5, 30); err != nil {
					return err
				}
			}
			if !slices.Contains(lwCatalogStatuses, p.Status) {
				return fmt.Errorf("%s: status must be one of %s", at, strings.Join(lwCatalogStatuses, ", "))
			}
			for member, value := range map[string]string{"displayName": p.DisplayName, "description": p.Description, "statusMessage": p.StatusMessage} {
				if err := lwText(at, member, value); err != nil {
					return err
				}
			}
			if err := p.validateFields(at); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *LaunchWizardPattern) validateFields(at string) error {
	if len(p.Specifications) < 1 || len(p.Specifications) > lwMaxFields {
		return fmt.Errorf("%s: specifications must hold 1 to %d fields", at, lwMaxFields)
	}
	names := map[string]bool{}
	for k := range p.Specifications {
		f := &p.Specifications[k]
		at := fmt.Sprintf("%s.specifications[%d]", at, k)
		if err := lwName(at, "name", f.Name, lwSpecKey, 3, 256); err != nil {
			return err
		}
		if names[f.Name] {
			return fmt.Errorf("%s: name %q appears twice", at, f.Name)
		}
		names[f.Name] = true
		if !slices.Contains(lwRequiredValues, f.Required) {
			return fmt.Errorf("%s: required must be Yes or No", at)
		}
		if err := lwText(at, "description", f.Description); err != nil {
			return err
		}
		if f.AllowedValues != nil && (len(f.AllowedValues) == 0 || len(f.AllowedValues) > lwMaxAllowed) {
			return fmt.Errorf("%s: allowedValues must hold 1 to %d values when present", at, lwMaxAllowed)
		}
		values := map[string]bool{}
		for _, v := range f.AllowedValues {
			if len(v) < 1 || len(v) > lwMaxValue || !utf8.ValidString(v) {
				return fmt.Errorf("%s: each allowed value is 1 to %d bytes of UTF-8", at, lwMaxValue)
			}
			if values[v] {
				return fmt.Errorf("%s: allowed value %q appears twice", at, v)
			}
			values[v] = true
		}
		if f.Conditionals != nil && (len(f.Conditionals) == 0 || len(f.Conditionals) > lwMaxConditionals) {
			return fmt.Errorf("%s: conditionals must hold 1 to %d conditions when present", at, lwMaxConditionals)
		}
		for _, c := range f.Conditionals {
			if !slices.Contains(lwComparators, c.Comparator) {
				return fmt.Errorf("%s: comparator must be Equal or NotEqual", at)
			}
			if len(c.Value) < 1 || len(c.Value) > lwMaxValue || !utf8.ValidString(c.Value) {
				return fmt.Errorf("%s: a condition value is 1 to %d bytes of UTF-8", at, lwMaxValue)
			}
			if c.Name == f.Name {
				return fmt.Errorf("%s: a condition cannot name its own field", at)
			}
		}
	}
	// A condition names another field of the same pattern.
	for k, f := range p.Specifications {
		for _, c := range f.Conditionals {
			if !names[c.Name] {
				return fmt.Errorf("%s.specifications[%d]: condition names %q, which is not a field of this pattern", at, k, c.Name)
			}
		}
	}
	return nil
}

// lwKeys are the exact member names of the file, read from the types.
var lwKeys = func() map[string]bool {
	keys := map[string]bool{}
	for _, t := range []reflect.Type{reflect.TypeOf(LaunchWizardCatalog{}), reflect.TypeOf(LaunchWizardWorkload{}),
		reflect.TypeOf(LaunchWizardPattern{}), reflect.TypeOf(LaunchWizardField{}), reflect.TypeOf(LaunchWizardCondition{})} {
		for i := 0; i < t.NumField(); i++ {
			keys[strings.Split(t.Field(i).Tag.Get("json"), ",")[0]] = true
		}
	}
	return keys
}()

const lwMaxDepth = 10

// lwStrict walks the tokens: encoding/json keeps the last of two equal keys
// and matches names in any letter case, so every key must be an exact member
// name, appear once per object, and exactly one document must follow.
func lwStrict(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := lwWalk(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("the file must hold exactly one JSON document")
	}
	return nil
}

func lwWalk(decoder *json.Decoder, depth int) error {
	if depth > lwMaxDepth {
		return errors.New("the document is nested too deeply")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if !lwKeys[name] {
				return fmt.Errorf("member %q is not a member of the file (names are exact and case-sensitive)", name)
			}
			if seen[name] {
				return fmt.Errorf("member %q appears twice in one object", name)
			}
			seen[name] = true
		}
		if err := lwWalk(decoder, depth+1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func (c *LaunchWizardCatalog) workload(name string) *LaunchWizardWorkload {
	if c == nil {
		return nil
	}
	for i := range c.Workloads {
		if c.Workloads[i].WorkloadName == name {
			return &c.Workloads[i]
		}
	}
	return nil
}

func (w *LaunchWizardWorkload) pattern(name string) *LaunchWizardPattern {
	for i := range w.DeploymentPatterns {
		if w.DeploymentPatterns[i].DeploymentPatternName == name {
			return &w.DeploymentPatterns[i]
		}
	}
	return nil
}

// applies reports whether every condition of a field holds for the given
// specifications. Equal needs the named field to carry the value; NotEqual
// holds when it is absent or carries another value. This reading of the
// undocumented conditionals is the simulator's.
func (f *LaunchWizardField) applies(specs map[string]string) bool {
	for _, c := range f.Conditionals {
		value, present := specs[c.Name]
		equal := present && value == c.Value
		if c.Comparator == "Equal" && !equal || c.Comparator == "NotEqual" && equal {
			return false
		}
	}
	return true
}

// check lists every problem of the specifications against the pattern:
// unknown names, values outside allowedValues and missing required fields
// whose conditions hold. The list is empty when the specifications fit.
func (p *LaunchWizardPattern) check(specs map[string]string) []string {
	var problems []string
	known := map[string]*LaunchWizardField{}
	for i := range p.Specifications {
		known[p.Specifications[i].Name] = &p.Specifications[i]
	}
	keys := make([]string, 0, len(specs))
	for k := range specs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		f := known[k]
		if f == nil {
			problems = append(problems, k+" is not a specification of this deployment pattern")
			continue
		}
		if len(f.AllowedValues) > 0 && !slices.Contains(f.AllowedValues, specs[k]) {
			problems = append(problems, k+" must be one of its allowed values")
		}
	}
	for _, f := range p.Specifications {
		if _, present := specs[f.Name]; !present && f.Required == "Yes" && f.applies(specs) {
			problems = append(problems, f.Name+" is required")
		}
	}
	return problems
}
