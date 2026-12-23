package catalog

import (
	"database/sql"
	"errors"
	"slices"
	"time"
)

// wspDirectory is one stored directory registration.
type wspDirectory struct {
	ID, State string
	Changed   int64
	Doc       map[string]any
}

func wspScanDirectory(s scanner) (wspDirectory, error) {
	var d wspDirectory
	var raw string
	if err := s.Scan(&d.ID, &d.State, &d.Changed, &raw); err != nil {
		return d, err
	}
	doc, err := wspDecode(raw)
	d.Doc = doc
	return d, err
}

// view is the official description at now, and whether the registration has
// ended.
func (d wspDirectory) view(now time.Time) (map[string]any, bool) {
	state, gone := wspSettled(d.State, d.Changed, now)
	out := map[string]any{}
	for k, v := range d.Doc {
		out[k] = v
	}
	out["DirectoryId"], out["State"] = d.ID, state
	return out, gone
}

// wspDirectoryTypes maps the identity types a registration without a
// DirectoryId may use to the directory type it reports.
var wspDirectoryTypes = map[string]string{"CUSTOMER_MANAGED": "CUSTOMER_MANAGED", "AWS_IAM_IDENTITY_CENTER": "AWS_IAM_IDENTITY_CENTER"}

func (q *request) wspRegisterDirectory() (map[string]any, error) {
	if err := wspNoTags(q.input); err != nil {
		return nil, err
	}
	if id, ok := q.input["DirectoryId"].(string); ok {
		if err := q.authorize(q.wspARN("directory", id)); err != nil {
			return nil, err
		}
		var found bool
		err := q.wspRead(func(tx *sql.Tx) error {
			d, err := wspScanDirectory(tx.QueryRowContext(q.ctx, "SELECT id,state,changed,doc FROM aws_wsp_directories WHERE region=? AND id=?", q.region, id))
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			_, gone := d.view(q.now())
			found = !gone
			return nil
		})
		if err != nil {
			return nil, err
		}
		if found {
			return nil, wspExists("The directory %s is already registered.", id)
		}
		return nil, wspMissing(id, "The directory %s is not registered: WorkSpaces does not use the directories of AWS Directory Service, which are records without a domain controller. Only registrations with a WorkspaceDirectoryName are served.", id)
	}
	name, _ := q.input["WorkspaceDirectoryName"].(string)
	if name == "" {
		return nil, wspInvalid("Provide a DirectoryId or a WorkspaceDirectoryName.")
	}
	description, _ := q.input["WorkspaceDirectoryDescription"].(string)
	for member, value := range map[string]string{"WorkspaceDirectoryName": name, "WorkspaceDirectoryDescription": description} {
		if err := wspText(member, value); err != nil {
			return nil, err
		}
	}
	identity, _ := q.input["UserIdentityType"].(string)
	directoryType, ok := wspDirectoryTypes[identity]
	if !ok {
		return nil, wspInvalid("A registration without a DirectoryId needs UserIdentityType CUSTOMER_MANAGED or AWS_IAM_IDENTITY_CENTER; AWS_DIRECTORY_SERVICE is refused because WorkSpaces does not use the directories of AWS Directory Service.")
	}
	idc, hasIDC := q.input["IdcInstanceArn"].(string)
	if identity == "AWS_IAM_IDENTITY_CENTER" && !hasIDC {
		return nil, wspInvalid("UserIdentityType AWS_IAM_IDENTITY_CENTER needs IdcInstanceArn.")
	}
	if self, _ := q.input["EnableSelfService"].(bool); self {
		return nil, wspInvalid("Self-service permissions are not modelled, so EnableSelfService must be false or omitted.")
	}
	subnets := wspStrings(q.input["SubnetIds"])
	for i, subnet := range subnets {
		if slices.Contains(subnets[:i], subnet) {
			return nil, wspInvalid("SubnetIds names %s twice.", subnet)
		}
	}
	workspaceType, _ := q.input["WorkspaceType"].(string)
	if workspaceType == "" {
		workspaceType = "PERSONAL"
	}
	tenancy, _ := q.input["Tenancy"].(string)
	if tenancy == "" {
		tenancy = "SHARED"
	}
	id, err := newID("alnum:10:wsd-", "")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.wspARN("directory", id)); err != nil {
		return nil, err
	}
	if q.e.cfg.WorkSpacesReferences == nil {
		return nil, wspInvalid("The native EC2 and IAM stores that WorkSpaces directories are checked against are not connected.")
	}
	doc := map[string]any{
		"WorkspaceDirectoryName": name, "UserIdentityType": identity, "WorkspaceType": workspaceType,
		"Tenancy": tenancy, "DirectoryType": directoryType, "SubnetIds": subnets, "ipGroupIds": []any{},
	}
	if description != "" {
		doc["WorkspaceDirectoryDescription"] = description
	}
	if hasIDC {
		doc["IDCConfig"] = map[string]any{"InstanceArn": idc}
	}
	for _, member := range []string{"MicrosoftEntraConfig", "ActiveDirectoryConfig"} {
		if value, ok := q.input[member]; ok {
			doc[member] = value
		}
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.wspPurge(tx); err != nil {
			return err
		}
		var live int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_wsp_directories WHERE region=? AND NOT (state='DEREGISTERING' AND changed<=?)", q.region, q.now().UnixMilli()-wspSettleInterval.Milliseconds()).Scan(&live); err != nil {
			return err
		}
		if live >= wspQuotaDirectories {
			return wspLimit("This Region already has %d registered directories, the documented quota.", wspQuotaDirectories)
		}
		network, err := q.e.cfg.WorkSpacesReferences(q.ctx, tx, q.region, subnets)
		if err != nil {
			return err
		}
		if network.DefaultRoleARN == "" {
			return wspFault("notfound", "WorkspacesDefaultRoleNotFoundException", "The IAM role workspaces_DefaultRole does not exist in this account; create it before registering a directory.")
		}
		doc["IamRoleId"] = network.DefaultRoleARN
		zones, vpc := []string{}, ""
		for _, subnet := range subnets {
			i := slices.IndexFunc(network.Subnets, func(s WorkSpacesSubnet) bool { return s.ID == subnet })
			if i < 0 {
				return wspInvalid("The subnet %s does not exist in Region %s.", subnet, q.region)
			}
			found := network.Subnets[i]
			if vpc != "" && found.VPCID != vpc {
				return wspFault("unsupported", "UnsupportedNetworkConfigurationException", "The subnets must be in one VPC.")
			}
			if slices.Contains(zones, found.AvailabilityZone) {
				return wspNotSupported("The subnets must be in separate Availability Zones.")
			}
			vpc = found.VPCID
			zones = append(zones, found.AvailabilityZone)
		}
		raw, err := wspEncode(doc)
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wsp_directories(region,id,state,changed,doc) VALUES(?,?,'REGISTERING',?,?)", q.region, id, q.now().UnixMilli(), raw))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"DirectoryId": id, "State": "REGISTERING"}, nil
}

func (q *request) wspDescribeDirectories() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	size, after, err := q.wspPageInput("Limit")
	if err != nil {
		return nil, err
	}
	ids, names := wspStrings(q.input["DirectoryIds"]), wspStrings(q.input["WorkspaceDirectoryNames"])
	filters := map[string][]string{}
	given, _ := q.input["Filters"].([]any)
	for _, item := range given {
		filter := item.(map[string]any)
		member := map[string]string{"USER_IDENTITY_TYPE": "UserIdentityType", "WORKSPACE_TYPE": "WorkspaceType"}[filter["Name"].(string)]
		filters[member] = append(filters[member], wspStrings(filter["Values"])...)
	}
	items := []map[string]any{}
	err = q.wspRead(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.ctx, "SELECT id,state,changed,doc FROM aws_wsp_directories WHERE region=? ORDER BY id", q.region)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			d, err := wspScanDirectory(rows)
			if err != nil {
				return err
			}
			view, gone := d.view(q.now())
			if gone || len(ids) > 0 && !slices.Contains(ids, d.ID) || len(names) > 0 && !slices.Contains(names, view["WorkspaceDirectoryName"].(string)) {
				continue
			}
			matched := true
			for member, values := range filters {
				value, _ := view[member].(string)
				matched = matched && slices.Contains(values, value)
			}
			if matched {
				items = append(items, view)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	wspPage(items, "DirectoryId", size, after, out, "Directories")
	return out, nil
}

func (q *request) wspDeregisterDirectory() (map[string]any, error) {
	id := q.input["DirectoryId"].(string)
	if err := q.authorize(q.wspARN("directory", id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.wspPurge(tx); err != nil {
			return err
		}
		d, err := wspScanDirectory(tx.QueryRowContext(q.ctx, "SELECT id,state,changed,doc FROM aws_wsp_directories WHERE region=? AND id=?", q.region, id))
		if errors.Is(err, sql.ErrNoRows) {
			return wspMissing(id, "The directory %s is not registered.", id)
		}
		if err != nil {
			return err
		}
		state, _ := wspSettled(d.State, d.Changed, q.now())
		if state != "REGISTERED" {
			return wspBadState("The directory %s is %s; only a REGISTERED directory can be deregistered.", id, state)
		}
		if n, err := q.wspLiveWorkspaces(tx, "directory", id); err != nil || n > 0 {
			if err == nil {
				err = wspNotSupported("The directory %s still has %d WorkSpaces; terminate them before deregistering it.", id, n)
			}
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_wsp_directories SET state='DEREGISTERING',changed=? WHERE region=? AND id=? AND state='REGISTERING' AND changed=?", q.now().UnixMilli(), q.region, id, d.Changed))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// wspLiveWorkspaces counts the WorkSpaces of a directory or bundle that are
// not yet TERMINATED at now.
func (q *request) wspLiveWorkspaces(tx *sql.Tx, column, id string) (int, error) {
	var n int
	err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_wsp_workspaces WHERE region=? AND "+column+"=? AND NOT (state='TERMINATING' AND changed<=?)", q.region, id, q.now().UnixMilli()-wspSettleInterval.Milliseconds()).Scan(&n)
	return n, err
}
