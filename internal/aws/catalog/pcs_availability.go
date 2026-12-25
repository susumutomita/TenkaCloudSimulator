package catalog

import (
	"encoding/json"
	"errors"
	"net/http"
)

// pcsAvailabilityError is the ConflictException a request receives when the
// state of a cluster, group or queue does not admit it. Status values are
// configuration lifecycle only: no Slurm controller or instance exists.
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

// pcsResourceError retains the ordinary fault family and authorization order,
// adding the required PCS wire metadata for an already resolved failure.
type pcsResourceError struct {
	*fault
	resourceID, resourceType string
}

func (e *pcsResourceError) Unwrap() error { return e.fault }

func (q *request) missingResource(kind, identifier, message string) error {
	failure := &fault{kind: "notfound", message: message}
	if res := q.b.spec.resource(kind); res != nil {
		failure.code = res.Missing
	}
	if q.b.spec.Model == dlModel || q.b.spec.Model == novaActModel || q.b.spec.Model == "repostspace" {
		failure.fields = map[string]any{"resourceId": identifier, "resourceType": kind}
	}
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
	} else if code == "ServiceQuotaExceededException" {
		// serviceCode is required by the modeled shape; no quota code is claimed.
		body["serviceCode"] = "pcs"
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
