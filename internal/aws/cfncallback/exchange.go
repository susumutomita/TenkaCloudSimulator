package cfncallback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/guesthttp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const maxResponseBytes = 4096

// Sink is issued for exactly one invocation. Only its URL is supplied in the
// guest event. Neither a URL alone nor an unscoped Lambda invocation can respond.
type Sink struct {
	store   *Store
	request Request
	host    string
	url     string
	digest  [sha256.Size]byte
}

func (s *Sink) ResponseURL() string { return s.url }

// Exchange wraps the embedding provider's existing saved-role SDK capability.
// Only the callback is consumed here: a frame of cfnresponse, or an HTTP PUT to
// the ResponseURL. SDK requests keep the original exchange and the original
// invocation context.
func (s *Sink) Exchange(sdk python.Exchange) python.Exchange {
	return func(ctx context.Context, body json.RawMessage) (json.RawMessage, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if call, ok, err := guesthttp.Read(body); ok && err == nil && call.Host == s.host {
			return s.put(ctx, call)
		}
		var header struct{ Service string }
		if err := json.Unmarshal(body, &header); err == nil && header.Service != "cfnresponse" && sdk != nil {
			return sdk(ctx, body)
		}
		fields, err := wireObject(body, "service", "operation", "responseURL", "response")
		if err != nil || wireString(fields["service"]) != "cfnresponse" || wireString(fields["operation"]) != "Send" ||
			subtle.ConstantTimeCompare([]byte(wireString(fields["responseURL"])), []byte(s.url)) != 1 {
			return json.RawMessage(`{"error":{"code":"InvalidCallback","message":"Invalid callback scope or request."}}`), nil
		}
		response := fields["response"]
		state, err := s.validate(response)
		if err != nil {
			return json.RawMessage(`{"error":{"code":"InvalidCallback","message":"Invalid custom resource response."}}`), nil
		}
		if err = s.accept(ctx, state, response); errors.Is(err, ErrNotPending) {
			return json.RawMessage(`{"error":{"code":"CallbackClosed","message":"The callback is no longer pending."}}`), nil
		} else if err != nil {
			return nil, err
		}
		return json.RawMessage(`{"result":{}}`), nil
	}
}

// put answers as the storage behind a presigned URL does: 403 once the URL is
// no longer valid. A body that CloudFormation could not use gets 400 at once,
// where AWS would only fail the resource later.
func (s *Sink) put(ctx context.Context, call guesthttp.Call) (json.RawMessage, error) {
	if call.Request == nil {
		return guesthttp.Connected(), nil
	}
	answer := func(status int, text string) (json.RawMessage, error) {
		return call.Answer(status, http.Header{"Content-Type": {"text/plain"}}, []byte(text)), nil
	}
	url := "https://" + s.host + call.Request.URL.RequestURI()
	if call.Request.Method != http.MethodPut || subtle.ConstantTimeCompare([]byte(url), []byte(s.url)) != 1 {
		return answer(403, "Not the ResponseURL of this request.")
	}
	state, err := s.validate(call.Body)
	if err != nil {
		return answer(400, "Invalid custom resource response.")
	}
	if err = s.accept(ctx, state, call.Body); errors.Is(err, ErrNotPending) {
		return answer(403, "The callback is no longer pending.")
	} else if err != nil {
		return nil, err
	}
	return answer(200, "")
}

// wireObject preserves the raw nested response bytes (including its exact size)
// and accepts only exact, unique wire member names.
func wireObject(raw []byte, names ...string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) || !jsonwire.ValidUnicodeEscapes(raw) {
		return nil, ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if open, _ := dec.Token(); open != json.Delim('{') {
		return nil, ErrInvalid
	}
	result := make(map[string]json.RawMessage, len(names))
	for dec.More() {
		token, _ := dec.Token()
		key, ok := token.(string)
		if !ok || !slices.Contains(names, key) || result[key] != nil {
			return nil, ErrInvalid
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, ErrInvalid
		}
		result[key] = value
	}
	return result, nil
}

func wireString(raw json.RawMessage) string {
	var out string
	if json.Unmarshal(raw, &out) != nil {
		return ""
	}
	return out
}

func (s *Sink) validate(body json.RawMessage) (string, error) {
	if len(body) > maxResponseBytes {
		return "", ErrInvalid
	}
	fields, err := wireObject(body, "Status", "Reason", "StackId", "RequestId", "LogicalResourceId", "PhysicalResourceId", "Data", "NoEcho")
	if err != nil || wireString(fields["StackId"]) != s.request.StackID || wireString(fields["RequestId"]) != s.request.RequestID ||
		wireString(fields["LogicalResourceId"]) != s.request.LogicalID {
		return "", ErrInvalid
	}
	// Python code sends None for a value that it does not have.
	for _, name := range []string{"Data", "Reason"} {
		if string(fields[name]) == "null" {
			delete(fields, name)
		}
	}
	status, physical := wireString(fields["Status"]), wireString(fields["PhysicalResourceId"])
	// The answer to Delete may name another ID: handlers send the log stream of
	// the invocation. The stack deletes the ID that it asked for either way.
	if (status != Succeeded && status != Failed) || !validPhysicalID(physical) {
		return "", ErrInvalid
	}
	if r := fields["Reason"]; (r != nil && r[0] != '"') || (status == Failed && strings.TrimSpace(wireString(r)) == "") {
		return "", ErrInvalid
	}
	data, mask := fields["Data"], fields["NoEcho"]
	// AWS documents both for Create and Update only, but its cfnresponse module
	// sends them for Delete too, where they have no use.
	if (data != nil && data[0] != '{') || (mask != nil && string(mask) != "true" && string(mask) != "false") {
		return "", ErrInvalid
	}
	return status, nil
}

func (s *Sink) accept(ctx context.Context, state string, response []byte) error {
	// Acquire the simulator's immediate write transaction before sampling time.
	// A delayed callback must not use a deadline check from before lock contention.
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ref := s.request.Ref
	now := s.store.now().UnixNano()
	var accepted string
	err = tx.QueryRowContext(ctx, `UPDATE aws_cfn_custom_callbacks
		SET state=CASE WHEN deadline<=? THEN ? ELSE ? END,
		    response=CASE WHEN deadline<=? THEN NULL ELSE ? END
		WHERE stack_id=? AND request_id=? AND invocation_id=? AND nonce_hash=? AND state=?
		RETURNING state`, now, Expired, state, now, response,
		ref.StackID, ref.RequestID, ref.InvocationID, s.digest[:], Pending).Scan(&accepted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotPending
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if accepted == Expired {
		return ErrNotPending
	}
	return nil
}
