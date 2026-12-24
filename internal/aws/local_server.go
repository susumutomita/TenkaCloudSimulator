package aws

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// functionServer answers requests of the AWS Emulator's functions and state
// machines for an AWS service that Tenka owns. Its caller has checked that the
// role allows the operation in target, which is the X-Amz-Target header.
type functionServer interface {
	serve(ctx context.Context, region, role, service, target string, body []byte) (status int, headers map[string]string, response []byte)
}

// localServer sends such a request through the simulator's own handler, signed
// as its operator. It passes the same checks as a request of an SDK.
type localServer struct {
	handler http.Handler
	secret  string
}

func (s localServer) serve(ctx context.Context, region, _, service, target string, body []byte) (int, map[string]string, []byte) {
	unavailable := func() (int, map[string]string, []byte) {
		return http.StatusInternalServerError, map[string]string{"Content-Type": cognitoMedia}, []byte(`{"__type":"InternalFailure","message":"TenkaCloud Simulator has no answer."}`)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(body))
	if err != nil {
		return unavailable()
	}
	r.Host = "127.0.0.1"
	now := time.Now().UTC()
	stamp := now.Format("20060102T150405Z")
	r.Header.Set("Content-Type", cognitoMedia)
	r.Header.Set("X-Amz-Date", stamp)
	r.Header.Set("X-Amz-Target", target)
	names := []string{"content-type", "host", "x-amz-date", "x-amz-target"}
	signature := sdkSignature{service: service, region: region, date: now.Format("20060102"), headers: strings.Join(names, ";")}
	signature.scope = signature.date + "/" + region + "/" + service + "/aws4_request"
	mac := signatureMAC(signature, s.secret, stamp, http.MethodPost, "/", "", signedHeaderBlock(r, names), payloadHash(body))
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=TCSIMOPERATOR/%s, SignedHeaders=%s, Signature=%x", signature.scope, signature.headers, mac))
	w := &capabilityResponse{header: make(http.Header), limit: relayedBody}
	s.handler.ServeHTTP(w, r)
	if w.exceeded || w.code == 0 {
		return unavailable()
	}
	return w.code, map[string]string{"Content-Type": w.header.Get("Content-Type")}, w.body.Bytes()
}
