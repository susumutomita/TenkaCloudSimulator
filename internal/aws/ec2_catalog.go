package aws

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// serveEC2Catalog hands an operation that the catalog's EC2 specification
// declares to the catalog engine, with the request that serveEC2 has already
// checked. It reports whether it answered. No operation is both native and
// declared: a native one never reaches this function.
func (g *Gateway) serveEC2Catalog(w http.ResponseWriter, r *http.Request, action string, body []byte) bool {
	engine, ok := g.Catalog.(*catalog.Engine)
	if !ok || !engine.Implements("ec2", action) {
		return false
	}
	if _, scoped := r.Context().Value(consoleInstanceBoundaryKey{}).(consoleInstanceBoundary); scoped {
		ec2Error(w, "UnauthorizedOperation", "This console session is limited to its own instance.", http.StatusForbidden)
		return true
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	engine.ServeHTTP(w, r)
	return true
}

// ec2OneAction reports whether a form names one action of the served version.
func ec2OneAction(fields url.Values) bool {
	return len(fields["Action"]) == 1 && len(fields["Version"]) == 1 && fields.Get("Version") == "2016-11-15"
}

// changeCatalogEC2Tag changes one tag of a resource that the catalog's EC2
// specification declares.
func (s *StackStore) changeCatalogEC2Tag(ctx context.Context, action, region string, q ec2NativeTagQuery) error {
	var value *string
	if q.hasValue {
		value = &q.value
	}
	err := catalog.ChangeEC2Tag(ctx, s.db, region, networkARN(region, q.resourceType, q.id), q.key, value, action == ec2DeleteVPCTag)
	if code, message, status, ok := catalog.EC2ErrorCode(err); ok {
		return &ec2Failure{code, message, status}
	}
	return err
}
