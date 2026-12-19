package catalog

import (
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

type wspWorkspace struct {
	ID, Directory, Bundle, User, State string
	Changed                            int64
	Doc                                map[string]any
}

const wspWorkspaceColumns = "id,directory,bundle,user,state,changed,doc"

func wspScanWorkspace(s scanner) (wspWorkspace, error) {
	var w wspWorkspace
	var raw string
	if err := s.Scan(&w.ID, &w.Directory, &w.Bundle, &w.User, &w.State, &w.Changed, &raw); err != nil {
		return w, err
	}
	doc, err := wspDecode(raw)
	w.Doc = doc
	return w, err
}

func (w wspWorkspace) view(now time.Time) (map[string]any, bool) {
	state, gone := wspSettled(w.State, w.Changed, now)
	out := map[string]any{}
	for k, v := range w.Doc {
		out[k] = v
	}
	out["WorkspaceId"], out["DirectoryId"], out["BundleId"], out["UserName"], out["State"] = w.ID, w.Directory, w.Bundle, w.User, state
	return out, gone
}

func (w wspWorkspace) runningMode() string {
	properties, _ := w.Doc["WorkspaceProperties"].(map[string]any)
	mode, _ := properties["RunningMode"].(string)
	return mode
}

// wspRequestRefusal is why the simulator refuses a WorkspaceRequest member
// before anything is read or written, or "".
func wspRequestRefusal(request map[string]any) string {
	if tags, _ := request["Tags"].([]any); len(tags) > 0 {
		return "The simulator does not implement the WorkSpaces tag APIs, so tags cannot be stored."
	}
	user, _ := request["UserName"].(string)
	if _, named := request["WorkspaceName"]; named || user == "[UNDEFINED]" {
		return "User-decoupled WorkSpaces are only supported by Amazon WorkSpaces Core."
	}
	if wspText("UserName", user) != nil {
		return "UserName must not contain control characters."
	}
	if _, ok := request["Ipv6Address"]; ok {
		return "IPv6 addresses are not assigned: no network interface exists."
	}
	_, key := request["VolumeEncryptionKey"]
	root, _ := request["RootVolumeEncryptionEnabled"].(bool)
	userVolume, _ := request["UserVolumeEncryptionEnabled"].(bool)
	if key || root || userVolume {
		return "Volume encryption is not modelled: no volume exists."
	}
	properties, _ := request["WorkspaceProperties"].(map[string]any)
	for _, member := range []string{"OperatingSystemName", "GlobalAccelerator"} {
		if _, ok := properties[member]; ok {
			return member + " is not modelled."
		}
	}
	switch properties["RunningMode"] {
	case "MANUAL":
		return "The MANUAL running mode is only supported by Amazon WorkSpaces Core."
	}
	if timeout, ok := properties["RunningModeAutoStopTimeoutInMinutes"].(int64); ok && (timeout <= 0 || timeout%60 != 0) {
		return "RunningModeAutoStopTimeoutInMinutes is configured in 60-minute intervals."
	}
	return ""
}

// wspProtocols is the protocol of a WorkSpace launched from an image: images
// imported with a _WSP ingestion process use DCV (WSP), the others PCoIP.
func wspProtocols(process string) []any {
	if strings.HasSuffix(process, "_WSP") {
		return []any{"WSP"}
	}
	return []any{"PCOIP"}
}

// wspCapacityGib reads a stored bundle volume capacity.
func wspCapacityGib(doc map[string]any, member string) (int64, bool) {
	storage, _ := doc[member].(map[string]any)
	capacity, _ := storage["Capacity"].(string)
	n, err := strconv.ParseInt(capacity, 10, 64)
	return n, err == nil
}

// wspProperties derives the WorkSpace properties from the bundle and the
// request, or says why the request does not match the bundle.
func wspProperties(request map[string]any, bundle wspBundle, process string) (map[string]any, string) {
	given, _ := request["WorkspaceProperties"].(map[string]any)
	mode, _ := given["RunningMode"].(string)
	if mode == "" {
		mode = "ALWAYS_ON"
	}
	out := map[string]any{"RunningMode": mode, "ComputeTypeName": wspCompute(bundle.Doc), "Protocols": wspProtocols(process)}
	if timeout, ok := given["RunningModeAutoStopTimeoutInMinutes"]; ok {
		out["RunningModeAutoStopTimeoutInMinutes"] = timeout
	} else if mode == "AUTO_STOP" {
		// The AutoStop time is 1 hour by default (Manage the running mode).
		out["RunningModeAutoStopTimeoutInMinutes"] = int64(60)
	}
	for member, storage := range map[string]string{"RootVolumeSizeGib": "RootStorage", "UserVolumeSizeGib": "UserStorage"} {
		if size, ok := wspCapacityGib(bundle.Doc, storage); ok {
			out[member] = size
		}
	}
	for _, member := range []string{"ComputeTypeName", "RootVolumeSizeGib", "UserVolumeSizeGib"} {
		if value, ok := given[member]; ok && value != out[member] {
			return nil, member + " must match the bundle " + bundle.ID + "."
		}
	}
	if protocols, ok := given["Protocols"]; ok && !slices.Equal(wspStrings(protocols), wspStrings(out["Protocols"])) {
		return nil, "Protocols must match the protocol of the bundle's image."
	}
	return out, ""
}

func (q *request) wspCreateWorkspaces() (map[string]any, error) {
	requests := q.input["Workspaces"].([]any)
	for _, item := range requests {
		if reason := wspRequestRefusal(item.(map[string]any)); reason != "" {
			return nil, wspInvalid("%s", reason)
		}
	}
	ids := make([]string, len(requests))
	for i, item := range requests {
		request := item.(map[string]any)
		id, err := newID("alnum:9:ws-", "")
		if err != nil {
			return nil, err
		}
		ids[i] = id
		for _, arn := range []string{q.wspARN("directory", request["DirectoryId"].(string)), q.wspARN("workspacebundle", request["BundleId"].(string)), q.wspARN("workspace", id)} {
			if err := q.authorize(arn); err != nil {
				return nil, err
			}
		}
	}
	failed, pending := []any{}, []any{}
	err := q.commit(func(tx *sql.Tx) error {
		failed, pending = []any{}, []any{}
		if err := q.wspPurge(tx); err != nil {
			return err
		}
		for i, item := range requests {
			request := item.(map[string]any)
			workspace, code, message, err := q.wspCreateOne(tx, ids[i], request)
			if err != nil {
				return err
			}
			if code != "" {
				failed = append(failed, map[string]any{"WorkspaceRequest": request, "ErrorCode": code, "ErrorMessage": message})
				continue
			}
			pending = append(pending, workspace)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FailedRequests": failed, "PendingRequests": pending}, nil
}

// wspCreateOne stores one WorkSpace, or reports why the request failed.
func (q *request) wspCreateOne(tx *sql.Tx, id string, request map[string]any) (map[string]any, string, string, error) {
	directoryID, bundleID, user := request["DirectoryId"].(string), request["BundleId"].(string), request["UserName"].(string)
	directory, err := wspScanDirectory(tx.QueryRowContext(q.ctx, "SELECT id,state,changed,doc FROM aws_wsp_directories WHERE region=? AND id=?", q.region, directoryID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "ResourceNotFoundException", "The directory " + directoryID + " is not registered.", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	if state, _ := wspSettled(directory.State, directory.Changed, q.now()); state != "REGISTERED" {
		return nil, "InvalidResourceStateException", "The directory " + directoryID + " is " + state + ".", nil
	}
	if directory.Doc["WorkspaceType"] == "POOLS" {
		return nil, "InvalidParameterValuesException", "The directory " + directoryID + " is registered for WorkSpaces Pools.", nil
	}
	var bundle wspBundle
	var raw, process string
	err = tx.QueryRowContext(q.ctx, "SELECT b.id,b.name,b.image,b.doc,json_extract(i.doc,'$.IngestionProcess') FROM aws_wsp_bundles b JOIN aws_wsp_images i ON i.region=b.region AND i.id=b.image WHERE b.region=? AND b.id=?", q.region, bundleID).Scan(&bundle.ID, &bundle.Name, &bundle.Image, &raw, &process)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "ResourceNotFoundException", "The bundle " + bundleID + " does not exist.", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	if bundle.Doc, err = wspDecode(raw); err != nil {
		return nil, "", "", err
	}
	properties, reason := wspProperties(request, bundle, process)
	if reason != "" {
		return nil, "InvalidParameterValuesException", reason, nil
	}
	if compute := wspCompute(bundle.Doc); slices.Contains(wspZeroQuotaCompute, compute) {
		return nil, "ResourceLimitExceededException", "The documented default quota of " + compute + " WorkSpaces is 0.", nil
	}
	var live int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_wsp_workspaces WHERE region=? AND NOT (state='TERMINATING' AND changed<=?)", q.region, q.now().UnixMilli()-wspSettleInterval.Milliseconds()).Scan(&live); err != nil {
		return nil, "", "", err
	}
	if live >= wspQuotaWorkspaces {
		return nil, "ResourceLimitExceededException", "This Region already has " + strconv.Itoa(live) + " WorkSpaces; the documented default quota is " + strconv.Itoa(wspQuotaWorkspaces) + ".", nil
	}
	doc := map[string]any{"WorkspaceProperties": properties, "RootVolumeEncryptionEnabled": false, "UserVolumeEncryptionEnabled": false}
	if subnets := wspStrings(directory.Doc["SubnetIds"]); len(subnets) > 0 {
		doc["SubnetId"] = subnets[0]
	}
	encoded, err := wspEncode(doc)
	if err != nil {
		return nil, "", "", err
	}
	w := wspWorkspace{ID: id, Directory: directoryID, Bundle: bundleID, User: user, State: "PENDING", Changed: q.now().UnixMilli(), Doc: doc}
	if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wsp_workspaces(region,id,directory,bundle,user,state,changed,doc) VALUES(?,?,?,?,?,?,?,?)", q.region, w.ID, w.Directory, w.Bundle, w.User, w.State, w.Changed, encoded)); err != nil {
		return nil, "", "", err
	}
	view, _ := w.view(q.now())
	return view, "", "", nil
}

func (q *request) wspDescribeWorkspaces() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	ids := wspStrings(q.input["WorkspaceIds"])
	directory, _ := q.input["DirectoryId"].(string)
	user, hasUser := q.input["UserName"].(string)
	bundle, _ := q.input["BundleId"].(string)
	// No user-decoupled WorkSpace exists, so a WorkspaceName matches none.
	_, hasName := q.input["WorkspaceName"].(string)
	filters := 0
	for _, set := range []bool{len(ids) > 0, directory != "", bundle != "", hasName} {
		if set {
			filters++
		}
	}
	if filters > 1 {
		return nil, wspInvalid("Use only one of WorkspaceIds, DirectoryId, BundleId and WorkspaceName.")
	}
	if hasUser && directory == "" {
		return nil, wspInvalid("UserName must be specified with DirectoryId.")
	}
	size, after, err := q.wspPageInput("Limit")
	if err != nil {
		return nil, err
	}
	items := []map[string]any{}
	err = q.wspRead(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.ctx, "SELECT "+wspWorkspaceColumns+" FROM aws_wsp_workspaces WHERE region=? ORDER BY id", q.region)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			w, err := wspScanWorkspace(rows)
			if err != nil {
				return err
			}
			view, gone := w.view(q.now())
			// The directory user name is not case-sensitive (CreateWorkspaces UserName).
			if gone || len(ids) > 0 && !slices.Contains(ids, w.ID) || directory != "" && w.Directory != directory ||
				hasUser && !strings.EqualFold(w.User, user) || bundle != "" && w.Bundle != bundle || hasName {
				continue
			}
			items = append(items, view)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	wspPage(items, "WorkspaceId", size, after, out, "Workspaces")
	return out, nil
}

// wspChanges lists the documented preconditions of the three state changes:
// the running modes and current states they accept and the state they start.
var wspChanges = map[string]struct {
	member string
	modes  []string // nil accepts every running mode
	from   []string // nil accepts every state but the refused ones
	refuse []string
	to     string
}{
	// StartWorkspaces: running mode AutoStop or Manual and state STOPPED.
	"StartWorkspaces": {member: "StartWorkspaceRequests", modes: []string{"AUTO_STOP", "MANUAL"}, from: []string{"STOPPED"}, to: "STARTING"},
	// StopWorkspaces: running mode AutoStop or Manual and state AVAILABLE, IMPAIRED, UNHEALTHY or ERROR.
	"StopWorkspaces": {member: "StopWorkspaceRequests", modes: []string{"AUTO_STOP", "MANUAL"}, from: []string{"AVAILABLE", "IMPAIRED", "UNHEALTHY", "ERROR"}, to: "STOPPING"},
	// TerminateWorkspaces: any state except SUSPENDED.
	"TerminateWorkspaces": {member: "TerminateWorkspaceRequests", refuse: []string{"SUSPENDED"}, to: "TERMINATING"},
}

func (q *request) wspChangeWorkspaces() (map[string]any, error) {
	change := wspChanges[q.op.Name]
	failed := []any{}
	ids := []string{}
	for _, item := range q.input[change.member].([]any) {
		id, ok := item.(map[string]any)["WorkspaceId"].(string)
		if !ok {
			failed = append(failed, map[string]any{"ErrorCode": "InvalidParameterValuesException", "ErrorMessage": "WorkspaceId is required."})
			continue
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if err := q.authorize(q.wspARN("workspace", id)); err != nil {
			return nil, err
		}
	}
	var results []any
	err := q.commit(func(tx *sql.Tx) error {
		results = slices.Clone(failed)
		if err := q.wspPurge(tx); err != nil {
			return err
		}
		for _, id := range ids {
			code, message, err := q.wspChangeOne(tx, id, change.modes, change.from, change.refuse, change.to)
			if err != nil {
				return err
			}
			if code != "" {
				results = append(results, map[string]any{"WorkspaceId": id, "ErrorCode": code, "ErrorMessage": message})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FailedRequests": results}, nil
}

func (q *request) wspChangeOne(tx *sql.Tx, id string, modes, from, refuse []string, to string) (string, string, error) {
	w, err := wspScanWorkspace(tx.QueryRowContext(q.ctx, "SELECT "+wspWorkspaceColumns+" FROM aws_wsp_workspaces WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return "ResourceNotFoundException", "The WorkSpace " + id + " does not exist.", nil
	}
	if err != nil {
		return "", "", err
	}
	state, _ := wspSettled(w.State, w.Changed, q.now())
	if modes != nil && !slices.Contains(modes, w.runningMode()) {
		return "OperationNotSupportedException", "The WorkSpace " + id + " runs in " + w.runningMode() + " mode; only AutoStop and Manual WorkSpaces are started and stopped.", nil
	}
	if from != nil && !slices.Contains(from, state) || slices.Contains(refuse, state) {
		return "InvalidResourceStateException", "The WorkSpace " + id + " is " + state + ".", nil
	}
	if to == "TERMINATING" && (state == "TERMINATING" || state == "TERMINATED") {
		// Already being terminated: the request is accepted and changes nothing.
		return "", "", nil
	}
	return "", "", exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_wsp_workspaces SET state=?,changed=? WHERE region=? AND id=? AND state=? AND changed=?", to, q.now().UnixMilli(), q.region, id, w.State, w.Changed))
}
