package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
)

// PCS availability is distinct from its lower-level persisted configuration
// primitives. Those primitives do not establish a provisioned Slurm controller.
type pcsAvailabilityError struct {
	message, resourceID, resourceType string
}

func (e *pcsAvailabilityError) Error() string { return e.message }

func writePCSAvailabilityError(w http.ResponseWriter, model *Model, failure *pcsAvailabilityError) {
	// All three are required by the pinned ConflictException shape. The caller
	// supplies actual authorized stored identity, never a caller-selected ARN.
	w.Header().Set("X-Amzn-ErrorType", "ConflictException")
	w.Header().Set("Content-Type", contentType(model))
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"__type": "ConflictException", "message": failure.message, "resourceId": failure.resourceID, "resourceType": failure.resourceType})
}

func (q *request) pcsWireAvailability() (bool, map[string]any, error) {
	if q.b.spec.Model != "pcs" || q.op == nil {
		return false, nil, nil
	}
	switch q.op.Name {
	case "CreateComputeNodeGroup", "CreateQueue":
		candidate, parent, err := q.prepareCreate(0)
		if err != nil {
			return true, nil, err
		}
		if err = q.authorizeTarget(candidate.ARN, parent); err != nil {
			return true, nil, err
		}
		if err = q.checkRefs(q.resource(), candidate.Document); err != nil {
			return true, nil, err
		}
		return true, nil, q.pcsUnavailableParent(parent)
	case "UpdateComputeNodeGroup", "UpdateQueue":
		// Explicit association removal is existing cleanup, not new admission.
		// Normal update lookup/authorization and the exact stored lifetime still
		// apply. No general pending-resource update or delete bypass is installed.
		if q.op.Name == "UpdateQueue" && pcsQueueDetachOnly(q.input) {
			return false, nil, nil
		}
		candidate, parent, err := q.lookup()
		if err != nil {
			return true, nil, err
		}
		if _, err = q.prepareUpdateDocument(candidate, parent); err != nil {
			return true, nil, err
		}
		return true, nil, q.pcsUnavailableParent(parent)
	}
	return false, nil, nil
}

// The typed request can carry other queue settings as well as associations.
// A cleanup request cannot change those settings while its parent is unavailable.
func pcsQueueDetachOnly(input map[string]any) bool {
	entries, ok := input["computeNodeGroupConfigurations"].([]any)
	if !ok || len(entries) != 0 {
		return false
	}
	for member := range input {
		switch member {
		case "clusterIdentifier", "queueIdentifier", "computeNodeGroupConfigurations", "clientToken":
		default:
			return false
		}
	}
	return true
}

func (q *request) pcsUnavailableParent(parent *row) error {
	if _, err := q.pcsParentARN(parent); err != nil {
		return err
	}
	status, ok := parent.Document["status"].(string)
	statuses := q.b.model.shape(q.b.model.shape("Cluster").Members["status"].Shape).Enum
	if !ok || !slices.Contains(statuses, status) {
		return fmt.Errorf("PCS cluster provisioning status is inconsistent")
	}
	if status == "ACTIVE" {
		// No implemented backend can produce/certify this state. A stored label is
		// not a provisioning witness, including data from an unsupported producer.
		return fmt.Errorf("PCS provisioning backend is unavailable; metadata cannot certify an ACTIVE cluster")
	}
	return &pcsAvailabilityError{message: "The cluster must be ACTIVE before compute node group or queue admission; native scheduler provisioning is not implemented.", resourceID: parent.ID, resourceType: "cluster"}
}

// pcsResourceError retains the ordinary fault family and authorization order,
// adding the required PCS wire metadata for an already resolved failure.
type pcsResourceError struct {
	*fault
	resourceID, resourceType string
}

func (e *pcsResourceError) Unwrap() error { return e.fault }

func (q *request) missingResource(kind, identifier, message string) error {
	failure := &fault{kind: "notfound", message: message}
	if q.b.spec.Model != "pcs" {
		return failure
	}
	return &pcsResourceError{fault: failure, resourceID: identifier, resourceType: kind}
}

func writePCSModeledError(w http.ResponseWriter, model *Model, code string, status int, message string, err error) bool {
	body := map[string]any{"__type": code, "message": message}
	var resource *pcsResourceError
	if errors.As(err, &resource) {
		body["resourceId"], body["resourceType"] = resource.resourceID, resource.resourceType
	} else if code == "ValidationException" {
		// other is the modeled general semantic reason; no fabricated field-list
		// attribution is claimed for shared catalog validation.
		body["reason"] = "other"
	} else {
		return false
	}
	w.Header().Set("X-Amzn-ErrorType", code)
	w.Header().Set("Content-Type", contentType(model))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
	return true
}
