package catalog

import (
	"database/sql"
	"errors"
	"fmt"
)

// PCS uses compute node group IDs, rather than the ARN references used by
// the generic catalog. Resolve them in the queue's persisted parent scope.
// The caller repeats this check in the same transaction as each mutation.
func (q *request) checkPCSQueueReferences(db querier, res *Resource, document map[string]any) error {
	if q.b.spec.Model != "pcs" || res.Kind != "queue" {
		return nil
	}
	parent, _ := document["clusterId"].(string)
	if q.op != nil {
		identifier, _ := q.input[q.op.Parent].(string)
		cluster, err := find(db, "pcs", q.region, "cluster", "", identifier)
		if errors.Is(err, sql.ErrNoRows) {
			return q.missingResource("cluster", identifier, "The queue cluster does not exist.")
		}
		if err != nil {
			return err
		}
		if parent != cluster.ID {
			return fmt.Errorf("PCS queue cluster identity is inconsistent; saved state preserved")
		}
	}
	configurations, _ := document["computeNodeGroupConfigurations"].([]any)
	for _, entry := range configurations {
		configuration, _ := entry.(map[string]any)
		if id, _ := configuration["computeNodeGroupId"].(string); id == "" {
			return invalid("The simulator requires computeNodeGroupId in each queue configuration.")
		}
	}
	for _, id := range refValues(document, "computeNodeGroupConfigurations[].computeNodeGroupId") {
		found, err := find(db, "pcs", q.region, "computeNodeGroup", parent, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && found.ID != id {
			return q.missingResource("computeNodeGroup", id, "The referenced compute node group does not exist in this cluster.")
		}
		if err != nil {
			return err
		}
		if found.Document["clusterId"] != parent {
			return fmt.Errorf("PCS compute node group cluster identity is inconsistent; saved state preserved")
		}
	}
	return nil
}

// Both this predicate and the final generation check run in the deleting
// transaction. No authorized queue creation/update can leave a dangling ID.
func pcsCheckDeleteComputeNodeGroup(db querier, group row) error {
	queues, err := listKind(db, "pcs", "queue")
	if err != nil {
		return err
	}
	for _, queue := range queues {
		if queue.Region != group.Region || queue.Parent != group.Parent {
			continue
		}
		for _, id := range refValues(queue.Document, "computeNodeGroupConfigurations[].computeNodeGroupId") {
			if id == group.ID {
				return &pcsResourceError{fault: &fault{kind: "conflict", message: "The compute node group is associated with a queue; remove its queue associations first."}, resourceID: group.ID, resourceType: "computeNodeGroup"}
			}
		}
	}
	return nil
}

// Only reviewed PCS associations, tagged creation and cluster retirement use context-aware write
// admission and the final pre-commit fence. Other catalog lifecycles stay put.
func (q *request) pcsAssociationMutation() bool {
	return q.b.spec.Model == "pcs" && q.op != nil && (q.op.Name == "CreateQueue" || q.op.Name == "UpdateQueue" || q.op.Name == "DeleteComputeNodeGroup" || q.pcsTaggedClusterCreate() || q.pcsClusterDelete())
}

func (q *request) pcsAssociationContext() error {
	if q.pcsAssociationMutation() && q.ctx != nil {
		return q.ctx.Err()
	}
	return nil
}
