package aws

import (
	"bytes"
	"context"
	"net/http"
	"strings"
)

// The existing parameter handler owns validation and SSM/KMS authorization.
func (sdk workerSDK) parameter(ctx context.Context, op workerRequest) (int, []byte) {
	if sdk.parameters == nil {
		return denyWorkerCall()
	}
	call := context.WithValue(executionRoleContext{ctx}, sdkPolicyContextKey{}, op.policy)
	r, err := http.NewRequestWithContext(call, "POST", "http://simulator.invalid/", bytes.NewReader(op.data))
	if err != nil {
		return denyWorkerCall()
	}
	r.Header.Set("Content-Type", "application/x-amz-json-1.1")
	r.Header.Set("X-Amz-Target", op.target)
	r.Header.Set("X-Simulator-Region", op.Region)
	r.Header.Set("X-Simulator-Principal", strings.TrimPrefix(op.Role, "arn:aws:iam::000000000000:role/"))
	w := &capabilityResponse{header: make(http.Header)}
	sdk.parameters.ServeHTTP(w, r)
	if w.exceeded || w.code == 0 || w.body.Len() == 0 {
		return denyWorkerCall()
	}
	return w.code, w.body.Bytes()
}
