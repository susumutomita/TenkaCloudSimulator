package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"
)

// AWS Health events, their event types and affected entities are data that
// AWS owns: no operation of the API lets a caller author them. The simulator
// has none of its own. They come only from a file the operator names at
// start-up, and every event in it is operator-supplied synthetic data, never
// an AWS event.

const (
	// Local bounds of the operator file. They are the simulator's choice.
	healthFileLimit        = 1 << 20
	healthMaxEventTypes    = 100
	healthMaxEvents        = 500
	healthMaxEntities      = 100 // per event
	healthMaxAccounts      = 100 // per account-specific event
	healthMaxMetadata      = 20  // entries per event or entity
	healthMaxDescription   = 10000
	healthMaxEntityURL     = 2048
	healthMaxDepth         = 8
	healthEventMetaLength  = 32766 // model: metadataKey and metadataValue
	healthEntityMetaLength = 1024  // model: entityMetadataKey and entityMetadataValue
	healthMaxARNLength     = 1600  // model: eventArn
	healthMaxEntityValue   = 1224  // model: entityValue
)

// HealthEventType is one operator-supplied event type.
type HealthEventType struct {
	Service       string   `json:"service"`
	Code          string   `json:"code"`
	Category      string   `json:"category"`
	Actionability string   `json:"actionability,omitempty"`
	Personas      []string `json:"personas,omitempty"`
}

// HealthEntity is one operator-supplied affected entity of an event.
type HealthEntity struct {
	EntityValue     string            `json:"entityValue"`
	AWSAccountID    string            `json:"awsAccountId"`
	StatusCode      string            `json:"statusCode"`
	LastUpdatedTime string            `json:"lastUpdatedTime"`
	EntityURL       string            `json:"entityUrl,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// HealthEvent is one operator-supplied event. Its Region, service and event
// type code are the segments of its ARN.
type HealthEvent struct {
	ARN              string            `json:"arn"`
	AvailabilityZone string            `json:"availabilityZone,omitempty"`
	StartTime        string            `json:"startTime"`
	EndTime          string            `json:"endTime,omitempty"`
	LastUpdatedTime  string            `json:"lastUpdatedTime"`
	EventScopeCode   string            `json:"eventScopeCode"`
	AffectedAccounts []string          `json:"affectedAccounts,omitempty"`
	Description      string            `json:"description,omitempty"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	Entities         []HealthEntity    `json:"entities,omitempty"`
}

// HealthEventsCatalog is the validated content of the operator file.
type HealthEventsCatalog struct {
	EventTypes []HealthEventType `json:"eventTypes"`
	Events     []HealthEvent     `json:"events"`
}

var (
	// The event ARN format of the Event documentation,
	// arn:aws:health:event-region::event/SERVICE/EVENT_TYPE_CODE/EVENT_TYPE_PLUS_ID.
	healthEventARN  = regexp.MustCompile(`^arn:aws:health:([^:/]{2,25})::event/([\w-]+)/([\w-]+)/([\w-]+)$`)
	healthService   = regexp.MustCompile(`^[A-Za-z0-9_-]{2,30}$`)
	healthTypeCode  = regexp.MustCompile(`^[a-zA-Z0-9_-]{3,100}$`)
	healthZone      = regexp.MustCompile(`^[a-z]{2}-[0-9a-z-]{4,16}$`)
	healthAccountID = regexp.MustCompile(`^[0-9]{12}$`)
)

var (
	// investigation is in the model enum, but the model documents that it
	// "isn't supported at this time", so the file cannot use it.
	healthCategories     = []string{"issue", "accountNotification", "scheduledChange"}
	healthActionability  = []string{"ACTION_REQUIRED", "ACTION_MAY_BE_REQUIRED", "INFORMATIONAL"}
	healthPersonas       = []string{"OPERATIONS", "SECURITY", "BILLING"}
	healthEntityStatuses = []string{"IMPAIRED", "UNIMPAIRED", "UNKNOWN", "PENDING", "RESOLVED"}
)

// healthKeys are the member names of each object kind of the file.
var healthKeys = map[string][]string{
	"root":      {"eventTypes", "events"},
	"eventType": {"service", "code", "category", "actionability", "personas"},
	"event":     {"arn", "availabilityZone", "startTime", "endTime", "lastUpdatedTime", "eventScopeCode", "affectedAccounts", "description", "metadata", "entities"},
	"entity":    {"entityValue", "awsAccountId", "statusCode", "lastUpdatedTime", "entityUrl", "metadata"},
}

// LoadHealthEventsCatalog reads and validates the operator file. A file that
// is not a regular file, is too large or has any invalid content is refused
// whole: nothing is loaded from it.
func LoadHealthEventsCatalog(path string) (*HealthEventsCatalog, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("AWS Health events file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("AWS Health events file must be a regular file, not a link or device")
	}
	if info.Size() > healthFileLimit {
		return nil, fmt.Errorf("AWS Health events file is larger than %d bytes", healthFileLimit)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("AWS Health events file: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, healthFileLimit+1))
	if err != nil {
		return nil, fmt.Errorf("AWS Health events file: %w", err)
	}
	return ParseHealthEventsCatalog(data)
}

// ParseHealthEventsCatalog validates the document of the operator file.
func ParseHealthEventsCatalog(data []byte) (*HealthEventsCatalog, error) {
	if len(data) > healthFileLimit {
		return nil, fmt.Errorf("AWS Health events file is larger than %d bytes", healthFileLimit)
	}
	// encoding/json keeps the last of two equal keys and matches names in any
	// letter case, so walk the tokens first: every key must be an exact member
	// name, appear once per object, and exactly one document must follow.
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := healthWalk(decoder, "root", 0); err != nil {
		return nil, fmt.Errorf("AWS Health events file is not valid: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("AWS Health events file is not valid: the file must hold exactly one JSON document")
	}
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.DisallowUnknownFields()
	var catalog HealthEventsCatalog
	if err := strict.Decode(&catalog); err != nil {
		return nil, fmt.Errorf("AWS Health events file is not valid: %w", err)
	}
	if err := catalog.validate(); err != nil {
		return nil, fmt.Errorf("AWS Health events file: %w", err)
	}
	return &catalog, nil
}

// healthWalk checks member names by object kind. Metadata objects take any
// key, but still once.
func healthWalk(decoder *json.Decoder, kind string, depth int) error {
	if depth > healthMaxDepth {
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
		child := kind
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if kind != "metadata" && !slices.Contains(healthKeys[kind], name) {
				return fmt.Errorf("member %q is not a member of the file (names are exact and case-sensitive)", name)
			}
			if seen[name] {
				return fmt.Errorf("member %q appears twice in one object", name)
			}
			seen[name] = true
			switch name {
			case "eventTypes":
				child = "eventType"
			case "events":
				child = "event"
			case "entities":
				child = "entity"
			case "metadata":
				child = "metadata"
			}
		}
		if err := healthWalk(decoder, child, depth+1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

// healthTime parses a file timestamp: RFC 3339 in UTC or with an offset.
func healthTime(at, member, text string, required bool) (*time.Time, error) {
	if text == "" {
		if required {
			return nil, fmt.Errorf("%s: %s is required", at, member)
		}
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return nil, fmt.Errorf("%s: %s must be an RFC 3339 timestamp", at, member)
	}
	// The wire carries milliseconds; compare what a caller can read back.
	t = t.UTC().Truncate(time.Millisecond)
	return &t, nil
}

func healthMetadata(at string, metadata map[string]string, limit int) error {
	if len(metadata) > healthMaxMetadata {
		return fmt.Errorf("%s: at most %d metadata entries are supported", at, healthMaxMetadata)
	}
	for key, value := range metadata {
		if key == "" || utf8.RuneCountInString(key) > limit || utf8.RuneCountInString(value) > limit {
			return fmt.Errorf("%s: metadata keys must have 1 to %d characters and values at most %d", at, limit, limit)
		}
	}
	return nil
}

// RequireRegions refuses a catalog with an event of a Region the simulator
// does not serve, so the start stops before any state is opened.
func (c *HealthEventsCatalog) RequireRegions(regions []string) error {
	for i, e := range c.Events {
		if match := healthEventARN.FindStringSubmatch(e.ARN); match == nil || !slices.Contains(regions, match[1]) {
			return fmt.Errorf("AWS Health events file: event %d: its Region is not a Region the simulator serves", i+1)
		}
	}
	return nil
}

func (c *HealthEventsCatalog) validate() error {
	if len(c.EventTypes) > healthMaxEventTypes {
		return fmt.Errorf("at most %d event types are supported", healthMaxEventTypes)
	}
	if len(c.Events) > healthMaxEvents {
		return fmt.Errorf("at most %d events are supported", healthMaxEvents)
	}
	types := map[string]HealthEventType{}
	for i, t := range c.EventTypes {
		at := fmt.Sprintf("event type %d", i+1)
		if !healthService.MatchString(t.Service) {
			return fmt.Errorf("%s: service must have 2 to 30 letters, digits, hyphens or underscores", at)
		}
		if !healthTypeCode.MatchString(t.Code) {
			return fmt.Errorf("%s: code must have 3 to 100 letters, digits, hyphens or underscores", at)
		}
		if _, dup := types[t.Code]; dup {
			return fmt.Errorf("%s: code %s is used twice", at, t.Code)
		}
		if !slices.Contains(healthCategories, t.Category) {
			return fmt.Errorf("%s: category must be issue, accountNotification or scheduledChange", at)
		}
		if t.Actionability != "" && !slices.Contains(healthActionability, t.Actionability) {
			return fmt.Errorf("%s: actionability must be ACTION_REQUIRED, ACTION_MAY_BE_REQUIRED or INFORMATIONAL", at)
		}
		for j, persona := range t.Personas {
			if !slices.Contains(healthPersonas, persona) || slices.Contains(t.Personas[:j], persona) {
				return fmt.Errorf("%s: personas must name OPERATIONS, SECURITY or BILLING at most once each", at)
			}
		}
		types[t.Code] = t
	}
	arns := map[string]bool{}
	for i := range c.Events {
		e := &c.Events[i]
		at := fmt.Sprintf("event %d", i+1)
		match := healthEventARN.FindStringSubmatch(e.ARN)
		if match == nil || len(e.ARN) > healthMaxARNLength {
			return fmt.Errorf("%s: arn must be arn:aws:health:<region>::event/<service>/<event type code>/<id>", at)
		}
		if arns[e.ARN] {
			return fmt.Errorf("%s: arn %s is used twice", at, e.ARN)
		}
		arns[e.ARN] = true
		region, service, code := match[1], match[2], match[3]
		t, ok := types[code]
		if !ok || t.Service != service {
			return fmt.Errorf("%s: the service and event type code of the arn must name an event type of the file", at)
		}
		if e.AvailabilityZone != "" {
			if !healthZone.MatchString(e.AvailabilityZone) || len(e.AvailabilityZone) < 6 || len(e.AvailabilityZone) > 18 || len(e.AvailabilityZone) <= len(region) || e.AvailabilityZone[:len(region)] != region {
				return fmt.Errorf("%s: availabilityZone must be a zone name of the event Region %s", at, region)
			}
		}
		start, err := healthTime(at, "startTime", e.StartTime, true)
		if err != nil {
			return err
		}
		end, err := healthTime(at, "endTime", e.EndTime, false)
		if err != nil {
			return err
		}
		if end != nil && !end.After(*start) {
			return fmt.Errorf("%s: endTime must be after startTime", at)
		}
		if _, err := healthTime(at, "lastUpdatedTime", e.LastUpdatedTime, true); err != nil {
			return err
		}
		switch e.EventScopeCode {
		case "PUBLIC":
			if len(e.AffectedAccounts) != 0 {
				return fmt.Errorf("%s: a PUBLIC event has no affectedAccounts", at)
			}
		case "ACCOUNT_SPECIFIC":
			if len(e.AffectedAccounts) == 0 || len(e.AffectedAccounts) > healthMaxAccounts {
				return fmt.Errorf("%s: an ACCOUNT_SPECIFIC event names 1 to %d affectedAccounts", at, healthMaxAccounts)
			}
			for j, account := range e.AffectedAccounts {
				if !healthAccountID.MatchString(account) || slices.Contains(e.AffectedAccounts[:j], account) {
					return fmt.Errorf("%s: affectedAccounts must be distinct 12-digit account IDs", at)
				}
			}
		default:
			return fmt.Errorf("%s: eventScopeCode must be PUBLIC or ACCOUNT_SPECIFIC", at)
		}
		if utf8.RuneCountInString(e.Description) > healthMaxDescription {
			return fmt.Errorf("%s: description has more than %d characters", at, healthMaxDescription)
		}
		if err := healthMetadata(at, e.Metadata, healthEventMetaLength); err != nil {
			return err
		}
		if len(e.Entities) > healthMaxEntities {
			return fmt.Errorf("%s: at most %d entities are supported", at, healthMaxEntities)
		}
		seen := map[[2]string]bool{}
		for j, entity := range e.Entities {
			where := fmt.Sprintf("%s entity %d", at, j+1)
			if entity.EntityValue == "" || utf8.RuneCountInString(entity.EntityValue) > healthMaxEntityValue || !utf8.ValidString(entity.EntityValue) {
				return fmt.Errorf("%s: entityValue must have 1 to %d characters", where, healthMaxEntityValue)
			}
			if !healthAccountID.MatchString(entity.AWSAccountID) {
				return fmt.Errorf("%s: awsAccountId must be a 12-digit account ID", where)
			}
			if e.EventScopeCode == "ACCOUNT_SPECIFIC" && !slices.Contains(e.AffectedAccounts, entity.AWSAccountID) {
				return fmt.Errorf("%s: awsAccountId must be one of the affectedAccounts of the event", where)
			}
			key := [2]string{entity.AWSAccountID, entity.EntityValue}
			if seen[key] {
				return fmt.Errorf("%s: the event lists entity %s of account %s twice", where, entity.EntityValue, entity.AWSAccountID)
			}
			seen[key] = true
			if !slices.Contains(healthEntityStatuses, entity.StatusCode) {
				return fmt.Errorf("%s: statusCode must be IMPAIRED, UNIMPAIRED, UNKNOWN, PENDING or RESOLVED", where)
			}
			if _, err := healthTime(where, "lastUpdatedTime", entity.LastUpdatedTime, true); err != nil {
				return err
			}
			if len(entity.EntityURL) > healthMaxEntityURL {
				return fmt.Errorf("%s: entityUrl has more than %d characters", where, healthMaxEntityURL)
			}
			if err := healthMetadata(where, entity.Metadata, healthEntityMetaLength); err != nil {
				return err
			}
		}
	}
	return nil
}
