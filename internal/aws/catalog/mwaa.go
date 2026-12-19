package catalog

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Rules of Amazon MWAA that the generic resource engine cannot express. Each
// value set and range below is copied from the pinned botocore model
// (CreateEnvironmentInput, Environment) or from the Amazon MWAA service quotas
// page of the AWS General Reference; docs/aws-mwaa.md lists what is unchecked.

// mwaaAirflowVersions are the "Valid values" of AirflowVersion in the current
// CreateEnvironment and UpdateEnvironment API reference. The pinned botocore
// model lists an older set (1.10.12 to 2.10.3). Versions the service has
// deprecated since cannot be told apart from the documentation, so an
// environment keeps reading with any version it stores. The user guide lists
// newer versions (3.3.1, 3.2.1, 2.11.2) that the API reference does not, and
// they are refused. The last entry is the latest of this list, the default.
var mwaaAirflowVersions = []string{"2.7.2", "2.8.1", "2.9.2", "2.10.1", "2.10.3", "2.11.0", "3.0.6"}

// mwaaEnvironmentClasses are the "Valid values" of EnvironmentClass.
var mwaaEnvironmentClasses = []string{"mw1.micro", "mw1.small", "mw1.medium", "mw1.large", "mw1.xlarge", "mw1.2xlarge"}

const (
	// Default service quotas: workers per environment and web servers per environment.
	mwaaMaxWorkersQuota   = 25
	mwaaMaxWebserverQuota = 5
	mwaaMicro             = "mw1.micro"
)

func mwaaText(document map[string]any, key string) string {
	text, _ := document[key].(string)
	return text
}

// mwaaValidate applies the documented rules to the members named by supplied.
// A member the request did not supply is never re-judged, so a row written by
// an earlier release stays readable and updatable. document holds the members
// as they will be stored (the request itself on create).
func mwaaValidate(document, supplied map[string]any) error {
	has := func(keys ...string) bool {
		for _, key := range keys {
			if _, ok := supplied[key]; ok {
				return true
			}
		}
		return false
	}
	if _, ok := supplied["AirflowVersion"]; ok && !slices.Contains(mwaaAirflowVersions, mwaaText(document, "AirflowVersion")) {
		return Failure("ValidationException", "AirflowVersion must be one of "+strings.Join(mwaaAirflowVersions, ", ")+".")
	}
	if _, ok := supplied["EnvironmentClass"]; ok && !slices.Contains(mwaaEnvironmentClasses, mwaaText(document, "EnvironmentClass")) {
		return Failure("ValidationException", "EnvironmentClass must be one of "+strings.Join(mwaaEnvironmentClasses, ", ")+".")
	}
	for _, rule := range []struct {
		member string
		limit  float64
	}{{"MinWorkers", mwaaMaxWorkersQuota}, {"MaxWorkers", mwaaMaxWorkersQuota}, {"MinWebservers", mwaaMaxWebserverQuota}, {"MaxWebservers", mwaaMaxWebserverQuota}} {
		if value, ok := Number(supplied[rule.member]); ok && value > rule.limit {
			return Failure("ValidationException", fmt.Sprintf("%s must not exceed the default quota of %d.", rule.member, int(rule.limit)))
		}
	}
	if has("MinWorkers", "MaxWorkers") || has("MinWebservers", "MaxWebservers") {
		if err := airflowCapacity(document); err != nil {
			return err
		}
	}
	class := mwaaText(document, "EnvironmentClass")
	if has("Schedulers") {
		if count, ok := Number(document["Schedulers"]); ok && count < 1 {
			return Failure("ValidationException", "Schedulers must be at least 1.")
		}
	}
	if has("Schedulers", "EnvironmentClass") {
		if count, ok := Number(document["Schedulers"]); ok && class != "" && class != mwaaMicro && (count < 2 || count > 5) {
			return Failure("ValidationException", "Schedulers must be from 2 to 5 for an environment larger than "+mwaaMicro+".")
		}
	}
	if has("MinWebservers", "MaxWebservers", "EnvironmentClass") && class != "" && class != mwaaMicro {
		for _, member := range []string{"MinWebservers", "MaxWebservers"} {
			if count, ok := Number(document[member]); ok && (count < 2 || count > 5) {
				return Failure("ValidationException", member+" must be from 2 to 5 for an environment larger than "+mwaaMicro+".")
			}
		}
	}
	// mw1.micro has one web server, one worker and one scheduler and does not auto-scale.
	if class == mwaaMicro && has("Schedulers", "MinWorkers", "MaxWorkers", "MinWebservers", "MaxWebservers", "EnvironmentClass") {
		for _, member := range []string{"Schedulers", "MinWorkers", "MaxWorkers", "MinWebservers", "MaxWebservers"} {
			if count, ok := Number(document[member]); ok && count > 1 {
				return Failure("ValidationException", member+" must be 1 on "+mwaaMicro+", which does not scale.")
			}
		}
	}
	return nil
}

// mwaaInit stores the documented defaults of a new environment: the latest
// Airflow version and the scheduler count that follows from the size.
// EnvironmentClass has no documented default, so a count is stored only when
// the class decides it.
func mwaaInit(document map[string]any) {
	if mwaaText(document, "AirflowVersion") == "" {
		document["AirflowVersion"] = mwaaAirflowVersions[len(mwaaAirflowVersions)-1]
	}
	if _, ok := document["Schedulers"]; ok {
		return
	}
	switch class := mwaaText(document, "EnvironmentClass"); {
	case class == mwaaMicro:
		document["Schedulers"] = int64(1)
	case class != "":
		document["Schedulers"] = int64(2)
	}
}

// mwaaTransition refuses an Airflow version change to another major version,
// which the user guide does not support in either direction. A stored version
// that is absent (a row of an earlier release) cannot be judged and is allowed.
func mwaaTransition(previous, next map[string]any) error {
	from, to := mwaaText(previous, "AirflowVersion"), mwaaText(next, "AirflowVersion")
	if from == "" || to == "" || from == to {
		return nil
	}
	if strings.SplitN(from, ".", 2)[0] != strings.SplitN(to, ".", 2)[0] {
		return Failure("ValidationException", "AirflowVersion "+from+" cannot move to "+to+": an environment can change its version only within a major version.")
	}
	return nil
}

// mwaaMerged validates the merged document of an update.
func mwaaMerged(document, supplied map[string]any) error {
	return mwaaValidate(document, supplied)
}

// mwaaReferences resolves the customer managed KMS key inside the create
// transaction. IAM roles, S3 buckets, subnets and security groups are not
// resolved: the simulator has no native stores it may read for them here.
func (q *request) mwaaReferences(tx *sql.Tx, document map[string]any) error {
	key := mwaaText(document, "KmsKey")
	if key == "" {
		return nil
	}
	key = strings.TrimPrefix(key, "key/")
	if strings.Contains(key, "alias/") {
		return Failure("ValidationException", "The simulator does not resolve KMS aliases for KmsKey; pass a key ID or a key ARN.")
	}
	if q.e.cfg.KMSKey == nil {
		return Failure("ValidationException", "KmsKey needs the native KMS service, which is not connected.")
	}
	_, exists, enabled, err := q.e.cfg.KMSKey(q.ctx, tx, q.region, key)
	if err != nil {
		return err
	}
	if !exists {
		return Failure("ValidationException", "The KMS key "+key+" does not exist in account "+q.e.cfg.Account+" and Region "+q.region+".")
	}
	if !enabled {
		return Failure("ValidationException", "The KMS key "+key+" is disabled or pending deletion.")
	}
	return nil
}

// mwaaRecordUpdate records a successful UpdateEnvironment in LastUpdate. The
// update is only stored, so no Status is reported: nothing applies it.
func (q *request) mwaaRecordUpdate(r *row) {
	last := map[string]any{"CreatedAt": q.now().Format(time.RFC3339Nano)}
	if strategy, ok := q.input["WorkerReplacementStrategy"].(string); ok {
		last["WorkerReplacementStrategy"] = strategy
	}
	r.Document["LastUpdate"] = last
}
