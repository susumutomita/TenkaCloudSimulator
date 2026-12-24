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
	"time"
	"unicode/utf8"
)

// No operation of the Trusted Advisor API lets a caller author a check, a
// recommendation or a resource finding. The operator may supply them in a file
// named at start-up; every value in it is synthetic data, never an AWS finding
// and never an evaluation of the simulator (trustedadvisor_rules.go).

const (
	// Local bounds of the operator file. They are the simulator's choice.
	taFileLimit        = 1 << 20
	taMaxChecks        = 200
	taMaxRecs          = 200
	taMaxResources     = 100
	taMaxServices      = 10
	taMaxMetadata      = 32
	taMaxNameLength    = 256
	taMaxDescription   = 4096
	taMaxMetadataText  = 256
	taMaxResourceID    = 256
	taMaxCheckIDLength = 32 // keeps the check ARN within CheckIdentifier's 64 characters
	taMaxIDLength      = 64
	taMaxDepth         = 6
)

// TrustedAdvisorCheck is one operator-supplied check.
type TrustedAdvisorCheck struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	AwsServices []string          `json:"awsServices"`
	Pillars     []string          `json:"pillars"`
	Source      string            `json:"source"`
	Metadata    map[string]string `json:"metadata"`
}

// TrustedAdvisorCostOptimizing is the cost aggregate of a recommendation.
type TrustedAdvisorCostOptimizing struct {
	EstimatedMonthlySavings        float64 `json:"estimatedMonthlySavings"`
	EstimatedPercentMonthlySavings float64 `json:"estimatedPercentMonthlySavings"`
}

// TrustedAdvisorResource is one operator-supplied resource finding.
type TrustedAdvisorResource struct {
	ID            string            `json:"id"`
	AwsResourceID string            `json:"awsResourceId"`
	RegionCode    string            `json:"regionCode"`
	Status        string            `json:"status"`
	Metadata      map[string]string `json:"metadata"`
	LastUpdatedAt string            `json:"lastUpdatedAt"`
}

// TrustedAdvisorRecommendation is one operator-supplied recommendation.
type TrustedAdvisorRecommendation struct {
	ID             string                        `json:"id"`
	CheckID        string                        `json:"checkId"`
	Name           string                        `json:"name"`
	Description    string                        `json:"description"`
	Type           string                        `json:"type"`
	Pillars        []string                      `json:"pillars"`
	AwsServices    []string                      `json:"awsServices"`
	Source         string                        `json:"source"`
	LastUpdatedAt  string                        `json:"lastUpdatedAt"`
	CreatedAt      string                        `json:"createdAt"`
	CreatedBy      string                        `json:"createdBy"`
	LifecycleStage string                        `json:"lifecycleStage"`
	CostOptimizing *TrustedAdvisorCostOptimizing `json:"costOptimizing"`
	Resources      []TrustedAdvisorResource      `json:"resources"`
}

// TrustedAdvisorData is the validated content of the operator file.
type TrustedAdvisorData struct {
	Language        string                         `json:"language"`
	Checks          []TrustedAdvisorCheck          `json:"checks"`
	Recommendations []TrustedAdvisorRecommendation `json:"recommendations"`
}

// Enumerations of the pinned official model (botocore 1.41.6, trustedadvisor 2022-09-15).
var (
	taLanguages = []string{"en", "ja", "zh", "fr", "de", "ko", "zh_TW", "it", "es", "pt_BR", "id"}
	taPillars   = []string{"cost_optimizing", "performance", "security", "service_limits", "fault_tolerance", "operational_excellence"}
	taSources   = []string{"aws_config", "compute_optimizer", "cost_explorer", "lse", "manual", "pse", "rds", "resilience", "resilience_hub", "security_hub", "stir", "ta_check", "well_architected"}
	taStatuses  = []string{"ok", "warning", "error"}
	taTypes     = []string{"standard", "priority"}
	taStages    = []string{"in_progress", "pending_response", "dismissed", "resolved"}
)

var (
	// [\w-]+ is the identifier part of the official ARN patterns.
	taCheckID  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	taPartID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	taRegionID = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]{1,2}$`)
)

// LoadTrustedAdvisorData reads and validates the operator file. A file that
// is not a regular file, is too large or has any invalid content is refused
// whole: nothing is loaded from it.
func LoadTrustedAdvisorData(path string) (*TrustedAdvisorData, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("Trusted Advisor data file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Trusted Advisor data file must be a regular file, not a link or device")
	}
	if info.Size() > taFileLimit {
		return nil, fmt.Errorf("Trusted Advisor data file is larger than %d bytes", taFileLimit)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("Trusted Advisor data file: %w", err)
	}
	return ParseTrustedAdvisorData(data)
}

// ParseTrustedAdvisorData validates the document of the operator file.
func ParseTrustedAdvisorData(data []byte) (*TrustedAdvisorData, error) {
	if len(data) > taFileLimit {
		return nil, fmt.Errorf("Trusted Advisor data file is larger than %d bytes", taFileLimit)
	}
	if err := taStrict(data); err != nil {
		return nil, fmt.Errorf("Trusted Advisor data file is not valid: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var parsed TrustedAdvisorData
	if err := decoder.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("Trusted Advisor data file is not valid: %w", err)
	}
	if err := parsed.validate(); err != nil {
		return nil, fmt.Errorf("Trusted Advisor data file: %w", err)
	}
	return &parsed, nil
}

func (d *TrustedAdvisorData) validate() error {
	if d.Language == "" {
		d.Language = "en"
	}
	if !slices.Contains(taLanguages, d.Language) {
		return fmt.Errorf("language must be one of %s", strings.Join(taLanguages, ", "))
	}
	if len(d.Checks) > taMaxChecks {
		return fmt.Errorf("at most %d checks are supported", taMaxChecks)
	}
	if len(d.Recommendations) > taMaxRecs {
		return fmt.Errorf("at most %d recommendations are supported", taMaxRecs)
	}
	checks := map[string]bool{}
	for i := range d.Checks {
		c := &d.Checks[i]
		at := fmt.Sprintf("check %d", i+1)
		if !taCheckID.MatchString(c.ID) {
			return fmt.Errorf("%s: id must be 1 to %d letters, digits, underscores or hyphens", at, taMaxCheckIDLength)
		}
		if taCriteria(c.ID) != "" {
			return fmt.Errorf("%s: id %s is a check the simulator evaluates itself; authored data needs another id", at, c.ID)
		}
		if checks[c.ID] {
			return fmt.Errorf("%s: id %s is used twice", at, c.ID)
		}
		checks[c.ID] = true
		if err := taCommon(at, c.Name, c.Description, c.AwsServices, c.Pillars, c.Source); err != nil {
			return err
		}
		if err := taMetadata(at, c.Metadata); err != nil {
			return err
		}
	}
	recs := map[string]bool{}
	for i := range d.Recommendations {
		r := &d.Recommendations[i]
		at := fmt.Sprintf("recommendation %d", i+1)
		if !taPartID.MatchString(r.ID) {
			return fmt.Errorf("%s: id must be 1 to %d letters, digits, underscores or hyphens", at, taMaxIDLength)
		}
		if strings.HasPrefix(r.ID, taEvaluatedPrefix) {
			return fmt.Errorf("%s: an id starting with %s belongs to the simulator's own evaluation", at, taEvaluatedPrefix)
		}
		if recs[r.ID] {
			return fmt.Errorf("%s: id %s is used twice", at, r.ID)
		}
		recs[r.ID] = true
		if r.CheckID != "" && !checks[r.CheckID] {
			return fmt.Errorf("%s: checkId %s names no check of the file", at, r.CheckID)
		}
		if err := taCommon(at, r.Name, r.Description, r.AwsServices, r.Pillars, r.Source); err != nil {
			return err
		}
		if !slices.Contains(taTypes, r.Type) {
			return fmt.Errorf("%s: type must be standard or priority", at)
		}
		if _, err := taTime(at, "lastUpdatedAt", r.LastUpdatedAt); err != nil {
			return err
		}
		if r.Type == "priority" {
			if !slices.Contains(taStages, r.LifecycleStage) {
				return fmt.Errorf("%s: a priority recommendation needs lifecycleStage %s", at, strings.Join(taStages, ", "))
			}
			if r.CreatedAt != "" {
				if _, err := taTime(at, "createdAt", r.CreatedAt); err != nil {
					return err
				}
			}
			if utf8.RuneCountInString(r.CreatedBy) > taMaxNameLength || taControl(r.CreatedBy) {
				return fmt.Errorf("%s: createdBy is at most %d characters without control characters", at, taMaxNameLength)
			}
		} else if r.LifecycleStage != "" || r.CreatedAt != "" || r.CreatedBy != "" {
			// The model documents lifecycleStage, createdAt and createdBy as
			// Trusted Advisor Priority members.
			return fmt.Errorf("%s: lifecycleStage, createdAt and createdBy belong only to a priority recommendation", at)
		}
		if c := r.CostOptimizing; c != nil {
			if !slices.Contains(r.Pillars, "cost_optimizing") {
				return fmt.Errorf("%s: costOptimizing needs the cost_optimizing pillar", at)
			}
			// JSON cannot carry NaN or infinity, so the sign and the percent range are the checks left.
			if c.EstimatedMonthlySavings < 0 || c.EstimatedPercentMonthlySavings < 0 || c.EstimatedPercentMonthlySavings > 100 {
				return fmt.Errorf("%s: estimatedMonthlySavings must be a non-negative number and estimatedPercentMonthlySavings 0 to 100", at)
			}
		}
		if len(r.Resources) > taMaxResources {
			return fmt.Errorf("%s: at most %d resources are supported", at, taMaxResources)
		}
		ids := map[string]bool{}
		for j := range r.Resources {
			res := &r.Resources[j]
			rat := fmt.Sprintf("%s resource %d", at, j+1)
			if !taPartID.MatchString(res.ID) {
				return fmt.Errorf("%s: id must be 1 to %d letters, digits, underscores or hyphens", rat, taMaxIDLength)
			}
			if ids[res.ID] {
				return fmt.Errorf("%s: id %s is used twice", rat, res.ID)
			}
			ids[res.ID] = true
			if res.AwsResourceID == "" || utf8.RuneCountInString(res.AwsResourceID) > taMaxResourceID || taControl(res.AwsResourceID) {
				return fmt.Errorf("%s: awsResourceId is 1 to %d characters without control characters", rat, taMaxResourceID)
			}
			// RecommendationRegionCode is 9 to 20 characters in the model.
			if len(res.RegionCode) < 9 || len(res.RegionCode) > 20 || !taRegionID.MatchString(res.RegionCode) {
				return fmt.Errorf("%s: regionCode must be a Region code of 9 to 20 characters", rat)
			}
			if !slices.Contains(taStatuses, res.Status) {
				return fmt.Errorf("%s: status must be ok, warning or error", rat)
			}
			if err := taMetadata(rat, res.Metadata); err != nil {
				return err
			}
			if _, err := taTime(rat, "lastUpdatedAt", res.LastUpdatedAt); err != nil {
				return err
			}
		}
	}
	return nil
}

func taCommon(at, name, description string, services, pillars []string, source string) error {
	if name == "" || utf8.RuneCountInString(name) > taMaxNameLength || taControl(name) {
		return fmt.Errorf("%s: name is 1 to %d characters without control characters", at, taMaxNameLength)
	}
	if description == "" || utf8.RuneCountInString(description) > taMaxDescription {
		return fmt.Errorf("%s: description is 1 to %d characters", at, taMaxDescription)
	}
	if len(services) == 0 || len(services) > taMaxServices {
		return fmt.Errorf("%s: awsServices names 1 to %d services", at, taMaxServices)
	}
	for j, s := range services {
		// RecommendationAwsService is 2 to 30 characters in the model.
		if utf8.RuneCountInString(s) < 2 || utf8.RuneCountInString(s) > 30 || taControl(s) || slices.Contains(services[:j], s) {
			return fmt.Errorf("%s: each awsServices entry is distinct and 2 to 30 characters", at)
		}
	}
	if len(pillars) == 0 {
		return fmt.Errorf("%s: pillars names at least one pillar", at)
	}
	for j, p := range pillars {
		if !slices.Contains(taPillars, p) || slices.Contains(pillars[:j], p) {
			return fmt.Errorf("%s: pillars are distinct values of %s", at, strings.Join(taPillars, ", "))
		}
	}
	if !slices.Contains(taSources, source) {
		return fmt.Errorf("%s: source must be one of %s", at, strings.Join(taSources, ", "))
	}
	return nil
}

func taMetadata(at string, metadata map[string]string) error {
	if len(metadata) > taMaxMetadata {
		return fmt.Errorf("%s: metadata holds at most %d entries", at, taMaxMetadata)
	}
	if _, claimed := metadata[taProvenance]; claimed {
		return fmt.Errorf("%s: the simulator sets the metadata entry %s itself", at, taProvenance)
	}
	for k, v := range metadata {
		if k == "" || utf8.RuneCountInString(k) > taMaxMetadataText || utf8.RuneCountInString(v) > taMaxMetadataText || taControl(k) || taControl(v) {
			return fmt.Errorf("%s: a metadata key is 1 to %d characters and a value at most %d, without control characters", at, taMaxMetadataText, taMaxMetadataText)
		}
	}
	return nil
}

func taControl(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// taTime parses a file timestamp: RFC 3339 in UTC.
func taTime(at, member, text string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || !strings.HasSuffix(text, "Z") {
		return time.Time{}, fmt.Errorf("%s: %s must be an RFC 3339 UTC timestamp ending in Z", at, member)
	}
	return t.UTC().Truncate(time.Millisecond), nil
}

// taKeys are the exact member names of the file, read from the types.
var taKeys = func() map[string]bool {
	keys := map[string]bool{}
	for _, t := range []reflect.Type{reflect.TypeOf(TrustedAdvisorData{}), reflect.TypeOf(TrustedAdvisorCheck{}), reflect.TypeOf(TrustedAdvisorRecommendation{}),
		reflect.TypeOf(TrustedAdvisorResource{}), reflect.TypeOf(TrustedAdvisorCostOptimizing{})} {
		for i := 0; i < t.NumField(); i++ {
			keys[strings.Split(t.Field(i).Tag.Get("json"), ",")[0]] = true
		}
	}
	return keys
}()

// taStrict walks the tokens before decoding: encoding/json keeps the last of
// two equal keys and matches names in any letter case. Every key outside a
// metadata object must be an exact member name, no key may appear twice in one
// object, and exactly one document must follow.
func taStrict(data []byte) error {
	if first := bytes.TrimLeft(data, " \t\r\n"); len(first) == 0 || first[0] != '{' {
		// null, an array or a scalar would decode to no data at all.
		return errors.New("the file must hold one JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := taWalk(decoder, 0, false); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("the file must hold exactly one JSON document")
	}
	return nil
}

func taWalk(decoder *json.Decoder, depth int, metadata bool) error {
	if depth > taMaxDepth {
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
		child := false
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if !metadata && !taKeys[name] {
				return fmt.Errorf("member %q is not a member of the file (names are exact and case-sensitive)", name)
			}
			if seen[name] {
				return fmt.Errorf("member %q appears twice in one object", name)
			}
			seen[name] = true
			child = !metadata && name == "metadata"
		}
		if err := taWalk(decoder, depth+1, child); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}
