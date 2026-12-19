package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// AWS Transform MGN (Application Migration Service) source servers. Source
// servers come only from StartImport: no AWS Replication Agent, vCenter client
// or connector runs, so a server stays PENDING_INSTALLATION until it is
// disconnected, archived or deleted, and nothing ever replicates or launches.

const mgnModel = "mgn"

const (
	// mgnServerQuota is "Max non-archived source servers" of the MGN service
	// quota page.
	mgnServerQuota = 4000
	// mgnServersPerApplication is "Max source servers per application".
	mgnServersPerApplication = 200
	// mgnApplicationsPerWave is "Max applications per wave".
	mgnApplicationsPerWave = 1000
	// mgnMaxPage is the model maximum of maxResults; it is also the
	// simulator's default page size.
	mgnMaxPage = 1000
)

var (
	mgnServerIDPattern = regexp.MustCompile(`^s-[0-9a-zA-Z]{17}$`)
)

// mgnLifeCycleStates are the LifeCycleState values a stored server can have.
var mgnLifeCycleStates = []string{"STOPPED", "NOT_READY", "READY_FOR_TEST", "TESTING", "READY_FOR_CUTOVER", "CUTTING_OVER", "CUTOVER", "DISCONNECTED", "DISCOVERED", "PENDING_INSTALLATION"}

func mgnARN(q *request, kind, id string) string {
	return "arn:aws:mgn:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

func mgnNotFound(kind, id string) *fault {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The %s %s does not exist.", kind, id)}
}

func mgnConflict(format string, args ...any) *fault {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func mgnQuota(format string, args ...any) *fault {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...)}
}

// mgnRow loads one row of kind by its identifier in the request's Region.
func mgnRow(q *request, db querier, kind, arnKind, id string) (row, error) {
	r, err := findARN(db, mgnModel, mgnARN(q, arnKind, id))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != q.region) {
		return row{}, mgnNotFound(arnKind, id)
	}
	return r, err
}

func mgnServer(q *request, db querier, id string) (row, error) {
	return mgnRow(q, db, "sourceServer", "source-server", id)
}

// mgnServerOutput is the SourceServer document of a stored row.
func mgnServerOutput(r row) map[string]any {
	out := map[string]any{"sourceServerID": r.ID, "arn": r.ARN, "tags": mgnTags(r.Tags)}
	for _, member := range []string{"isArchived", "replicationType", "userProvidedID", "fqdnForActionFramework", "applicationID", "lifeCycle", "connectorAction"} {
		if value, ok := r.Document[member]; ok {
			out[member] = value
		}
	}
	return out
}

func mgnTags(tags map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range tags {
		out[k] = v
	}
	return out
}

func mgnState(r row) string {
	life, _ := r.Document["lifeCycle"].(map[string]any)
	return dataText(life["state"])
}

func mgnSetState(r row, state string) {
	life, _ := r.Document["lifeCycle"].(map[string]any)
	life["state"] = state
}

func mgnArchived(r row) bool {
	archived, _ := r.Document["isArchived"].(bool)
	return archived
}

// mgnReservedTags refuses tag keys with the reserved aws: prefix in any
// letter case.
func mgnReservedTags(tags any) error {
	values, _ := tags.(map[string]any)
	for key := range values {
		if mgnReservedKey(key) {
			return invalid("Tag keys starting with aws: are reserved.")
		}
	}
	return nil
}

func mgnReservedKey(key string) bool {
	return len(key) >= 4 && strings.EqualFold(key[:4], "aws:")
}

// mgnCheckTags is the Check of every tagged create and of TagResource.
func mgnCheckTags(input map[string]any) error {
	return mgnReservedTags(input["tags"])
}

// mgnServerIDs refuses a repeated source server ID; the engine checks each ID
// and the list length against the model.
func mgnServerIDs(value any) ([]string, error) {
	items, _ := value.([]any)
	ids := make([]string, 0, len(items))
	for _, item := range items {
		id, _ := item.(string)
		if slices.Contains(ids, id) {
			return nil, invalid("The source server %s is named more than once.", id)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// mgnDescribeServers serves DescribeSourceServers in creation order with
// every documented filter.
func mgnDescribeServers(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filters, _ := q.input["filters"].(map[string]any)
	ids, err := mgnServerIDs(filters["sourceServerIDs"])
	if err != nil {
		return nil, err
	}
	states := mgnStrings(filters["lifeCycleStates"])
	types := mgnStrings(filters["replicationTypes"])
	apps := mgnStrings(filters["applicationIDs"])
	archived, filterArchived := filters["isArchived"].(bool)
	limit, after, err := mgnPage(q, "servers")
	if err != nil {
		return nil, err
	}
	rows, err := list(mskReader{q.ctx, q.e.store.db}, mgnModel, q.region, "sourceServer", "")
	if err != nil {
		return nil, err
	}
	items := []any{}
	next := ""
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(ids) > 0 && !slices.Contains(ids, r.ID) || len(states) > 0 && !slices.Contains(states, mgnState(r)) ||
			len(types) > 0 && !slices.Contains(types, dataText(r.Document["replicationType"])) ||
			len(apps) > 0 && !slices.Contains(apps, dataText(r.Document["applicationID"])) || filterArchived && mgnArchived(r) != archived {
			continue
		}
		if len(items) == limit {
			next = pageToken(q.op.Name, q.region, "servers", after)
			break
		}
		items = append(items, mgnServerOutput(r))
		after = r.Seq
	}
	out := map[string]any{"items": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.mqOutput(out)
}

func mgnStrings(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// mgnPage reads maxResults (model range 1-1000, simulator default 1000) and
// a nextToken bound to this operation, Region and scope.
func mgnPage(q *request, scope string) (int, int64, error) {
	limit := mgnMaxPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok && token != "" {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, invalid("The nextToken does not belong to this request.")
		}
	}
	return limit, after, nil
}

// mgnServerAction authorizes the server ARN built from sourceServerID before
// it is read, then runs change on the stored row in one transaction and
// answers the SourceServer.
func mgnServerAction(change func(q *request, tx *sql.Tx, r *row) error, empty bool) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		id := dataText(q.input["sourceServerID"])
		if err := q.authorize(mgnARN(q, "source-server", id)); err != nil {
			return nil, err
		}
		var out row
		err := q.commit(func(tx *sql.Tx) error {
			r, err := mgnServer(q, tx, id)
			if err != nil {
				return err
			}
			if err := change(q, tx, &r); err != nil {
				return err
			}
			out = r
			return nil
		})
		if err != nil {
			return nil, err
		}
		if empty {
			return map[string]any{}, nil
		}
		return q.mqOutput(mgnServerOutput(out))
	}
}

// mgnDisconnect serves DisconnectFromService. No agent is installed and
// nothing replicates, so disconnecting only records DISCONNECTED.
func mgnDisconnect(q *request, tx *sql.Tx, r *row) error {
	if mgnArchived(*r) {
		return mgnConflict("The source server %s is archived.", r.ID)
	}
	if mgnState(*r) == "DISCONNECTED" {
		return mgnConflict("The source server %s is already disconnected.", r.ID)
	}
	mgnSetState(*r, "DISCONNECTED")
	return updateRow(tx, *r)
}

// mgnArchive serves MarkAsArchived, which the API reference allows only for
// servers whose lifecycle state is DISCONNECTED or CUTOVER.
func mgnArchive(q *request, tx *sql.Tx, r *row) error {
	if mgnArchived(*r) {
		return mgnConflict("The source server %s is already archived.", r.ID)
	}
	if state := mgnState(*r); state != "DISCONNECTED" && state != "CUTOVER" {
		return mgnConflict("Only a DISCONNECTED or CUTOVER source server can be archived; %s is %s.", r.ID, state)
	}
	r.Document["isArchived"] = true
	return updateRow(tx, *r)
}

// mgnDelete serves DeleteSourceServer. No stored server replicates, so every
// server may be deleted; its application membership goes with it.
func mgnDelete(q *request, tx *sql.Tx, r *row) error {
	return deleteRow(tx, *r)
}

// mgnLifeCycle serves ChangeServerLifeCycleState. The API reference allows it
// only for launchable servers (dataReplicationInfo.lagDuration set); no
// stored server has replicated, so every valid request is refused.
func mgnLifeCycle(q *request, tx *sql.Tx, r *row) error {
	return mgnConflict("The source server %s has never replicated data, so it is not launchable and its lifecycle state cannot be changed.", r.ID)
}

// mgnUpdateServer serves UpdateSourceServer, whose only modeled change is
// connectorAction. The connector must exist in the Region; the credentials
// secret ARN is stored as given and never read.
func mgnUpdateServer(q *request, tx *sql.Tx, r *row) error {
	action, ok := q.input["connectorAction"].(map[string]any)
	if !ok {
		return nil
	}
	if mgnArchived(*r) {
		return mgnConflict("The source server %s is archived.", r.ID)
	}
	connector := dataText(action["connectorArn"])
	secret := dataText(action["credentialsSecretArn"])
	if connector == "" && secret == "" {
		delete(r.Document, "connectorAction")
		return updateRow(tx, *r)
	}
	if connector == "" {
		return invalid("connectorAction.connectorArn is required with credentialsSecretArn.")
	}
	stored, err := findARN(tx, mgnModel, connector)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (stored.Kind != "connector" || stored.Region != q.region) {
		return mgnNotFound("connector", connector)
	}
	if err != nil {
		return err
	}
	value := map[string]any{"connectorArn": connector}
	if secret != "" {
		value["credentialsSecretArn"] = secret
	}
	r.Document["connectorAction"] = value
	return updateRow(tx, *r)
}

// mgnLaunchMembers are the LaunchConfiguration members the simulator stores.
var mgnLaunchMembers = []string{"bootMode", "copyPrivateIp", "copyTags", "enableMapAutoTagging", "launchDisposition", "licensing", "mapAutoTaggingMpeID", "name", "targetInstanceTypeRightSizingMethod"}

// mgnReplicationMembers are the ReplicationConfiguration members the
// simulator stores.
var mgnReplicationMembers = []string{"associateDefaultSecurityGroup", "bandwidthThrottling", "createPublicIP", "dataPlaneRouting", "defaultLargeStagingDiskType",
	"ebsEncryption", "ebsEncryptionKeyArn", "name", "replicationServerInstanceType", "replicationServersSecurityGroupsIDs", "stagingAreaSubnetId",
	"stagingAreaTags", "useDedicatedReplicationServer", "useFipsEndpoint"}

// mgnReplicationEncryption checks the effective mode after merging a CSV
// row or API update. Changing to DEFAULT clears only a previously stored key.
func mgnReplicationEncryption(config map[string]any, keySupplied bool) error {
	if dataText(config["ebsEncryption"]) == "CUSTOM" {
		if dataText(config["ebsEncryptionKeyArn"]) == "" {
			return invalid("ebsEncryption CUSTOM needs ebsEncryptionKeyArn.")
		}
		return nil
	}
	if keySupplied {
		return invalid("ebsEncryptionKeyArn applies only when ebsEncryption is CUSTOM.")
	}
	delete(config, "ebsEncryptionKeyArn")
	return nil
}

// mgnConfiguration serves Get/UpdateLaunchConfiguration and
// Get/UpdateReplicationConfiguration from the server's stored document.
func mgnConfiguration(key string, members []string, update bool) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if update {
			if _, ok := q.input["postLaunchActions"]; ok {
				return nil, invalid("postLaunchActions is not supported: no instance is ever launched, so no post-launch action runs.")
			}
			if disks, ok := q.input["replicatedDisks"].([]any); ok && len(disks) > 0 {
				return nil, invalid("replicatedDisks is not supported: no replication agent has reported a disk of this server.")
			}
			if err := mgnReservedTags(q.input["stagingAreaTags"]); err != nil {
				return nil, err
			}
		}
		var stored map[string]any
		change := func(q *request, tx *sql.Tx, r *row) error {
			current, _ := r.Document[key].(map[string]any)
			if current == nil {
				current = map[string]any{}
			}
			if update {
				if mgnArchived(*r) {
					return mgnConflict("The source server %s is archived.", r.ID)
				}
				for _, member := range members {
					if value, ok := q.input[member]; ok {
						current[member] = value
					}
				}
				if key == "replicationConfiguration" {
					_, keySupplied := q.input["ebsEncryptionKeyArn"]
					if err := mgnReplicationEncryption(current, keySupplied); err != nil {
						return err
					}
				}
				r.Document[key] = current
				if err := updateRow(tx, *r); err != nil {
					return err
				}
			}
			stored = map[string]any{"sourceServerID": r.ID}
			for k, v := range current {
				stored[k] = v
			}
			return nil
		}
		if _, err := mgnServerAction(change, true)(q); err != nil {
			return nil, err
		}
		return q.mqOutput(stored)
	}
}

// mgnAssociation describes Associate/DisassociateSourceServers (members of an
// application) and Associate/DisassociateApplications (members of a wave).
type mgnAssociation struct {
	owner, ownerARN, ownerMember  string // stored kind, ARN kind and request member of the container
	member, memberARN, listMember string // stored kind, ARN kind and request list of the members
	limit                         int
	quotaName                     string
}

var (
	mgnServersOfApplication = mgnAssociation{owner: "application", ownerARN: "application", ownerMember: "applicationID",
		member: "sourceServer", memberARN: "source-server", listMember: "sourceServerIDs",
		limit: mgnServersPerApplication, quotaName: "Max source servers per application"}
	mgnApplicationsOfWave = mgnAssociation{owner: "wave", ownerARN: "wave", ownerMember: "waveID",
		member: "application", memberARN: "application", listMember: "applicationIDs",
		limit: mgnApplicationsPerWave, quotaName: "Max applications per wave"}
)

// mgnAssociate serves the four association operations. The container ARN and
// then every member ARN are authorized before anything is read, as the
// service authorization reference lists both resources. A member already in
// another container is refused, never moved.
func mgnAssociate(a mgnAssociation, associate bool) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		ownerID := dataText(q.input[a.ownerMember])
		items, _ := q.input[a.listMember].([]any)
		ids := []string{}
		for _, item := range items {
			id, _ := item.(string)
			if slices.Contains(ids, id) {
				return nil, invalid("%s names %s more than once.", a.listMember, id)
			}
			ids = append(ids, id)
		}
		if err := q.authorize(mgnARN(q, a.ownerARN, ownerID)); err != nil {
			return nil, err
		}
		for _, id := range ids {
			if err := q.authorize(mgnARN(q, a.memberARN, id)); err != nil {
				return nil, err
			}
		}
		err := q.commit(func(tx *sql.Tx) error {
			owner, err := mgnRow(q, tx, a.owner, a.ownerARN, ownerID)
			if err != nil {
				return err
			}
			if archived, _ := owner.Document["isArchived"].(bool); archived && associate {
				return mgnConflict("The %s %s is archived.", a.owner, ownerID)
			}
			added := 0
			for _, id := range ids {
				r, err := mgnRow(q, tx, a.member, a.memberARN, id)
				if err != nil {
					return err
				}
				current := dataText(r.Document[a.ownerMember])
				switch {
				case associate && current == ownerID, !associate && current == "":
					continue
				case associate && current != "":
					return mgnConflict("The %s %s belongs to %s %s; disassociate it first.", a.memberARN, id, a.owner, current)
				case !associate && current != ownerID:
					return mgnConflict("The %s %s does not belong to %s %s.", a.memberARN, id, a.owner, ownerID)
				}
				if associate {
					r.Document[a.ownerMember] = ownerID
					added++
				} else {
					delete(r.Document, a.ownerMember)
				}
				if err := updateRow(tx, r); err != nil {
					return err
				}
			}
			if added == 0 {
				return nil
			}
			n, err := mgnMembers(tx, q.region, a, ownerID)
			if err != nil {
				return err
			}
			if n > a.limit {
				return mgnQuota("The %s quota of %d would be exceeded.", a.quotaName, a.limit)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	}
}

func mgnMembers(db querier, region string, a mgnAssociation, ownerID string) (int, error) {
	var n int
	err := db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND json_extract(document,'$."+a.ownerMember+"')=?", mgnModel, region, a.member, ownerID).Scan(&n)
	return n, err
}

// mgnContainerInUse refuses deleting an application that still has source
// servers or a wave that still has applications.
func mgnContainerInUse(a mgnAssociation) func(*request, querier, row) error {
	return func(q *request, db querier, r row) error {
		n, err := mgnMembers(db, r.Region, a, r.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			return mgnConflict("The %s %s still has %d associated %s; disassociate them first.", a.owner, r.ID, n, a.listMember)
		}
		return nil
	}
}

// mgnConnectorInUse refuses deleting a connector that a source server's
// connectorAction still names.
func mgnConnectorInUse(q *request, db querier, r row) error {
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='sourceServer' AND json_extract(document,'$.connectorAction.connectorArn')=?", mgnModel, r.Region, r.ARN).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		// DeleteConnector models no ConflictException; its ValidationException answers.
		return invalid("The connector %s is named by %d source server(s); update them first.", r.ID, n)
	}
	return nil
}
