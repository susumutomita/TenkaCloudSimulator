package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// latticeTrafficPrefix starts the local data plane of VPC Lattice services:
// /_vpc-lattice/{region}/{vpc-id}/{service-domain-name}/{port}/{path}. The VPC
// stands for the client's network position, which AWS takes from the
// connection; the simulator has no VPC network, so the request names it.
const latticeTrafficPrefix = "/_vpc-lattice/"

var latticeMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}

// latticeRoute is one consistent snapshot of everything a request resolves to.
type latticeRoute struct {
	network, service, listener row
	// group is the target group the listener forwards to; it has no ID when
	// the listener answers with a fixed response.
	group row
}

// usesIAM reports whether an auth policy decides about the request.
func (r latticeRoute) usesIAM() bool {
	return r.network.Document["authType"] == "AWS_IAM" || r.service.Document["authType"] == "AWS_IAM"
}

// latticeRefusal is an answer of the simulator itself, not of a listener.
type latticeRefusal struct {
	status int
	reason string
}

func (r *latticeRefusal) Error() string { return r.reason }

func latticeRefuse(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Simulator-Lattice-Reason", reason)
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "%d %s\n", status, reason)
}

// latticeResolve follows the documented chain in one read transaction: the
// client's VPC has an association with one service network, the domain name
// belongs to a service, that service is associated with that service
// network, and the service has a listener on the port.
func (e *Engine) latticeResolve(ctx context.Context, region, vpc, domain string, port int64) (latticeRoute, error) {
	route := latticeRoute{}
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return route, err
	}
	defer tx.Rollback()
	association, err := scanRow(tx.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND name=?", latticeModel, region, latticeVpcAssociation, vpc))
	if errors.Is(err, sql.ErrNoRows) {
		return route, &latticeRefusal{http.StatusNotFound, "The VPC has no service network association in this Region."}
	}
	if err != nil {
		return route, err
	}
	if route.network, err = findBy(tx, latticeModel, region, "serviceNetwork", "", association.Parent, "id"); err != nil {
		return route, err
	}
	unknown := &latticeRefusal{http.StatusNotFound, "No service of this Region has this domain name."}
	label, ok := strings.CutSuffix(strings.ToLower(domain), latticeDomainSuffix(region))
	if !ok || len(label) < 19 || label[len(label)-18] != '-' {
		return route, unknown
	}
	route.service, err = findBy(tx, latticeModel, region, "service", "", "svc-"+label[len(label)-17:], "id")
	if errors.Is(err, sql.ErrNoRows) || err == nil && route.service.Name != label[:len(label)-18] {
		return route, unknown
	}
	if err != nil {
		return route, err
	}
	associated, err := nameTaken(tx, latticeModel, region, latticeServiceAssociation, route.network.ID, route.service.ID)
	if err != nil {
		return route, err
	}
	if !associated {
		return route, &latticeRefusal{http.StatusNotFound, "The service is not associated with the service network of the VPC."}
	}
	listeners, err := list(tx, latticeModel, region, "listener", route.service.ID)
	if err != nil {
		return route, err
	}
	for _, listener := range listeners {
		if n, ok := Number(listener.Document["port"]); ok && int64(n) == port {
			route.listener = listener
			route.group, err = latticeForwardGroup(tx, listener)
			return route, err
		}
	}
	return route, &latticeRefusal{http.StatusNotFound, "The service has no listener on this port."}
}

// latticeAuthorize applies "How authorization works": when the service
// network or the service uses AWS_IAM, the caller's identity policy must
// allow vpc-lattice-svcs:Invoke, then the auth policy of each resource that
// uses AWS_IAM must allow it. A resource with AWS_IAM and no auth policy
// denies every request. The result names the access-log authDeniedReason.
func (e *Engine) latticeAuthorize(ctx context.Context, w http.ResponseWriter, principal string, route latticeRoute, resource string) (string, error) {
	levels := []struct {
		r      row
		reason string
	}{{route.network, "Network"}, {route.service, "Service"}}
	if !route.usesIAM() {
		return "", nil
	}
	decision, err := e.cfg.Authorize(ctx, principal, "vpc-lattice-svcs:Invoke", resource)
	if err != nil {
		return "", err
	}
	w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		return "Identity", nil
	}
	for _, level := range levels {
		if level.r.Document["authType"] != "AWS_IAM" {
			continue
		}
		stored, present := latticeStoredPolicy(level.r)
		if !present {
			return level.reason, nil
		}
		text, _ := stored["policy"].(string)
		statements, err := latticeParsePolicy(text)
		if err != nil {
			return "", errors.New("stored VPC Lattice auth policy is not valid")
		}
		if latticeDecide(statements, e.cfg.Account, principal, "vpc-lattice-svcs:Invoke", resource, nil) != "allowed" {
			return level.reason, nil
		}
	}
	return "", nil
}

// serveLatticeTraffic resolves, authorizes and routes one request to a
// service. The local token perimeter precedes it. A listener answers with
// the fixed response of its default action or with the response of the Lambda
// function registered with the target group it forwards to.
func (e *Engine) serveLatticeTraffic(w http.ResponseWriter, r *http.Request) bool {
	bindings := e.bySigning[latticeModel]
	if len(bindings) == 0 || !strings.HasPrefix(r.URL.Path, latticeTrafficPrefix) || restService(r) != latticeModel || r.Header.Get("X-Amz-Target") != "" {
		return false
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), latticeTrafficPrefix), "/", 5)
	if len(parts) < 4 {
		latticeRefuse(w, http.StatusNotFound, "Use /_vpc-lattice/{region}/{vpc-id}/{service-domain-name}/{port}/{path}.")
		return true
	}
	port, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || port < 1 || port > 65535 || strconv.FormatInt(port, 10) != parts[3] {
		latticeRefuse(w, http.StatusNotFound, "The listener port is not a port number.")
		return true
	}
	region, err := e.region(r, bindings[0])
	if err != nil || region != parts[0] {
		latticeRefuse(w, http.StatusNotFound, "The Region of the path is not a simulator Region or differs from the Region of the request.")
		return true
	}
	if !slices.Contains(latticeMethods, r.Method) {
		latticeRefuse(w, http.StatusMethodNotAllowed, "The request method is not supported.")
		return true
	}
	route, err := e.latticeResolve(r.Context(), region, parts[1], parts[2], port)
	var refusal *latticeRefusal
	if errors.As(err, &refusal) {
		latticeRefuse(w, refusal.status, refusal.reason)
		return true
	}
	if err != nil {
		latticeRefuse(w, http.StatusInternalServerError, "VPC Lattice state could not be read.")
		return true
	}
	w.Header().Set("X-Simulator-Lattice-Service-Network", route.network.ID)
	w.Header().Set("X-Simulator-Lattice-Service", route.service.ID)
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	path := ""
	if len(parts) == 5 {
		path = parts[4]
	}
	denied, err := e.latticeAuthorize(r.Context(), w, principal, route, route.service.ARN+"/"+path)
	if err != nil {
		latticeRefuse(w, http.StatusInternalServerError, "VPC Lattice authorization could not be evaluated.")
		return true
	}
	if denied != "" {
		w.Header().Set("X-Simulator-Lattice-Auth-Denied-Reason", denied)
		latticeRefuse(w, http.StatusForbidden, "Access to the service is denied.")
		return true
	}
	if route.listener.Document["protocol"] != "HTTP" {
		latticeRefuse(w, http.StatusNotImplemented, "The simulator serves only HTTP listeners: it terminates no TLS.")
		return true
	}
	if route.group.ID != "" {
		e.latticeForward(w, r, route, LatticeForward{Region: region, VPC: parts[1], Path: "/" + path, Caller: principal})
		return true
	}
	action, _ := route.listener.Document["defaultAction"].(map[string]any)
	fixed, _ := action["fixedResponse"].(map[string]any)
	status, ok := Number(fixed["statusCode"])
	if !ok || status != 404 && status != 500 {
		latticeRefuse(w, http.StatusNotImplemented, "The simulator cannot serve the default action of this listener.")
		return true
	}
	w.Header().Set("X-Simulator-Lattice-Listener", route.listener.ID)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(int(status))
	return true
}
