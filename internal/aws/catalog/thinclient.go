package catalog

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"unicode"
)

const thinClientModel = "workspaces-thin-client"

// thinClientRegions are the Regions of the workspaces-thin-client endpoints in
// the pinned botocore 1.41.6 endpoint data. The AWS General Reference
// endpoint page for the service could not be read; the simulator serves the
// intersection with its own Regions and refuses the rest.
var thinClientRegions = map[string]bool{"ap-south-1": true, "ca-central-1": true, "eu-central-1": true, "eu-west-1": true,
	"eu-west-2": true, "us-east-1": true, "us-west-2": true}

// thinClientActivationCode draws a code matching the ActivationCode pattern
// [a-z]{2}[a-z0-9]{6} of the pinned model. Nothing can use it: no device
// registers in the simulator.
func thinClientActivationCode() string {
	const letters, alnum = "abcdefghijklmnopqrstuvwxyz", "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	// crypto/rand.Read never returns an error; it aborts the process instead.
	_, _ = rand.Read(b)
	for i := range b {
		if i < 2 {
			b[i] = letters[int(b[i])%len(letters)]
		} else {
			b[i] = alnum[int(b[i])%len(alnum)]
		}
	}
	return string(b)
}

// thinClientNameRune reports whether r may appear in an environment name.
// The model pattern is $|^[0-9\p{IsAlphabetic}+:,.@'" -][0-9\p{IsAlphabetic}+=:,.@'" -]*,
// which RE2 cannot compile because of the Java class \p{IsAlphabetic}
// (letters, letter numbers and Other_Alphabetic). '=' is allowed after the
// first character only.
func thinClientNameRune(r rune, first bool) bool {
	switch {
	case r >= '0' && r <= '9', unicode.IsLetter(r), unicode.Is(unicode.Nl, r), unicode.Is(unicode.Other_Alphabetic, r):
		return true
	case r == '=':
		return !first
	}
	return strings.ContainsRune(`+:,.@'" -`, r)
}

// thinClientTagKeyRune is the class of the DeviceCreationTagKey pattern
// (?!aws:)[A-Za-z0-9 _=@:.+-/]+, where +-/ is the range '+' to '/'
// (+ , - . /). RE2 cannot compile the lookahead, so the generic validator
// drops the whole pattern.
func thinClientTagKeyRune(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r >= '+' && r <= '/' || strings.ContainsRune(" _=@:", r)
}

// thinClientText refuses U+0000 in every string the request carries: SQLite
// text functions stop at it, and no pattern of the model asks for it.
func thinClientText(value any, at string) error {
	switch v := value.(type) {
	case string:
		if strings.ContainsRune(v, 0) {
			return Failure("ValidationException", at+" must not contain the character U+0000.")
		}
	case map[string]any:
		for k, item := range v {
			if err := thinClientText(k, at); err != nil {
				return err
			}
			if err := thinClientText(item, at+"."+k); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := thinClientText(item, at); err != nil {
				return err
			}
		}
	}
	return nil
}

// thinClientInput applies the checks the generic validator cannot express to
// any Thin Client request.
func thinClientInput(input map[string]any) error {
	for member, value := range input {
		if err := thinClientText(value, member); err != nil {
			return err
		}
	}
	if name, ok := input["name"].(string); ok {
		for i, r := range []rune(name) {
			if !thinClientNameRune(r, i == 0) {
				return Failure("ValidationException", "name does not match the official pattern: letters, digits, spaces and +:,.@'\"- (and = after the first character).")
			}
		}
	}
	// Tagging AWS Resources, "Best practices and strategies": tags that begin
	// with aws: are reserved for AWS use. The pinned TagsMap has no key
	// pattern, so the reserved prefix is checked here, as written (tag keys
	// are case sensitive). Removing such a key stays possible.
	if tags, ok := input["tags"].(map[string]any); ok {
		for key := range tags {
			if strings.HasPrefix(key, "aws:") {
				return Failure("ValidationException", "Tag keys that begin with aws: are reserved for AWS use.")
			}
		}
	}
	if tags, ok := input["deviceCreationTags"].(map[string]any); ok {
		for key := range tags {
			if strings.HasPrefix(key, "aws:") {
				return Failure("ValidationException", "deviceCreationTags keys must not start with aws:.")
			}
			for _, r := range key {
				if !thinClientTagKeyRune(r) {
					return Failure("ValidationException", "deviceCreationTags keys must match the official pattern [A-Za-z0-9 _=@:.+-/]+.")
				}
			}
		}
	}
	return nil
}

// thinClientTagAuthorization checks thinclient:TagResource on the
// environment when a CreateEnvironment or UpdateEnvironment request sets
// tags. The service authorization reference lists TagResource among the
// authorized actions of both operations. CreateEnvironment can set the
// resource tags and deviceCreationTags; UpdateEnvironment can set only
// deviceCreationTags, the tags of devices created later. A request that sets
// neither needs only its own action.
func (q *request) thinClientTagAuthorization(arn string) error {
	if q.b.spec.Model != thinClientModel || q.op.Name != "CreateEnvironment" && q.op.Name != "UpdateEnvironment" {
		return nil
	}
	for _, member := range []string{"tags", "deviceCreationTags"} {
		if tags, ok := q.input[member].(map[string]any); ok && len(tags) > 0 {
			return q.authorizeAction("thinclient:TagResource", arn)
		}
	}
	return nil
}

// An older simulator could create environments without a regional endpoint.
// Keep them discoverable for cleanup, with the same authorization as a normal list.
func thinClientList(q *request) (map[string]any, error) {
	out, err := q.list()
	if err == nil && !thinClientRegions[q.region] {
		items, _ := out["environments"].([]any)
		if len(items) == 0 {
			return nil, invalid("Amazon WorkSpaces Thin Client has no endpoint in %s.", q.region)
		}
	}
	return out, err
}

// thinClientDelete deletes an environment and records its client token, so a
// retry of a delete that succeeded answers success again instead of
// ResourceNotFoundException. The token is checked before the row is read.
func thinClientDelete(q *request) (map[string]any, error) {
	id, _ := q.input["id"].(string)
	res := q.resource()
	arn := q.formatARN(res, id, "", nil)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	token, _ := q.input["clientToken"].(string)
	sum := fingerprint(q.input, "clientToken")
	err := q.commit(func(tx *sql.Tx) error {
		if token != "" {
			var previous string
			err := tx.QueryRow("SELECT fingerprint FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
				thinClientModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous)
			switch {
			case err == nil && previous == sum:
				return nil
			case err == nil:
				return &fault{kind: "conflict", code: "ConflictException", message: "The client token was already used with different parameters."}
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		r, err := findARN(tx, thinClientModel, arn)
		// The ARN carries the Region and the environment/ prefix, so a row of
		// another Region or kind is never found.
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The environment " + id + " does not exist."}
		}
		if err != nil {
			return err
		}
		if err := deleteRow(tx, r); err != nil {
			return err
		}
		if token == "" {
			return nil
		}
		if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND created<=?", thinClientModel, q.region, q.op.Name, q.now().Unix()-idempotencyLifetime); err != nil {
			return err
		}
		var rows int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
			return err
		}
		if rows >= maxIdempotencyRows {
			// DeleteEnvironment declares no quota error; the budget frees itself as
			// tokens expire, which ThrottlingException describes.
			return &fault{kind: "limit", code: "ThrottlingException", message: "The simulator client-token budget is exhausted."}
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", thinClientModel, q.region, q.op.Name, token, sum, arn, q.now().Unix()))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
