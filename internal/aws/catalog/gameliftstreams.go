package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Amazon GameLift Streams (gameliftstreams): the control plane of
// applications, stream groups and stream sessions. An application is created
// READY when its executable exists in a local S3 bucket of the same Region
// and ERROR (accessDenied) otherwise; nothing is copied, cached or
// replicated. Stream groups keep their locations, capacities and application
// associations, and expire 365 days after creation, evaluated on read against
// the engine clock. No compute is provisioned and no media is streamed: a
// stream session is stored as ERROR (placementTimeout) and never runs, and
// the connection and file export operations answer UnknownOperationException
// with HTTP 501.
// docs/aws-gameliftstreams.md lists every rule and where it comes from.
const gameLiftStreamsModel = "gameliftstreams"

const (
	// Quota page (Amazon GameLift Streams endpoints and quotas): applications
	// and stream groups per account and Region.
	glsApplicationQuota = 20
	glsStreamGroupQuota = 5
	// The reference of every list operation: "Default value is 25."
	glsDefaultPage = 25
	// A simulator bound: sessions are records that leave only with their group.
	glsSessionLimit = 1000
	// CreateStreamGroup reference: stream groups older than 180 days take no
	// new application associations and expire when they are 365 days old.
	glsAssociationAge = 180 * 24 * time.Hour
	glsLifetime       = 365 * 24 * time.Hour
)

// GameLiftStreamsContent reports, inside the caller's transaction, whether a
// bucket of the given Region exists in the local S3 store and whether it
// holds the object.
type GameLiftStreamsContent func(ctx context.Context, tx *sql.Tx, region, bucket, key string) (bucketFound, objectFound bool, err error)

var (
	glsSourceURI = regexp.MustCompile(`^s3://([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])(/.*)?$`)
	// "Regions, quotas, and limitations": the streaming locations.
	glsLocations = []string{"us-east-1", "us-east-2", "us-west-2", "ap-south-1", "ap-northeast-2", "ap-southeast-2",
		"ap-northeast-1", "eu-central-1", "eu-west-1", "eu-west-2", "eu-north-1", "sa-east-1"}
	// The RuntimeEnvironment member reference lists these pairs.
	glsRuntimes = map[string][]string{"UBUNTU": {"22_04_LTS"}, "WINDOWS": {"2022"}, "PROTON": {"20250516", "20241007", "20230704"}}
	// No session has exported files, so an ExportFilesStatus filter selects none.
	glsSessionFilters = map[string]string{"Status": "Status", "ExportFilesStatus": "ExportFilesMetadata.Status"}
)

var gameLiftStreams = &Service{
	Model: gameLiftStreamsModel, Title: "Amazon GameLift Streams", IAMPrefix: "gameliftstreams", Issues: []int{152},
	Resources: []*Resource{
		{Kind: "application", Shape: "GetApplicationOutput", Summary: "ApplicationSummary", ID: "alnum:9:a-",
			ARN:       "arn:{partition}:gameliftstreams:{region}:{account}:application/{id}",
			ARNMember: "Arn", IDMember: "Id", Limit: glsApplicationQuota, TagOnCreate: "TagResource",
			Generate: map[string]any{"Status": "INITIALIZED", "CreatedAt": "$now", "LastUpdatedAt": "$now", "AssociatedStreamGroups": []any{}, "ReplicationStatuses": []any{}}},
		{Kind: "streamGroup", Shape: "GetStreamGroupOutput", Summary: "StreamGroupSummary", ID: "alnum:9:sg-",
			ARN:       "arn:{partition}:gameliftstreams:{region}:{account}:streamgroup/{id}",
			ARNMember: "Arn", IDMember: "Id", Limit: glsStreamGroupQuota},
		// The status is what StartStreamSession documents when no capacity is
		// found; 120 and 43200 are its documented defaults.
		{Kind: "streamSession", Shape: "GetStreamSessionOutput", Summary: "StreamSessionSummary", ID: "alnum:13",
			ARN:       "arn:{partition}:gameliftstreams:{region}:{account}:streamsession/{parent}/{id}",
			ARNMember: "Arn", Parent: "streamGroup", Limit: glsSessionLimit, Aliases: map[string]string{"ApplicationIdentifier": "ApplicationArn"},
			Generate: map[string]any{"StreamGroupId": "$parentId", "Status": "ERROR", "StatusReason": "placementTimeout",
				"ConnectionTimeoutSeconds": 120, "SessionLengthSeconds": 43200, "CreatedAt": "$now", "LastUpdatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: "application", Check: glsCheckApplication, Record: (*request).glsApplicationContent,
			AuthorizeResource: func(*request, string) string { return "*" }},
		{Name: "GetApplication", Kind: Read, Resource: "application", Lookup: "Identifier"},
		{Name: "ListApplications", Kind: List, Resource: "application", DefaultPage: glsDefaultPage, ListRequiresWildcard: true},
		{Name: "UpdateApplication", Kind: Update, Resource: "application", Lookup: "Identifier", Touch: []string{"LastUpdatedAt"},
			Fields: []string{"Description", "ApplicationLogPaths", "ApplicationLogOutputUri"}, Check: glsCheckLogPaths, Merged: glsMergedLogs},
		{Name: "DeleteApplication", Kind: Delete, Resource: "application", Lookup: "Identifier", CheckDelete: glsApplicationUnused},
		{Name: "CreateStreamGroup", Kind: Create, Described: true, Resource: "streamGroup", Handle: (*request).glsCreateStreamGroup},
		{Name: "GetStreamGroup", Kind: Read, Described: true, Resource: "streamGroup", Lookup: "Identifier", Handle: (*request).glsGetStreamGroup},
		{Name: "ListStreamGroups", Kind: List, Resource: "streamGroup", Described: true, Handle: (*request).glsListStreamGroups},
		{Name: "UpdateStreamGroup", Kind: Update, Described: true, Resource: "streamGroup", Lookup: "Identifier", Handle: (*request).glsUpdateStreamGroup},
		{Name: "DeleteStreamGroup", Kind: Delete, Described: true, Resource: "streamGroup", Lookup: "Identifier", Handle: (*request).glsDeleteStreamGroup},
		{Name: "AddStreamGroupLocations", Kind: Update, Resource: "streamGroup", Lookup: "Identifier", Handle: (*request).glsAddLocations},
		{Name: "RemoveStreamGroupLocations", Kind: Update, Resource: "streamGroup", Lookup: "Identifier", Handle: (*request).glsRemoveLocations},
		{Name: "AssociateApplications", Kind: Update, Resource: "streamGroup", Lookup: "Identifier", Handle: (*request).glsAssociate},
		{Name: "DisassociateApplications", Kind: Update, Resource: "streamGroup", Lookup: "Identifier", Handle: (*request).glsDisassociate},
		// The service authorization reference lists only the stream group for
		// the operations on its sessions, and no resource for the account list.
		// The offer in SignalRequest holds the client's ICE credentials: it is
		// not kept. glsSession checks Locations; no session is placed in one.
		{Name: "StartStreamSession", Kind: Create, Resource: "streamSession", Parent: "Identifier", AuthorizeChain: true, AuthorizeParent: true,
			Accept: []string{"SignalRequest", "Locations"}, Record: (*request).glsSession},
		{Name: "GetStreamSession", Kind: Read, Resource: "streamSession", Parent: "Identifier", AuthorizeChain: true, AuthorizeParent: true, Lookup: "StreamSessionIdentifier"},
		{Name: "ListStreamSessions", Kind: List, Resource: "streamSession", Parent: "Identifier", AuthorizeChain: true, AuthorizeParent: true,
			DefaultPage: glsDefaultPage, Filters: glsSessionFilters},
		{Name: "ListStreamSessionsByAccount", Kind: List, Resource: "streamSession", EveryParent: true, ListRequiresWildcard: true,
			DefaultPage: glsDefaultPage, Filters: glsSessionFilters},
		{Name: "TerminateStreamSession", Kind: Update, Resource: "streamSession", Parent: "Identifier", AuthorizeChain: true, AuthorizeParent: true, Lookup: "StreamSessionIdentifier",
			Touch: []string{"LastUpdatedAt"}, Set: map[string]any{"Status": "TERMINATED", "StatusReason": "apiTerminated"}},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: glsTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Check: glsTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn", Check: glsTaggable},
	},
	Bounds: []string{
		"CreateApplication checks that the executable exists in a local S3 bucket of the same Region: the application is READY when it does and ERROR with StatusReason accessDenied when it does not. Nothing is copied, cached or replicated, bucket policies are not evaluated, the executable's content is not inspected, and nothing is written to ApplicationLogOutputUri. Applications stored by an earlier version stay INITIALIZED and can be deleted but not associated.",
		"Stream groups keep their locations, capacities and associations and are ACTIVE as soon as the creating request completes; they expire 365 days after creation. No compute is provisioned, so AllocatedCapacity and IdleCapacity are never reported and the per-location GPU quotas are not enforced. The primary location is the request's Region, which must be a streaming location; the four primary-location endpoints are not enforced.",
		"A stream session is a record that never streams. StartStreamSession requires an ACTIVE stream group, an associated application and locations of the group, then answers ERROR with StatusReason placementTimeout at once, without waiting for the documented timeout, because no location has capacity. No session is ever ACTIVATING, ACTIVE or CONNECTED, and none has a Location, SignalResponse, WebSdkProtocolUrl, log file or exported files. SignalRequest is not parsed, stored or returned. TerminateStreamSession sets TERMINATED with apiTerminated. A stream group keeps at most 1000 sessions (a simulator bound), which are deleted with it.",
		"CreateStreamSessionConnection and ExportStreamSessionFiles return UnknownOperationException with HTTP 501: the simulator holds no WebRTC signaling, and no session produces files.",
		"IAM condition keys (aws:RequestTag, aws:TagKeys, aws:ResourceTag) are not evaluated.",
	},
}

func glsValidation(format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...)}
}

// glsTaggable keeps tags to applications and stream groups, the resources the
// tagging operations name.
func glsTaggable(input map[string]any) error {
	arn, _ := input["ResourceArn"].(string)
	if parts := strings.SplitN(arn, ":", 6); len(parts) == 6 && strings.HasPrefix(parts[5], "streamsession/") {
		return glsValidation("A stream session cannot be tagged.")
	}
	return nil
}

func glsNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

// glsContained reports whether a path stays inside the application's root
// folder: relative, with no parent segment.
func glsContained(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") || strings.HasPrefix(path, `\`) {
		return false
	}
	for _, segment := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if segment == ".." {
			return false
		}
	}
	return true
}

// glsCheckLogPaths requires every log path to stay inside the application
// root, as the ApplicationLogPaths reference requires paths relative to
// ApplicationSourceUri.
func glsCheckLogPaths(input map[string]any) error {
	paths, _ := input["ApplicationLogPaths"].([]any)
	for _, item := range paths {
		if path, _ := item.(string); !glsContained(path) {
			return glsValidation("ApplicationLogPaths entry %q must be relative to ApplicationSourceUri and stay inside it.", path)
		}
	}
	return nil
}

// glsMergedLogs applies the ApplicationLogOutputUri reference: the URI is
// "Required if you specify one or more ApplicationLogPaths".
func glsMergedLogs(document, _ map[string]any) error {
	paths, _ := document["ApplicationLogPaths"].([]any)
	if uri, _ := document["ApplicationLogOutputUri"].(string); len(paths) > 0 && uri == "" {
		return glsValidation("ApplicationLogOutputUri is required when ApplicationLogPaths lists a path.")
	}
	return nil
}

// glsCheckApplication validates the CreateApplication rules the official
// shapes cannot express. It reads no state.
func glsCheckApplication(input map[string]any) error {
	uri, _ := input["ApplicationSourceUri"].(string)
	if !glsSourceURI.MatchString(uri) {
		return glsValidation("ApplicationSourceUri must be an Amazon S3 URI such as s3://bucket/prefix.")
	}
	runtime, _ := input["RuntimeEnvironment"].(map[string]any)
	kind, _ := runtime["Type"].(string)
	version, _ := runtime["Version"].(string)
	if !slices.Contains(glsRuntimes[kind], version) {
		return glsValidation("RuntimeEnvironment %s version %s is not supported; supported versions are %s.", kind, version, strings.Join(glsRuntimes[kind], ", "))
	}
	executable, _ := input["ExecutablePath"].(string)
	if !glsContained(executable) {
		return glsValidation("ExecutablePath %q must be relative to ApplicationSourceUri and stay inside it.", executable)
	}
	if kind != "UBUNTU" {
		lower := strings.ToLower(executable)
		if !strings.HasSuffix(lower, ".exe") && !strings.HasSuffix(lower, ".cmd") && !strings.HasSuffix(lower, ".bat") {
			return glsValidation("ExecutablePath %s must end with .exe, .cmd or .bat for a %s application.", executable, kind)
		}
	}
	if err := glsCheckLogPaths(input); err != nil {
		return err
	}
	return glsMergedLogs(input, nil)
}

// glsExecutableKey returns the bucket and the object key of the executable.
func glsExecutableKey(document map[string]any) (string, string) {
	uri, _ := document["ApplicationSourceUri"].(string)
	match := glsSourceURI.FindStringSubmatch(uri)
	if match == nil {
		return "", ""
	}
	prefix := strings.TrimPrefix(match[2], "/")
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	executable, _ := document["ExecutablePath"].(string)
	return match[1], prefix + strings.ReplaceAll(executable, `\`, "/")
}

// glsSession checks a new stream session against its stream group and names
// its application by ARN.
func (q *request) glsSession(tx *sql.Tx, r *row) error {
	group, err := find(tx, gameLiftStreamsModel, r.Region, "streamGroup", "", r.Parent)
	if errors.Is(err, sql.ErrNoRows) {
		return glsNotFound("Stream group %s no longer exists.", r.Parent)
	}
	if err != nil {
		return err
	}
	if err := q.glsRequireActive(group); err != nil {
		return err
	}
	identifier, _ := r.Document["ApplicationArn"].(string)
	app, err := q.glsApplication(tx, identifier, "")
	if err != nil {
		return err
	}
	if !slices.Contains(glsStrings(group.Document["AssociatedApplications"]), app.ARN) {
		return glsValidation("Application %s is not associated with stream group %s; associate it before starting a stream session.", app.ID, group.ID)
	}
	r.Document["ApplicationArn"] = app.ARN
	return glsRequireLocations(group, glsStrings(q.input["Locations"]))
}

// glsApplicationContent sets a new application's status from the local S3
// store. Without the bridge the application stays INITIALIZED.
func (q *request) glsApplicationContent(tx *sql.Tx, r *row) error {
	if q.e.cfg.GameLiftStreamsContent == nil {
		return nil
	}
	bucket, key := glsExecutableKey(r.Document)
	bucketFound, objectFound, err := q.e.cfg.GameLiftStreamsContent(q.ctx, tx, r.Region, bucket, key)
	if err != nil {
		return err
	}
	if bucketFound && objectFound {
		r.Document["Status"] = "READY"
		r.Document["ReplicationStatuses"] = []any{map[string]any{"Location": r.Region, "Status": "COMPLETED"}}
		return nil
	}
	r.Document["Status"] = "ERROR"
	r.Document["StatusReason"] = "accessDenied"
	return nil
}

// glsApplicationUnused applies the DeleteApplication rule that an
// application linked to a stream group, or the default application of one,
// cannot be deleted. The default application is always linked.
func glsApplicationUnused(_ querier, r row) error {
	if groups, _ := r.Document["AssociatedStreamGroups"].([]any); len(groups) > 0 {
		return glsValidation("Application %s is associated with %d stream group(s); disassociate it or delete the stream groups first.", r.ID, len(groups))
	}
	return nil
}

// ----- stream groups -----

func glsTenancy(class string) int64 {
	if strings.HasSuffix(class, "_high") {
		return 2
	}
	return 1
}

func glsTime(text any) time.Time {
	s, _ := text.(string)
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// glsStatus evaluates a stored stream group's status on read.
func (q *request) glsStatus(document map[string]any) string {
	if expires := glsTime(document["ExpiresAt"]); !expires.IsZero() && !q.now().Before(expires) {
		return "EXPIRED"
	}
	status, _ := document["Status"].(string)
	return status
}

// glsView copies a stored stream group for output with its evaluated status.
func (q *request) glsView(r row) row {
	view := map[string]any{}
	for key, value := range r.Document {
		view[key] = value
	}
	view["Status"] = q.glsStatus(r.Document)
	r.Document = view
	return r
}

// glsRequireActive refuses a change to a stream group that is not ACTIVE;
// the references of every changing operation require ACTIVE status.
func (q *request) glsRequireActive(r row) error {
	if status := q.glsStatus(r.Document); status != "ACTIVE" {
		return glsValidation("Stream group %s is %s; it must be ACTIVE for %s.", r.ID, status, q.op.Name)
	}
	return nil
}

// glsCapacities validates LocationConfigurations against the stream class.
// Each element becomes a stored location state; a capacity the request
// omits comes from previous, or from the documented defaults.
func glsCapacities(class string, configs []any, previous map[string]map[string]any) ([]map[string]any, error) {
	tenancy := glsTenancy(class)
	seen := map[string]bool{}
	out := make([]map[string]any, 0, len(configs))
	for _, item := range configs {
		config, _ := item.(map[string]any)
		name, _ := config["LocationName"].(string)
		if !slices.Contains(glsLocations, name) {
			return nil, glsValidation("Location %s is not an Amazon GameLift Streams streaming location.", name)
		}
		if seen[name] {
			return nil, glsValidation("Location %s is listed more than once.", name)
		}
		seen[name] = true
		alwaysOn, onDemand := tenancy, int64(0)
		if old := previous[name]; old != nil {
			alwaysOn, _ = int64Of(old["AlwaysOnCapacity"])
			onDemand, _ = int64Of(old["OnDemandCapacity"])
		}
		for member, target := range map[string]*int64{"AlwaysOnCapacity": &alwaysOn, "OnDemandCapacity": &onDemand} {
			if value, ok := config[member].(int64); ok {
				if value%tenancy != 0 {
					return nil, glsValidation("%s %d for %s must be a multiple of %d, the tenancy of stream class %s.", member, value, name, tenancy, class)
				}
				*target = value
			}
		}
		out = append(out, map[string]any{"LocationName": name, "Status": "ACTIVE", "AlwaysOnCapacity": alwaysOn, "OnDemandCapacity": onDemand, "RequestedCapacity": alwaysOn})
	}
	return out, nil
}

func int64Of(value any) (int64, bool) {
	n, ok := Number(value)
	return int64(n), ok
}

func glsLocationsOf(document map[string]any) []map[string]any {
	items, _ := document["LocationStates"].([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if location, ok := item.(map[string]any); ok {
			out = append(out, location)
		}
	}
	return out
}

// glsRequireLocations refuses a location the stream group does not have.
func glsRequireLocations(group row, names []string) error {
	current := glsLocationsOf(group.Document)
	for _, name := range names {
		if !slices.ContainsFunc(current, func(location map[string]any) bool { return location["LocationName"] == name }) {
			return glsValidation("Location %s is not in stream group %s.", name, group.ID)
		}
	}
	return nil
}

func glsAnyList[T any](items []T) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

func glsStrings(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// glsActivating marks the named locations ACTIVATING in a response copy: the
// create and add references set that status, and the location is ACTIVE on
// the next read because nothing is provisioned.
func glsActivating(locations []map[string]any, names map[string]bool) []any {
	out := make([]any, 0, len(locations))
	for _, location := range locations {
		copied := map[string]any{}
		for key, value := range location {
			copied[key] = value
		}
		if names[location["LocationName"].(string)] {
			copied["Status"] = "ACTIVATING"
		}
		out = append(out, copied)
	}
	return out
}

// glsApplication resolves an application identifier (ID or ARN) of this
// Region after authorizing action on it (none when action is empty); a
// missing application is authorized against its would-be ARN first, so a
// denied caller learns nothing.
func (q *request) glsApplication(tx querier, identifier, action string) (row, error) {
	res := q.b.spec.resource("application")
	r, err := find(tx, gameLiftStreamsModel, q.region, "application", "", identifier)
	target := identifier
	if err == nil {
		target = r.ARN
	} else if !strings.HasPrefix(identifier, "arn:") {
		target = q.formatARN(res, identifier, identifier, nil)
	}
	if !errors.Is(err, sql.ErrNoRows) && err != nil {
		return row{}, err
	}
	if action != "" {
		if denied := q.authorizeAction("gameliftstreams:"+action, target); denied != nil {
			return row{}, denied
		}
	}
	if err != nil {
		return row{}, glsNotFound("Application %s does not exist.", identifier)
	}
	return r, nil
}

// glsLink records an association on both rows inside tx and makes the
// application the default when the group has none.
func glsLink(tx *sql.Tx, group *row, app row) error {
	apps := glsStrings(group.Document["AssociatedApplications"])
	if !slices.Contains(apps, app.ARN) {
		group.Document["AssociatedApplications"] = glsAnyList(append(apps, app.ARN))
		groups := glsStrings(app.Document["AssociatedStreamGroups"])
		app.Document["AssociatedStreamGroups"] = glsAnyList(append(groups, group.ARN))
		if err := updateRow(tx, app); err != nil {
			return err
		}
	}
	if _, ok := group.Document["DefaultApplication"]; !ok {
		group.Document["DefaultApplication"] = map[string]any{"Id": app.ID, "Arn": app.ARN}
	}
	return nil
}

// glsUnlink removes an association from both rows inside tx and picks the
// first remaining application as the default when the default is removed.
func glsUnlink(tx *sql.Tx, group *row, app row) error {
	apps := slices.DeleteFunc(glsStrings(group.Document["AssociatedApplications"]), func(arn string) bool { return arn == app.ARN })
	group.Document["AssociatedApplications"] = glsAnyList(apps)
	groups := slices.DeleteFunc(glsStrings(app.Document["AssociatedStreamGroups"]), func(arn string) bool { return arn == group.ARN })
	app.Document["AssociatedStreamGroups"] = glsAnyList(groups)
	if err := updateRow(tx, app); err != nil {
		return err
	}
	if current, _ := group.Document["DefaultApplication"].(map[string]any); current["Arn"] == app.ARN {
		delete(group.Document, "DefaultApplication")
		if len(apps) > 0 {
			next, err := findARN(tx, gameLiftStreamsModel, apps[0])
			if err != nil {
				return err
			}
			group.Document["DefaultApplication"] = map[string]any{"Id": next.ID, "Arn": next.ARN}
		}
	}
	return nil
}

// glsReadyApplication re-reads an application in tx and requires READY,
// as CreateStreamGroup, UpdateStreamGroup and AssociateApplications do.
func (q *request) glsReadyApplication(tx *sql.Tx, arn string) (row, error) {
	app, err := findARN(tx, gameLiftStreamsModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "conflict", message: "The application changed concurrently; read it again before retrying."}
	}
	if err != nil {
		return row{}, err
	}
	if status, _ := app.Document["Status"].(string); status != "READY" {
		return row{}, glsValidation("Application %s is %s; only a READY application can be used by a stream group.", app.ID, status)
	}
	return app, nil
}

func (q *request) glsCreateStreamGroup() (map[string]any, error) {
	res := q.resource()
	id, err := newID(res.ID, "")
	if err != nil {
		return nil, err
	}
	arn := q.formatARN(res, id, id, nil)
	class, _ := q.input["StreamClass"].(string)
	configs, _ := q.input["LocationConfigurations"].([]any)
	primary := false
	for _, item := range configs {
		primary = primary || item.(map[string]any)["LocationName"] == q.region
	}
	if !primary {
		// The primary location is the Region the group is created in.
		configs = append([]any{map[string]any{"LocationName": q.region}}, configs...)
	}
	locations, err := glsCapacities(class, configs, nil)
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	if raw, ok := q.input["Tags"].(map[string]any); ok {
		for key, value := range raw {
			tags[key] = value.(string)
		}
	}
	// The service authorization reference lists no resource for
	// CreateStreamGroup, and TagResource and AssociateApplications as
	// authorized actions beside it.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("gameliftstreams:TagResource", arn); err != nil {
			return nil, err
		}
	}
	var defaultApp row
	defaultID, hasDefault := q.input["DefaultApplicationIdentifier"].(string)
	if hasDefault {
		if defaultApp, err = q.glsApplication(q.readStore(), defaultID, "AssociateApplications"); err != nil {
			return nil, err
		}
		if err := q.authorizeAction("gameliftstreams:AssociateApplications", arn); err != nil {
			return nil, err
		}
	}
	token, hasToken := q.input["ClientToken"].(string)
	now := q.now()
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if hasToken {
			replayed, found, err := q.glsReplay(tx, token)
			if err != nil || found {
				if found {
					out = q.output(q.glsView(replayed), nil)
				}
				return err
			}
		}
		count, err := countKind(tx, gameLiftStreamsModel, q.region, "streamGroup", "")
		if err != nil {
			return err
		}
		if count >= glsStreamGroupQuota {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("This Region already has %d stream groups, the default quota.", glsStreamGroupQuota)}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		created := now.Format(time.RFC3339Nano)
		group := row{Service: gameLiftStreamsModel, Region: q.region, Kind: "streamGroup", ID: id, Name: id, ARN: arn, Tags: tags, Seq: seq, Generation: 1,
			Document: map[string]any{"Arn": arn, "Id": id, "StreamClass": class, "Status": "ACTIVE", "LocationStates": glsAnyList(locations),
				"CreatedAt": created, "LastUpdatedAt": created, "ExpiresAt": now.Add(glsLifetime).Format(time.RFC3339Nano), "AssociatedApplications": []any{}}}
		if description, ok := q.input["Description"]; ok {
			group.Document["Description"] = description
		}
		if hasDefault {
			app, err := q.glsReadyApplication(tx, defaultApp.ARN)
			if err != nil {
				return err
			}
			if err := glsLink(tx, &group, app); err != nil {
				return err
			}
		}
		if err := insertRow(tx, group); err != nil {
			return err
		}
		if hasToken {
			if err := q.glsRemember(tx, token, arn); err != nil {
				return err
			}
		}
		view := q.glsView(group)
		view.Document["Status"] = "ACTIVATING"
		names := map[string]bool{}
		for _, location := range locations {
			names[location["LocationName"].(string)] = true
		}
		view.Document["LocationStates"] = glsActivating(locations, names)
		out = q.output(view, nil)
		return nil
	})
	return out, err
}

// glsReplay returns the stream group a client token already created, or
// refuses the token reused with other parameters. The lookup and the purge
// in glsRemember use the same lifetime.
func (q *request) glsReplay(tx *sql.Tx, token string) (row, bool, error) {
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		gameLiftStreamsModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	if err != nil {
		return row{}, false, err
	}
	if previous != fingerprint(q.input, "ClientToken") {
		return row{}, false, &fault{kind: "conflict", code: "ConflictException", message: "The client token was already used with different parameters."}
	}
	existing, err := findARN(tx, gameLiftStreamsModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, &fault{kind: "conflict", code: "ConflictException", message: "The stream group created with this client token no longer exists."}
	}
	return existing, err == nil, err
}

func (q *request) glsRemember(tx *sql.Tx, token, arn string) error {
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "The simulator client-token budget is exhausted."}
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		gameLiftStreamsModel, q.region, q.op.Name, token, fingerprint(q.input, "ClientToken"), arn, q.now().Unix()))
}

func (q *request) glsGetStreamGroup() (map[string]any, error) {
	group, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	return q.output(q.glsView(group), nil), nil
}

func (q *request) glsListStreamGroups() (map[string]any, error) {
	limit := glsDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		if n < 1 {
			return nil, glsValidation("MaxResults must be at least 1.")
		}
		limit = int(min(n, maxListLimit))
	}
	start := int64(0)
	if text, ok := q.input["NextToken"].(string); ok {
		after, valid := pageAfter(text, q.op.Name, q.region, "")
		if !valid {
			return nil, glsValidation("NextToken is not valid for this request.")
		}
		start = after
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.readStore(), gameLiftStreamsModel, q.region, "streamGroup", "")
	if err != nil {
		return nil, err
	}
	page := []row{}
	for _, r := range rows {
		if r.Seq > start {
			page = append(page, q.glsView(r))
		}
	}
	next := ""
	if len(page) > limit {
		page = page[:limit]
		next = pageToken(q.op.Name, q.region, "", page[len(page)-1].Seq)
	}
	return q.listOutput(page, nil, "NextToken", next), nil
}

// glsLockedGroup re-reads the looked-up stream group in tx so a concurrent
// change fails the write instead of being overwritten.
func glsLockedGroup(tx *sql.Tx, looked row) (row, error) {
	group, err := findARN(tx, gameLiftStreamsModel, looked.ARN)
	if errors.Is(err, sql.ErrNoRows) || err == nil && group.Generation != looked.Generation {
		return row{}, &fault{kind: "conflict", code: "ConflictException", message: "The stream group changed concurrently; read it again before retrying."}
	}
	return group, err
}

func (q *request) glsUpdateStreamGroup() (map[string]any, error) {
	looked, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	var defaultApp row
	defaultID, hasDefault := q.input["DefaultApplicationIdentifier"].(string)
	if hasDefault {
		// The authorization reference lists only the stream group for
		// UpdateStreamGroup, so the application is resolved without a
		// further IAM check.
		if defaultApp, err = q.glsApplication(q.readStore(), defaultID, ""); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		group, err := glsLockedGroup(tx, looked)
		if err != nil {
			return err
		}
		if err := q.glsRequireActive(group); err != nil {
			return err
		}
		if configs, ok := q.input["LocationConfigurations"].([]any); ok {
			current := glsLocationsOf(group.Document)
			byName := map[string]map[string]any{}
			for _, location := range current {
				byName[location["LocationName"].(string)] = location
			}
			class, _ := group.Document["StreamClass"].(string)
			changed, err := glsCapacities(class, configs, byName)
			if err != nil {
				return err
			}
			for _, location := range changed {
				name := location["LocationName"].(string)
				if byName[name] == nil {
					return glsValidation("Location %s is not in stream group %s; add it with AddStreamGroupLocations.", name, group.ID)
				}
				location["Status"] = byName[name]["Status"]
				byName[name] = location
			}
			for i, location := range current {
				current[i] = byName[location["LocationName"].(string)]
			}
			group.Document["LocationStates"] = glsAnyList(current)
		}
		if description, ok := q.input["Description"]; ok {
			group.Document["Description"] = description
		}
		if hasDefault {
			app, err := q.glsReadyApplication(tx, defaultApp.ARN)
			if err != nil {
				return err
			}
			if !slices.Contains(glsStrings(group.Document["AssociatedApplications"]), app.ARN) {
				return glsValidation("Application %s is not associated with stream group %s; associate it before making it the default.", app.ID, group.ID)
			}
			group.Document["DefaultApplication"] = map[string]any{"Id": app.ID, "Arn": app.ARN}
		}
		group.Document["LastUpdatedAt"] = q.now().Format(time.RFC3339Nano)
		if err := updateRow(tx, group); err != nil {
			return err
		}
		out = q.output(q.glsView(group), nil)
		return nil
	})
	return out, err
}

func (q *request) glsDeleteStreamGroup() (map[string]any, error) {
	looked, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		group, err := glsLockedGroup(tx, looked)
		if err != nil {
			return err
		}
		// DeleteStreamGroup removes all information related to the group: its
		// sessions and every association that refers to it.
		for _, arn := range glsStrings(group.Document["AssociatedApplications"]) {
			app, err := findARN(tx, gameLiftStreamsModel, arn)
			if err != nil {
				return err
			}
			app.Document["AssociatedStreamGroups"] = glsAnyList(slices.DeleteFunc(glsStrings(app.Document["AssociatedStreamGroups"]), func(s string) bool { return s == group.ARN }))
			if err := updateRow(tx, app); err != nil {
				return err
			}
		}
		if err := deleteChildren(tx, group.Service, group.Region, group.ID, q.children(q.resource())); err != nil {
			return err
		}
		return deleteRow(tx, group)
	})
	return map[string]any{}, err
}

func (q *request) glsAddLocations() (map[string]any, error) {
	looked, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	configs, _ := q.input["LocationConfigurations"].([]any)
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		group, err := glsLockedGroup(tx, looked)
		if err != nil {
			return err
		}
		if err := q.glsRequireActive(group); err != nil {
			return err
		}
		class, _ := group.Document["StreamClass"].(string)
		added, err := glsCapacities(class, configs, nil)
		if err != nil {
			return err
		}
		current := glsLocationsOf(group.Document)
		names := map[string]bool{}
		for _, location := range added {
			name := location["LocationName"].(string)
			for _, existing := range current {
				if existing["LocationName"] == name {
					return glsValidation("Location %s is already in stream group %s.", name, group.ID)
				}
			}
			names[name] = true
		}
		group.Document["LocationStates"] = glsAnyList(append(current, added...))
		group.Document["LastUpdatedAt"] = q.now().Format(time.RFC3339Nano)
		if err := updateRow(tx, group); err != nil {
			return err
		}
		out = map[string]any{"Identifier": group.ARN, "Locations": glsActivating(added, names)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.glsProject(out)
}

func (q *request) glsProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid Amazon GameLift Streams output")
	}
	return projected.(map[string]any), nil
}

func (q *request) glsRemoveLocations() (map[string]any, error) {
	looked, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	removing := glsStrings(q.input["Locations"])
	err = q.commit(func(tx *sql.Tx) error {
		group, err := glsLockedGroup(tx, looked)
		if err != nil {
			return err
		}
		if err := q.glsRequireActive(group); err != nil {
			return err
		}
		if slices.Contains(removing, group.Region) {
			return glsValidation("Location %s is the primary location of stream group %s and cannot be removed.", group.Region, group.ID)
		}
		if err := glsRequireLocations(group, removing); err != nil {
			return err
		}
		kept := slices.DeleteFunc(glsLocationsOf(group.Document), func(location map[string]any) bool {
			return slices.Contains(removing, location["LocationName"].(string))
		})
		group.Document["LocationStates"] = glsAnyList(kept)
		group.Document["LastUpdatedAt"] = q.now().Format(time.RFC3339Nano)
		return updateRow(tx, group)
	})
	return map[string]any{}, err
}

// glsApplications authorizes action on every requested application and
// resolves them, without duplicates, in request order.
func (q *request) glsApplications(action string) ([]row, error) {
	apps := []row{}
	seen := map[string]bool{}
	for _, identifier := range glsStrings(q.input["ApplicationIdentifiers"]) {
		app, err := q.glsApplication(q.readStore(), identifier, action)
		if err != nil {
			return nil, err
		}
		if !seen[app.ARN] {
			seen[app.ARN] = true
			apps = append(apps, app)
		}
	}
	return apps, nil
}

func (q *request) glsAssociate() (map[string]any, error) {
	looked, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	apps, err := q.glsApplications("AssociateApplications")
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		group, err := glsLockedGroup(tx, looked)
		if err != nil {
			return err
		}
		if err := q.glsRequireActive(group); err != nil {
			return err
		}
		if !q.now().Before(glsTime(group.Document["CreatedAt"]).Add(glsAssociationAge)) {
			return glsValidation("Stream group %s is older than 180 days and can no longer take new application associations.", group.ID)
		}
		arns := []any{}
		for _, requested := range apps {
			app, err := q.glsReadyApplication(tx, requested.ARN)
			if err != nil {
				return err
			}
			if err := glsLink(tx, &group, app); err != nil {
				return err
			}
			arns = append(arns, app.ARN)
		}
		group.Document["LastUpdatedAt"] = q.now().Format(time.RFC3339Nano)
		if err := updateRow(tx, group); err != nil {
			return err
		}
		out = map[string]any{"Arn": group.ARN, "ApplicationArns": arns}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.glsProject(out)
}

func (q *request) glsDisassociate() (map[string]any, error) {
	looked, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	apps, err := q.glsApplications("DisassociateApplications")
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		group, err := glsLockedGroup(tx, looked)
		if err != nil {
			return err
		}
		if err := q.glsRequireActive(group); err != nil {
			return err
		}
		arns := []any{}
		for _, requested := range apps {
			if !slices.Contains(glsStrings(group.Document["AssociatedApplications"]), requested.ARN) {
				continue
			}
			app, err := findARN(tx, gameLiftStreamsModel, requested.ARN)
			if err != nil {
				return err
			}
			if err := glsUnlink(tx, &group, app); err != nil {
				return err
			}
			arns = append(arns, app.ARN)
		}
		group.Document["LastUpdatedAt"] = q.now().Format(time.RFC3339Nano)
		if err := updateRow(tx, group); err != nil {
			return err
		}
		out = map[string]any{"Arn": group.ARN, "ApplicationArns": arns}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.glsProject(out)
}
