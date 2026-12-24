package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	smsATSuccess = "+43676800442031"
	smsATFailure = "+43676800442032"
	smsBase      = "arn:aws:sms-voice:us-east-1:000000000000:"
)

func smsCall(h *harness, op string, input map[string]any) reply {
	h.t.Helper()
	return h.json1(smsModel, op, input)
}

// smsCallIn sends one operation signed for a Region.
func smsCallIn(h *harness, region, op string, input map[string]any) reply {
	h.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "PinpointSMSVoiceV2."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, "sms-voice", region)
	return h.do(req)
}

func smsOK(h *harness, op string, input map[string]any) map[string]any {
	h.t.Helper()
	r := smsCall(h, op, input)
	if r.status != 200 {
		h.t.Fatalf("%s: %d %s", op, r.status, r.raw)
	}
	return r.body
}

// smsRefused expects a modeled refusal with its Reason member.
func smsRefused(h *harness, op string, input map[string]any, code, reason string) {
	h.t.Helper()
	r := smsCall(h, op, input)
	got, _ := r.body["Reason"].(string)
	if r.status != 400 || r.code() != code || got != reason {
		h.t.Fatalf("%s: want 400 %s %q, got %d %s", op, code, reason, r.status, r.raw)
	}
}

func smsSender(h *harness, id, country string, types ...any) string {
	h.t.Helper()
	if types == nil {
		types = []any{"TRANSACTIONAL", "PROMOTIONAL"}
	}
	return str(smsOK(h, "RequestSenderId", map[string]any{"SenderId": id, "IsoCountryCode": country, "MessageTypes": types})["SenderIdArn"])
}

func smsPool(h *harness, sender, country string) string {
	h.t.Helper()
	return str(smsOK(h, "CreatePool", map[string]any{"OriginationIdentity": sender, "IsoCountryCode": country, "MessageType": "TRANSACTIONAL"})["PoolId"])
}

func smsSend(h *harness, origin, destination string) string {
	h.t.Helper()
	return str(smsOK(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": destination, "OriginationIdentity": origin, "MessageBody": "hello"})["MessageId"])
}

// smsDump renders every table the service writes.
func smsDump(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT arn, document, tags, seq, generation FROM aws_catalog_resources ORDER BY seq",
		"SELECT region, pool, identity FROM aws_sms_pool_identities ORDER BY seq",
		"SELECT region,id,destination,country,origination,pool,configuration_set,message_type,body,outcome,accepted_ms,feedback_enabled,feedback,feedback_ms FROM aws_sms_messages ORDER BY seq",
		"SELECT message, step FROM aws_sms_progress ORDER BY message",
		"SELECT operation, token, arn FROM aws_catalog_idempotency ORDER BY operation, token",
		"SELECT next FROM aws_catalog_sequence",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			for i := range values {
				values[i] = new(any)
			}
			if err := rows.Scan(values...); err != nil {
				t.Fatal(err)
			}
			for _, value := range values {
				fmt.Fprintf(&out, "%v|", *value.(*any))
			}
			out.WriteString("\n")
		}
		rows.Close()
		out.WriteString("--\n")
	}
	return out.String()
}

func smsSink(h *harness, region string) []SMSMessage {
	h.t.Helper()
	messages, err := h.engine.SMSSinkList(context.Background(), region)
	if err != nil {
		h.t.Fatal(err)
	}
	return messages
}

func TestSMSVoiceSenderPoolAndSendServeOfficialWireShapes(t *testing.T) {
	h := newHarness(t, smsVoice)
	h.now = time.Date(2026, 12, 11, 9, 30, 15, 250_000_000, time.UTC)
	requested := smsOK(h, "RequestSenderId", map[string]any{"SenderId": "My_Co-1", "IsoCountryCode": "AT", "MessageTypes": []any{"TRANSACTIONAL"},
		"DeletionProtectionEnabled": false, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})
	arn := smsBase + "sender-id/My_Co-1/AT"
	want := map[string]any{"SenderIdArn": arn, "SenderId": "My_Co-1", "IsoCountryCode": "AT", "MonthlyLeasingPrice": "0.00",
		"DeletionProtectionEnabled": false, "Registered": false}
	for key, value := range want {
		if requested[key] != value {
			t.Fatalf("RequestSenderId %s = %v: %v", key, requested[key], requested)
		}
	}
	if types := requested["MessageTypes"].([]any); len(types) != 1 || types[0] != "TRANSACTIONAL" {
		t.Fatalf("message types %v", types)
	}
	if tags := requested["Tags"].([]any); len(tags) != 1 || tags[0].(map[string]any)["Key"] != "team" {
		t.Fatalf("tags %v", requested["Tags"])
	}
	if len(requested) != 8 {
		t.Fatalf("unexpected members %v", requested)
	}
	// An omitted MessageTypes is stored as the empty list the caller implied.
	bare := smsOK(h, "RequestSenderId", map[string]any{"SenderId": "Second", "IsoCountryCode": "AT"})
	if types, ok := bare["MessageTypes"].([]any); !ok || len(types) != 0 {
		t.Fatalf("omitted message types %v", bare)
	}
	described := smsOK(h, "DescribeSenderIds", map[string]any{})["SenderIds"].([]any)
	if len(described) != 2 || described[0].(map[string]any)["SenderIdArn"] != arn || described[0].(map[string]any)["Tags"] != nil {
		t.Fatalf("DescribeSenderIds %v", described)
	}
	for _, id := range []string{"My_Co-1", arn} {
		named := smsOK(h, "DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": id, "IsoCountryCode": "AT"}, map[string]any{"SenderId": id, "IsoCountryCode": "AT"}}})["SenderIds"].([]any)
		if len(named) != 1 || named[0].(map[string]any)["SenderId"] != "My_Co-1" {
			t.Fatalf("named sender %s: %v", id, named)
		}
	}

	pool := smsOK(h, "CreatePool", map[string]any{"OriginationIdentity": arn, "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL", "DeletionProtectionEnabled": false,
		"Tags": []any{map[string]any{"Key": "env", "Value": "test"}}})
	poolID, poolARN := str(pool["PoolId"]), str(pool["PoolArn"])
	if !strings.HasPrefix(poolID, "pool-") || len(poolID) != 37 || poolARN != smsBase+"pool/"+poolID {
		t.Fatalf("pool identity %v", pool)
	}
	// A JSON-protocol timestamp is epoch seconds with millisecond precision.
	if created, ok := pool["CreatedTimestamp"].(json.Number); !ok || created.String() != "1796981415.25" {
		t.Fatalf("CreatedTimestamp wire value %v (%T)", pool["CreatedTimestamp"], pool["CreatedTimestamp"])
	}
	for key, value := range map[string]any{"Status": "ACTIVE", "MessageType": "TRANSACTIONAL", "TwoWayEnabled": false, "SelfManagedOptOutsEnabled": false,
		"OptOutListName": "Default", "SharedRoutesEnabled": false, "DeletionProtectionEnabled": false} {
		if pool[key] != value {
			t.Fatalf("CreatePool %s = %v", key, pool[key])
		}
	}
	if tags := pool["Tags"].([]any); len(tags) != 1 || tags[0].(map[string]any)["Value"] != "test" {
		t.Fatalf("pool tags %v", pool["Tags"])
	}
	for _, id := range []string{poolID, poolARN} {
		pools := smsOK(h, "DescribePools", map[string]any{"PoolIds": []any{id, id}})["Pools"].([]any)
		if len(pools) != 1 || pools[0].(map[string]any)["PoolArn"] != poolARN || pools[0].(map[string]any)["CreatedTimestamp"].(json.Number).String() != "1796981415.25" {
			t.Fatalf("DescribePools %s: %v", id, pools)
		}
	}
	listed := smsOK(h, "ListPoolOriginationIdentities", map[string]any{"PoolId": poolARN})
	identities := listed["OriginationIdentities"].([]any)
	first := identities[0].(map[string]any)
	if listed["PoolArn"] != poolARN || listed["PoolId"] != poolID || len(identities) != 1 || first["OriginationIdentityArn"] != arn || first["OriginationIdentity"] != "My_Co-1" ||
		first["IsoCountryCode"] != "AT" || len(first["NumberCapabilities"].([]any)) != 1 || first["NumberCapabilities"].([]any)[0] != "SMS" || first["PhoneNumber"] != nil {
		t.Fatalf("ListPoolOriginationIdentities %v", listed)
	}
	expect(t, smsCall(h, "CreateConfigurationSet", map[string]any{"ConfigurationSetName": "events"}), 200, "")

	// Every documented form of the origination identity reaches the sink.
	h.now = h.now.Add(time.Second)
	sent := []string{}
	for _, origin := range []string{"My_Co-1", arn, poolID, poolARN} {
		out := smsOK(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": origin, "MessageBody": "code 1234",
			"MessageType": "TRANSACTIONAL", "ConfigurationSetName": "events", "DryRun": false, "MessageFeedbackEnabled": false})
		if len(out) != 1 || len(str(out["MessageId"])) != 36 {
			t.Fatalf("SendTextMessage %v", out)
		}
		sent = append(sent, str(out["MessageId"]))
	}
	failed := str(smsOK(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": strings.TrimPrefix(smsATFailure, "+"), "OriginationIdentity": poolID, "MessageBody": "x",
		"ConfigurationSetName": smsBase + "configuration-set/events"})["MessageId"])
	h.now = h.now.Add(2 * smsStep) // Both outcomes are reached.
	sink := smsSink(h, "us-east-1")
	if len(sink) != 5 || sink[0].MessageID != failed || sink[4].MessageID != sent[0] {
		t.Fatalf("sink order %+v", sink)
	}
	if got := sink[0]; got.Outcome != "FAILURE" || got.Destination != smsATFailure || got.Country != "AT" || got.OriginationIdentity != arn || got.Pool != poolARN ||
		got.ConfigurationSet != smsBase+"configuration-set/events" || got.MessageType != "" || got.Body != "x" || got.Feedback != "NOT_REQUESTED" || got.AcceptedAt != "2026-12-11T09:30:16.25Z" {
		t.Fatalf("failure record %+v", got)
	}
	if got := sink[4]; got.Outcome != "SUCCESS" || got.Pool != "" || got.OriginationIdentity != arn || got.MessageType != "TRANSACTIONAL" || got.Body != "code 1234" {
		t.Fatalf("success record %+v", got)
	}
	if got := sink[1]; got.Pool != poolARN || got.OriginationIdentity != arn {
		t.Fatalf("pool record %+v", got)
	}

	deleted := smsOK(h, "DeletePool", map[string]any{"PoolId": poolID})
	if deleted["Status"] != "DELETING" || deleted["PoolArn"] != poolARN || deleted["DeletionProtectionEnabled"] != nil || deleted["OptOutListName"] != "Default" {
		t.Fatalf("DeletePool %v", deleted)
	}
	smsRefused(h, "DescribePools", map[string]any{"PoolIds": []any{poolID}}, "ResourceNotFoundException", "")
	released := smsOK(h, "ReleaseSenderId", map[string]any{"SenderId": arn, "IsoCountryCode": "AT"})
	if released["SenderIdArn"] != arn || released["MonthlyLeasingPrice"] != "0.00" || released["Registered"] != false || released["DeletionProtectionEnabled"] != nil {
		t.Fatalf("ReleaseSenderId %v", released)
	}
	// Released identities and deleted pools leave the message records in place.
	if len(smsSink(h, "us-east-1")) != 5 {
		t.Fatal("message records were removed with their origination identity")
	}
}

func TestSMSVoiceTagsReachSenderIDsAndPoolsByARN(t *testing.T) {
	h := newHarness(t, smsVoice)
	sender := smsSender(h, "Tagged", "DE")
	pool := smsBase + "pool/" + smsPool(h, "Tagged", "DE")
	for _, arn := range []string{sender, pool} {
		expect(t, smsCall(h, "TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 200, "")
		tags := smsOK(h, "ListTagsForResource", map[string]any{"ResourceArn": arn})["Tags"].([]any)
		if len(tags) != 1 || tags[0].(map[string]any)["Key"] != "k" {
			t.Fatalf("tags of %s: %v", arn, tags)
		}
		expect(t, smsCall(h, "UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"k"}}), 200, "")
	}
	many := []any{}
	for i := 0; i < 51; i++ {
		many = append(many, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
	}
	before := smsDump(t, h.db)
	smsRefused(h, "RequestSenderId", map[string]any{"SenderId": "TooMany", "IsoCountryCode": "DE", "Tags": many}, "ServiceQuotaExceededException", "TAGS_PER_RESOURCE")
	smsRefused(h, "CreatePool", map[string]any{"OriginationIdentity": "Tagged", "IsoCountryCode": "DE", "MessageType": "TRANSACTIONAL", "Tags": many}, "ServiceQuotaExceededException", "TAGS_PER_RESOURCE")
	if smsDump(t, h.db) != before {
		t.Fatal("a refused tag set changed state")
	}
	expect(t, smsCall(h, "RequestSenderId", map[string]any{"SenderId": "Fifty", "IsoCountryCode": "DE", "Tags": many[:50]}), 200, "")
}

func TestSMSVoiceSenderIDRulesFollowTheDocumentedConstraints(t *testing.T) {
	h := newHarness(t, smsVoice)
	before := smsDump(t, h.db)
	for name, tc := range map[string]struct {
		id, country, reason string
	}{
		"no letter":             {"12345", "AT", "FIELD_VALIDATION_FAILED"},
		"leading hyphen":        {"-abc", "AT", "FIELD_VALIDATION_FAILED"},
		"trailing hyphen":       {"abc-", "AT", "FIELD_VALIDATION_FAILED"},
		"hyphen in France":      {"ab-c", "FR", "FIELD_VALIDATION_FAILED"},
		"underscore in France":  {"ab_c", "FR", "FIELD_VALIDATION_FAILED"},
		"unsupported country":   {"abc", "US", "SENDER_ID_NOT_SUPPORTED"},
		"registration required": {"abc", "GB", "SENDER_ID_REQUIRES_REGISTRATION"},
		"country not modeled":   {"abc", "JP", ""},
		"Sudan has no row":      {"abc", "SD", ""},
	} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			smsRefused(h, "RequestSenderId", map[string]any{"SenderId": tc.id, "IsoCountryCode": tc.country}, "ValidationException", tc.reason)
		})
	}
	h.t = t
	smsRefused(h, "RequestSenderId", map[string]any{"SenderId": "abc", "IsoCountryCode": "AT", "MessageTypes": []any{"PROMOTIONAL", "PROMOTIONAL"}}, "ValidationException", "FIELD_VALIDATION_FAILED")
	smsRefused(h, "RequestSenderId", map[string]any{"SenderId": "abc", "IsoCountryCode": "AT", "DeletionProtectionEnabled": true}, "ValidationException", "")
	smsRefused(h, "RequestSenderId", map[string]any{"SenderId": "twelve_chars", "IsoCountryCode": "AT"}, "ValidationException", "")
	smsRefused(h, "RequestSenderId", map[string]any{"SenderId": "a b", "IsoCountryCode": "AT"}, "ValidationException", "")
	if smsDump(t, h.db) != before || len(h.policy.calls) != 0 {
		t.Fatalf("a refused sender ID was authorized or stored: %v", h.policy.calls)
	}
	// The model's underscore, a hyphen inside and plain alphanumerics in France are accepted.
	smsSender(h, "a_b-c", "AT")
	smsSender(h, "abc123", "FR")
	smsSender(h, "1a", "SG")
	// Every country with sender ID support and a simulator number can hold a sender ID and receive a send.
	for number, entry := range smsSimulatorNumbers {
		if smsSenderSupport[entry.country] != smsSenderYes || !entry.success {
			continue
		}
		smsCall(h, "RequestSenderId", map[string]any{"SenderId": "World", "IsoCountryCode": entry.country})
		smsSend(h, "World", number)
	}
}

func TestSMSVoiceDestinationsAreTheDocumentedSimulatorNumbers(t *testing.T) {
	if len(smsSimulatorNumbers) != 66 {
		t.Fatalf("the documented table has 66 deterministic numbers, the simulator holds %d", len(smsSimulatorNumbers))
	}
	countries := map[string]bool{}
	failures := 0
	for number, entry := range smsSimulatorNumbers {
		countries[entry.country] = true
		if !entry.success {
			failures++
		}
		if got, found, err := smsDestination(strings.TrimPrefix(number, "+")); err != nil || got != number || found != entry {
			t.Fatalf("%s without a plus sign: %v %v %v", number, got, found, err)
		}
	}
	if len(countries) != 34 || failures != 28 {
		t.Fatalf("%d countries and %d failure numbers", len(countries), failures)
	}
	for country := range smsSenderSupport {
		if !countries[country] {
			t.Fatalf("sender ID country %s has no simulator number", country)
		}
	}
	h := newHarness(t, smsVoice)
	smsSender(h, "Shop", "AT")
	before := smsDump(t, h.db)
	calls := len(h.policy.calls)
	for name, number := range map[string]string{"real number": "+12065550100", "random outcome": "+14254147970", "random without plus": "14254147970", "neighbour of a simulator number": "+43676800442033"} {
		t.Run(name, func(t *testing.T) {
			h.t = t
			smsRefused(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": number, "OriginationIdentity": "Shop", "MessageBody": "x"}, "ValidationException", "")
		})
	}
	h.t = t
	if smsDump(t, h.db) != before || len(h.policy.calls) != calls {
		t.Fatal("a refused destination was authorized or stored")
	}
}

func TestSMSVoiceRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, smsVoice)
	sender := smsSender(h, "Shop", "AT", "TRANSACTIONAL")
	smsSender(h, "Promo", "AT", "PROMOTIONAL")
	smsSender(h, "Typeless", "AT", []any{}...)
	smsOK(h, "RequestSenderId", map[string]any{"SenderId": "NoTypes", "IsoCountryCode": "AT"})
	smsSender(h, "Berlin", "DE")
	pool := smsPool(h, "Shop", "AT")
	feedbackless := smsSend(h, "Shop", smsATSuccess)
	send := func(extra map[string]any) map[string]any {
		input := map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x"}
		for key, value := range extra {
			if value == nil {
				delete(input, key)
			} else {
				input[key] = value
			}
		}
		return input
	}
	missingPool := "pool-00000000000000000000000000000000"
	cases := []struct {
		name, op     string
		input        map[string]any
		code, reason string
	}{
		{"duplicate sender ID", "RequestSenderId", map[string]any{"SenderId": "Shop", "IsoCountryCode": "AT"}, "ConflictException", "RESOURCE_ALREADY_EXISTS"},
		{"describe filters", "DescribeSenderIds", map[string]any{"Filters": []any{map[string]any{"Name": "sender-id", "Values": []any{"Shop"}}}}, "ValidationException", ""},
		{"describe owner", "DescribeSenderIds", map[string]any{"Owner": "SELF"}, "ValidationException", ""},
		{"describe missing sender", "DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": "Nobody", "IsoCountryCode": "AT"}}}, "ResourceNotFoundException", ""},
		{"describe sender of another country", "DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": "Shop", "IsoCountryCode": "DE"}}}, "ResourceNotFoundException", ""},
		{"describe sender ARN with another country", "DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": sender, "IsoCountryCode": "DE"}}}, "ValidationException", "COUNTRY_CODE_MISMATCH"},
		{"describe a pool ARN as a sender", "DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": smsBase + "pool/" + pool + "/AT", "IsoCountryCode": "AT"}}}, "ResourceNotFoundException", ""},
		{"release missing sender", "ReleaseSenderId", map[string]any{"SenderId": "Nobody", "IsoCountryCode": "AT"}, "ResourceNotFoundException", ""},
		{"release sender in a pool", "ReleaseSenderId", map[string]any{"SenderId": "Shop", "IsoCountryCode": "AT"}, "ConflictException", "SENDER_ID_ASSOCIATED_TO_POOL"},
		{"release with a malformed sender", "ReleaseSenderId", map[string]any{"SenderId": "way/too/long/for/a/sender", "IsoCountryCode": "AT"}, "ValidationException", "FIELD_VALIDATION_FAILED"},
		{"pool with deletion protection", "CreatePool", map[string]any{"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL", "DeletionProtectionEnabled": true}, "ValidationException", ""},
		{"pool from a missing sender", "CreatePool", map[string]any{"OriginationIdentity": "Nobody", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL"}, "ResourceNotFoundException", ""},
		{"pool from a phone number ID", "CreatePool", map[string]any{"OriginationIdentity": "phone-0123456789abcdef0123456789abcdef", "IsoCountryCode": "US", "MessageType": "TRANSACTIONAL"}, "ResourceNotFoundException", ""},
		{"pool from a phone number ARN", "CreatePool", map[string]any{"OriginationIdentity": smsBase + "phone-number/phone-1", "IsoCountryCode": "US", "MessageType": "TRANSACTIONAL"}, "ResourceNotFoundException", ""},
		{"pool with a type the sender lacks", "CreatePool", map[string]any{"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "PROMOTIONAL"}, "ConflictException", "MESSAGE_TYPE_MISMATCH"},
		{"pool from a sender without types", "CreatePool", map[string]any{"OriginationIdentity": "NoTypes", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL"}, "ConflictException", "MESSAGE_TYPE_MISMATCH"},
		{"pool with a mismatched country", "CreatePool", map[string]any{"OriginationIdentity": sender, "IsoCountryCode": "DE", "MessageType": "TRANSACTIONAL"}, "ValidationException", "COUNTRY_CODE_MISMATCH"},
		{"describe pool filters", "DescribePools", map[string]any{"Filters": []any{map[string]any{"Name": "status", "Values": []any{"ACTIVE"}}}}, "ValidationException", ""},
		{"describe pool owner", "DescribePools", map[string]any{"Owner": "SHARED"}, "ValidationException", ""},
		{"describe missing pool", "DescribePools", map[string]any{"PoolIds": []any{pool, missingPool}}, "ResourceNotFoundException", ""},
		{"describe a sender ARN as a pool", "DescribePools", map[string]any{"PoolIds": []any{sender}}, "ResourceNotFoundException", ""},
		{"delete missing pool", "DeletePool", map[string]any{"PoolId": missingPool}, "ResourceNotFoundException", ""},
		{"delete a sender ARN as a pool", "DeletePool", map[string]any{"PoolId": sender}, "ResourceNotFoundException", ""},
		{"associate to a missing pool", "AssociateOriginationIdentity", map[string]any{"PoolId": missingPool, "OriginationIdentity": "Promo", "IsoCountryCode": "AT"}, "ResourceNotFoundException", ""},
		{"associate a missing sender", "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Nobody", "IsoCountryCode": "AT"}, "ResourceNotFoundException", ""},
		{"associate a phone number", "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "phone-0123456789abcdef", "IsoCountryCode": "US"}, "ResourceNotFoundException", ""},
		{"associate a sender of another type", "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Promo", "IsoCountryCode": "AT"}, "ConflictException", "MESSAGE_TYPE_MISMATCH"},
		{"associate twice", "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Shop", "IsoCountryCode": "AT"}, "ConflictException", "RESOURCE_ALREADY_EXISTS"},
		{"associate with a mismatched country", "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": sender, "IsoCountryCode": "DE"}, "ValidationException", "COUNTRY_CODE_MISMATCH"},
		{"disassociate a sender outside the pool", "DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Berlin", "IsoCountryCode": "DE"}, "ConflictException", ""},
		{"disassociate the last identity", "DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Shop", "IsoCountryCode": "AT"}, "ConflictException", ""},
		{"disassociate from a missing pool", "DisassociateOriginationIdentity", map[string]any{"PoolId": missingPool, "OriginationIdentity": "Shop", "IsoCountryCode": "AT"}, "ResourceNotFoundException", ""},
		{"disassociate a missing sender", "DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Nobody", "IsoCountryCode": "AT"}, "ResourceNotFoundException", ""},
		{"list identities with filters", "ListPoolOriginationIdentities", map[string]any{"PoolId": pool, "Filters": []any{map[string]any{"Name": "iso-country-code", "Values": []any{"AT"}}}}, "ValidationException", ""},
		{"list identities of a missing pool", "ListPoolOriginationIdentities", map[string]any{"PoolId": missingPool}, "ResourceNotFoundException", ""},
		{"list identities of a sender ARN", "ListPoolOriginationIdentities", map[string]any{"PoolId": sender}, "ResourceNotFoundException", ""},
		{"send without an origination identity", "SendTextMessage", send(map[string]any{"OriginationIdentity": nil}), "ValidationException", ""},
		{"send without a body", "SendTextMessage", send(map[string]any{"MessageBody": nil}), "ValidationException", "MISSING_PARAMETER"},
		{"send a blank body", "SendTextMessage", send(map[string]any{"MessageBody": " \n\t"}), "ValidationException", "FIELD_VALIDATION_FAILED"},
		{"send with a keyword", "SendTextMessage", send(map[string]any{"Keyword": "HELP"}), "ValidationException", ""},
		{"send with a maximum price", "SendTextMessage", send(map[string]any{"MaxPrice": "0.10"}), "ValidationException", ""},
		{"send with a time to live", "SendTextMessage", send(map[string]any{"TimeToLive": 60}), "ValidationException", ""},
		{"send with context", "SendTextMessage", send(map[string]any{"Context": map[string]any{"k": "v"}}), "ValidationException", ""},
		{"send with country parameters", "SendTextMessage", send(map[string]any{"DestinationCountryParameters": map[string]any{"IN_ENTITY_ID": "1"}}), "ValidationException", ""},
		{"send with a protect configuration", "SendTextMessage", send(map[string]any{"ProtectConfigurationId": "protect-1"}), "ValidationException", ""},
		{"send as a dry run", "SendTextMessage", send(map[string]any{"DryRun": true}), "ValidationException", ""},
		{"send from a missing sender", "SendTextMessage", send(map[string]any{"OriginationIdentity": "Nobody"}), "ResourceNotFoundException", ""},
		{"send from a sender of another country", "SendTextMessage", send(map[string]any{"OriginationIdentity": "Berlin"}), "ResourceNotFoundException", ""},
		{"send from a sender ARN of another country", "SendTextMessage", send(map[string]any{"OriginationIdentity": smsBase + "sender-id/Berlin/DE"}), "ValidationException", "INVALID_IDENTITY_FOR_DESTINATION_COUNTRY"},
		{"send from a missing pool", "SendTextMessage", send(map[string]any{"OriginationIdentity": missingPool}), "ResourceNotFoundException", ""},
		{"send from a pool without the country", "SendTextMessage", send(map[string]any{"OriginationIdentity": pool, "DestinationPhoneNumber": "+4917717817034"}), "ConflictException", "NO_ORIGINATION_IDENTITIES_FOUND"},
		{"send from a phone number", "SendTextMessage", send(map[string]any{"OriginationIdentity": "+12065550100"}), "ResourceNotFoundException", ""},
		{"send from a phone number ARN", "SendTextMessage", send(map[string]any{"OriginationIdentity": smsBase + "phone-number/phone-1"}), "ResourceNotFoundException", ""},
		{"send with a missing configuration set", "SendTextMessage", send(map[string]any{"ConfigurationSetName": "absent"}), "ResourceNotFoundException", ""},
		{"send with a pool as configuration set", "SendTextMessage", send(map[string]any{"ConfigurationSetName": smsBase + "pool/" + pool}), "ResourceNotFoundException", ""},
		{"feedback for a missing message", "PutMessageFeedback", map[string]any{"MessageId": "00000000-0000-4000-8000-000000000000", "MessageFeedbackStatus": "RECEIVED"}, "ResourceNotFoundException", ""},
		{"feedback for a message without feedback", "PutMessageFeedback", map[string]any{"MessageId": feedbackless, "MessageFeedbackStatus": "RECEIVED"}, "ResourceNotFoundException", ""},
		{"feedback with an unknown status", "PutMessageFeedback", map[string]any{"MessageId": feedbackless, "MessageFeedbackStatus": "PENDING"}, "ValidationException", ""},
	}
	before := smsDump(t, h.db)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.t = t
			smsRefused(h, tc.op, tc.input, tc.code, tc.reason)
			if after := smsDump(t, h.db); after != before {
				t.Fatalf("refusal changed state:\n%s\n%s", before, after)
			}
		})
	}
	h.t = t
	// The resource members of a not-found and of a conflict name what was asked for.
	missing := smsCall(h, "DeletePool", map[string]any{"PoolId": missingPool})
	if missing.body["ResourceType"] != "pool" || missing.body["ResourceId"] != missingPool || missing.body["Message"] == nil {
		t.Fatalf("not-found members %s", missing.raw)
	}
	inUse := smsCall(h, "ReleaseSenderId", map[string]any{"SenderId": "Shop", "IsoCountryCode": "AT"})
	if inUse.body["ResourceType"] != "sender-id" || inUse.body["ResourceId"] != "Shop" {
		t.Fatalf("conflict members %s", inUse.raw)
	}
	message := smsCall(h, "PutMessageFeedback", map[string]any{"MessageId": feedbackless, "MessageFeedbackStatus": "FAILED"})
	if message.body["ResourceType"] != "message" || message.body["ResourceId"] != feedbackless {
		t.Fatalf("message not-found members %s", message.raw)
	}
}

func TestSMSVoiceUnboundAndUnknownOperations(t *testing.T) {
	h := newHarness(t, smsVoice)
	for _, op := range []string{"SendVoiceMessage", "SendMediaMessage", "RequestPhoneNumber", "DescribePhoneNumbers", "UpdatePool", "UpdateSenderId", "PutOptedOutNumber",
		"SetDefaultSenderId", "SetDefaultMessageType", "SetDefaultMessageFeedbackEnabled", "DescribeAccountAttributes", "CreateRegistration", "CarrierLookup", "PutKeyword"} {
		expect(t, smsCall(h, op, map[string]any{}), 501, "UnknownOperationException")
	}
	// A name the pinned model does not have is not a simulator gap.
	expect(t, smsCall(h, "DescribeMessages", map[string]any{}), 400, "UnknownOperationException")
	if bound := len(smsVoice.Ops); bound != 23 {
		t.Fatalf("%d bound operations", bound)
	}
}

func TestSMSVoicePoolMembershipLifecycle(t *testing.T) {
	h := newHarness(t, smsVoice)
	smsSender(h, "First", "AT")
	second := smsSender(h, "Second", "AT")
	berlin := smsSender(h, "Berlin", "DE")
	pool := smsPool(h, "First", "AT")
	poolARN := smsBase + "pool/" + pool
	associated := smsOK(h, "AssociateOriginationIdentity", map[string]any{"PoolId": poolARN, "OriginationIdentity": second, "IsoCountryCode": "AT"})
	if associated["PoolArn"] != poolARN || associated["PoolId"] != pool || associated["OriginationIdentityArn"] != second || associated["OriginationIdentity"] != "Second" || associated["IsoCountryCode"] != "AT" || len(associated) != 5 {
		t.Fatalf("AssociateOriginationIdentity %v", associated)
	}
	smsOK(h, "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Berlin", "IsoCountryCode": "DE"})
	// A sender ID can be associated with multiple pools.
	other := smsPool(h, "Second", "AT")
	// The pool sends with its first associated sender ID of the destination's country.
	if got := smsSink(h, "us-east-1"); len(got) != 0 {
		t.Fatal(got)
	}
	smsSend(h, pool, smsATSuccess)
	smsSend(h, pool, "+4917717817034")
	sink := smsSink(h, "us-east-1")
	if sink[1].OriginationIdentity != smsBase+"sender-id/First/AT" || sink[0].OriginationIdentity != berlin || sink[0].Country != "DE" {
		t.Fatalf("pool selection %+v", sink)
	}
	removed := smsOK(h, "DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "First", "IsoCountryCode": "AT"})
	if removed["OriginationIdentity"] != "First" || removed["PoolId"] != pool || len(removed) != 5 {
		t.Fatalf("DisassociateOriginationIdentity %v", removed)
	}
	smsSend(h, pool, smsATSuccess)
	if got := smsSink(h, "us-east-1")[0].OriginationIdentity; got != second {
		t.Fatalf("after disassociation the pool sent as %s", got)
	}
	// A disassociated sender ID that is in no pool can be released; one in another pool cannot.
	expect(t, smsCall(h, "ReleaseSenderId", map[string]any{"SenderId": "First", "IsoCountryCode": "AT"}), 200, "")
	smsRefused(h, "ReleaseSenderId", map[string]any{"SenderId": "Second", "IsoCountryCode": "AT"}, "ConflictException", "SENDER_ID_ASSOCIATED_TO_POOL")
	// Deleting a pool disassociates all of its identities, and only its own.
	smsOK(h, "DeletePool", map[string]any{"PoolId": poolARN})
	expect(t, smsCall(h, "ReleaseSenderId", map[string]any{"SenderId": "Berlin", "IsoCountryCode": "DE"}), 200, "")
	smsRefused(h, "ReleaseSenderId", map[string]any{"SenderId": "Second", "IsoCountryCode": "AT"}, "ConflictException", "SENDER_ID_ASSOCIATED_TO_POOL")
	if left := smsOK(h, "ListPoolOriginationIdentities", map[string]any{"PoolId": other})["OriginationIdentities"].([]any); len(left) != 1 {
		t.Fatalf("the other pool lost its member: %v", left)
	}
	smsOK(h, "DeletePool", map[string]any{"PoolId": other})
	expect(t, smsCall(h, "ReleaseSenderId", map[string]any{"SenderId": "Second", "IsoCountryCode": "AT"}), 200, "")
	var rows int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_sms_pool_identities) + (SELECT count(*) FROM aws_catalog_resources)").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("cleanup left %d rows: %v", rows, err)
	}
}

func TestSMSVoiceDocumentedQuotasAndTheSinkBound(t *testing.T) {
	h := newHarness(t, smsVoice)
	for i := 0; i < smsMaxSenderIDs; i++ {
		smsSender(h, fmt.Sprintf("s%d", i), "AT")
	}
	before := smsDump(t, h.db)
	smsRefused(h, "RequestSenderId", map[string]any{"SenderId": "over", "IsoCountryCode": "AT"}, "ServiceQuotaExceededException", "SENDER_IDS_PER_ACCOUNT")
	// The quota is per Region.
	expect(t, smsCallIn(h, "ap-northeast-1", "RequestSenderId", map[string]any{"SenderId": "over", "IsoCountryCode": "AT"}), 200, "")
	expect(t, smsCallIn(h, "ap-northeast-1", "ReleaseSenderId", map[string]any{"SenderId": "over", "IsoCountryCode": "AT"}), 200, "")
	pool := smsPool(h, "s0", "AT")
	for i := 1; i < smsMaxPoolIdentities; i++ {
		smsOK(h, "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": fmt.Sprintf("s%d", i), "IsoCountryCode": "AT"})
	}
	smsRefused(h, "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "s100", "IsoCountryCode": "AT"}, "ServiceQuotaExceededException", "ORIGINATION_IDENTITIES_PER_POOL")
	for i := 1; i < smsMaxPools; i++ {
		smsPool(h, "s1", "AT")
	}
	smsRefused(h, "CreatePool", map[string]any{"OriginationIdentity": "s1", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL"}, "ServiceQuotaExceededException", "POOLS_PER_ACCOUNT")
	smsOK(h, "DeletePool", map[string]any{"PoolId": pool})
	pool = smsPool(h, "s1", "AT")
	// Releasing a sender ID frees its place.
	smsOK(h, "ReleaseSenderId", map[string]any{"SenderId": "s199", "IsoCountryCode": "AT"})
	smsSender(h, "again", "AT")
	_ = before

	ids := []string{}
	for i := 0; i < smsMaxMessages; i++ {
		ids = append(ids, smsSend(h, "s1", smsATSuccess))
	}
	state := smsDump(t, h.db)
	smsRefused(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "s1", "MessageBody": "x"}, "ServiceQuotaExceededException", "")
	if smsDump(t, h.db) != state {
		t.Fatal("a refused send changed the sink")
	}
	// The bound is per Region and the operator's deletion frees a place.
	smsCallIn(h, "ap-northeast-1", "RequestSenderId", map[string]any{"SenderId": "tokyo", "IsoCountryCode": "AT"})
	expect(t, smsCallIn(h, "ap-northeast-1", "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "tokyo", "MessageBody": "x"}), 200, "")
	if _, err := h.engine.SMSSinkMessage(context.Background(), "us-east-1", ids[0], true); err != nil {
		t.Fatal(err)
	}
	smsSend(h, "s1", smsATSuccess)
	if len(smsSink(h, "us-east-1")) != smsMaxMessages {
		t.Fatal("the sink does not hold its bound")
	}
}

func TestSMSVoiceListsPageWithBoundTokens(t *testing.T) {
	h := newHarness(t, smsVoice)
	for _, name := range []string{"a1", "b2", "c3", "d4", "e5"} {
		smsSender(h, name, "AT")
	}
	pool := smsPool(h, "a1", "AT")
	for _, name := range []string{"b2", "c3", "d4", "e5"} {
		smsOK(h, "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": name, "IsoCountryCode": "AT"})
	}
	second := smsPool(h, "b2", "AT")
	third := smsPool(h, "c3", "AT")
	walk := func(op, member, key string, input map[string]any) []string {
		t.Helper()
		seen := []string{}
		token := ""
		for page := 0; page < 10; page++ {
			request := map[string]any{"MaxResults": 2}
			for k, v := range input {
				request[k] = v
			}
			if token != "" {
				request["NextToken"] = token
			}
			out := smsOK(h, op, request)
			items := out[member].([]any)
			if len(items) > 2 {
				t.Fatalf("%s page of %d", op, len(items))
			}
			for _, item := range items {
				seen = append(seen, str(item.(map[string]any)[key]))
			}
			token = str(out["NextToken"])
			if token == "" {
				return seen
			}
			if len(items) != 2 {
				t.Fatalf("%s returned a token after a short page", op)
			}
		}
		t.Fatalf("%s never ended", op)
		return nil
	}
	if got := strings.Join(walk("DescribeSenderIds", "SenderIds", "SenderId", nil), ","); got != "a1,b2,c3,d4,e5" {
		t.Fatalf("sender pages %s", got)
	}
	if got := strings.Join(walk("DescribePools", "Pools", "PoolId", nil), ","); got != pool+","+second+","+third {
		t.Fatalf("pool pages %s", got)
	}
	if got := strings.Join(walk("ListPoolOriginationIdentities", "OriginationIdentities", "OriginationIdentity", map[string]any{"PoolId": pool}), ","); got != "a1,b2,c3,d4,e5" {
		t.Fatalf("identity pages %s", got)
	}
	// Named resources come back once each, in creation order, and page like the rest.
	named := map[string]any{"PoolIds": []any{third, pool, second}}
	if got := strings.Join(walk("DescribePools", "Pools", "PoolId", named), ","); got != pool+","+second+","+third {
		t.Fatalf("named pool pages %s", got)
	}
	// An exactly full last page carries no token.
	if out := smsOK(h, "DescribeSenderIds", map[string]any{"MaxResults": 5}); out["NextToken"] != nil || len(out["SenderIds"].([]any)) != 5 {
		t.Fatalf("full page %v", out)
	}
	if out := smsOK(h, "ListPoolOriginationIdentities", map[string]any{"PoolId": pool, "MaxResults": 5}); out["NextToken"] != nil || len(out["OriginationIdentities"].([]any)) != 5 {
		t.Fatalf("full identity page %v", out)
	}
	token := str(smsOK(h, "DescribeSenderIds", map[string]any{"MaxResults": 2})["NextToken"])
	poolToken := str(smsOK(h, "ListPoolOriginationIdentities", map[string]any{"PoolId": pool, "MaxResults": 2})["NextToken"])
	// A token belongs to its operation, its Region and its other members.
	smsRefused(h, "DescribePools", map[string]any{"NextToken": token}, "ValidationException", "INVALID_NEXT_TOKEN")
	smsRefused(h, "DescribeSenderIds", map[string]any{"NextToken": token, "SenderIds": []any{map[string]any{"SenderId": "a1", "IsoCountryCode": "AT"}}}, "ValidationException", "INVALID_NEXT_TOKEN")
	smsRefused(h, "DescribeSenderIds", map[string]any{"NextToken": "not-a-token"}, "ValidationException", "INVALID_NEXT_TOKEN")
	smsRefused(h, "ListPoolOriginationIdentities", map[string]any{"PoolId": second, "NextToken": poolToken}, "ValidationException", "INVALID_NEXT_TOKEN")
	if r := smsCallIn(h, "ap-northeast-1", "DescribeSenderIds", map[string]any{"NextToken": token}); r.status != 400 || r.body["Reason"] != "INVALID_NEXT_TOKEN" {
		t.Fatalf("token in another Region: %s", r.raw)
	}
	// A token whose remaining members were removed ends the listing with an empty page.
	for _, name := range []string{"c3", "d4", "e5"} {
		smsOK(h, "DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": name, "IsoCountryCode": "AT"})
	}
	if out := smsOK(h, "ListPoolOriginationIdentities", map[string]any{"PoolId": pool, "MaxResults": 2, "NextToken": poolToken}); len(out["OriginationIdentities"].([]any)) != 0 || out["NextToken"] != nil || out["PoolId"] != pool {
		t.Fatalf("page after removal %v", out)
	}
	// The page size may change between pages.
	if out := smsOK(h, "DescribeSenderIds", map[string]any{"NextToken": token, "MaxResults": 100}); len(out["SenderIds"].([]any)) != 3 {
		t.Fatalf("continued page %v", out)
	}
	expect(t, smsCall(h, "DescribeSenderIds", map[string]any{"MaxResults": 0}), 400, "ValidationException")
	expect(t, smsCall(h, "DescribeSenderIds", map[string]any{"MaxResults": 101}), 400, "ValidationException")
	// Without MaxResults a page holds the simulator's 100.
	for i := 0; i < 100; i++ {
		smsSender(h, fmt.Sprintf("x%d", i), "DE")
	}
	if out := smsOK(h, "DescribeSenderIds", map[string]any{}); len(out["SenderIds"].([]any)) != 100 || out["NextToken"] == nil {
		t.Fatalf("default page of %d", len(out["SenderIds"].([]any)))
	}
}

func TestSMSVoiceStateSurvivesRestartAndRegionsAreIsolated(t *testing.T) {
	h := newHarness(t, smsVoice)
	h.now = time.Date(2026, 12, 11, 9, 0, 0, 123_000_000, time.UTC)
	sender := smsSender(h, "Shop", "AT")
	pool := smsPool(h, "Shop", "AT")
	message := str(smsOK(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": pool, "MessageBody": "kept", "MessageFeedbackEnabled": true})["MessageId"])

	// The other Region sees none of it and keeps its own resources of the same name.
	tokyo := func(op string, input map[string]any) reply { return smsCallIn(h, "ap-northeast-1", op, input) }
	if out := tokyo("DescribeSenderIds", map[string]any{}); out.status != 200 || len(out.body["SenderIds"].([]any)) != 0 {
		t.Fatalf("senders leaked: %s", out.raw)
	}
	if out := tokyo("DescribePools", map[string]any{}); out.status != 200 || len(out.body["Pools"].([]any)) != 0 {
		t.Fatalf("pools leaked: %s", out.raw)
	}
	for name, r := range map[string]reply{
		"describe sender by ARN": tokyo("DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": sender, "IsoCountryCode": "AT"}}}),
		"describe pool":          tokyo("DescribePools", map[string]any{"PoolIds": []any{smsBase + "pool/" + pool}}),
		"list pool":              tokyo("ListPoolOriginationIdentities", map[string]any{"PoolId": smsBase + "pool/" + pool}),
		"delete pool":            tokyo("DeletePool", map[string]any{"PoolId": smsBase + "pool/" + pool}),
		"release sender":         tokyo("ReleaseSenderId", map[string]any{"SenderId": sender, "IsoCountryCode": "AT"}),
		"create pool":            tokyo("CreatePool", map[string]any{"OriginationIdentity": sender, "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL"}),
		"send from sender":       tokyo("SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": sender, "MessageBody": "x"}),
		"send from pool":         tokyo("SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": smsBase + "pool/" + pool, "MessageBody": "x"}),
		"feedback":               tokyo("PutMessageFeedback", map[string]any{"MessageId": message, "MessageFeedbackStatus": "RECEIVED"}),
	} {
		if r.status != 400 || r.code() != "ResourceNotFoundException" {
			t.Fatalf("%s across Regions: %d %s", name, r.status, r.raw)
		}
	}
	created := tokyo("RequestSenderId", map[string]any{"SenderId": "Shop", "IsoCountryCode": "AT"})
	if created.status != 200 || created.body["SenderIdArn"] != "arn:aws:sms-voice:ap-northeast-1:000000000000:sender-id/Shop/AT" {
		t.Fatalf("same name in another Region: %s", created.raw)
	}
	if got := smsSink(h, "ap-northeast-1"); len(got) != 0 {
		t.Fatalf("sink leaked: %+v", got)
	}
	if _, err := h.engine.SMSSinkMessage(context.Background(), "ap-northeast-1", message, false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("message read across Regions: %v", err)
	}

	before := smsDump(t, h.db)
	restarted, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{smsVoice})
	if err != nil {
		t.Fatal(err)
	}
	if smsDump(t, h.db) != before {
		t.Fatal("start-up changed stored state")
	}
	h.engine = restarted
	if out := smsOK(h, "DescribePools", map[string]any{"PoolIds": []any{pool}})["Pools"].([]any); out[0].(map[string]any)["CreatedTimestamp"].(json.Number).String() != "1796979600.123" {
		t.Fatalf("pool after restart %v", out)
	}
	if out := smsOK(h, "ListPoolOriginationIdentities", map[string]any{"PoolId": pool})["OriginationIdentities"].([]any); len(out) != 1 || out[0].(map[string]any)["OriginationIdentityArn"] != sender {
		t.Fatalf("members after restart %v", out)
	}
	if got := smsSink(h, "us-east-1"); len(got) != 1 || got[0].MessageID != message || got[0].Body != "kept" || got[0].Feedback != "PENDING" || got[0].AcceptedAt != "2026-12-11T09:00:00.123Z" {
		t.Fatalf("sink after restart %+v", got)
	}
	smsOK(h, "PutMessageFeedback", map[string]any{"MessageId": message, "MessageFeedbackStatus": "RECEIVED"})
	smsSend(h, pool, smsATSuccess)
}

func TestSMSVoiceMessageFeedbackFollowsTheDocumentedHour(t *testing.T) {
	h := newHarness(t, smsVoice)
	start := time.Date(2026, 12, 11, 9, 0, 0, 789_000_000, time.UTC)
	h.now = start
	smsSender(h, "Shop", "AT")
	send := func() string {
		return str(smsOK(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "otp", "MessageFeedbackEnabled": true})["MessageId"])
	}
	read := func(id string) SMSMessage {
		t.Helper()
		m, err := h.engine.SMSSinkMessage(context.Background(), "us-east-1", id, false)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	silent, received := send(), send()
	if m := read(silent); m.Feedback != "PENDING" || m.FeedbackAt != "" {
		t.Fatalf("new feedback record %+v", m)
	}
	h.now = start.Add(10 * time.Minute)
	out := smsOK(h, "PutMessageFeedback", map[string]any{"MessageId": received, "MessageFeedbackStatus": "RECEIVED"})
	if out["MessageId"] != received || out["MessageFeedbackStatus"] != "RECEIVED" || len(out) != 2 {
		t.Fatalf("PutMessageFeedback %v", out)
	}
	// One millisecond before the hour the silent record is still pending; at the hour it has failed.
	h.now = start.Add(time.Hour - time.Millisecond)
	if m := read(silent); m.Feedback != "PENDING" {
		t.Fatalf("before the hour %+v", m)
	}
	h.now = start.Add(time.Hour)
	if m := read(silent); m.Feedback != "FAILED" || m.FeedbackAt != "2026-12-11T10:00:00.789Z" {
		t.Fatalf("at the hour %+v", m)
	}
	// The stored row is not rewritten by the read, and the answer holds long after.
	var stored string
	if err := h.db.QueryRow("SELECT feedback FROM aws_sms_messages WHERE id=?", silent).Scan(&stored); err != nil || stored != "" {
		t.Fatalf("read wrote %q: %v", stored, err)
	}
	h.now = start.Add(72 * time.Hour)
	if m := read(silent); m.Feedback != "FAILED" || m.FeedbackAt != "2026-12-11T10:00:00.789Z" {
		t.Fatalf("three days later %+v", m)
	}
	if m := read(received); m.Feedback != "RECEIVED" || m.FeedbackAt != "2026-12-11T09:10:00.789Z" {
		t.Fatalf("received record three days later %+v", m)
	}
	list := smsSink(h, "us-east-1")
	if list[0].Feedback != "RECEIVED" || list[1].Feedback != "FAILED" {
		t.Fatalf("list feedback %+v", list)
	}
	// The record still accepts a status after the hour, as the guide recommends for failures.
	smsOK(h, "PutMessageFeedback", map[string]any{"MessageId": silent, "MessageFeedbackStatus": "FAILED"})
	if m := read(silent); m.Feedback != "FAILED" || m.FeedbackAt != "2026-12-14T09:00:00.789Z" {
		t.Fatalf("explicit failure %+v", m)
	}
	smsOK(h, "PutMessageFeedback", map[string]any{"MessageId": silent, "MessageFeedbackStatus": "RECEIVED"})
	if m := read(silent); m.Feedback != "RECEIVED" {
		t.Fatalf("last status %+v", m)
	}
	// Removing a message returns it once; afterwards it is gone for the API too.
	if m, err := h.engine.SMSSinkMessage(context.Background(), "us-east-1", silent, true); err != nil || m.MessageID != silent {
		t.Fatalf("remove %+v %v", m, err)
	}
	if _, err := h.engine.SMSSinkMessage(context.Background(), "us-east-1", silent, true); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("second remove %v", err)
	}
	smsRefused(h, "PutMessageFeedback", map[string]any{"MessageId": silent, "MessageFeedbackStatus": "RECEIVED"}, "ResourceNotFoundException", "")
	if len(smsSink(h, "us-east-1")) != 1 {
		t.Fatal("removal took another message")
	}
}

func TestSMSVoiceClientTokensReplayAndRefuseDifferentRequests(t *testing.T) {
	h := newHarness(t, smsVoice)
	request := map[string]any{"SenderId": "Shop", "IsoCountryCode": "AT", "MessageTypes": []any{"TRANSACTIONAL"}, "ClientToken": "sender-1"}
	first := smsOK(h, "RequestSenderId", request)
	state := smsDump(t, h.db)
	if again := smsOK(h, "RequestSenderId", request); again["SenderIdArn"] != first["SenderIdArn"] || smsDump(t, h.db) != state {
		t.Fatalf("replay %v", again)
	}
	smsRefused(h, "RequestSenderId", map[string]any{"SenderId": "Other", "IsoCountryCode": "AT", "ClientToken": "sender-1"}, "ConflictException", "")
	poolRequest := map[string]any{"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL", "ClientToken": "pool-1"}
	pool := smsOK(h, "CreatePool", poolRequest)
	state = smsDump(t, h.db)
	if again := smsOK(h, "CreatePool", poolRequest); again["PoolId"] != pool["PoolId"] || smsDump(t, h.db) != state {
		t.Fatalf("pool replay %v", again)
	}
	smsRefused(h, "CreatePool", map[string]any{"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "PROMOTIONAL", "ClientToken": "pool-1"}, "ConflictException", "")
	// The same token is a different request for another operation.
	smsSender(h, "Extra", "AT")
	member := map[string]any{"PoolId": pool["PoolId"], "OriginationIdentity": "Extra", "IsoCountryCode": "AT", "ClientToken": "pool-1"}
	smsOK(h, "AssociateOriginationIdentity", member)
	state = smsDump(t, h.db)
	if again := smsOK(h, "AssociateOriginationIdentity", member); again["OriginationIdentity"] != "Extra" || smsDump(t, h.db) != state {
		t.Fatalf("association replay %v", again)
	}
	smsOK(h, "DisassociateOriginationIdentity", member)
	state = smsDump(t, h.db)
	if again := smsOK(h, "DisassociateOriginationIdentity", member); again["OriginationIdentity"] != "Extra" || smsDump(t, h.db) != state {
		t.Fatalf("disassociation replay %v", again)
	}
	smsRefused(h, "DisassociateOriginationIdentity", map[string]any{"PoolId": pool["PoolId"], "OriginationIdentity": "Shop", "IsoCountryCode": "AT", "ClientToken": "pool-1"}, "ConflictException", "")
	smsRefused(h, "AssociateOriginationIdentity", map[string]any{"PoolId": pool["PoolId"], "OriginationIdentity": "Shop", "IsoCountryCode": "AT", "ClientToken": "pool-1"}, "ConflictException", "")
	// A token whose resource is gone does not create a second one.
	smsOK(h, "DeletePool", map[string]any{"PoolId": pool["PoolId"]})
	smsRefused(h, "CreatePool", poolRequest, "ConflictException", "")
	smsRefused(h, "AssociateOriginationIdentity", member, "ConflictException", "")
	smsRefused(h, "DisassociateOriginationIdentity", member, "ConflictException", "")
	smsOK(h, "ReleaseSenderId", map[string]any{"SenderId": "Shop", "IsoCountryCode": "AT"})
	smsRefused(h, "RequestSenderId", request, "ConflictException", "")
	// A full client-token table refuses a new token and stores nothing.
	inject(t, h.db, "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000) INSERT INTO aws_catalog_idempotency SELECT 'other','us-east-1','Op','t'||i,'f','arn',"+fmt.Sprint(h.now.Unix())+" FROM n")
	state = smsDump(t, h.db)
	smsRefused(h, "RequestSenderId", map[string]any{"SenderId": "Budget", "IsoCountryCode": "AT", "ClientToken": "fresh"}, "ServiceQuotaExceededException", "")
	if smsDump(t, h.db) != state {
		t.Fatal("a refused token stored the sender ID")
	}
	inject(t, h.db, "DELETE FROM aws_catalog_idempotency WHERE service='other'")
	// After the 24-hour lifetime the token is new again.
	h.now = h.now.Add(24*time.Hour + time.Second)
	if again := smsOK(h, "RequestSenderId", request); again["SenderId"] != "Shop" {
		t.Fatalf("expired token %v", again)
	}
}

func TestSMSVoiceAuthorizesExactlyTheReferencedResources(t *testing.T) {
	h := newHarness(t, smsVoice)
	sender := smsSender(h, "Shop", "AT")
	extra := smsSender(h, "Extra", "AT")
	pool := smsPool(h, "Shop", "AT")
	poolARN := smsBase + "pool/" + pool
	expect(t, smsCall(h, "CreateConfigurationSet", map[string]any{"ConfigurationSetName": "events"}), 200, "")
	message := str(smsOK(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x", "MessageFeedbackEnabled": true})["MessageId"])
	set := smsBase + "configuration-set/events"
	cases := []struct {
		op    string
		input map[string]any
		want  []string
	}{
		{"RequestSenderId", map[string]any{"SenderId": "New", "IsoCountryCode": "AT", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, []string{"*", "sms-voice:TagResource " + smsBase + "sender-id/New/AT"}},
		{"RequestSenderId", map[string]any{"SenderId": "Plain", "IsoCountryCode": "AT"}, []string{"*"}},
		// The reference lists no resource type for these two creates, so AWS
		// matches only "*"; TagResource still names the new resource.
		{"CreateConfigurationSet", map[string]any{"ConfigurationSetName": "audit", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, []string{"*", "sms-voice:TagResource " + smsBase + "configuration-set/audit"}},
		{"CreateConfigurationSet", map[string]any{"ConfigurationSetName": "plain"}, []string{"*"}},
		{"CreateOptOutList", map[string]any{"OptOutListName": "stops", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, []string{"*", "sms-voice:TagResource " + smsBase + "opt-out-list/stops"}},
		{"CreateOptOutList", map[string]any{"OptOutListName": "plain"}, []string{"*"}},
		{"DescribeSenderIds", map[string]any{}, []string{smsBase + "sender-id/*"}},
		{"DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": "Shop", "IsoCountryCode": "AT"}, map[string]any{"SenderId": extra, "IsoCountryCode": "AT"}}}, []string{sender, extra}},
		{"CreatePool", map[string]any{"OriginationIdentity": "Extra", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, []string{extra, "sms-voice:TagResource {PoolArn}"}},
		{"CreatePool", map[string]any{"OriginationIdentity": "Extra", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL"}, []string{extra}},
		{"DescribePools", map[string]any{}, []string{smsBase + "pool/*"}},
		{"DescribePools", map[string]any{"PoolIds": []any{pool}}, []string{poolARN}},
		{"ListPoolOriginationIdentities", map[string]any{"PoolId": pool}, []string{poolARN}},
		{"AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Extra", "IsoCountryCode": "AT"}, []string{poolARN, extra}},
		{"DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Extra", "IsoCountryCode": "AT"}, []string{poolARN, extra}},
		{"SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x"}, []string{sender}},
		{"SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": pool, "MessageBody": "x", "ConfigurationSetName": "events"}, []string{poolARN, set}},
		{"PutMessageFeedback", map[string]any{"MessageId": message, "MessageFeedbackStatus": "RECEIVED"}, []string{smsBase + "message/" + message}},
		{"ReleaseSenderId", map[string]any{"SenderId": "New", "IsoCountryCode": "AT"}, []string{smsBase + "sender-id/New/AT"}},
		{"DeletePool", map[string]any{"PoolId": pool}, []string{poolARN}},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			h.t = t
			h.policy.calls = nil
			r := smsCall(h, tc.op, tc.input)
			if r.status != 200 || r.header.Get("X-Simulator-IAM-Decision") != "allowed" {
				t.Fatalf("%d %s", r.status, r.raw)
			}
			want := []string{}
			for _, resource := range tc.want {
				// An entry that names its action is a dependent action of the operation.
				if !strings.HasPrefix(resource, "sms-voice:") {
					resource = "sms-voice:" + tc.op + " " + resource
				}
				want = append(want, "simulator-admin "+strings.ReplaceAll(resource, "{PoolArn}", str(r.body["PoolArn"])))
			}
			if got := strings.Join(h.policy.calls, "\n"); got != strings.Join(want, "\n") {
				t.Fatalf("authorized\n%s\nwant\n%s", got, strings.Join(want, "\n"))
			}
		})
	}
}

func TestSMSVoiceDenialsPrecedeDisclosureAndChangeNothing(t *testing.T) {
	for _, decision := range []string{"explicit-deny", "implicitDeny"} {
		t.Run(decision, func(t *testing.T) {
			h := newHarness(t, smsVoice)
			sender := smsSender(h, "Shop", "AT")
			smsSender(h, "Extra", "AT")
			pool := smsPool(h, "Shop", "AT")
			poolARN := smsBase + "pool/" + pool
			expect(t, smsCall(h, "CreateConfigurationSet", map[string]any{"ConfigurationSetName": "events"}), 200, "")
			message := str(smsOK(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x", "MessageFeedbackEnabled": true})["MessageId"])
			denied := map[string]bool{}
			engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: func(_ context.Context, _, action, resource string) (string, error) {
					if denied[action+" "+resource] {
						return decision, nil
					}
					return "allowed", nil
				}, Now: func() time.Time { return h.now }}, []*Service{smsVoice})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			missingPool := smsBase + "pool/pool-00000000000000000000000000000000"
			cases := []struct {
				name, op string
				input    map[string]any
				deny     string
			}{
				{"request", "RequestSenderId", map[string]any{"SenderId": "New", "IsoCountryCode": "AT"}, "*"},
				{"create configuration set", "CreateConfigurationSet", map[string]any{"ConfigurationSetName": "denied"}, "*"},
				{"create opt-out list", "CreateOptOutList", map[string]any{"OptOutListName": "denied"}, "*"},
				{"describe all senders", "DescribeSenderIds", map[string]any{}, smsBase + "sender-id/*"},
				{"describe a sender", "DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": "Shop", "IsoCountryCode": "AT"}}}, sender},
				{"describe a missing sender", "DescribeSenderIds", map[string]any{"SenderIds": []any{map[string]any{"SenderId": "Nobody", "IsoCountryCode": "AT"}}}, smsBase + "sender-id/Nobody/AT"},
				{"release", "ReleaseSenderId", map[string]any{"SenderId": "Extra", "IsoCountryCode": "AT"}, smsBase + "sender-id/Extra/AT"},
				{"release missing", "ReleaseSenderId", map[string]any{"SenderId": "Nobody", "IsoCountryCode": "AT"}, smsBase + "sender-id/Nobody/AT"},
				{"create pool", "CreatePool", map[string]any{"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL"}, sender},
				{"create pool from a phone number", "CreatePool", map[string]any{"OriginationIdentity": smsBase + "phone-number/phone-1", "IsoCountryCode": "US", "MessageType": "TRANSACTIONAL"}, smsBase + "phone-number/phone-1"},
				{"describe all pools", "DescribePools", map[string]any{}, smsBase + "pool/*"},
				{"describe a pool", "DescribePools", map[string]any{"PoolIds": []any{pool}}, poolARN},
				{"describe a missing pool", "DescribePools", map[string]any{"PoolIds": []any{missingPool}}, missingPool},
				{"delete pool", "DeletePool", map[string]any{"PoolId": pool}, poolARN},
				{"delete missing pool", "DeletePool", map[string]any{"PoolId": missingPool}, missingPool},
				{"list identities", "ListPoolOriginationIdentities", map[string]any{"PoolId": pool}, poolARN},
				{"list identities of a missing pool", "ListPoolOriginationIdentities", map[string]any{"PoolId": missingPool}, missingPool},
				{"associate, pool denied", "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Extra", "IsoCountryCode": "AT"}, poolARN},
				{"associate, sender denied", "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Extra", "IsoCountryCode": "AT"}, smsBase + "sender-id/Extra/AT"},
				{"disassociate, pool denied", "DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Shop", "IsoCountryCode": "AT"}, poolARN},
				{"disassociate, sender denied", "DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Shop", "IsoCountryCode": "AT"}, sender},
				{"send, sender denied", "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x"}, sender},
				{"send, pool denied", "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": pool, "MessageBody": "x"}, poolARN},
				{"send, configuration set denied", "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x", "ConfigurationSetName": "events"}, smsBase + "configuration-set/events"},
				{"send, missing configuration set denied", "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x", "ConfigurationSetName": "absent"}, smsBase + "configuration-set/absent"},
				{"send from a phone number", "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "+12065550100", "MessageBody": "x"}, smsBase + "phone-number/+12065550100"},
				{"send from a phone number ID", "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "phone-0123456789abcdef0123456789abcdef", "MessageBody": "x"}, smsBase + "phone-number/phone-0123456789abcdef0123456789abcdef"},
				{"feedback", "PutMessageFeedback", map[string]any{"MessageId": message, "MessageFeedbackStatus": "RECEIVED"}, smsBase + "message/" + message},
				{"feedback for a missing message", "PutMessageFeedback", map[string]any{"MessageId": "absent", "MessageFeedbackStatus": "RECEIVED"}, smsBase + "message/absent"},
			}
			before := smsDump(t, h.db)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					h.t = t
					clear(denied)
					denied["sms-voice:"+tc.op+" "+tc.deny] = true
					r := smsCall(h, tc.op, tc.input)
					// The API reference gives AccessDeniedException HTTP 400 for this service.
					if r.status != 400 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != decision {
						t.Fatalf("%d %s (%s)", r.status, r.raw, r.header.Get("X-Simulator-IAM-Decision"))
					}
					if r.body["ResourceId"] != nil || r.body["ResourceType"] != nil || strings.Contains(r.raw, "exist") {
						t.Fatalf("a denial disclosed the resource: %s", r.raw)
					}
					if smsDump(t, h.db) != before {
						t.Fatal("a denied request changed state")
					}
				})
			}
		})
	}
}

func TestSMSVoiceConcurrentWritesNeverFailInternally(t *testing.T) {
	h := newHarness(t, smsVoice)
	smsSender(h, "Shop", "AT")
	smsSender(h, "Extra", "AT")
	pool := smsPool(h, "Shop", "AT")
	run := func(name string, n int, call func(i int) reply) map[int]int {
		t.Helper()
		var wg sync.WaitGroup
		var mu sync.Mutex
		statuses := map[int]int{}
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := call(i)
				mu.Lock()
				defer mu.Unlock()
				statuses[r.status]++
				if r.status != 200 && r.status != 400 {
					t.Errorf("%s: %d %s", name, r.status, r.raw)
				}
			}()
		}
		wg.Wait()
		return statuses
	}
	if got := run("same sender", 12, func(int) reply {
		return smsCall(h, "RequestSenderId", map[string]any{"SenderId": "Race", "IsoCountryCode": "AT", "MessageTypes": []any{"TRANSACTIONAL"}})
	}); got[200] != 1 || got[400] != 11 {
		t.Fatalf("same sender ID requested concurrently: %v", got)
	}
	if got := run("same association", 12, func(int) reply {
		return smsCall(h, "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Extra", "IsoCountryCode": "AT"})
	}); got[200] != 1 || got[400] != 11 {
		t.Fatalf("same association concurrently: %v", got)
	}
	// Release and association of one sender ID race: whichever commits first decides.
	run("release against association", 12, func(i int) reply {
		if i%2 == 0 {
			return smsCall(h, "ReleaseSenderId", map[string]any{"SenderId": "Race", "IsoCountryCode": "AT"})
		}
		return smsCall(h, "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Race", "IsoCountryCode": "AT"})
	})
	var orphans int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_sms_pool_identities m WHERE NOT EXISTS(SELECT 1 FROM aws_catalog_resources s WHERE s.arn=m.identity)").Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("%d pool members without a sender ID: %v", orphans, err)
	}
	// Sends race for the last places of the sink; none is lost and none exceeds the bound.
	for i := 0; i < smsMaxMessages-5; i++ {
		smsSend(h, pool, smsATSuccess)
	}
	if got := run("sends", 12, func(int) reply {
		return smsCall(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": pool, "MessageBody": "x"})
	}); got[200] != 5 || got[400] != 7 {
		t.Fatalf("concurrent sends: %v", got)
	}
	if len(smsSink(h, "us-east-1")) != smsMaxMessages {
		t.Fatal("the sink exceeded its bound")
	}
	id := smsSink(h, "us-east-1")[0].MessageID
	inject(t, h.db, "UPDATE aws_sms_messages SET feedback_enabled=1 WHERE id='"+id+"'")
	if got := run("feedback", 12, func(i int) reply {
		return smsCall(h, "PutMessageFeedback", map[string]any{"MessageId": id, "MessageFeedbackStatus": []string{"RECEIVED", "FAILED"}[i%2]})
	}); got[200] != 12 {
		t.Fatalf("concurrent feedback: %v", got)
	}
	if got := run("delete pool", 12, func(int) reply { return smsCall(h, "DeletePool", map[string]any{"PoolId": pool}) }); got[200] != 1 {
		t.Fatalf("concurrent delete: %v", got)
	}
}

func TestSMSVoiceStorageFaultsLeaveNoPartialWrite(t *testing.T) {
	type call func(op string, input map[string]any) error
	cases := map[string]func(c call, pool string) error{
		"request sender ID": func(c call, _ string) error {
			return c("RequestSenderId", map[string]any{"SenderId": "New", "IsoCountryCode": "AT", "ClientToken": "t"})
		},
		"create pool": func(c call, _ string) error {
			return c("CreatePool", map[string]any{"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL", "ClientToken": "t"})
		},
		"associate": func(c call, pool string) error {
			return c("AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Extra", "IsoCountryCode": "AT", "ClientToken": "t"})
		},
		"disassociate": func(c call, pool string) error {
			return c("DisassociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Second", "IsoCountryCode": "AT", "ClientToken": "t"})
		},
		"delete pool": func(c call, pool string) error { return c("DeletePool", map[string]any{"PoolId": pool}) },
		"release": func(c call, _ string) error {
			return c("ReleaseSenderId", map[string]any{"SenderId": "Extra", "IsoCountryCode": "AT"})
		},
		"send": func(c call, pool string) error {
			return c("SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": pool, "MessageBody": "x", "ConfigurationSetName": "events"})
		},
		"feedback": func(c call, _ string) error {
			return c("PutMessageFeedback", map[string]any{"MessageId": "fixed", "MessageFeedbackStatus": "RECEIVED"})
		},
	}
	for name, operation := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{smsVoice})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				smsSender(h, "Shop", "AT")
				smsSender(h, "Second", "AT")
				smsSender(h, "Extra", "AT")
				pool := smsPool(h, "Shop", "AT")
				smsOK(h, "AssociateOriginationIdentity", map[string]any{"PoolId": pool, "OriginationIdentity": "Second", "IsoCountryCode": "AT"})
				expect(t, smsCall(h, "CreateConfigurationSet", map[string]any{"ConfigurationSetName": "events"}), 200, "")
				inject(t, db, "INSERT INTO aws_sms_messages(region,id,destination,country,origination,pool,configuration_set,message_type,body,outcome,accepted_ms,feedback_enabled,feedback,feedback_ms) VALUES('us-east-1','fixed','"+smsATSuccess+"','AT','"+smsBase+"sender-id/Shop/AT','','','','x','SUCCESS',1,1,'',0)")
				return func(context.Context) error {
					return operation(func(op string, input map[string]any) error {
						if r := smsCall(h, op, input); r.status != 200 {
							return fmt.Errorf("%s: %d %s", op, r.status, r.raw)
						}
						return nil
					}, pool)
				}
			})
		})
	}
}

func TestSMSVoiceReadFaultsAndDamagedRowsAreReported(t *testing.T) {
	h := newHarness(t, smsVoice)
	smsSender(h, "Shop", "AT")
	pool := smsPool(h, "Shop", "AT")
	id := smsSend(h, pool, smsATSuccess)
	// A message row the service could not have written is reported, not repaired.
	inject(t, h.db, "PRAGMA ignore_check_constraints=1", "UPDATE aws_sms_messages SET accepted_ms='soon' WHERE id='"+id+"'", "PRAGMA ignore_check_constraints=0")
	if _, err := h.engine.SMSSinkList(context.Background(), "us-east-1"); err == nil {
		t.Fatal("a damaged message row was listed")
	}
	if _, err := h.engine.SMSSinkMessage(context.Background(), "us-east-1", id, true); err == nil {
		t.Fatal("a damaged message row was removed")
	}
	inject(t, h.db, "UPDATE aws_catalog_resources SET document='{' WHERE kind='senderId'")
	before := smsDump(t, h.db)
	for op, input := range map[string]map[string]any{
		"DescribeSenderIds":               {},
		"ReleaseSenderId":                 {"SenderId": "Shop", "IsoCountryCode": "AT"},
		"AssociateOriginationIdentity":    {"PoolId": pool, "OriginationIdentity": "Shop", "IsoCountryCode": "AT"},
		"SendTextMessage":                 {"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x"},
		"CreatePool":                      {"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL"},
		"DisassociateOriginationIdentity": {"PoolId": pool, "OriginationIdentity": "Shop", "IsoCountryCode": "AT"},
	} {
		if r := smsCall(h, op, input); r.status != 500 || r.code() != "InternalServerException" {
			t.Fatalf("%s on a damaged row: %d %s", op, r.status, r.raw)
		}
	}
	if smsDump(t, h.db) != before {
		t.Fatal("a damaged row was changed")
	}
	// A closed store fails every handler with the modeled internal error.
	closed := newHarness(t, smsVoice)
	closed.db.Close()
	for op, input := range map[string]map[string]any{
		"RequestSenderId":               {"SenderId": "Shop", "IsoCountryCode": "AT"},
		"DescribePools":                 {},
		"DeletePool":                    {"PoolId": pool},
		"ListPoolOriginationIdentities": {"PoolId": pool},
		"PutMessageFeedback":            {"MessageId": id, "MessageFeedbackStatus": "FAILED"},
	} {
		if r := smsCall(closed, op, input); r.status != 500 || r.code() != "InternalServerException" {
			t.Fatalf("%s on a closed store: %d %s", op, r.status, r.raw)
		}
	}
	if _, err := closed.engine.SMSSinkList(context.Background(), "us-east-1"); err == nil {
		t.Fatal("list on a closed store")
	}
	if _, err := closed.engine.SMSSinkMessage(context.Background(), "us-east-1", id, false); err == nil {
		t.Fatal("read on a closed store")
	}
}

// Rows of configuration sets and opt-out lists exactly as the release before
// sender IDs, pools and sends stored them.
func TestSMSVoiceRowsOfThePreviousReleaseStillServe(t *testing.T) {
	h := newHarness(t, smsVoice)
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES('pinpoint-sms-voice-v2','us-east-1','configurationSet','','old','old','arn:aws:sms-voice:us-east-1:000000000000:configuration-set/old','{"ConfigurationSetArn":"arn:aws:sms-voice:us-east-1:000000000000:configuration-set/old","ConfigurationSetName":"old","CreatedTimestamp":"2026-11-06T12:00:00Z","DefaultMessageFeedbackEnabled":false,"EventDestinations":[]}','{"a":"b"}',1,1)`,
		`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES('pinpoint-sms-voice-v2','us-east-1','optOutList','','ol','ol','arn:aws:sms-voice:us-east-1:000000000000:opt-out-list/ol','{"CreatedTimestamp":"2026-11-06T12:00:00Z","OptOutListArn":"arn:aws:sms-voice:us-east-1:000000000000:opt-out-list/ol","OptOutListName":"ol"}','{}',2,1)`,
		"UPDATE aws_catalog_sequence SET next=3")
	restarted, err := New(h.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{smsVoice})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	sets := smsOK(h, "DescribeConfigurationSets", map[string]any{})["ConfigurationSets"].([]any)
	if len(sets) != 1 || sets[0].(map[string]any)["ConfigurationSetName"] != "old" || sets[0].(map[string]any)["DefaultMessageFeedbackEnabled"] != false {
		t.Fatalf("old configuration set %v", sets)
	}
	if lists := smsOK(h, "DescribeOptOutLists", map[string]any{})["OptOutLists"].([]any); len(lists) != 1 {
		t.Fatalf("old opt-out list %v", lists)
	}
	// The old rows are neither sender IDs nor pools.
	if out := smsOK(h, "DescribeSenderIds", map[string]any{}); len(out["SenderIds"].([]any)) != 0 {
		t.Fatalf("old rows listed as sender IDs: %v", out)
	}
	if out := smsOK(h, "DescribePools", map[string]any{}); len(out["Pools"].([]any)) != 0 {
		t.Fatalf("old rows listed as pools: %v", out)
	}
	smsRefused(h, "DeletePool", map[string]any{"PoolId": "arn:aws:sms-voice:us-east-1:000000000000:configuration-set/old"}, "ResourceNotFoundException", "")
	smsRefused(h, "ReleaseSenderId", map[string]any{"SenderId": "arn:aws:sms-voice:us-east-1:000000000000:opt-out-list/ol/AT", "IsoCountryCode": "AT"}, "ResourceNotFoundException", "")
	// A send records an old configuration set, and an opt-out list is not one.
	smsSender(h, "Shop", "AT")
	smsOK(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x", "ConfigurationSetName": "old"})
	smsRefused(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": "Shop", "MessageBody": "x", "ConfigurationSetName": "arn:aws:sms-voice:us-east-1:000000000000:opt-out-list/ol"}, "ResourceNotFoundException", "")
	if got := smsSink(h, "us-east-1"); len(got) != 1 || got[0].ConfigurationSet != "arn:aws:sms-voice:us-east-1:000000000000:configuration-set/old" {
		t.Fatalf("sink %+v", got)
	}
	tags := smsOK(h, "ListTagsForResource", map[string]any{"ResourceArn": "arn:aws:sms-voice:us-east-1:000000000000:configuration-set/old"})["Tags"].([]any)
	if len(tags) != 1 {
		t.Fatalf("old tags %v", tags)
	}
	expect(t, smsCall(h, "DeleteConfigurationSet", map[string]any{"ConfigurationSetName": "old"}), 200, "")
	expect(t, smsCall(h, "DeleteOptOutList", map[string]any{"OptOutListName": "ol"}), 200, "")
	// New identifiers continue after the old sequence.
	var seq int64
	if err := h.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE kind='senderId'").Scan(&seq); err != nil || seq != 3 {
		t.Fatalf("sequence %d %v", seq, err)
	}
}

func TestSMSVoiceStartUpStoresNothing(t *testing.T) {
	h := newHarness(t, smsVoice)
	var rows int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_catalog_resources)+(SELECT count(*) FROM aws_sms_pool_identities)+(SELECT count(*) FROM aws_sms_messages)").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("start-up stored %d rows: %v", rows, err)
	}
}

// The service authorization reference lists sms-voice:TagResource among the
// authorized actions of RequestSenderId, CreatePool, CreateConfigurationSet
// and CreateOptOutList. A create with tags needs it on the new resource; a
// create without tags does not ask for it.
func TestSMSVoiceTaggedCreatesNeedTagResource(t *testing.T) {
	tagged := []any{map[string]any{"Key": "team", "Value": "a"}}
	creates := []struct {
		op    string
		input map[string]any
		arn   string
	}{
		{"RequestSenderId", map[string]any{"SenderId": "New", "IsoCountryCode": "AT", "MessageTypes": []any{"TRANSACTIONAL"}}, smsBase + "sender-id/New/AT"},
		{"CreatePool", map[string]any{"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL"}, smsBase + "pool/"},
		{"CreateConfigurationSet", map[string]any{"ConfigurationSetName": "events"}, smsBase + "configuration-set/events"},
		{"CreateOptOutList", map[string]any{"OptOutListName": "stops"}, smsBase + "opt-out-list/stops"},
	}
	for _, decision := range []string{"allowed", "explicit-deny", "implicitDeny"} {
		for _, tc := range creates {
			t.Run(decision+"/"+tc.op, func(t *testing.T) {
				h := newHarness(t, smsVoice)
				smsSender(h, "Shop", "AT")
				var calls []string
				engine, err := New(h.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: func(_ context.Context, _, action, resource string) (string, error) {
						calls = append(calls, action+" "+resource)
						if action == "sms-voice:TagResource" {
							return decision, nil
						}
						return "allowed", nil
					}, Now: func() time.Time { return h.now }}, []*Service{smsVoice})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				before := smsDump(t, h.db)
				input := smsCopy(tc.input)
				input["Tags"] = tagged
				r := smsCall(h, tc.op, input)
				last := calls[len(calls)-1]
				if !strings.HasPrefix(last, "sms-voice:TagResource "+tc.arn) {
					t.Fatalf("the last check was %q, want TagResource on %s", last, tc.arn)
				}
				if decision != "allowed" {
					if r.status != 400 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != decision {
						t.Fatalf("%d %s", r.status, r.raw)
					}
					if smsDump(t, h.db) != before {
						t.Fatal("a create denied TagResource stored the resource")
					}
					// Without tags the same create needs no TagResource.
					calls = nil
					r = smsCall(h, tc.op, tc.input)
					for _, call := range calls {
						if strings.HasPrefix(call, "sms-voice:TagResource ") {
							t.Fatalf("an untagged create checked %s", call)
						}
					}
				}
				if r.status != 200 {
					t.Fatalf("%d %s", r.status, r.raw)
				}
			})
		}
	}
}

// AWS reserves the aws: tag key prefix (Tag Editor, "Best practices and
// strategies"). The model patterns accept it and NUL, so the simulator refuses
// both where tags are written; a key stored by an earlier release stays removable.
func TestSMSVoiceTagRulesRefuseReservedKeysAndNUL(t *testing.T) {
	h := newHarness(t, smsVoice)
	sender := smsSender(h, "Shop", "AT")
	before := smsDump(t, h.db)
	for name, tag := range map[string]map[string]any{
		"aws prefix":    {"Key": "aws:x", "Value": "v"},
		"upper AWS":     {"Key": "AWS:x", "Value": "v"},
		"NUL in key":    {"Key": "k\x00", "Value": "v"},
		"NUL in value":  {"Key": "k", "Value": "v\x00"},
		"NUL key alone": {"Key": "\x00", "Value": ""},
	} {
		tags := []any{map[string]any{"Key": "ok", "Value": "v"}, tag}
		for _, call := range []struct {
			op    string
			input map[string]any
		}{
			{"RequestSenderId", map[string]any{"SenderId": "New", "IsoCountryCode": "AT", "Tags": tags}},
			{"CreatePool", map[string]any{"OriginationIdentity": "Shop", "IsoCountryCode": "AT", "MessageType": "TRANSACTIONAL", "Tags": tags}},
			{"CreateConfigurationSet", map[string]any{"ConfigurationSetName": "events", "Tags": tags}},
			{"CreateOptOutList", map[string]any{"OptOutListName": "stops", "Tags": tags}},
			{"TagResource", map[string]any{"ResourceArn": sender, "Tags": tags}},
		} {
			t.Run(name+"/"+call.op, func(t *testing.T) {
				h.t = t
				smsRefused(h, call.op, call.input, "ValidationException", "FIELD_VALIDATION_FAILED")
			})
		}
	}
	h.t = t
	if smsDump(t, h.db) != before {
		t.Fatal("a refused tag changed state")
	}
	// A key that merely contains aws: elsewhere is an ordinary key.
	expect(t, smsCall(h, "TagResource", map[string]any{"ResourceArn": sender, "Tags": []any{map[string]any{"Key": "team:aws:x", "Value": ""}}}), 200, "")
	// A reserved key stored by an earlier release can still be removed.
	inject(t, h.db, `UPDATE aws_catalog_resources SET tags='{"aws:old":"v","team:aws:x":""}' WHERE arn='`+sender+`'`)
	expect(t, smsCall(h, "UntagResource", map[string]any{"ResourceArn": sender, "TagKeys": []any{"aws:old"}}), 200, "")
	if tags := smsOK(h, "ListTagsForResource", map[string]any{"ResourceArn": sender})["Tags"].([]any); len(tags) != 1 {
		t.Fatalf("tags after untag: %v", tags)
	}
}
