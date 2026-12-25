// Package universalledger serves the Google Cloud Universal Ledger API v1 over a
// ledger of its own in the simulator's database. It verifies the signatures of
// transactions, runs them one by one and keeps the resulting accounts. It has no
// validators and no consensus, and it reaches no real network.
// https://docs.cloud.google.com/universal-ledger/reference/rest
package universalledger

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	// Prefix is the path of the API below the Google Cloud provider.
	Prefix = "/universalledger/v1/"
	// Network is the name of the local network and of its only endpoint. It is
	// none of the networks that Google runs.
	Network = "local-testing"
	// Location is the only location with an endpoint.
	Location = "us-central1"

	maxBody   = 64 << 10
	maxKey    = 1 << 10         // of the PEM text
	maxExpiry = 5 * time.Minute // documented
)

// Methods are the served methods.
var Methods = []string{"projects.locations.list", "projects.locations.get", "projects.locations.endpoints.list", "projects.locations.endpoints.get",
	"projects.locations.endpoints.submitTransaction", "projects.locations.endpoints.queryData", "projects.locations.endpoints.queryTransactionState"}

// Bounds states what the provider does not do.
var Bounds = []string{
	"One ledger in the local database, without validators or consensus. A transaction is final when the submit method returns, in a round of its own. Certificates have no validator signatures, checksums or Merkle proofs.",
	"Keys are PEM keys of the P-256 curve with at most 1 KiB. ML-DSA and Tink keys, contracts and operational transactions are refused.",
	"Tokens have no value. Nothing is connected to a network of Google.",
	"At most 1000 accounts, 5000 transactions, 10 token managers for each currency operator, 10 units in a chain and 64 KiB in a request.",
}

// Config is supplied by the trusted host. OperatorKey is empty after the first
// start with it.
type Config struct {
	Project, Number, Owner string
	OperatorKey            []byte // PEM public key of the first platform operator
	Subject                func(context.Context) (string, bool)
}

type Handler struct {
	db      *sql.DB
	cfg     Config
	enabled bool
}

// Enabled says whether the database has a ledger. Without one every method is denied.
func (h *Handler) Enabled() bool { return h.enabled }

// LoadOperatorKey reads the public key of the first platform operator.
func LoadOperatorKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err == nil && (!info.Mode().IsRegular() || info.Size() > maxKey) {
		err = fmt.Errorf("it must be a regular file of at most %d bytes", maxKey)
	}
	var data []byte
	if err == nil {
		data, err = os.ReadFile(path)
	}
	if err == nil {
		_, _, err = publicKey(data)
	}
	if err != nil {
		return nil, fmt.Errorf("Universal Ledger operator key file: %w", err)
	}
	return data, nil
}

// New creates the ledger of the project with the operator's key, or opens the
// ledger that the database has.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	if db == nil || cfg.Project == "" || cfg.Owner == "" || cfg.Subject == nil {
		return nil, errors.New("Universal Ledger requires a configured project and trusted owner")
	}
	h := &Handler{db: db, cfg: cfg}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return nil, err
	}
	if len(cfg.OperatorKey) > 0 {
		_, text, err := publicKey(cfg.OperatorKey)
		if err != nil {
			return nil, err
		}
		var first []byte
		err = tx.QueryRow("SELECT operator_key FROM gcp_ledger_networks WHERE project=?", cfg.Project).Scan(&first)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err = genesis(tx, cfg.Project, text); err != nil {
				return nil, err
			}
		case err != nil:
			return nil, err
		case !bytes.Equal(first, text):
			return nil, errors.New("Universal Ledger operator key file: the ledger of this database began with another key; replace a key with a transaction")
		}
	}
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_ledger_networks WHERE project=?)", cfg.Project).Scan(&h.enabled); err != nil {
		return nil, err
	}
	return h, tx.Commit()
}

func genesis(tx *sql.Tx, project string, key []byte) error {
	document, err := json.Marshal(account{Kind: platformOperator, Keys: [2]string{keyID(key)}})
	if err == nil {
		_, err = tx.Exec("INSERT INTO gcp_ledger_networks(project,operator_key,round,accounts) VALUES(?,?,1,1)", project, key)
	}
	if err == nil {
		_, err = tx.Exec("INSERT INTO gcp_ledger_keys(project,id,pem) VALUES(?,?,?)", project, keyID(key), key)
	}
	if err == nil {
		_, err = tx.Exec("INSERT INTO gcp_ledger_accounts(project,id,round,document) VALUES(?,?,1,?)", project, genesisID, document)
	}
	return err
}

type fault struct{ status, message string }

func (f *fault) Error() string { return f.message }
func invalid(format string, args ...any) error {
	return &fault{"INVALID_ARGUMENT", fmt.Sprintf(format, args...)}
}

// codes are the gRPC and HTTP codes of a status.
var codes = map[string][2]int{
	"OK": {0, 200}, "INVALID_ARGUMENT": {3, 400}, "NOT_FOUND": {5, 404}, "ALREADY_EXISTS": {6, 409}, "PERMISSION_DENIED": {7, 403},
	"RESOURCE_EXHAUSTED": {8, 429}, "FAILED_PRECONDITION": {9, 400}, "OUT_OF_RANGE": {11, 400}, "UNIMPLEMENTED": {12, 501}, "INTERNAL": {13, 500},
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out, err := h.serve(w, r)
	code := http.StatusOK
	if err != nil {
		var f *fault
		if !errors.As(err, &f) {
			f = &fault{"INTERNAL", "The local operation could not be completed."}
		}
		code = codes[f.status][1]
		out = map[string]any{"error": map[string]any{"code": code, "status": f.status, "message": f.message}}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(out)
}

var routes = map[string]string{
	"GET /locations": "locations.list", "GET /locations/": "locations.get",
	"GET /locations//endpoints": "endpoints.list", "GET /locations//endpoints/": "endpoints.get",
	"POST :submitTransaction": "submitTransaction", "POST :queryData": "queryData", "GET :queryTransactionState": "queryTransactionState",
	"POST :submitOperationalTransaction": "submitOperationalTransaction", "GET :queryAccount": "queryAccount",
}

// unserved are documented methods, refused before their parameters are read.
var unserved = map[string]string{
	"submitOperationalTransaction": refused[6],
	"queryAccount":                 "The deprecated queryAccount cannot say which fields it leaves out. Use queryData.",
}

// route names the method of a request that is for the configured project and an
// existing location and endpoint.
func (h *Handler) route(r *http.Request) (string, error) {
	path, action, custom := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), Prefix), ":")
	parts := strings.Split(path, "/")
	unknown := &fault{"NOT_FOUND", "The Universal Ledger API v1 has no such method."}
	if len(parts) < 3 || len(parts) > 6 || parts[0] != "projects" {
		return "", unknown
	}
	shape := ""
	for i, part := range parts[2:] {
		if i%2 == 1 {
			part = ""
		}
		shape += "/" + part
	}
	if custom {
		shape = strings.TrimPrefix(shape, "/locations//endpoints/") + ":" + action
	}
	method := routes[r.Method+" "+shape]
	switch {
	case method == "":
		return "", unknown
	case parts[1] != h.cfg.Project && parts[1] != h.cfg.Number:
		return "", &fault{"PERMISSION_DENIED", "Only the owner of the configured project has access, and only to that project."}
	case len(parts) > 3 && parts[3] != Location, len(parts) > 5 && parts[5] != Network:
		return "", &fault{"NOT_FOUND", "The simulator has the endpoint " + Network + " in " + Location + " only."}
	}
	return method, nil
}

// options refuses every query parameter that the method does not define.
func options(r *http.Request, method string) (url.Values, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, values := range query {
		switch {
		case len(values) != 1:
			return nil, invalid("Do not repeat query parameters.")
		case name == "prettyPrint", (name == "alt" || name == "$alt") && strings.HasPrefix(values[0], "json"):
		case name == "pageSize" && strings.HasSuffix(method, ".list"):
			if n, err := strconv.Atoi(values[0]); err != nil || n < 0 {
				return nil, invalid("pageSize must be a number that is not negative.")
			}
		case name == "transactionDigestHex" && method == "queryTransactionState":
		default:
			return nil, invalid("Unsupported query parameter or value: %.100s.", name)
		}
	}
	return query, nil
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	if subject, ok := h.cfg.Subject(r.Context()); !ok || subject != h.cfg.Owner {
		return nil, &fault{"PERMISSION_DENIED", "Only the owner of the configured project has access."}
	}
	method, err := h.route(r)
	if err != nil {
		return nil, err
	}
	if !h.enabled {
		return nil, &fault{"PERMISSION_DENIED", "No local ledger exists. The operator creates one with --universal-ledger-operator-key-file."}
	}
	if reason := unserved[method]; reason != "" {
		return nil, &fault{"UNIMPLEMENTED", reason}
	}
	query, err := options(r, method)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return nil, invalid("The request body is larger than %d bytes or unreadable.", maxBody)
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var round int64
	err = tx.QueryRow("SELECT round FROM gcp_ledger_networks WHERE project=?", h.cfg.Project).Scan(&round)
	var out map[string]any
	if err == nil {
		out, err = h.act(tx, method, query, body, round)
	}
	// database/sql may see a cancellation only after the last statement. A
	// caller that has gone away must not leave a transaction behind.
	if err == nil {
		err = r.Context().Err()
	}
	if err == nil {
		err = tx.Commit()
	}
	return out, err
}

func (h *Handler) act(tx *sql.Tx, method string, query url.Values, body []byte, round int64) (map[string]any, error) {
	parent := "projects/" + h.cfg.Project + "/locations"
	location := map[string]any{"name": parent + "/" + Location, "locationId": Location, "displayName": "Iowa"}
	endpoint := map[string]any{"name": parent + "/" + Location + "/endpoints/" + Network}
	var request struct {
		Transaction []byte `json:"serializedSignedTransaction"`
		Query       []byte `json:"serializedSignedQueryRequest"`
	}
	if method == "submitTransaction" || method == "queryData" {
		if !jsonwire.ValidUnicode(body) || jsonwire.Object(body, &request) != nil ||
			(len(request.Transaction) > 0) != (method == "submitTransaction") || (len(request.Query) > 0) != (method == "queryData") {
			return nil, invalid("The request must be a JSON object with the serialized message in Base64.")
		}
	} else if text := strings.TrimSpace(string(body)); text != "" && text != "{}" {
		return nil, invalid("This method takes no request body.")
	}
	switch method {
	case "locations.list":
		return map[string]any{"locations": []any{location}}, nil
	case "locations.get":
		return location, nil
	case "endpoints.list":
		return map[string]any{"endpoints": []any{endpoint}}, nil
	case "endpoints.get":
		return endpoint, nil
	case "submitTransaction":
		digest, err := submit(tx, h.cfg.Project, request.Transaction, time.Now().UTC().Format(time.RFC3339Nano))
		return map[string]any{"transactionDigestHex": digest}, err
	case "queryData":
		return h.query(tx, request.Query, round)
	}
	return h.transactionState(tx, query.Get("transactionDigestHex"))
}

// query runs a serialized SignedQueryRequest.
func (h *Handler) query(tx *sql.Tx, raw []byte, latest int64) (map[string]any, error) {
	var client, signature []byte
	var slot uint64
	var sender, id, digest string
	var seconds, nanos, round int64
	var expires, wantsAccount, wantsTransaction bool
	err := decode(raw, only(&client, &signature, &slot))
	if err == nil {
		err = decode(client, only(&sender,
			func(data []byte) error { expires = true; return decode(data, only(&seconds, &nanos)) },
			func(data []byte) error { wantsAccount = true; return decode(data, only(&id, &round)) },
			func(data []byte) error { wantsTransaction = true; return decode(data, only(&digest)) }))
	}
	if err != nil {
		return nil, invalid("The query is not a serialized SignedQueryRequest: %v.", err)
	}
	if wantsAccount == wantsTransaction {
		return nil, invalid("A query must be for an account or for a transaction.")
	}
	x, err := begin(tx, h.cfg.Project, "")
	if err != nil {
		return nil, err
	}
	reader := "" // without a signature the query is anonymous
	if len(signature) > 0 && sender != "" {
		now, expiry := time.Now(), time.Unix(seconds, nanos)
		if !expires || expiry.Before(now) || expiry.After(now.Add(maxExpiry)) {
			return nil, invalid("A signed query needs an expire_time in the next 5 minutes.")
		}
		if err = x.checkSignature(sender, slot, client, signature); err != nil {
			return nil, err
		}
		reader = sender
	}
	if wantsTransaction {
		state, err := h.transactionState(tx, digest)
		return map[string]any{"transactionState": state}, err
	}
	if round == 0 {
		round = latest
	}
	if round < 1 || round > latest {
		return nil, &fault{"OUT_OF_RANGE", "The latest round is " + strconv.FormatInt(latest, 10) + "."}
	}
	readers, err := x.readers(id)
	if err != nil {
		return nil, err
	}
	a, _, err := at(tx, h.cfg.Project, id, round)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, &fault{"NOT_FOUND", "The account does not exist in this round."}
	}
	currency := new(account)
	if a.Currency != "" {
		if currency, _, err = at(tx, h.cfg.Project, a.Currency, round); err != nil {
			return nil, err
		}
	}
	view, hidden := a.view(currency, round, reader != "" && slices.Contains(readers, reader))
	key, err := x.key(a.Keys[0])
	if err != nil {
		return nil, err
	}
	if key != nil {
		view["publicKey"] = key
	}
	out := map[string]any{"account": view}
	if len(hidden) > 0 {
		redacted := []any{}
		for _, path := range hidden {
			redacted = append(redacted, map[string]any{"redactedPath": "account." + path, "reasonCode": "PERMISSION_DENIED", "reason": "Only the account and its managers may read this field, with a signed query."})
		}
		out["redactedFields"] = redacted
	}
	return out, nil
}

// readers are the account itself and those that administer it now, also when the
// query is for an earlier round: whoever was replaced, perhaps because of a
// stolen key, reads no amounts any more. Google does not publish its rule.
func (x *execution) readers(id string) ([]string, error) {
	a, err := x.find(id, "")
	if err != nil || a.Currency == "" {
		return []string{id}, err
	}
	currency, err := x.load(a.Currency)
	if err != nil {
		return nil, err
	}
	readers := []string{id, currency.Operator}
	switch a.Kind {
	case user:
		readers = append(readers, a.Creator, a.TokenManager)
	case tokenManager:
		readers = append(readers, currency.Clearinghouse)
	}
	return readers, nil
}

var roleNames = map[uint64]string{rolePayer: "ROLE_PAYER", roleReceiver: "ROLE_RECEIVER", 7: "ROLE_CONTRACT_CREATOR", 8: "ROLE_CONTRACT_PARTICIPANT"}

// view is the Account message. Without full it leaves the amounts out and
// returns their paths.
func (a *account) view(currency *account, round int64, full bool) (out map[string]any, hidden []string) {
	status := "ACCOUNT_STATUS_ACTIVE"
	if a.Inactive {
		status = "ACCOUNT_STATUS_INACTIVE"
	}
	out = map[string]any{"sequenceNumber": strconv.FormatInt(a.Sequence, 10), "roundId": strconv.FormatInt(round, 10), "comment": a.Comment}
	details := map[string]any{}
	name := ""
	amount := func(field string, value any) {
		if full {
			details[field] = value
		} else {
			hidden = append(hidden, name+"."+field)
		}
	}
	tokens := func(n int64) any { return map[string]any{"value": strconv.FormatInt(n, 10)} }
	switch a.Kind {
	case user:
		name = "userDetails"
		roles := []string{}
		for _, role := range a.Roles {
			roles = append(roles, roleNames[role])
		}
		details = map[string]any{"accountManagerId": a.Creator, "tokenManagerId": a.TokenManager, "roles": roles, "accountStatus": status}
		amount("balance", tokens(a.Balance))
	case accountManager:
		name = "accountManagerDetails"
		details = map[string]any{"numAccounts": a.Accounts, "tokenManagerId": a.TokenManager, "currencyOperatorId": currency.Operator}
	case tokenManager:
		name = "tokenManagerDetails"
		details = map[string]any{"currencyOperatorId": currency.Operator, "clearinghouseId": currency.Clearinghouse}
		amount("issuanceLimit", tokens(a.Limit))
		amount("issuedTokens", tokens(a.Issued))
	case clearinghouse:
		name = "clearinghouseDetails"
		mode := map[uint64]string{modeDeferred: "SETTLEMENT_MODE_DEFERRED", modeInstant: "SETTLEMENT_MODE_INSTANT"}[a.Mode]
		details = map[string]any{"accountStatus": status, "currencyOperatorId": currency.Operator, "settlementMode": mode}
		debts := []any{}
		for _, d := range a.Debts {
			debts = append(debts, map[string]any{"balance": tokens(d.Amount), "balancePayerId": d.Payer, "balanceReceiverId": d.Receiver})
		}
		amount("balances", debts)
	case currencyOperator:
		name = "currencyOperatorDetails"
		details = map[string]any{"accountStatus": status, "currencyCode": currency.Code, "platformOperatorId": a.Creator,
			"previousCurrencyOperatorId": a.Previous, "clearinghouseId": currency.Clearinghouse}
	case platformOperator:
		name = "platformOperatorDetails"
		details = map[string]any{"accountStatus": status, "previousPlatformOperatorId": a.Previous}
	}
	out[name] = details
	return out, hidden
}

var digestText = regexp.MustCompile(`^[0-9a-f]{64}$`)

// transactionState is the TransactionState message of a digest. The ledger runs
// a digest once, so it has one attempt, and only what really happened to it.
func (h *Handler) transactionState(tx *sql.Tx, digest string) (map[string]any, error) {
	digest = strings.ToLower(digest)
	if !digestText.MatchString(digest) {
		return nil, invalid("A transaction digest has 64 hexadecimal digits.")
	}
	known, err := transactionOf(tx, h.cfg.Project, digest)
	if err != nil {
		return nil, err
	}
	if known == nil {
		return nil, &fault{"NOT_FOUND", "The ledger has no transaction with this digest."}
	}
	round := strconv.FormatInt(known.Round, 10)
	status := map[string]any{"code": codes[known.Status][0]}
	if known.Message != "" {
		status["message"] = base64.StdEncoding.EncodeToString([]byte(known.Message))
	}
	events := []any{}
	for _, id := range known.Outputs {
		events = append(events, map[string]any{"type": "transaction_output", "attributes": []any{map[string]any{"key": "account_id", "value": id}}})
	}
	certificate := map[string]any{"transactionDigestHex": digest, "roundId": round, "transactionEffects": map[string]any{"status": status}, "events": events}
	event := func(kind string) map[string]any { return map[string]any{"eventTime": known.Time, "eventType": kind} }
	completed := event("EVENT_TYPE_EXECUTION_COMPLETED")
	completed["eventDetails"] = map[string]any{"executionDetails": map[string]any{"roundId": round}}
	return map[string]any{"transactionAttempts": []any{map[string]any{
		"status": "FINALIZED", "proofOfInclusion": map[string]any{"transactionCertificate": certificate},
		"statusEvents": []any{event("EVENT_TYPE_RECEIVED"), completed, event("EVENT_TYPE_FINALIZED")},
	}}}, nil
}
