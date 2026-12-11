package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// CodeDeploy deployment groups and deployments for the EC2/On-Premises
// (Server) compute platform. The simulator resolves no instance for a
// deployment group, so every deployment ends Failed with NO_INSTANCES unless
// it is stopped first. Deployments live in their own table and disappear with
// their deployment group, as the user guide documents for deleting a group or
// an application. Deployment groups are rows of the catalog table, so the tag
// operations reach them by ARN; the trigger removes them with their
// application inside the deleting transaction.
const codeDeploySchema = `CREATE TABLE IF NOT EXISTS aws_codedeploy_deployments (
 seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, region TEXT NOT NULL,
 group_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 created_ms INTEGER NOT NULL, stopped_ms INTEGER, stop_rollback INTEGER, document TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS aws_codedeploy_deployments_group ON aws_codedeploy_deployments(group_arn, seq);
 CREATE TRIGGER IF NOT EXISTS aws_codedeploy_application_groups AFTER DELETE ON aws_catalog_resources
 WHEN old.service='codedeploy' AND old.kind='application' BEGIN
 DELETE FROM aws_catalog_resources WHERE service='codedeploy' AND kind='deploymentGroup' AND parent=old.id; END`

const (
	// Documented quotas of the "CodeDeploy quotas" page of the user guide.
	codeDeployApplicationQuota = 1000 // Applications associated per account per region
	codeDeployConfigQuota      = 50   // Custom deployment configurations per account
	codeDeployGroupQuota       = 1000 // Deployment groups associated with a single application
	codeDeployTagFilterQuota   = 10   // Tags in a deployment group
	codeDeployTagSetQuota      = 3    // TagSetListLimitExceededException: at most 3 tag groups
	codeDeployTagKeyQuota      = 128  // Size of tag key
	codeDeployTagValueQuota    = 256  // Size of tag value
	// codeDeployPage is the simulator's page size: the API has no limit
	// member and documents no page size.
	codeDeployPage = 100
)

// codeDeployServerConfigs are the predefined configurations the user guide
// lists for the EC2/on-premises compute platform.
var codeDeployServerConfigs = map[string]bool{
	"CodeDeployDefault.AllAtOnce": true, "CodeDeployDefault.HalfAtATime": true, "CodeDeployDefault.OneAtATime": true,
}

// codeDeployRole is the form of an IAM role ARN. The role is neither read
// from the native IAM store nor assumed.
var codeDeployRole = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]{1,576}$`)

func (q *request) codeDeployARN(kind, name string) string {
	return "arn:aws:codedeploy:" + q.region + ":" + q.e.cfg.Account + ":" + kind + ":" + name
}

func codeDeployFault(kind, code, format string, args ...any) *fault {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

// codeDeployGroupNames refuses names that would make the deployment group ARN
// application/group ambiguous (a forward slash) or that an IAM policy
// evaluation could read as a wildcard (* and ?), before the ARN is built.
func codeDeployGroupNames(input map[string]any) error {
	if strings.ContainsAny(dataText(input["applicationName"]), "/*?") {
		return Failure("InvalidApplicationNameException", "The simulator serves deployment groups only for applications whose name has no forward slash, asterisk or question mark: the deployment group ARN joins both names with a slash, and the other two are policy wildcards.")
	}
	if strings.ContainsAny(dataText(input["deploymentGroupName"]), "/*?") {
		return Failure("InvalidDeploymentGroupNameException", "A deployment group name cannot contain a forward slash, asterisk or question mark in the simulator: the deployment group ARN joins the application and group names with a slash, and the other two are policy wildcards.")
	}
	return nil
}

// codeDeployRollbackConfig applies the documented rule of
// InvalidAutoRollbackConfigException: an enabled configuration lists events.
func codeDeployRollbackConfig(value any) error {
	config, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	events, _ := config["events"].([]any)
	if enabled, _ := config["enabled"].(bool); enabled && len(events) == 0 {
		return Failure("InvalidAutoRollbackConfigException", "Automatic rollback is enabled, but no event types were listed.")
	}
	return nil
}

func codeDeployTagFilters(value any, code string) error {
	filters, _ := value.([]any)
	if len(filters) > codeDeployTagFilterQuota {
		return Failure(code, fmt.Sprintf("A deployment group holds at most %d tags (the documented quota).", codeDeployTagFilterQuota))
	}
	return nil
}

// codeDeployCreateGroup validates CreateDeploymentGroup before authorization.
// Members whose effect needs a service the simulator does not have are refused
// with the exception the operation models for them.
func codeDeployCreateGroup(input map[string]any) error {
	if err := codeDeployGroupNames(input); err != nil {
		return err
	}
	if !codeDeployRole.MatchString(dataText(input["serviceRoleArn"])) {
		return Failure("InvalidRoleException", "serviceRoleArn must be an IAM role ARN of the form arn:aws:iam::<account>:role/<name>.")
	}
	if groups, _ := input["autoScalingGroups"].([]any); len(groups) > 0 {
		return Failure("InvalidAutoScalingGroupException", "The Auto Scaling group does not exist: the simulator has no Amazon EC2 Auto Scaling groups.")
	}
	if triggers, _ := input["triggerConfigurations"].([]any); len(triggers) > 0 {
		return Failure("InvalidTriggerConfigException", "The simulator sends no deployment notifications, so triggerConfigurations is not supported.")
	}
	if _, ok := input["alarmConfiguration"]; ok {
		return Failure("InvalidAlarmConfigException", "The simulator does not poll CloudWatch alarms during a deployment, so alarmConfiguration is not supported.")
	}
	if _, ok := input["blueGreenDeploymentConfiguration"]; ok {
		return Failure("InvalidBlueGreenDeploymentConfigurationException", "The simulator runs no blue/green deployment, so blueGreenDeploymentConfiguration is not supported.")
	}
	if _, ok := input["loadBalancerInfo"]; ok {
		return Failure("InvalidLoadBalancerInfoException", "The simulator routes no deployment traffic, so loadBalancerInfo is not supported.")
	}
	if services, _ := input["ecsServices"].([]any); len(services) > 0 {
		return Failure("InvalidECSServiceException", "The simulator serves deployment groups for the Server compute platform only, so ecsServices is not supported.")
	}
	if hook, _ := input["terminationHookEnabled"].(bool); hook {
		return Failure("InvalidInputException", "terminationHookEnabled needs an Amazon EC2 Auto Scaling group, which the simulator does not have.")
	}
	if style, ok := input["deploymentStyle"].(map[string]any); ok {
		if kind := dataText(style["deploymentType"]); kind != "" && kind != "IN_PLACE" {
			return Failure("InvalidDeploymentStyleException", "The simulator accepts only the IN_PLACE deployment type: a blue/green deployment needs replacement instances and a load balancer.")
		}
		if option := dataText(style["deploymentOption"]); option != "" && option != "WITHOUT_TRAFFIC_CONTROL" {
			return Failure("InvalidDeploymentStyleException", "The simulator accepts only the WITHOUT_TRAFFIC_CONTROL deployment option: it routes no deployment traffic.")
		}
	}
	_, filters := input["ec2TagFilters"]
	set, sets := input["ec2TagSet"].(map[string]any)
	if filters && sets {
		return Failure("InvalidEC2TagCombinationException", "ec2TagFilters and ec2TagSet cannot be used in the same call.")
	}
	_, filters = input["onPremisesInstanceTagFilters"]
	onPremises, sets := input["onPremisesTagSet"].(map[string]any)
	if filters && sets {
		return Failure("InvalidOnPremisesTagCombinationException", "onPremisesInstanceTagFilters and onPremisesTagSet cannot be used in the same call.")
	}
	if err := codeDeployTagFilters(input["ec2TagFilters"], "InvalidEC2TagException"); err != nil {
		return err
	}
	if err := codeDeployTagFilters(input["onPremisesInstanceTagFilters"], "InvalidTagException"); err != nil {
		return err
	}
	for _, list := range []any{set["ec2TagSetList"], onPremises["onPremisesTagSetList"]} {
		groups, _ := list.([]any)
		if len(groups) > codeDeployTagSetQuota {
			return Failure("TagSetListLimitExceededException", fmt.Sprintf("A tag set list holds at most %d tag groups.", codeDeployTagSetQuota))
		}
		for _, group := range groups {
			if err := codeDeployTagFilters(group, "InvalidInputException"); err != nil {
				return err
			}
		}
	}
	if err := codeDeployRollbackConfig(input["autoRollbackConfiguration"]); err != nil {
		return err
	}
	return codeDeployTags(input["tags"])
}

// codeDeployTags applies the documented tag sizes ("Size of tag key" and
// "Size of tag value", counted in Unicode characters) and distinct keys to
// the tags of CreateApplication, CreateDeploymentGroup and TagResource.
func codeDeployTags(value any) error {
	seen := map[string]bool{}
	tags, _ := value.([]any)
	if len(tags) > maxTagsPerResource {
		return Failure("InvalidTagsToAddException", fmt.Sprintf("The simulator stores at most %d tags per resource.", maxTagsPerResource))
	}
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		key, value := dataText(tag["Key"]), dataText(tag["Value"])
		if key == "" || utf8.RuneCountInString(key) > codeDeployTagKeyQuota || utf8.RuneCountInString(value) > codeDeployTagValueQuota || seen[key] {
			return Failure("InvalidTagsToAddException", fmt.Sprintf("Each tag needs a distinct key of 1 to %d characters and a value of at most %d characters.", codeDeployTagKeyQuota, codeDeployTagValueQuota))
		}
		seen[key] = true
	}
	return nil
}

// codeDeployApplication reads an application by its name only.
func codeDeployApplication(db querier, region, name string) (row, error) {
	app, err := findBy(db, "codedeploy", region, "application", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, codeDeployFault("notfound", "ApplicationDoesNotExistException", "No application named %s exists in this Region.", name)
	}
	return app, err
}

// codeDeployGroup reads a deployment group by application and group name.
func codeDeployGroup(db querier, region, application, name string) (row, error) {
	app, err := codeDeployApplication(db, region, application)
	if err != nil {
		return row{}, err
	}
	group, err := findBy(db, "codedeploy", region, "deploymentGroup", app.ID, name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, codeDeployFault("notfound", "DeploymentGroupDoesNotExistException", "No deployment group named %s exists for application %s.", name, application)
	}
	return group, err
}

// codeDeployConfig requires a Server deployment configuration: a predefined
// one of the user guide's list, or a stored custom one.
func codeDeployConfig(db querier, region, name string) error {
	if codeDeployServerConfigs[name] {
		return nil
	}
	if strings.HasPrefix(name, "CodeDeployDefault.") {
		return Failure("InvalidDeploymentConfigNameException", "The simulator knows only the predefined Server configurations CodeDeployDefault.AllAtOnce, CodeDeployDefault.HalfAtATime and CodeDeployDefault.OneAtATime; "+name+" is not one of them.")
	}
	config, err := findBy(db, "codedeploy", region, "deploymentConfig", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return codeDeployFault("notfound", "DeploymentConfigDoesNotExistException", "No deployment configuration named %s exists in this Region.", name)
	}
	if err != nil {
		return err
	}
	if config.Document["computePlatform"] != "Server" {
		return Failure("InvalidDeploymentConfigNameException", "The deployment configuration "+name+" is not for the Server compute platform.")
	}
	return nil
}

func (q *request) codeDeployCreateGroup() (map[string]any, error) {
	application, name := dataText(q.input["applicationName"]), dataText(q.input["deploymentGroupName"])
	arn := q.codeDeployARN("deploymentgroup", application+"/"+name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", dataText(q.input["serviceRoleArn"])); err != nil {
		return nil, err
	}
	tags := map[string]string{}
	if value, ok := q.input["tags"]; ok {
		tags = q.tagsFrom("TagList", value)
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("codedeploy:TagResource", arn); err != nil {
			return nil, err
		}
	}
	document := map[string]any{"deploymentConfigName": "CodeDeployDefault.OneAtATime", "computePlatform": "Server"}
	for key, value := range q.input {
		if key != "tags" {
			document[key] = stored(value)
		}
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	document["deploymentGroupId"] = id
	err = q.commit(func(tx *sql.Tx) error {
		app, err := codeDeployApplication(tx, q.region, application)
		if err != nil {
			return err
		}
		if app.Document["computePlatform"] != "Server" {
			return Failure("InvalidInputException", "The simulator serves deployment groups for applications of the Server compute platform only.")
		}
		if taken, err := nameTaken(tx, "codedeploy", q.region, "deploymentGroup", app.ID, name); err != nil {
			return err
		} else if taken {
			return codeDeployFault("conflict", "DeploymentGroupAlreadyExistsException", "A deployment group named %s already exists for application %s.", name, application)
		}
		if count, err := countKind(tx, "codedeploy", q.region, "deploymentGroup", app.ID); err != nil {
			return err
		} else if count >= codeDeployGroupQuota {
			return codeDeployFault("limit", "DeploymentGroupLimitExceededException", "An application holds at most %d deployment groups (the documented quota).", codeDeployGroupQuota)
		}
		if err := codeDeployConfig(tx, q.region, dataText(document["deploymentConfigName"])); err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return insertRow(tx, row{Service: "codedeploy", Region: q.region, Kind: "deploymentGroup", Parent: app.ID, ID: id, Name: name, ARN: arn, Document: document, Tags: tags, Seq: seq})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"deploymentGroupId": id}, nil
}

func (q *request) codeDeployGetGroup() (map[string]any, error) {
	application, name := dataText(q.input["applicationName"]), dataText(q.input["deploymentGroupName"])
	if err := q.authorize(q.codeDeployARN("deploymentgroup", application+"/"+name)); err != nil {
		return nil, err
	}
	// One transaction reads the group and its newest deployment, so a
	// concurrent delete answers the documented not-found error.
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	group, err := codeDeployGroup(tx, q.region, application, name)
	if err != nil {
		return nil, err
	}
	info := group.Document
	last, err := codeDeployLoad(tx.QueryRowContext(q.ctx, "SELECT "+codeDeployColumns+" FROM aws_codedeploy_deployments WHERE group_arn=? ORDER BY seq DESC LIMIT 1", group.ARN))
	if err == nil {
		status, _, complete := last.status(q.now())
		attempt := map[string]any{"deploymentId": last.ID, "status": status, "createTime": codeDeployTime(last.Created)}
		if complete != 0 {
			attempt["endTime"] = codeDeployTime(complete)
		}
		info["lastAttemptedDeployment"] = attempt
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return q.codeDeployProject(map[string]any{"deploymentGroupInfo": info})
}

func (q *request) codeDeployListGroups() (map[string]any, error) {
	application := dataText(q.input["applicationName"])
	if err := q.authorize(q.codeDeployARN("application", application)); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	app, err := codeDeployApplication(tx, q.region, application)
	if err != nil {
		return nil, err
	}
	after, err := q.codeDeployAfter(app.ID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT name, seq FROM aws_catalog_resources WHERE service='codedeploy' AND region=? AND kind='deploymentGroup' AND parent=? AND seq>? ORDER BY seq LIMIT ?", q.region, app.ID, after, codeDeployPage+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []any{}
	out := map[string]any{"applicationName": application}
	var last int64
	for rows.Next() {
		var name string
		var seq int64
		if err := rows.Scan(&name, &seq); err != nil {
			return nil, err
		}
		if len(names) == codeDeployPage {
			out["nextToken"] = pageToken(q.op.Name, q.region, app.ID, last)
			break
		}
		names = append(names, name)
		last = seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["deploymentGroups"] = names
	return out, nil
}

// codeDeployAfter reads the request's nextToken, which is bound to the
// operation, the Region and the scope it was issued for.
func (q *request) codeDeployAfter(scope string) (int64, error) {
	token, ok := q.input["nextToken"].(string)
	if !ok {
		return 0, nil
	}
	after, valid := pageAfter(token, q.op.Name, q.region, scope)
	if !valid {
		return 0, codeDeployFault("token", "InvalidNextTokenException", "The nextToken is not valid for this request.")
	}
	return after, nil
}

// codeDeployDeleteGroup succeeds when the group or its application is already
// gone: the official operation models no not-found error.
func (q *request) codeDeployDeleteGroup() (map[string]any, error) {
	application, name := dataText(q.input["applicationName"]), dataText(q.input["deploymentGroupName"])
	if err := q.authorize(q.codeDeployARN("deploymentgroup", application+"/"+name)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		group, err := codeDeployGroup(tx, q.region, application, name)
		var missing *fault
		if errors.As(err, &missing) && missing.kind == "notfound" {
			return nil
		}
		if err != nil {
			return err
		}
		return deleteRow(tx, group)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"hooksNotCleanedUp": []any{}}, nil
}

// codeDeployConfigInUse refuses deleting a custom deployment configuration
// that a deployment group of the Region names.
func codeDeployConfigInUse(q *request, db querier, config row) error {
	var users int
	if err := db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='codedeploy' AND region=? AND kind='deploymentGroup' AND json_extract(document,'$.deploymentConfigName')=?", config.Region, config.Name).Scan(&users); err != nil {
		return err
	}
	if users > 0 {
		return codeDeployFault("dependents", "DeploymentConfigInUseException", "The deployment configuration %s is still used by %d deployment group(s).", config.Name, users)
	}
	return nil
}

// codeDeployProject projects a native output through the official shape.
func (q *request) codeDeployProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(q.official.Output, value, 0)
	return out.(map[string]any), nil
}
