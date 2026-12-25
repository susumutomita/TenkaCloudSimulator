package catalog

import (
	"slices"
	"strings"
)

// rdsFilterMembers are the stored members that the filters of the Describe
// operations compare. The API reference documents each filter with its
// operation, and rdsFilters names those that an operation takes.
var rdsFilterMembers = map[string]string{
	"db-cluster-id": "DBClusterIdentifier", "db-cluster-snapshot-id": "DBClusterSnapshotIdentifier", "db-instance-id": "DBInstanceIdentifier",
	"db-snapshot-id": "DBSnapshotIdentifier", "dbi-resource-id": "DbiResourceId", "engine": "Engine", "parameter-name": "ParameterName", "snapshot-type": "SnapshotType",
}

// rdsFilters adds the filters an operation supports to its Check. A documented
// filter on something that no record has here (a domain, a clone group, the
// resource identifier of a cluster) is refused rather than answered with
// nothing.
func rdsFilters(check func(map[string]any) error, names ...string) func(map[string]any) error {
	return func(input map[string]any) error {
		filters, _ := input["Filters"].([]any)
		for _, item := range filters {
			filter, _ := item.(map[string]any)
			name, _ := filter["Name"].(string)
			if !slices.Contains(names, name) {
				return invalid("The filter %q is not supported: the simulator serves %s for this operation.", name, strings.Join(names, ", "))
			}
			if values, _ := filter["Values"].([]any); len(values) == 0 {
				return invalid("The filter %s needs at least one value.", name)
			}
		}
		return check(input)
	}
}

// rdsSelects reports whether a record passes every filter of an RDS request,
// each with any of its values. Values are case-sensitive and hold no wildcard;
// a DB instance or a DB cluster is also named by its ARN.
func (q *request) rdsSelects(document map[string]any) bool {
	if q.b.spec.Model != "rds" {
		return true
	}
	filters, _ := q.input["Filters"].([]any)
	for _, item := range filters {
		filter, _ := item.(map[string]any)
		name, _ := filter["Name"].(string)
		stored, given := document[rdsFilterMembers[name]].(string)
		values, _ := filter["Values"].([]any)
		if !given || !slices.ContainsFunc(values, func(value any) bool {
			return value == stored || name == "db-instance-id" && value == q.docdbARN("dbInstance", stored) || name == "db-cluster-id" && value == q.docdbARN("dbCluster", stored)
		}) {
			return false
		}
	}
	return true
}
