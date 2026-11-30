package cfncallback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const maxResponseBytes = 4096

// Sink is issued for exactly one invocation. Only its URL is supplied in the
// guest event. Neither a URL alone nor an unscoped Lambda invocation can respond.
type Sink struct {
	store   *Store
	request Request
	url     string
	digest  [sha256.Size]byte
}

func (s *Sink) ResponseURL() string { return s.url }

// Exchange wraps the embedding provider's existing saved-role SDK capability.
// Only the callback frame is consumed here. SDK requests keep the original
// exchange and the original invocation context.
func (s *Sink) Exchange(sdk python.Exchange) python.Exchange {
	return func(ctx context.Context, body json.RawMessage) (json.RawMessage, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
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
	status, physical := wireString(fields["Status"]), wireString(fields["PhysicalResourceId"])
	if (status != Succeeded && status != Failed) || !validPhysicalID(physical) ||
		(s.request.Type == "Delete" && physical != s.request.PhysicalID) {
		return "", ErrInvalid
	}
	if r := fields["Reason"]; (r != nil && r[0] != '"') || (status == Failed && strings.TrimSpace(wireString(r)) == "") {
		return "", ErrInvalid
	}
	data, mask := fields["Data"], fields["NoEcho"]
	if (data != nil && data[0] != '{') || (mask != nil && string(mask) != "true" && string(mask) != "false") ||
		(s.request.Type == "Delete" && (data != nil || mask != nil)) {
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
