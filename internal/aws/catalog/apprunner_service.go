package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// App Runner services keep their configuration in aws_catalog_resources (kind
// "service") and their asynchronous operations in aws_apprunner_operations. An
// operation that deploys a version has a row in aws_apprunner_deployments, which
// apprunner_runs.go ends with the result of a real health check. The others
// (pause, delete and every operation of an earlier version of the simulator) stay
// IN_PROGRESS for a fixed window of the engine clock and are SUCCEEDED
// afterwards. The status of a service is derived on read from its newest
// operation and from whether it has a healthy version.
const appRunnerSchema = `
CREATE TABLE IF NOT EXISTS aws_apprunner_operations(
 service_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 seq INTEGER NOT NULL, id TEXT NOT NULL UNIQUE, type TEXT NOT NULL, started_ms INTEGER NOT NULL,
 PRIMARY KEY(service_arn, seq));
CREATE TABLE IF NOT EXISTS aws_apprunner_deployments(
 operation_id TEXT PRIMARY KEY REFERENCES aws_apprunner_operations(id) ON DELETE CASCADE,
 ended_ms INTEGER, failed INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS aws_apprunner_deployments_open ON aws_apprunner_deployments(operation_id) WHERE ended_ms IS NULL;`

const (
	// appRunnerWindow is the simulator's choice: the official API documents no duration.
	appRunnerWindow = 3 * time.Second
	// appRunnerServiceQuota is the documented default quota of services per account and Region.
	appRunnerServiceQuota = 30
	// appRunnerOperationsKept is the simulator's retention of operation records per service.
	appRunnerOperationsKept = 100
	appRunnerDefaultScaling = "DefaultConfiguration"
)

var (
	appRunnerImageECR   = regexp.MustCompile(`^[0-9]{12}\.dkr\.ecr\.`)
	appRunnerPort       = regexp.MustCompile(`^[0-9]{1,5}$`)
	appRunnerConfigName = regexp.MustCompile(`^arn:aws:apprunner:([a-z0-9-]+):([0-9]{12}):(autoscalingconfiguration|observabilityconfiguration|vpcconnector)/([^/]+)(?:/([0-9]+)(?:/([0-9a-f]{32}))?)?$`)
	// Supported (CPU units, memory MB) pairs of the App Runner architecture page.
	appRunnerSizes = map[[2]int]bool{{256, 512}: true, {256, 1024}: true, {512, 1024}: true, {1024, 2048}: true, {1024, 3072}: true, {1024, 4096}: true,
		{2048, 4096}: true, {2048, 6144}: true, {4096, 8192}: true, {4096, 10240}: true, {4096, 12288}: true}
	appRunnerCPU    = map[string]int{"256": 256, "0.25 vCPU": 256, "512": 512, "0.5 vCPU": 512, "1024": 1024, "1 vCPU": 1024, "2048": 2048, "2 vCPU": 2048, "4096": 4096, "4 vCPU": 4096}
	appRunnerMemory = map[string]int{"512": 512, "0.5 GB": 512, "1024": 1024, "1 GB": 1024, "2048": 2048, "2 GB": 2048, "3072": 3072, "3 GB": 3072, "4096": 4096, "4 GB": 4096,
		"6144": 6144, "6 GB": 6144, "8192": 8192, "8 GB": 8192, "10240": 10240, "10 GB": 10240, "12288": 12288, "12 GB": 12288}
)

func arInvalid(format string, args ...any) error {
	return Failure("InvalidRequestException", fmt.Sprintf(format, args...))
}

func arState(format string, args ...any) error {
	return &fault{kind: "conflict", code: "InvalidStateException", message: fmt.Sprintf(format, args...)}
}

func arMissing() error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The App Runner service does not exist in this Region."}
}

func arObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

// appRunnerCheckSource validates one SourceConfiguration the way the model documents it.
func appRunnerCheckSource(source map[string]any) error {
	code, image := arObject(source["CodeRepository"]), arObject(source["ImageRepository"])
	if (code == nil) == (image == nil) {
		return arInvalid("SourceConfiguration needs exactly one of CodeRepository and ImageRepository.")
	}
	if code != nil {
		return arInvalid("Source code repositories are not supported: the simulator neither fetches Git repositories nor builds them. Use ImageRepository.")
	}
	identifier, _ := image["ImageIdentifier"].(string)
	kind, _ := image["ImageRepositoryType"].(string)
	private := appRunnerImageECR.MatchString(identifier)
	if (kind == "ECR") != private || kind == "ECR_PUBLIC" && !strings.HasPrefix(identifier, "public.ecr.aws/") {
		return arInvalid("ImageRepositoryType %s does not match the image identifier.", kind)
	}
	authentication := arObject(source["AuthenticationConfiguration"])
	if _, ok := authentication["ConnectionArn"]; ok {
		return arInvalid("ConnectionArn applies to source code repositories, which are not supported.")
	}
	if _, ok := authentication["AccessRoleArn"]; !ok && kind == "ECR" {
		return arInvalid("AuthenticationConfiguration.AccessRoleArn is required for an ECR image repository.")
	}
	if configuration := arObject(image["ImageConfiguration"]); configuration != nil {
		if _, reserved := arObject(configuration["RuntimeEnvironmentVariables"])["PORT"]; reserved {
			return arInvalid("PORT is a reserved environment variable of App Runner.")
		}
		if port, ok := configuration["Port"].(string); ok {
			n, _ := strconv.Atoi(port)
			if !appRunnerPort.MatchString(port) || n < 1 || n > 65535 {
				return arInvalid("ImageConfiguration.Port must be a TCP port number from 1 to 65535.")
			}
		}
	}
	return nil
}

// appRunnerSize reads a CPU or memory value in either documented notation.
func appRunnerSize(instance map[string]any) (int, int, error) {
	cpuText, memoryText := "1 vCPU", "2 GB"
	if value, ok := instance["Cpu"].(string); ok {
		cpuText = value
	}
	if value, ok := instance["Memory"].(string); ok {
		memoryText = value
	}
	cpu, memory := appRunnerCPU[cpuText], appRunnerMemory[memoryText]
	if cpu == 0 || memory == 0 || !appRunnerSizes[[2]int{cpu, memory}] {
		return 0, 0, arInvalid("Cpu %s with Memory %s is not a supported App Runner size.", cpuText, memoryText)
	}
	return cpu, memory, nil
}

func appRunnerCheckInstance(instance map[string]any) error {
	_, _, err := appRunnerSize(instance)
	return err
}

func appRunnerCheckNetwork(network map[string]any) error {
	egress := arObject(network["EgressConfiguration"])
	_, hasConnector := egress["VpcConnectorArn"]
	switch kind, _ := egress["EgressType"].(string); {
	case kind == "VPC" && !hasConnector:
		return arInvalid("EgressType VPC requires VpcConnectorArn.")
	case kind != "VPC" && hasConnector:
		return arInvalid("VpcConnectorArn is valid only when EgressType is VPC.")
	}
	return nil
}

func appRunnerCheckObservability(observability map[string]any) error {
	enabled, _ := observability["ObservabilityEnabled"].(bool)
	_, hasArn := observability["ObservabilityConfigurationArn"]
	if enabled != hasArn {
		return arInvalid("ObservabilityConfigurationArn is required when ObservabilityEnabled is true and is not allowed otherwise.")
	}
	return nil
}

// appRunnerCheckConfiguration applies the checks that need only the request.
func appRunnerCheckConfiguration(input map[string]any) error {
	checks := []struct {
		member string
		check  func(map[string]any) error
	}{{"SourceConfiguration", appRunnerCheckSource}, {"InstanceConfiguration", appRunnerCheckInstance},
		{"NetworkConfiguration", appRunnerCheckNetwork}, {"ObservabilityConfiguration", appRunnerCheckObservability}}
	for _, c := range checks {
		if value, ok := input[c.member].(map[string]any); ok {
			if err := c.check(value); err != nil {
				return err
			}
		}
	}
	if arn, ok := input["AutoScalingConfigurationArn"].(string); ok && !appRunnerConfigName.MatchString(arn) {
		return arInvalid("AutoScalingConfigurationArn must name an App Runner auto scaling configuration of this partition.")
	}
	return nil
}

func appRunnerCheckCreate(input map[string]any) error {
	if err := appRunnerCheckConfiguration(input); err != nil {
		return err
	}
	return appRunnerCheckTags(input)
}

// appRunnerCheckTags applies the model's tag key rule (1 or more characters, not
// starting with aws:) and refuses a repeated key rather than keeping one silently.
func appRunnerCheckTags(input map[string]any) error {
	tags, _ := input["Tags"].([]any)
	seen := map[string]bool{}
	for _, item := range tags {
		key, _ := arObject(item)["Key"].(string)
		if key == "" || strings.HasPrefix(key, "aws:") || seen[key] {
			return arInvalid("Tag keys must be unique, not empty and must not start with aws:.")
		}
		seen[key] = true
	}
	return nil
}

// ---- operations ----------------------------------------------------------

type arOperation struct {
	Seq       int64
	ID, Type  string
	StartedMS int64
	// Deploys is set for an operation whose end the worker records in EndedMS.
	Deploys bool
	EndedMS sql.NullInt64
	Failed  bool
}

// appRunnerOperationsOf selects the operations of one service.
const appRunnerOperationsOf = `SELECT o.seq,o.id,o.type,o.started_ms,d.operation_id IS NOT NULL,d.ended_ms,COALESCE(d.failed,0)
 FROM aws_apprunner_operations o LEFT JOIN aws_apprunner_deployments d ON d.operation_id=o.id WHERE o.service_arn=?`

func (o *arOperation) scan(s scanner) error {
	return s.Scan(&o.Seq, &o.ID, &o.Type, &o.StartedMS, &o.Deploys, &o.EndedMS, &o.Failed)
}

func (o arOperation) endedMS() int64 {
	if o.Deploys {
		return o.EndedMS.Int64
	}
	return o.StartedMS + appRunnerWindow.Milliseconds()
}

func (o arOperation) finished(nowMS int64) bool {
	if o.Deploys {
		return o.EndedMS.Valid
	}
	return nowMS >= o.endedMS()
}

func (o arOperation) status(nowMS int64) string {
	switch {
	case !o.finished(nowMS):
		return "IN_PROGRESS"
	case o.Failed:
		return "FAILED"
	}
	return "SUCCEEDED"
}

// appRunnerLiveInstance reports whether a deployment of the service ever passed
// its health check. A service of an earlier version of the simulator has none.
func appRunnerLiveInstance(service row) bool { return service.Document["_instance"] != nil }

// serves reports whether a service with this newest operation answers requests.
// The live version stays while another one is deployed.
func (o arOperation) serves(service row) bool {
	switch o.Type {
	case "PAUSE_SERVICE", "DELETE_SERVICE":
		return false
	case "RESUME_SERVICE":
		return o.EndedMS.Valid && !o.Failed
	}
	return appRunnerLiveInstance(service)
}

// appRunnerStatus is the service status implied by its newest operation.
func appRunnerStatus(latest arOperation, service row, nowMS int64) string {
	switch {
	case !latest.finished(nowMS):
		return "OPERATION_IN_PROGRESS"
	case latest.Type == "PAUSE_SERVICE" || latest.Type == "RESUME_SERVICE" && latest.Failed:
		return "PAUSED"
	case latest.Type == "DELETE_SERVICE":
		return "DELETED"
	case !latest.serves(service):
		return "CREATE_FAILED"
	}
	return "RUNNING"
}

func appRunnerLatest(db querier, arn string) (arOperation, error) {
	var o arOperation
	err := o.scan(db.QueryRow(appRunnerOperationsOf+" ORDER BY o.seq DESC LIMIT 1", arn))
	if errors.Is(err, sql.ErrNoRows) {
		return o, errors.New("App Runner service has no operation record; preserved for explicit repair")
	}
	return o, err
}

// appRunnerRecord appends an operation inside the transaction that changes the
// service. One that starts instances is a deployment, which the worker ends.
func appRunnerRecord(tx *sql.Tx, arn, kind string, nowMS int64) (string, error) {
	id, err := newID("uuid", "")
	if err != nil {
		return "", err
	}
	var seq int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(seq),0)+1 FROM aws_apprunner_operations WHERE service_arn=?", arn).Scan(&seq); err != nil {
		return "", err
	}
	if err := exactlyOne(tx.Exec("INSERT INTO aws_apprunner_operations(service_arn,seq,id,type,started_ms) VALUES(?,?,?,?,?)", arn, seq, id, kind, nowMS)); err != nil {
		return "", err
	}
	if kind != "PAUSE_SERVICE" && kind != "DELETE_SERVICE" {
		if err := exactlyOne(tx.Exec("INSERT INTO aws_apprunner_deployments(operation_id) VALUES(?)", id)); err != nil {
			return "", err
		}
	}
	_, err = tx.Exec("DELETE FROM aws_apprunner_operations WHERE service_arn=? AND seq<=?", arn, seq-appRunnerOperationsKept)
	return id, err
}

// appRunnerDeleted selects services whose delete operation has finished at ?.
const appRunnerDeleted = `EXISTS(SELECT 1 FROM aws_apprunner_operations o WHERE o.service_arn=aws_catalog_resources.arn AND o.type='DELETE_SERVICE' AND o.started_ms<=?)`

func (q *request) appRunnerDeletedBefore() int64 {
	return q.now().UnixMilli() - appRunnerWindow.Milliseconds()
}

func appRunnerGone(q *request, db querier, r row) (gone bool, err error) {
	err = db.QueryRow("SELECT "+appRunnerDeleted+" FROM aws_catalog_resources WHERE arn=?", q.appRunnerDeletedBefore(), r.ARN).Scan(&gone)
	return gone, err
}

// appRunnerLive lists the services of a Region whose deletion has not finished.
func appRunnerLive(db querier, region string, deletedBefore int64) ([]row, error) {
	rows, err := db.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service='apprunner' AND region=? AND kind='service' AND NOT "+appRunnerDeleted+" ORDER BY seq", region, deletedBefore)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- references ----------------------------------------------------------

// appRunnerUses reports the first live service of the Region that refers to arn.
func appRunnerUses(db querier, region, arn string, deletedBefore int64) (bool, error) {
	var used bool
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='apprunner' AND region=? AND kind='service' AND NOT `+appRunnerDeleted+`
 AND (json_extract(document,'$.AutoScalingConfigurationArn')=? OR json_extract(document,'$.NetworkConfiguration.EgressConfiguration.VpcConnectorArn')=? OR json_extract(document,'$.ObservabilityConfiguration.ObservabilityConfigurationArn')=?
 OR json_extract(document,'$._rollback.AutoScalingConfigurationArn')=? OR json_extract(document,'$._rollback.NetworkConfiguration.EgressConfiguration.VpcConnectorArn')=? OR json_extract(document,'$._rollback.ObservabilityConfiguration.ObservabilityConfigurationArn')=?))`,
		region, deletedBefore, arn, arn, arn, arn, arn, arn).Scan(&used)
	return used, err
}

// appRunnerInUse refuses deleting a configuration that a live service uses,
// as the official delete operations document.
func appRunnerInUse(q *request, db querier, r row) error {
	used, err := appRunnerUses(db, r.Region, r.ARN, q.appRunnerDeletedBefore())
	if err != nil {
		return err
	}
	if used {
		return Failure("InvalidRequestException", "The configuration is used by an App Runner service and cannot be deleted.")
	}
	return nil
}

var appRunnerRevision = map[string]string{"autoScalingConfiguration": "AutoScalingConfigurationRevision", "observabilityConfiguration": "ObservabilityConfigurationRevision", "vpcConnector": "VpcConnectorRevision"}

// appRunnerResolve finds the active configuration an ARN names: by name (the
// latest revision), by name and revision, or by the full ARN.
func (q *request) appRunnerResolve(db querier, kind, arn string) (row, error) {
	r, found, err := q.appRunnerStored(db, kind, arn)
	if err == nil && !found {
		err = arInvalid("The referenced %s does not exist in this Region.", kind)
	}
	return r, err
}

// appRunnerStored looks up the stored active configuration an ARN names and
// reports whether one exists.
func (q *request) appRunnerStored(db querier, kind, arn string) (row, bool, error) {
	match := appRunnerConfigName.FindStringSubmatch(arn)
	if match == nil || match[1] != q.region || match[2] != q.e.cfg.Account || match[3] != strings.ToLower(kind) {
		return row{}, false, nil
	}
	rows, err := list(db, "apprunner", q.region, kind, "")
	if err != nil {
		return row{}, false, err
	}
	for _, r := range rows {
		revision, _ := r.Document[appRunnerRevision[kind]].(json.Number)
		if r.Name != match[4] || r.Document["Status"] != "ACTIVE" || match[5] != "" && revision.String() != match[5] || match[6] != "" && r.ID != match[6] {
			continue
		}
		return r, true, nil
	}
	return row{}, false, nil
}

// appRunnerReferences lists the configuration ARNs a request names, for authorization.
func appRunnerReferences(input map[string]any) []string {
	var arns []string
	if arn, ok := input["AutoScalingConfigurationArn"].(string); ok {
		arns = append(arns, arn)
	}
	if arn, ok := arObject(arObject(arObject(input["NetworkConfiguration"])["EgressConfiguration"]))["VpcConnectorArn"].(string); ok {
		arns = append(arns, arn)
	}
	if arn, ok := arObject(input["ObservabilityConfiguration"])["ObservabilityConfigurationArn"].(string); ok {
		arns = append(arns, arn)
	}
	return arns
}

// ---- documents -----------------------------------------------------------

func arCopy(value map[string]any) map[string]any {
	out := make(map[string]any, len(value))
	for k, v := range value {
		out[k] = stored(v)
	}
	return out
}

// appRunnerSource completes a source configuration with the documented defaults.
func (q *request) appRunnerSource(source map[string]any) map[string]any {
	out := arCopy(source)
	image := arObject(out["ImageRepository"])
	if configuration := arObject(image["ImageConfiguration"]); configuration != nil {
		if _, ok := configuration["Port"]; !ok {
			configuration["Port"] = "8080"
		}
	}
	if _, ok := out["AutoDeploymentsEnabled"]; !ok {
		// Documented: true for an ECR repository of the service's own account, false otherwise.
		identifier, _ := image["ImageIdentifier"].(string)
		out["AutoDeploymentsEnabled"] = strings.HasPrefix(identifier, q.e.cfg.Account+".dkr.ecr.")
	}
	return out
}

func appRunnerInstance(instance map[string]any) map[string]any {
	out := arCopy(instance)
	for member, value := range map[string]string{"Cpu": "1 vCPU", "Memory": "2 GB"} {
		if _, ok := out[member]; !ok {
			out[member] = value
		}
	}
	return out
}

func appRunnerHealth(health map[string]any) map[string]any {
	out := arCopy(health)
	for member, value := range map[string]any{"Protocol": "TCP", "Path": "/", "Interval": 5, "Timeout": 2, "HealthyThreshold": 1, "UnhealthyThreshold": 5} {
		if _, ok := out[member]; !ok {
			out[member] = value
		}
	}
	return out
}

func appRunnerNetwork(network map[string]any) map[string]any {
	out := arCopy(network)
	if arObject(out["EgressConfiguration"]) == nil {
		out["EgressConfiguration"] = map[string]any{"EgressType": "DEFAULT"}
	}
	if arObject(out["IngressConfiguration"]) == nil {
		out["IngressConfiguration"] = map[string]any{"IsPubliclyAccessible": true}
	}
	if _, ok := out["IpAddressType"]; !ok {
		out["IpAddressType"] = "IPV4"
	}
	return out
}

// appRunnerApply resolves the configuration references of a request and
// stores the complete configuration members it supplied on the document.
func (q *request) appRunnerApply(db querier, document map[string]any, input map[string]any) error {
	if value, ok := input["SourceConfiguration"].(map[string]any); ok {
		document["SourceConfiguration"] = q.appRunnerSource(value)
	}
	if value, ok := input["InstanceConfiguration"].(map[string]any); ok {
		document["InstanceConfiguration"] = appRunnerInstance(value)
	}
	if value, ok := input["HealthCheckConfiguration"].(map[string]any); ok {
		document["HealthCheckConfiguration"] = appRunnerHealth(value)
	}
	if value, ok := input["NetworkConfiguration"].(map[string]any); ok {
		network := appRunnerNetwork(value)
		if arn, ok := arObject(network["EgressConfiguration"])["VpcConnectorArn"].(string); ok {
			connector, err := q.appRunnerResolve(db, "vpcConnector", arn)
			if err != nil {
				return err
			}
			network["EgressConfiguration"].(map[string]any)["VpcConnectorArn"] = connector.ARN
		}
		document["NetworkConfiguration"] = network
	}
	if value, ok := input["ObservabilityConfiguration"].(map[string]any); ok {
		observability := arCopy(value)
		if arn, ok := observability["ObservabilityConfigurationArn"].(string); ok {
			configuration, err := q.appRunnerResolve(db, "observabilityConfiguration", arn)
			if err != nil {
				return err
			}
			observability["ObservabilityConfigurationArn"] = configuration.ARN
		}
		document["ObservabilityConfiguration"] = observability
	}
	if arn, ok := input["AutoScalingConfigurationArn"].(string); ok {
		// The pinned model no longer reserves the name DefaultConfiguration, so
		// a stored configuration of that name is looked up first. The built-in
		// default is served from code, is never stored, and answers only when
		// no stored configuration matches.
		configuration, found, err := q.appRunnerStored(db, "autoScalingConfiguration", arn)
		if err != nil {
			return err
		}
		switch {
		case !found && q.appRunnerIsDefault(arn):
			delete(document, "AutoScalingConfigurationArn")
			delete(document, "AutoScalingConfigurationSummary")
		case !found:
			return arInvalid("The referenced %s does not exist in this Region.", "autoScalingConfiguration")
		default:
			document["AutoScalingConfigurationArn"] = configuration.ARN
			document["AutoScalingConfigurationSummary"] = map[string]any{
				"AutoScalingConfigurationArn": configuration.ARN, "AutoScalingConfigurationName": configuration.Name,
				"AutoScalingConfigurationRevision": configuration.Document["AutoScalingConfigurationRevision"], "CreatedAt": configuration.Document["CreatedAt"],
			}
		}
	}
	return nil
}

// appRunnerDefaultScaling is the built-in default configuration. It is served
// from code; its identifier derives from the Region and account.
func (q *request) appRunnerDefaultScaling() map[string]any {
	sum := sha256.Sum256([]byte("apprunner-default-scaling\x00" + q.region + "\x00" + q.e.cfg.Account))
	arn := "arn:aws:apprunner:" + q.region + ":" + q.e.cfg.Account + ":autoscalingconfiguration/" + appRunnerDefaultScaling + "/1/" + hex.EncodeToString(sum[:16])
	return map[string]any{"AutoScalingConfigurationArn": arn, "AutoScalingConfigurationName": appRunnerDefaultScaling, "AutoScalingConfigurationRevision": 1, "IsDefault": true}
}

// appRunnerIsDefault reports whether an ARN names the built-in DefaultConfiguration,
// by name, name and revision 1, or full ARN. A stored configuration of the same
// name takes precedence for the name and name-and-revision forms (appRunnerApply).
func (q *request) appRunnerIsDefault(arn string) bool {
	full := q.appRunnerDefaultScaling()["AutoScalingConfigurationArn"].(string)
	base := strings.SplitN(full, "/1/", 2)[0]
	return arn == full || arn == base || arn == base+"/1"
}

// ---- views ---------------------------------------------------------------

func arTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

// appRunnerView is the Service (or ServiceSummary) of a stored row at the engine clock.
func (q *request) appRunnerView(db querier, r row, summary bool) (map[string]any, error) {
	latest, err := appRunnerLatest(db, r.ARN)
	if err != nil {
		return nil, err
	}
	nowMS := q.now().UnixMilli()
	status := appRunnerStatus(latest, r, nowMS)
	out := map[string]any{"Status": status}
	members := []string{"ServiceName", "ServiceId", "ServiceArn", "ServiceUrl", "CreatedAt"}
	if !summary {
		members = append(members, "SourceConfiguration", "InstanceConfiguration", "EncryptionConfiguration", "HealthCheckConfiguration", "NetworkConfiguration", "ObservabilityConfiguration")
	}
	for _, member := range members {
		if value, ok := r.Document[member]; ok {
			out[member] = value
		}
	}
	updated := latest.StartedMS
	if latest.finished(nowMS) {
		updated = latest.endedMS()
	}
	out["UpdatedAt"] = arTime(updated)
	if summary {
		return out, nil
	}
	if status == "DELETED" {
		out["DeletedAt"] = arTime(latest.endedMS())
	}
	scaling := arObject(r.Document["AutoScalingConfigurationSummary"])
	if scaling == nil {
		scaling = q.appRunnerDefaultScaling()
		scaling["CreatedAt"] = r.Document["CreatedAt"]
	} else {
		scaling = arCopy(scaling)
		scaling["IsDefault"] = false
	}
	scaling["Status"] = "ACTIVE"
	if arn, ok := r.Document["AutoScalingConfigurationArn"].(string); ok {
		if _, err := findARN(db, "apprunner", arn); errors.Is(err, sql.ErrNoRows) {
			scaling["Status"] = "INACTIVE"
		} else if err != nil {
			return nil, err
		}
	}
	scaling["HasAssociatedService"] = status != "DELETED"
	out["AutoScalingConfigurationSummary"] = scaling
	return out, nil
}

func (q *request) appRunnerProject(shape string, value map[string]any) (map[string]any, error) {
	// Timestamps are stored as RFC 3339 text; the encoder renders the wire form.
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(shape, normalized, 0)
	if !ok {
		return nil, fmt.Errorf("App Runner %s is not representable", shape)
	}
	return projected.(map[string]any), nil
}

// appRunnerAssociated reports on read whether a live service uses a scaling configuration.
func (q *request) appRunnerAssociated(doc map[string]any) {
	if q.op.Kind != Read && q.op.Kind != List {
		return
	}
	arn, _ := doc["AutoScalingConfigurationArn"].(string)
	used, err := appRunnerUses(q.e.store.db, q.region, arn, q.appRunnerDeletedBefore())
	if err != nil {
		q.useErr = err
		return
	}
	doc["HasAssociatedService"] = used
}

// ---- handlers ------------------------------------------------------------

func appRunnerService(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "CreateService":
		return q.appRunnerCreate()
	case "ListServices":
		return q.appRunnerList()
	case "ListOperations":
		return q.appRunnerOperations()
	}
	arn, _ := q.input["ServiceArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if q.op.Name == "UpdateService" {
		for _, reference := range appRunnerReferences(q.input) {
			if err := q.authorizeAction("apprunner:UpdateService", reference); err != nil {
				return nil, err
			}
		}
	}
	if q.op.Name == "DescribeService" {
		found, err := q.appRunnerFind(q.e.store.db, arn)
		if err != nil {
			return nil, err
		}
		view, err := q.appRunnerView(q.e.store.db, found, false)
		if err != nil {
			return nil, err
		}
		return q.appRunnerAnswer(view, "")
	}
	return q.appRunnerChange(arn)
}

func (q *request) appRunnerFind(db querier, arn string) (row, error) {
	found, err := findARN(db, "apprunner", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (found.Region != q.region || found.Kind != "service") {
		return row{}, arMissing()
	}
	return found, err
}

func (q *request) appRunnerAnswer(service map[string]any, operation string) (map[string]any, error) {
	view, err := q.appRunnerProject("Service", service)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Service": view}
	if operation != "" {
		out["OperationId"] = operation
	}
	return out, nil
}

func (q *request) appRunnerCreate() (map[string]any, error) {
	name, _ := q.input["ServiceName"].(string)
	if err := q.authorize(q.formatARN(q.b.spec.resource("service"), "*", name, nil)); err != nil {
		return nil, err
	}
	for _, reference := range appRunnerReferences(q.input) {
		if err := q.authorizeAction("apprunner:CreateService", reference); err != nil {
			return nil, err
		}
	}
	id, err := newID("hex:32", "")
	if err != nil {
		return nil, err
	}
	r := row{Service: "apprunner", Region: q.region, Kind: "service", ID: id, Name: name, Tags: map[string]string{}}
	r.ARN = q.formatARN(q.b.spec.resource("service"), id, name, nil)
	nowMS := q.now().UnixMilli()
	r.Document = map[string]any{"ServiceName": name, "ServiceId": id, "ServiceArn": r.ARN, "ServiceUrl": id[:10] + "." + q.region + ".awsapprunner.com", "CreatedAt": arTime(nowMS)}
	if tags, ok := q.input["Tags"]; ok {
		r.Tags = q.tagsFrom("TagList", tags)
	}
	if len(r.Tags) > maxTagsPerResource {
		return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	if value, ok := q.input["EncryptionConfiguration"].(map[string]any); ok {
		r.Document["EncryptionConfiguration"] = arCopy(value)
	}
	var operation string
	var view map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		live, err := appRunnerLive(tx, q.region, q.appRunnerDeletedBefore())
		if err != nil {
			return err
		}
		for _, other := range live {
			if other.Name == name {
				return arInvalid("An App Runner service named %s already exists in this Region.", name)
			}
		}
		if len(live) >= appRunnerServiceQuota {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("The Region already has %d App Runner services, the default quota.", appRunnerServiceQuota)}
		}
		configuration := map[string]any{}
		for member, value := range q.input {
			configuration[member] = value
		}
		for _, member := range []string{"HealthCheckConfiguration", "NetworkConfiguration", "InstanceConfiguration"} {
			if _, ok := configuration[member]; !ok {
				configuration[member] = map[string]any{}
			}
		}
		if err := q.appRunnerApply(tx, r.Document, configuration); err != nil {
			return err
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		if operation, err = appRunnerRecord(tx, r.ARN, "CREATE_SERVICE", nowMS); err != nil {
			return err
		}
		// Read the answer inside the transaction: a failure here rolls the creation back.
		view, err = q.appRunnerView(tx, r, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.appRunnerAnswer(view, operation)
}

// appRunnerChange runs the state-changing operations of one existing service.
func (q *request) appRunnerChange(arn string) (map[string]any, error) {
	if _, err := q.appRunnerFind(q.e.store.db, arn); err != nil {
		return nil, err
	}
	kinds := map[string]string{"UpdateService": "UPDATE_SERVICE", "PauseService": "PAUSE_SERVICE", "ResumeService": "RESUME_SERVICE", "DeleteService": "DELETE_SERVICE", "StartDeployment": "START_DEPLOYMENT"}
	// The statuses from which each operation is documented to run.
	from := map[string][]string{"UpdateService": {"RUNNING", "CREATE_FAILED"}, "PauseService": {"RUNNING"}, "ResumeService": {"PAUSED"}, "DeleteService": {"RUNNING", "PAUSED", "CREATE_FAILED"}, "StartDeployment": {"RUNNING"}}
	var current row
	var operation string
	var view map[string]any
	nowMS := q.now().UnixMilli()
	err := q.commit(func(tx *sql.Tx) error {
		var err error
		if current, err = q.appRunnerFind(tx, arn); err != nil {
			return err
		}
		latest, err := appRunnerLatest(tx, current.ARN)
		if err != nil {
			return err
		}
		status := appRunnerStatus(latest, current, nowMS)
		allowed := false
		for _, candidate := range from[q.op.Name] {
			allowed = allowed || candidate == status
		}
		if !allowed {
			return arState("%s cannot run while the service status is %s.", q.op.Name, status)
		}
		if q.op.Name == "UpdateService" {
			// A failed service is rebuilt by an update with or without changes.
			if len(q.input) < 2 && status != "CREATE_FAILED" {
				return arInvalid("UpdateService needs at least one configuration member to change.")
			}
			appRunnerKeep(current.Document)
			if err := q.appRunnerApply(tx, current.Document, q.input); err != nil {
				return err
			}
			if err := updateRow(tx, current); err != nil {
				return err
			}
		}
		if operation, err = appRunnerRecord(tx, current.ARN, kinds[q.op.Name], nowMS); err != nil {
			return err
		}
		view, err = q.appRunnerView(tx, current, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	if q.op.Name == "StartDeployment" {
		return map[string]any{"OperationId": operation}, nil
	}
	return q.appRunnerAnswer(view, operation)
}

// appRunnerPage reads the optional MaxResults and the cursor of NextToken.
func (q *request) appRunnerPage(scope string) (int, int64, bool, error) {
	limit := 0
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	cursor, bounded := int64(0), false
	if token, ok := q.input["NextToken"].(string); ok {
		if cursor, bounded = pageAfter(token, q.op.Name, q.region, scope); !bounded {
			return 0, 0, false, arInvalid("The NextToken is not valid for this request.")
		}
	}
	return limit, cursor, bounded, nil
}

func (q *request) appRunnerList() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, after, _, err := q.appRunnerPage("")
	if err != nil {
		return nil, err
	}
	rows, err := appRunnerLive(q.e.store.db, q.region, q.appRunnerDeletedBefore())
	if err != nil {
		return nil, err
	}
	items, next := []any{}, ""
	var last int64
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if limit > 0 && len(items) == limit {
			next = pageToken(q.op.Name, q.region, "", last)
			break
		}
		view, err := q.appRunnerView(q.e.store.db, r, true)
		if err != nil {
			return nil, err
		}
		projected, err := q.appRunnerProject("ServiceSummary", view)
		if err != nil {
			return nil, err
		}
		items, last = append(items, projected), r.Seq
	}
	out := map[string]any{"ServiceSummaryList": items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

func (q *request) appRunnerOperations() (map[string]any, error) {
	arn, _ := q.input["ServiceArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	found, err := q.appRunnerFind(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	limit, cursor, bounded, err := q.appRunnerPage(arn)
	if err != nil {
		return nil, err
	}
	if !bounded {
		cursor = 1 << 62
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, appRunnerOperationsOf+" AND o.seq<? ORDER BY o.seq DESC", found.ARN, cursor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	nowMS := q.now().UnixMilli()
	items, next, last := []any{}, "", int64(0)
	for rows.Next() {
		var o arOperation
		if err := o.scan(rows); err != nil {
			return nil, err
		}
		if limit > 0 && len(items) == limit {
			next = pageToken(q.op.Name, q.region, arn, last)
			break
		}
		summary := map[string]any{"Id": o.ID, "Type": o.Type, "Status": o.status(nowMS), "TargetArn": found.ARN, "StartedAt": arTime(o.StartedMS), "UpdatedAt": arTime(o.StartedMS)}
		if o.finished(nowMS) {
			summary["EndedAt"], summary["UpdatedAt"] = arTime(o.endedMS()), arTime(o.endedMS())
		}
		projected, err := q.appRunnerProject("OperationSummary", summary)
		if err != nil {
			return nil, err
		}
		items, last = append(items, projected), o.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"OperationSummaryList": items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}
