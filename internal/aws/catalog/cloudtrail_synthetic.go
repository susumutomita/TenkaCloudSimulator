package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// cloudTrailSupply stores a supplied event, marked as synthetic.
const cloudTrailSupply = `INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record,resources,synthetic)
	VALUES(?,?,?,?,?,?,?,?,?,?,1)`

// cloudTrailSyntheticLimit is how many events one request supplies, and
// cloudTrailSyntheticStored how many of them a Region holds. Both are the
// simulator's choice.
const (
	cloudTrailSyntheticLimit  = 50
	cloudTrailSyntheticStored = 1000
)

// CloudTrailSyntheticEvents is the evidence an exercise starts with: made-up
// events of one Region from before the player arrives.
type CloudTrailSyntheticEvents struct {
	Synthetic bool                       `json:"synthetic"`
	Region    string                     `json:"region"`
	Events    []CloudTrailSyntheticEvent `json:"events"`
}

// CloudTrailSyntheticEvent holds what the operator chooses. The identity type
// and the user name of the event come from PrincipalARN.
type CloudTrailSyntheticEvent struct {
	EventTime         time.Time        `json:"eventTime"`
	EventSource       string           `json:"eventSource"`
	EventName         string           `json:"eventName"`
	ReadOnly          bool             `json:"readOnly"`
	PrincipalARN      string           `json:"principalArn"`
	AccessKeyID       string           `json:"accessKeyId"`
	SourceIPAddress   string           `json:"sourceIPAddress"`
	RequestParameters json.RawMessage  `json:"requestParameters"`
	ResponseElements  json.RawMessage  `json:"responseElements"`
	Resources         []NativeResource `json:"resources"`
}

// CloudTrailSyntheticResult names the stored events in the order of the request.
type CloudTrailSyntheticResult struct {
	Synthetic bool     `json:"synthetic"`
	EventIDs  []string `json:"eventIds"`
}

var (
	cloudTrailSource = regexp.MustCompile(`^[a-z0-9-]{1,63}\.amazonaws\.com$`)
	cloudTrailName   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,127}$`)
	// The simulator's IAM hands out these key IDs. None of them signs a request.
	cloudTrailLocalKey = regexp.MustCompile(`^SIMK[0-9A-F]{16}$`)
	cloudTrailResource = regexp.MustCompile(`^AWS::[A-Za-z0-9]{1,64}::[A-Za-z0-9]{1,64}$`)
	cloudTrailUser     = regexp.MustCompile(`^arn:aws:iam::(\d{12}):user/(?:[\w+=,.@-]+/)*([\w+=,.@-]{1,64})$`)
	cloudTrailSession  = regexp.MustCompile(`^arn:aws:sts::(\d{12}):assumed-role/[\w+=,.@-]{1,64}/([\w+=,.@-]{2,64})$`)
	// RFC 5737 and RFC 3849 reserve these for documentation: no real host has one.
	cloudTrailDocumentation = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32")}
)

// SupplyCloudTrailEvents adds made-up events to the event history. It is not an
// AWS API; the server exposes it to the simulator operator only. It only adds,
// and a refusal stores none of the events. Supplied events have a bound of their
// own, so they and recorded events never push each other out. LookupEvents
// returns them, each saying that it is synthetic. The services that draw
// conclusions from the history (GuardDuty, Detective, Audit Manager and
// Security Lake) read recorded events only.
func (e *Engine) SupplyCloudTrailEvents(ctx context.Context, set CloudTrailSyntheticEvents) (done CloudTrailSyntheticResult, err error) {
	if !set.Synthetic {
		return done, controlRefusal(http.StatusBadRequest, "synthetic must be true: supply only made-up events that describe no real account, person or host.")
	}
	if !e.cloudTrailEvents {
		return done, controlRefusal(http.StatusConflict, "This simulator keeps no event history.")
	}
	if !slices.Contains(e.cfg.Regions, set.Region) {
		return done, controlRefusal(http.StatusBadRequest, "Region %q is not served.", set.Region)
	}
	if len(set.Events) == 0 || len(set.Events) > cloudTrailSyntheticLimit {
		return done, controlRefusal(http.StatusBadRequest, "events must list 1 to %d events.", cloudTrailSyntheticLimit)
	}
	now := e.cfg.Now().UTC()
	rows := make([][]any, 0, len(set.Events))
	for i, event := range set.Events {
		id, err := newID("uuid", "")
		if err != nil {
			return done, err
		}
		row, problem := e.cloudTrailSynthetic(event, set.Region, id, now)
		if problem != "" {
			return done, controlRefusal(http.StatusBadRequest, "events[%d]: %s", i, problem)
		}
		rows, done.EventIDs = append(rows, row), append(done.EventIDs, id)
	}
	done.Synthetic = true
	if err := (&request{e: e, ctx: ctx}).commit(func(tx *sql.Tx) error {
		// An event that no lookup can return any more takes no place.
		if _, err := tx.ExecContext(ctx, cloudTrailPruneExpired, set.Region, now.Add(-cloudTrailRetention).Unix()); err != nil {
			return err
		}
		var held int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_cloudtrail_events WHERE region=? AND synthetic=1", set.Region).Scan(&held); err != nil {
			return err
		}
		if held+len(rows) > cloudTrailSyntheticStored {
			return controlRefusal(http.StatusConflict, "%s holds %d of at most %d supplied events.", set.Region, held, cloudTrailSyntheticStored)
		}
		for i, row := range rows {
			if _, err := tx.ExecContext(ctx, cloudTrailSupply, row...); err != nil {
				return err
			}
			// The simulator reads records with the JSON functions of SQLite, which refuse deep nesting.
			var parsed bool
			if err := tx.QueryRowContext(ctx, "SELECT json_valid(record) FROM aws_cloudtrail_events WHERE event_id=?", done.EventIDs[i]).Scan(&parsed); err != nil {
				return err
			}
			if !parsed {
				return controlRefusal(http.StatusBadRequest, "events[%d]: the values are nested too deeply.", i)
			}
		}
		return nil
	}); err != nil {
		return CloudTrailSyntheticResult{}, err
	}
	return done, nil
}

// cloudTrailSynthetic returns the row of one supplied event, or what is wrong with it.
func (e *Engine) cloudTrailSynthetic(event CloudTrailSyntheticEvent, region, id string, now time.Time) ([]any, string) {
	at := event.EventTime.UTC()
	if at.Nanosecond() != 0 || at.After(now) || at.Before(now.Add(-cloudTrailRetention)) {
		return nil, "eventTime must be in whole seconds, not in the future and at most 90 days ago."
	}
	if !cloudTrailSource.MatchString(event.EventSource) || !cloudTrailName.MatchString(event.EventName) {
		return nil, `eventSource must look like "lambda.amazonaws.com" and eventName like "PutParameter".`
	}
	kind, principal := "IAMUser", cloudTrailUser.FindStringSubmatch(event.PrincipalARN)
	if principal == nil {
		kind, principal = "AssumedRole", cloudTrailSession.FindStringSubmatch(event.PrincipalARN)
	}
	if principal == nil || principal[1] != e.cfg.Account {
		return nil, "principalArn must be the ARN of an IAM user or of an assumed-role session of account " + e.cfg.Account + "."
	}
	if event.AccessKeyID != "" && !cloudTrailLocalKey.MatchString(event.AccessKeyID) {
		return nil, "accessKeyId must have the form of a key ID of this simulator's IAM, SIMK and 16 hexadecimal digits. Such a key signs no request."
	}
	address, err := netip.ParseAddr(event.SourceIPAddress)
	if err != nil || !slices.ContainsFunc(cloudTrailDocumentation, func(p netip.Prefix) bool { return p.Contains(address) }) {
		return nil, "sourceIPAddress must be an address reserved for documentation, for example 203.0.113.77."
	}
	for _, resource := range event.Resources {
		if !cloudTrailResource.MatchString(resource.Type) || resource.Name == "" || strings.ContainsFunc(resource.Name, unicode.IsControl) {
			return nil, `every resource needs a ResourceType such as "AWS::S3::Bucket" and a ResourceName without control characters.`
		}
	}
	for _, values := range []json.RawMessage{event.RequestParameters, event.ResponseElements} {
		if len(values) > 0 && values[0] != '{' && string(values) != "null" {
			return nil, "requestParameters and responseElements must be JSON objects."
		}
	}
	requestID, err := newID("uuid", "")
	if err != nil {
		return nil, "no request ID could be made."
	}
	name := principal[2]
	identity := map[string]any{"type": kind, "principalId": name, "arn": event.PrincipalARN, "accountId": e.cfg.Account}
	if kind == "IAMUser" {
		identity["userName"] = name
	}
	if event.AccessKeyID != "" {
		identity["accessKeyId"] = event.AccessKeyID
	}
	record := map[string]any{
		"eventVersion": "1.11", "userIdentity": identity, "eventTime": at.Format(time.RFC3339),
		"eventSource": event.EventSource, "eventName": event.EventName, "awsRegion": region, "sourceIPAddress": address.String(),
		"requestParameters": event.RequestParameters, "responseElements": event.ResponseElements,
		"additionalEventData": map[string]any{"synthetic": true}, "requestID": requestID, "eventID": id,
		"readOnly": event.ReadOnly, "eventType": "AwsApiCall", "managementEvent": true,
		"recipientAccountId": e.cfg.Account, "eventCategory": "Management",
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return nil, "the event cannot be stored as JSON."
	}
	resources, _ := json.Marshal(append([]NativeResource{}, event.Resources...))
	return []any{region, id, at.Unix(), event.EventSource, event.EventName, strconv.FormatBool(event.ReadOnly), name, event.AccessKeyID, string(raw), string(resources)}, ""
}
