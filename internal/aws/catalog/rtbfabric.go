package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	rtbModel     = "rtbfabric"
	rtbRequester = "requesterGateway"
	rtbResponder = "responderGateway"
	rtbLink      = "link"

	// rtbTrafficPrefix starts the local bid request path. AWS serves it as
	// https://{gateway-id}.{account}.gateway.rtbfabric.{region}.amazonaws.com/link/{link-id}
	// inside the VPC of the requester gateway.
	rtbTrafficPrefix = "/_rtbfabric/"
	// rtbResponseLimit: "RTB Fabric waits up to 1.5 seconds for a responder to
	// answer a forwarded request."
	rtbResponseLimit = 1500 * time.Millisecond
	// rtbAnswerTime: "Links that are not accepted within 7 days of requesting
	// will time out".
	rtbAnswerTime = 7 * 24 * time.Hour
	// rtbBidBytes is the simulator's own bound of a bid request body.
	rtbBidBytes = 256 << 10
)

// A link is stored once under each of its two gateways with one link ID,
// because each side has its own ARN, tags, attributes and log settings. The
// Record functions below write both rows in one transaction, so a link never
// exists, or has a status, on one side only.

// rtbAnyResource: the service authorization reference lists no resource type
// for CreateLink and ListLinks.
func rtbAnyResource(*request, string) string { return "*" }

// rtbNoMasking refuses a setting the request path would not apply.
func rtbNoMasking(input map[string]any) error {
	if lookupPath(input, "attributes.responderErrorMasking") != nil {
		return &fault{kind: "unsupported", message: "Member attributes.responderErrorMasking is not supported by the simulator: responses are passed through unchanged."}
	}
	return nil
}

// rtbLinkAt ends a link request nobody accepted in time.
func rtbLinkAt(document map[string]any, now time.Time) {
	created, err := time.Parse(time.RFC3339Nano, dataText(document["createdAt"]))
	if document["status"] == "REQUESTED" && err == nil && !now.Before(created.Add(rtbAnswerTime)) {
		document["status"] = "FAILED"
	}
}

func rtbRow(tx querier, region, kind, parent, id string) (row, error) {
	return findBy(tx, rtbModel, region, kind, parent, id, "id")
}

// rtbOtherSide is the row of the same link under its peer gateway.
func rtbOtherSide(tx querier, r row) (row, error) {
	return rtbRow(tx, r.Region, rtbLink, dataText(r.Document["peerGatewayId"]), r.ID)
}

// rtbRequestLink stores the responder's side of a new link request.
func rtbRequestLink(q *request, tx *sql.Tx, r *row) error {
	if _, err := rtbRow(tx, r.Region, rtbRequester, "", r.Parent); errors.Is(err, sql.ErrNoRows) {
		return invalid("Only requester gateways can initiate links; %s is a responder gateway.", r.Parent)
	} else if err != nil {
		return err
	}
	id := dataText(r.Document["peerGatewayId"])
	peer, err := rtbRow(tx, r.Region, rtbResponder, "", id)
	if errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist.", rtbResponder, id)}
	} else if err != nil {
		return err
	}
	other := *r
	other.Parent, other.ARN, other.Tags = peer.ID, q.formatARN(q.resource(), r.ID, r.Name, &peer), map[string]string{}
	other.Document = map[string]any{"linkId": r.ID, "gatewayId": peer.ID, "peerGatewayId": r.Parent, "direction": "RESPONSE",
		"status": r.Document["status"], "createdAt": r.Document["createdAt"], "updatedAt": r.Document["updatedAt"]}
	if other.Seq, err = nextSeq(tx); err != nil {
		return err
	}
	return insertRow(tx, other)
}

// rtbAnswerable lets only the gateway that received a request answer it, once.
func rtbAnswerable(_ querier, previous, _ row) error {
	if previous.Document["direction"] != "RESPONSE" {
		return invalid("Only the responder gateway that received a link request can accept or reject it.")
	}
	if status := previous.Document["status"]; status != "REQUESTED" {
		return &fault{kind: "conflict", message: fmt.Sprintf("The link is %v; only a REQUESTED link can be accepted or rejected.", status)}
	}
	return nil
}

// rtbAnswerLink gives the requester's side the status of the answer.
func rtbAnswerLink(_ *request, tx *sql.Tx, r *row) error {
	other, err := rtbOtherSide(tx, *r)
	if err != nil {
		return err
	}
	other.Document["status"], other.Document["updatedAt"] = r.Document["status"], r.Document["updatedAt"]
	return updateRow(tx, other)
}

// rtbUnlink: "The link is immediately removed from both gateways."
func rtbUnlink(_ *request, tx *sql.Tx, r *row) error {
	other, err := rtbOtherSide(tx, *r)
	if err != nil {
		return err
	}
	return deleteRow(tx, other)
}

// rtbGateway answers a gateway with the counts of its links as they are now.
func rtbGateway(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	var total, active int64
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT count(*), count(CASE WHEN json_valid(document) AND json_extract(document,'$.status')='ACTIVE' THEN 1 END) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=?",
		rtbModel, q.region, rtbLink, out["gatewayId"]).Scan(&total, &active)
	out["totalLinksCount"], out["activeLinksCount"] = total, active
	return out, err
}

// RTBForward is one bid request for the endpoint of a responder gateway.
type RTBForward struct {
	Region, Domain, Path string
	Port                 int
	// Limit is how long the responder may take to answer.
	Limit time.Duration
}

// rtbRefuse answers with the documented error body. reason is the documented
// text of the status, detail says what the simulator found.
func rtbRefuse(w http.ResponseWriter, status int, detail string) {
	reason := detail
	switch status {
	case http.StatusServiceUnavailable:
		reason = "Service temporarily unavailable"
	case http.StatusRequestTimeout:
		reason = "Timeout waiting for response from responder."
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("x-amz-response-source", "RTBFabric")
	w.Header().Set("X-Simulator-RTB-Reason", detail)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "true", "reason": reason})
}

// rtbRoute reads one consistent snapshot of the link a request names and the
// endpoint of its responder gateway, or the status and detail of a refusal.
func (e *Engine) rtbRoute(ctx context.Context, region, gateway, id string) (RTBForward, int, string) {
	f := RTBForward{Region: region, Limit: rtbResponseLimit}
	const unreadable = "RTB Fabric state could not be read."
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return f, http.StatusInternalServerError, unreadable
	}
	defer tx.Rollback()
	link, err := rtbRow(tx, region, rtbLink, gateway, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && link.Document["direction"] != "REQUEST" {
		return f, http.StatusNotFound, "No requester gateway of this Region has this link."
	}
	if err != nil {
		return f, http.StatusInternalServerError, unreadable
	}
	if rtbLinkAt(link.Document, e.cfg.Now()); link.Document["status"] != "ACTIVE" {
		return f, http.StatusServiceUnavailable, "The link is " + dataText(link.Document["status"]) + ", not ACTIVE."
	}
	responder, err := rtbRow(tx, region, rtbResponder, "", dataText(link.Document["peerGatewayId"]))
	if err != nil {
		return f, http.StatusInternalServerError, unreadable
	}
	port, _ := Number(responder.Document["port"])
	f.Domain, f.Port = dataText(responder.Document["domainName"]), int(port)
	switch {
	case f.Domain == "":
		return f, http.StatusServiceUnavailable, "The responder gateway has no domain name; managed endpoints have no targets in the simulator."
	case responder.Document["protocol"] != "HTTP":
		return f, http.StatusServiceUnavailable, "The responder gateway uses HTTPS and the simulator has no TLS listener."
	case link.Document["httpResponderAllowed"] != true:
		return f, http.StatusServiceUnavailable, "The responder gateway uses HTTP and the link was created without httpResponderAllowed."
	}
	return f, 0, ""
}

// rtbBody reads a bid request, which must arrive within the latency limit.
func rtbBody(w http.ResponseWriter, r *http.Request) ([]byte, int, string) {
	arrival := http.NewResponseController(w)
	if err := arrival.SetReadDeadline(time.Now().Add(rtbResponseLimit)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, http.StatusInternalServerError, "The request deadline could not be configured."
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, rtbBidBytes))
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		return nil, http.StatusRequestEntityTooLarge, "The bid request exceeds the simulator's limit of 256 KiB."
	case err != nil:
		return nil, http.StatusRequestTimeout, "The request body did not arrive within the latency limit."
	}
	// The deadline stays set after a failure: the server must not wait for the
	// rest of the body before it answers.
	_ = arrival.SetReadDeadline(time.Time{})
	return body, 0, ""
}

// serveRTBTraffic takes one bid request to a link of a requester gateway:
// POST /_rtbfabric/{region}/{requester-gateway-id}/link/{link-id}[/{path}].
// The local token perimeter precedes it; no IAM action applies, because the
// service authorization reference has none for bid requests.
func (e *Engine) serveRTBTraffic(w http.ResponseWriter, r *http.Request) bool {
	bindings := e.bySigning[rtbModel]
	if len(bindings) == 0 || !strings.HasPrefix(r.URL.Path, rtbTrafficPrefix) || restService(r) != rtbModel || r.Header.Get("X-Amz-Target") != "" {
		return false
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), rtbTrafficPrefix), "/", 5)
	if len(parts) < 4 || parts[2] != "link" {
		rtbRefuse(w, http.StatusNotFound, "Use /_rtbfabric/{region}/{requester-gateway-id}/link/{link-id}/{path}.")
		return true
	}
	if region, err := e.region(r, bindings[0]); err != nil || region != parts[0] {
		rtbRefuse(w, http.StatusNotFound, "The Region of the path is not a simulator Region or differs from the Region of the request.")
		return true
	}
	if r.Method != http.MethodPost {
		rtbRefuse(w, http.StatusMethodNotAllowed, "Send a bid request with POST.")
		return true
	}
	f, status, detail := e.rtbRoute(r.Context(), parts[0], parts[1], parts[3])
	if status == 0 && e.cfg.RTBResponder == nil {
		status, detail = http.StatusNotImplemented, "This simulator composition has no responder endpoints."
	}
	if status != http.StatusNotFound {
		w.Header().Set("x-amz-rtb-link-id", parts[3])
	}
	if status != 0 {
		rtbRefuse(w, status, detail)
		return true
	}
	w.Header().Set("X-Simulator-RTB-Latency-Limit-Ms", strconv.FormatInt(f.Limit.Milliseconds(), 10))
	body, status, detail := rtbBody(w, r)
	if status != 0 {
		rtbRefuse(w, status, detail)
		return true
	}
	f.Path = "/" + strings.Join(parts[4:], "")
	forwarded := r.Clone(r.Context())
	forwarded.Body, forwarded.Host = io.NopCloser(bytes.NewReader(body)), f.Domain
	if f.Port != 80 {
		forwarded.Host += ":" + strconv.Itoa(f.Port)
	}
	forwarded.Header.Set("x-amz-rtb-link-id", parts[3])
	w.Header().Set("x-amz-response-source", "Responder")
	if status, detail := e.cfg.RTBResponder(w, forwarded, f); status != 0 {
		rtbRefuse(w, status, detail)
	}
	return true
}
