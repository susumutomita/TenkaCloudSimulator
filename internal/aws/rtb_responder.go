package aws

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// RTBResponder delivers RTB Fabric bid requests to the one kind of responder
// endpoint the simulator can call: the DNS name of a local Application Load
// Balancer. gateway is read per request. Whatever the load balancer answers,
// its own errors included, is the responder's answer.
func RTBResponder(gateway func() *Gateway) func(http.ResponseWriter, *http.Request, catalog.RTBForward) (int, string) {
	return func(w http.ResponseWriter, r *http.Request, f catalog.RTBForward) (int, string) {
		g, name, err := gateway(), "", sql.ErrNoRows
		if g.ELB != nil {
			err = g.ELB.db.QueryRowContext(r.Context(), "SELECT name FROM aws_elb_load_balancers WHERE region=? AND instr(arn,':loadbalancer/app/')>0 AND CASE WHEN json_valid(document) THEN json_extract(document,'$.DNSName') END=?", f.Region, strings.ToLower(f.Domain)).Scan(&name)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return 503, "The domain name of the responder gateway is not the DNS name of a local Application Load Balancer of this Region."
		} else if err != nil {
			return 500, "Load balancer state could not be read."
		}
		switch status, reason := g.answerELB(w, r, f.Region, name, f.Port, f.Path, f.Limit); status {
		case 0:
		case 404:
			return 503, "The load balancer has no HTTP listener on the port of the responder gateway."
		case 504:
			return 408, reason
		default:
			elbPlainError(w, status, reason)
		}
		return 0, ""
	}
}
