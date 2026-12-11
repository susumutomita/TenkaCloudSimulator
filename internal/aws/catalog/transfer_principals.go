package catalog

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"
)

// AWS Transfer Family service-managed users, their SSH public keys and
// directory-group accesses are stored below a stored server. Nothing listens:
// a key never authenticates a session, and a role, session policy, home
// directory or POSIX profile is configuration that no transfer evaluates.
// docs/aws-transfer-family.md lists every rule and its source.
const (
	// The "AWS Transfer Family endpoints and quotas" page gives these three.
	transferMaxUsers    = 10000
	transferMaxKeys     = 50
	transferMaxAccesses = 100
	// The quotas page allows 2,000 logical directory mappings per user, but
	// the engine's 4,096-node request bound refuses 1,023 typed or 1,364
	// untyped mappings in an otherwise minimal request. The simulator
	// therefore applies its own lower limit to users and accesses. Only a
	// request between the two reaches this check; a larger one, or one with
	// many tags as well, is refused by the node bound first.
	transferMaxMappings = 1000
	// The API reference states no default page size; 100 is the simulator's.
	transferDefaultPage = 100
)

// transferKeySizes maps an accepted ECDSA key type to its field size in bytes.
var transferKeySizes = map[string]int{"ecdsa-sha2-nistp256": 32, "ecdsa-sha2-nistp384": 48, "ecdsa-sha2-nistp521": 66}

func transferMissing(kind, id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "Unknown " + strings.ToLower(kind) + " " + id + ".",
		fields: map[string]any{"Resource": id, "ResourceType": kind}}
}

func transferExists(kind, id string) error {
	return &fault{kind: "conflict", code: "ResourceExistsException", message: kind + " " + id + " already exists.",
		fields: map[string]any{"Resource": id, "ResourceType": kind}}
}

func (q *request) transferARN(kind, path string) string {
	return "arn:aws:transfer:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + path
}

// transferAccessKey is the storage identity of an access. AWS gives an access
// no ARN, so transferTaggable keeps this one out of the tag operations.
func (q *request) transferAccessKey(server, sid string) string {
	return q.transferARN("access", server+"/"+sid)
}

// transferTaggable refuses the storage identity of an access as a tag target.
func transferTaggable(input map[string]any) error {
	if arn, _ := input["Arn"].(string); len(strings.Split(arn, ":")) > 5 && strings.HasPrefix(strings.Split(arn, ":")[5], "access/") {
		return invalid("Accesses have no ARN and cannot be tagged.")
	}
	return nil
}

// transferWireString reads one length-prefixed string of an SSH public key blob.
func transferWireString(blob []byte) ([]byte, []byte, bool) {
	if len(blob) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(blob)
	if uint64(n) > uint64(len(blob)-4) {
		return nil, nil, false
	}
	return blob[4 : 4+n], blob[4+n:], true
}

// transferPublicKey checks that a key body is a well-formed RSA, ECDSA or
// ED25519 public key of the documented types and returns its blob, which
// identifies the key whatever its comment.
func transferPublicKey(body string) (string, error) {
	bad := invalid("SshPublicKeyBody must be an ssh-rsa, ssh-ed25519, ecdsa-sha2-nistp256, ecdsa-sha2-nistp384 or ecdsa-sha2-nistp521 public key.")
	fields := strings.Fields(body)
	if len(fields) < 2 {
		return "", bad
	}
	kind := fields[0]
	blob, err := base64.RawStdEncoding.Strict().DecodeString(strings.TrimRight(fields[1], "="))
	if err != nil {
		return "", bad
	}
	name, rest, ok := transferWireString(blob)
	if !ok || string(name) != kind {
		return "", bad
	}
	var parts [][]byte
	for len(rest) > 0 {
		var part []byte
		if part, rest, ok = transferWireString(rest); !ok {
			return "", bad
		}
		parts = append(parts, part)
	}
	size := transferKeySizes[kind]
	switch {
	case kind == "ssh-rsa" && len(parts) == 2 && len(parts[0]) > 0 && len(bytes.TrimLeft(parts[1], "\x00")) > 0:
	case kind == "ssh-ed25519" && len(parts) == 1 && len(parts[0]) == 32:
	case size > 0 && len(parts) == 2 && string(parts[0]) == strings.TrimPrefix(kind, "ecdsa-sha2-") && len(parts[1]) == 1+2*size && parts[1][0] == 4:
	default:
		return "", bad
	}
	return base64.StdEncoding.EncodeToString(blob), nil
}

// transferSettings copies the supplied home, policy, POSIX and role members
// into a stored user or access and applies the documented relations between
// them to the result.
func transferSettings(document, input map[string]any) error {
	for _, member := range []string{"Role", "HomeDirectory", "HomeDirectoryType", "PosixProfile"} {
		if value, ok := input[member]; ok {
			document[member] = value
		}
	}
	if policy, ok := input["Policy"].(string); ok {
		// An empty policy removes the stored one.
		delete(document, "Policy")
		if policy != "" {
			decoder := json.NewDecoder(strings.NewReader(policy))
			var object map[string]any
			if err := decoder.Decode(&object); err != nil || object == nil {
				return invalid("Policy must be a JSON policy document.")
			}
			if _, err := decoder.Token(); err != io.EOF {
				return invalid("Policy must be one JSON policy document.")
			}
			document["Policy"] = policy
		}
	}
	if mappings, ok := input["HomeDirectoryMappings"].([]any); ok {
		if len(mappings) > transferMaxMappings {
			return invalid("The simulator accepts at most %d logical directory mappings per user or access; the AWS quota for a service-managed user is 2,000.", transferMaxMappings)
		}
		filled := make([]any, 0, len(mappings))
		for _, item := range mappings {
			entry, _ := item.(map[string]any)
			copied := map[string]any{"Entry": entry["Entry"], "Target": entry["Target"], "Type": "DIRECTORY"}
			if kind, ok := entry["Type"]; ok {
				copied["Type"] = kind
			}
			filled = append(filled, copied)
		}
		document["HomeDirectoryMappings"] = filled
	} else if input["HomeDirectoryType"] == "PATH" {
		// Mappings cannot be sent empty, so a change to PATH drops them.
		delete(document, "HomeDirectoryMappings")
	}
	_, mapped := document["HomeDirectoryMappings"]
	if logical := document["HomeDirectoryType"] == "LOGICAL"; logical != mapped {
		return invalid("HomeDirectoryMappings are required when HomeDirectoryType is LOGICAL and can be set only then.")
	}
	return nil
}

// transferServer reads the server of the request in the caller's transaction.
func (q *request) transferServer(tx *sql.Tx) (row, error) {
	id, _ := q.input["ServerId"].(string)
	server, err := findBy(tx, "transfer", q.region, "server", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, transferMissing("Server", id)
	}
	return server, err
}

// transferChild reads the user or access the request names below its server.
func (q *request) transferChild(tx *sql.Tx, server row, kind string) (row, error) {
	member, label := "UserName", "User"
	if kind == "access" {
		member, label = "ExternalId", "Access"
	}
	id, _ := q.input[member].(string)
	child, err := findBy(tx, "transfer", q.region, kind, server.ID, id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, transferMissing(label, id)
	}
	return child, err
}

// transferKeys returns the stored SSH public keys of a user.
func transferKeys(user row) ([]any, error) {
	keys, ok := user.Document["SshPublicKeys"].([]any)
	if !ok {
		return nil, errors.New("stored Transfer Family user has no SSH public key list")
	}
	for _, item := range keys {
		if _, ok := item.(map[string]any); !ok {
			return nil, errors.New("stored Transfer Family SSH public key is not an object")
		}
	}
	return keys, nil
}

// transferCount stores the number of users on their server, which
// DescribeServer and ListServers report as UserCount.
func (q *request) transferCount(tx *sql.Tx, server row) error {
	n, err := countKind(tx, "transfer", q.region, "user", server.ID)
	if err != nil {
		return err
	}
	server.Document["UserCount"] = n
	return updateRow(tx, server)
}

// transferPage reads the page size and cursor of a list request.
func (q *request) transferPage(server string) (int, int64, error) {
	limit, after := transferDefaultPage, int64(0)
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, server); !valid {
			return 0, 0, &fault{kind: "token", code: "InvalidNextTokenException", message: "The NextToken is not valid for this request."}
		}
	}
	return limit, after, nil
}

func (q *request) transferOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid Transfer Family output")
	}
	return out.(map[string]any), nil
}

// transferRead runs a read of several rows in one transaction, so a
// concurrent delete yields the documented not-found error.
func (q *request) transferRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

// transferPrincipals serves the user, SSH public key and access operations.
// Every operation is authorized on an ARN derived from the request alone
// before any row is read, and every write reads its rows inside its own
// transaction.
func transferPrincipals(q *request) (map[string]any, error) {
	serverID, _ := q.input["ServerId"].(string)
	name, _ := q.input["UserName"].(string)
	sid, _ := q.input["ExternalId"].(string)
	serverARN, userARN := q.transferARN("server", serverID), q.transferARN("user", serverID+"/"+name)
	access := strings.HasSuffix(q.op.Name, "Access") || q.op.Name == "ListAccesses"
	// The service authorization reference gives UpdateAccess no resource type,
	// the other access operations, CreateUser and ListUsers the server, and the
	// remaining user operations the user.
	target := userARN
	switch {
	case q.op.Name == "UpdateAccess":
		target = "*"
	case access || q.op.Name == "CreateUser" || q.op.Name == "ListUsers":
		target = serverARN
	}
	var blob string
	if body, ok := q.input["SshPublicKeyBody"].(string); ok {
		var err error
		if blob, err = transferPublicKey(body); err != nil {
			return nil, err
		}
	}
	settings := map[string]any{}
	if strings.HasPrefix(q.op.Name, "Create") {
		// Relations that the request alone decides fail before authorization.
		if err := transferSettings(settings, q.input); err != nil {
			return nil, err
		}
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	if role, ok := q.input["Role"].(string); ok {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	tags := map[string]string{}
	if value, ok := q.input["Tags"]; ok {
		tags = q.tagsFrom("Tags", value)
		if err := q.authorizeAction("transfer:TagResource", userARN); err != nil {
			return nil, err
		}
	}
	out := map[string]any{"ServerId": serverID}
	if access {
		out["ExternalId"] = sid
	} else {
		out["UserName"] = name
	}
	switch q.op.Name {
	case "DescribeUser", "DescribeAccess", "ListUsers", "ListAccesses":
		return q.transferView(out, access)
	}
	err := q.commit(func(tx *sql.Tx) error {
		server, err := q.transferServer(tx)
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "CreateUser", "CreateAccess":
			kind, id, key, label, limit, provider := "user", name, userARN, "User", transferMaxUsers, "SERVICE_MANAGED"
			if access {
				kind, id, key, label, limit, provider = "access", sid, q.transferAccessKey(serverID, sid), "Access", transferMaxAccesses, "AWS_DIRECTORY_SERVICE"
			}
			if server.Document["IdentityProviderType"] != provider {
				return invalid("%s needs a server whose IdentityProviderType is %s.", q.op.Name, provider)
			}
			if taken, err := nameTaken(tx, "transfer", q.region, kind, serverID, id); err != nil || taken {
				if err != nil {
					return err
				}
				return transferExists(label, id)
			}
			if n, err := countKind(tx, "transfer", q.region, kind, serverID); err != nil || n >= limit {
				if err != nil {
					return err
				}
				return invalid("The server already has the maximum of %d %s resources.", limit, kind)
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			if access {
				settings["ExternalId"] = sid
			} else {
				settings["Arn"], settings["UserName"] = userARN, name
				keys := []any{}
				if blob != "" {
					keyID, err := newID("hex:17:key-", "")
					if err != nil {
						return err
					}
					keys = append(keys, map[string]any{"SshPublicKeyId": keyID, "SshPublicKeyBody": q.input["SshPublicKeyBody"], "DateImported": q.now().Format(time.RFC3339Nano), "Blob": blob})
				}
				settings["SshPublicKeys"] = keys
			}
			if err := insertRow(tx, row{Service: "transfer", Region: q.region, Kind: kind, Parent: serverID, ID: id, Name: id, ARN: key, Document: settings, Tags: tags, Seq: seq}); err != nil {
				return err
			}
			if access {
				return nil
			}
			return q.transferCount(tx, server)
		}
		kind := "user"
		if access {
			kind = "access"
		}
		child, err := q.transferChild(tx, server, kind)
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "DeleteUser":
			if err := deleteRow(tx, child); err != nil {
				return err
			}
			return q.transferCount(tx, server)
		case "DeleteAccess":
			return deleteRow(tx, child)
		case "UpdateUser", "UpdateAccess":
			if err := transferSettings(child.Document, q.input); err != nil {
				return err
			}
		case "ImportSshPublicKey":
			keys, err := transferKeys(child)
			if err != nil {
				return err
			}
			for _, item := range keys {
				if item.(map[string]any)["Blob"] == blob {
					return transferExists("SshPublicKey", dataText(item.(map[string]any)["SshPublicKeyId"]))
				}
			}
			if len(keys) >= transferMaxKeys {
				return invalid("A service-managed user has at most %d SSH public keys.", transferMaxKeys)
			}
			keyID, err := newID("hex:17:key-", "")
			if err != nil {
				return err
			}
			out["SshPublicKeyId"] = keyID
			child.Document["SshPublicKeys"] = append(keys, map[string]any{"SshPublicKeyId": keyID, "SshPublicKeyBody": q.input["SshPublicKeyBody"], "DateImported": q.now().Format(time.RFC3339Nano), "Blob": blob})
		case "DeleteSshPublicKey":
			keys, err := transferKeys(child)
			if err != nil {
				return err
			}
			keyID, _ := q.input["SshPublicKeyId"].(string)
			at := slices.IndexFunc(keys, func(item any) bool { return item.(map[string]any)["SshPublicKeyId"] == keyID })
			if at < 0 {
				return transferMissing("SshPublicKey", keyID)
			}
			child.Document["SshPublicKeys"] = slices.Delete(keys, at, at+1)
		}
		return updateRow(tx, child)
	})
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(q.op.Name, "Delete") {
		return map[string]any{}, nil
	}
	return q.transferOutput(out)
}

// transferView answers the describe and list operations from one read
// transaction.
func (q *request) transferView(out map[string]any, access bool) (map[string]any, error) {
	kind, member := "user", "Users"
	if access {
		kind, member = "access", "Accesses"
	}
	list := strings.HasPrefix(q.op.Name, "List")
	limit, after := 0, int64(0)
	if list {
		var err error
		if limit, after, err = q.transferPage(dataText(out["ServerId"])); err != nil {
			return nil, err
		}
	}
	err := q.transferRead(func(tx *sql.Tx) error {
		server, err := q.transferServer(tx)
		if err != nil {
			return err
		}
		if !list {
			child, err := q.transferChild(tx, server, kind)
			if err != nil {
				return err
			}
			if access {
				out["Access"] = child.Document
				return nil
			}
			if _, err := transferKeys(child); err != nil {
				return err
			}
			// The DescribeUser API reference example shows an untagged user
			// with an empty Tags list.
			child.Document["Tags"] = q.renderTags("Tags", child.Tags)
			out["User"] = child.Document
			return nil
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='transfer' AND region=? AND kind=? AND parent=? AND seq>? ORDER BY seq LIMIT ?",
			q.region, kind, server.ID, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []any{}
		for rows.Next() {
			child, err := scanRow(rows)
			if err != nil {
				return err
			}
			if len(items) == limit {
				out["NextToken"] = pageToken(q.op.Name, q.region, server.ID, after)
				break
			}
			if !access {
				keys, err := transferKeys(child)
				if err != nil {
					return err
				}
				child.Document["SshPublicKeyCount"] = len(keys)
			}
			items, after = append(items, child.Document), child.Seq
		}
		out[member] = items
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return q.transferOutput(out)
}
