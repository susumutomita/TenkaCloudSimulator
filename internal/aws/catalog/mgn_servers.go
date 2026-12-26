package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
)

// AWS Transform MGN (Application Migration Service) source servers. Source
// servers come only from StartImport: no AWS Replication Agent, vCenter client
// or connector runs. A server stays PENDING_INSTALLATION until the team
// operator supplies its disks (source_servers.go), which makes it launchable.

const mgnModel = "mgn"

const (
	// mgnServerQuota is "Max non-archived source servers" of the MGN service
	// quota page.
	mgnServerQuota = 4000
	// mgnServersPerApplication is "Max source servers per application".
	mgnServersPerApplication = 200
	// mgnApplicationsPerWave is "Max applications per wave".
	mgnApplicationsPerWave = 1000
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

func mgnQuota(format string, args ...any) *fault {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...)}
}

// mgnServerOutput is the SourceServer document of a stored row.
func mgnServerOutput(q *request, r row) map[string]any {
	replicationLag(r.Document, q.now())
	out := map[string]any{"sourceServerID": r.ID, "arn": r.ARN, "tags": mgnTags(r.Tags)}
	for _, member := range []string{"isArchived", "replicationType", "userProvidedID", "fqdnForActionFramework", "applicationID", "lifeCycle", "connectorAction", "sourceProperties", "dataReplicationInfo"} {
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

// mgnCheckTags is the Check of every tagged create and of TagResource.
func mgnCheckTags(input map[string]any) error {
	return reservedTags(input["tags"])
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
	limit, after, err := serverPage(q, "servers")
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
		items = append(items, mgnServerOutput(q, r))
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

// mgnOwnKey refuses a server that asks for encryption with its own key: neither
// its EBS snapshots nor the volumes of a launch would have it.
func mgnOwnKey(server row) error {
	if dataText(lookupPath(server.Document, mgnReplicationSettings.key+".ebsEncryption")) == "CUSTOM" {
		return serverConflict("The source server %s asks for encryption with its own key, and the EBS snapshots and volumes of the simulator are not encrypted.", server.ID)
	}
	return nil
}

// mgnReported runs before the disks that the team operator supplies are
// stored. The first ones make an imported server ready for a test.
func mgnReported(server row) error {
	if err := mgnOwnKey(server); err != nil {
		return controlRefusal(http.StatusConflict, "%s", err.Error())
	}
	switch state := mgnState(server); {
	case mgnArchived(server) || state == "DISCONNECTED":
		return controlRefusal(http.StatusConflict, "The source server %s is %s and takes no more data.", server.ID, state)
	case state == "PENDING_INSTALLATION":
		mgnSetState(server, "READY_FOR_TEST")
	}
	return nil
}

// mgnStart serves StartTest and StartCutover. The API reference moves a server
// to TESTING or CUTTING_OVER when its launch starts, so that is its state
// although the launch fails.
func mgnStart(initiatedBy, ready, during, phase string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		launch := serverLaunch{initiatedBy: initiatedBy,
			admit: func(server row) error {
				if state := mgnState(server); state != ready && state != during {
					return serverConflict("The source server %s is %s. This launch needs %s or %s.", server.ID, state, ready, during)
				}
				return mgnOwnKey(server)
			},
			record: func(server row, started map[string]any) {
				mgnSetState(server, during)
				server.Document["lifeCycle"].(map[string]any)[phase] = map[string]any{"initiated": started}
			}}
		for _, id := range mgnStrings(q.input["sourceServerIDs"]) {
			launch.orders = append(launch.orders, launchOrder{server: id})
		}
		return launch.start(q)
	}
}

// mgnDisconnect serves DisconnectFromService, which deletes the staged data.
func mgnDisconnect(q *request, tx *sql.Tx, r *row) error {
	if mgnArchived(*r) {
		return serverConflict("The source server %s is archived.", r.ID)
	}
	if mgnState(*r) == "DISCONNECTED" {
		return serverConflict("The source server %s is already disconnected.", r.ID)
	}
	if err := endReplication(tx, q.now(), r, replicationDisconnected); err != nil {
		return err
	}
	mgnSetState(*r, "DISCONNECTED")
	return updateRow(tx, *r)
}

// mgnArchive serves MarkAsArchived, which the API reference allows only for
// servers whose lifecycle state is DISCONNECTED or CUTOVER.
func mgnArchive(q *request, tx *sql.Tx, r *row) error {
	if mgnArchived(*r) {
		return serverConflict("The source server %s is already archived.", r.ID)
	}
	if state := mgnState(*r); state != "DISCONNECTED" && state != "CUTOVER" {
		return serverConflict("Only a DISCONNECTED or CUTOVER source server can be archived; %s is %s.", r.ID, state)
	}
	r.Document["isArchived"] = true
	return updateRow(tx, *r)
}

// mgnDelete serves DeleteSourceServer. Every server may be deleted; its staged
// data and its application membership go with it.
func mgnDelete(q *request, tx *sql.Tx, r *row) error {
	if err := endReplication(tx, q.now(), r, replicationDisconnected); err != nil {
		return err
	}
	return deleteRow(tx, *r)
}

// mgnLifeCycle serves ChangeServerLifeCycleState. The API reference allows it
// only for launchable servers (dataReplicationInfo.lagDuration set). CUTOVER
// says that a cutover instance took over, which never happens here.
func mgnLifeCycle(q *request, tx *sql.Tx, r *row) error {
	if points, err := recoveryPoints(*r); err != nil {
		return err
	} else if len(points) == 0 {
		return serverConflict("The source server %s holds no replicated data, so it is not launchable and its lifecycle state cannot be changed.", r.ID)
	}
	state := dataText(lookupPath(q.input, "lifeCycle.state"))
	if state == "CUTOVER" {
		return serverConflict("The source server %s has no cutover instance to finalize, because the simulator launches no instances.", r.ID)
	}
	mgnSetState(*r, state)
	return updateRow(tx, *r)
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
		return serverConflict("The source server %s is archived.", r.ID)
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

var mgnLaunchSettings = serverSettings{key: "launchConfiguration",
	members: []string{"bootMode", "copyPrivateIp", "copyTags", "enableMapAutoTagging", "launchDisposition", "licensing", "mapAutoTaggingMpeID", "name", "targetInstanceTypeRightSizingMethod"},
	refused: map[string]string{"postLaunchActions": "no instance is ever launched, so no post-launch action runs."}}

var mgnReplicationSettings = serverSettings{key: "replicationConfiguration",
	members: []string{"associateDefaultSecurityGroup", "bandwidthThrottling", "createPublicIP", "dataPlaneRouting", "defaultLargeStagingDiskType",
		"ebsEncryption", "ebsEncryptionKeyArn", "name", "replicationServerInstanceType", "replicationServersSecurityGroupsIDs", "stagingAreaSubnetId",
		"stagingAreaTags", "useDedicatedReplicationServer", "useFipsEndpoint"},
	refused: map[string]string{"replicatedDisks": "no staging disk exists."},
	check: func(config, supplied map[string]any) error {
		_, keySupplied := supplied["ebsEncryptionKeyArn"]
		return mgnReplicationEncryption(config, keySupplied)
	}}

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
			owner, err := serverRow(q, tx, a.owner, ownerID)
			if err != nil {
				return err
			}
			if archived, _ := owner.Document["isArchived"].(bool); archived && associate {
				return serverConflict("The %s %s is archived.", a.owner, ownerID)
			}
			added := 0
			for _, id := range ids {
				r, err := serverRow(q, tx, a.member, id)
				if err != nil {
					return err
				}
				current := dataText(r.Document[a.ownerMember])
				switch {
				case associate && current == ownerID, !associate && current == "":
					continue
				case associate && current != "":
					return serverConflict("The %s %s belongs to %s %s; disassociate it first.", a.memberARN, id, a.owner, current)
				case !associate && current != ownerID:
					return serverConflict("The %s %s does not belong to %s %s.", a.memberARN, id, a.owner, ownerID)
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
			return serverConflict("The %s %s still has %d associated %s; disassociate them first.", a.owner, r.ID, n, a.listMember)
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
