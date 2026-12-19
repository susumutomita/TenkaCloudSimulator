package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// pushHarness opens a file-backed store so a test can close and reopen it.
func pushHarness(t *testing.T, path string) (*harness, func()) {
	t.Helper()
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 12, 13, 9, 30, 15, 123_000_000, time.UTC)}
	engine, err := New(store.Database(), Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{pinpoint})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	closed := false
	closeStore := func() {
		if !closed {
			closed = true
			_ = store.Close()
		}
	}
	t.Cleanup(closeStore)
	return h, closeStore
}

func (h *harness) push(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "mobiletargeting", region)
	return h.do(req)
}

func (h *harness) pushOK(method, path string, input any, status int) map[string]any {
	h.t.Helper()
	r := h.push("us-east-1", method, path, input)
	if r.status != status {
		h.t.Fatalf("%s %s: want %d, got %d %s", method, path, status, r.status, r.raw)
	}
	return r.body
}

func pushApp(h *harness, name string) string {
	h.t.Helper()
	return h.pushOK("POST", "/v1/apps", map[string]any{"Name": name}, 201)["Id"].(string)
}

// pushSecret generates credential-shaped text at run time; no literal key
// material is stored in the repository.
func pushSecret(t *testing.T) string {
	id, err := newID("hex:32", "")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func pushServiceJSON(t *testing.T) string {
	raw, _ := json.Marshal(map[string]any{"type": "service_account", "project_id": "local", "client_email": "push@local.test", "private_key": pushSecret(t)})
	return string(raw)
}

func pushCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func pushSnapshot(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT app||platform||enabled||method||has_key||has_token||created||modified||version FROM aws_push_channels ORDER BY app,platform",
		"SELECT seq||app||status||address||payload FROM aws_push_messages ORDER BY seq",
		"SELECT arn||document||generation FROM aws_catalog_resources ORDER BY arn",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out.WriteString(s + "\n")
		}
		rows.Close()
	}
	return out.String()
}

func TestPushChannelsSendsAndLocalReceipts(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	app := pushApp(h, "shop")
	base := "/v1/apps/" + app
	expect(t, h.push("us-east-1", "GET", base+"/channels/gcm", nil), 404, "NotFoundException")
	expect(t, h.push("us-east-1", "PUT", base+"/channels/gcm", map[string]any{"Enabled": true}), 400, "BadRequestException")

	gcm := h.pushOK("PUT", base+"/channels/gcm", map[string]any{"ServiceJson": pushServiceJSON(t), "DefaultAuthenticationMethod": "TOKEN"}, 200)
	want := map[string]any{"ApplicationId": app, "Platform": "GCM", "Enabled": true, "IsArchived": false, "DefaultAuthenticationMethod": "TOKEN",
		"HasFcmServiceCredentials": true, "Version": json.Number("1"), "CreationDate": "2026-12-13T09:30:15.123Z", "LastModifiedDate": "2026-12-13T09:30:15.123Z"}
	if fmt.Sprint(gcm) != fmt.Sprint(want) {
		t.Fatalf("gcm channel %v", gcm)
	}
	if strings.Contains(fmt.Sprint(gcm), "private_key") {
		t.Fatal("credential material returned")
	}
	// A later update may omit the credentials it already supplied.
	h.now = h.now.Add(time.Minute)
	gcm = h.pushOK("PUT", base+"/channels/gcm", map[string]any{"Enabled": false}, 200)
	if gcm["Enabled"] != false || gcm["Version"] != json.Number("2") || gcm["CreationDate"] != "2026-12-13T09:30:15.123Z" || gcm["LastModifiedDate"] != "2026-12-13T09:31:15.123Z" || gcm["DefaultAuthenticationMethod"] != "TOKEN" {
		t.Fatalf("gcm update %v", gcm)
	}
	// Switching to KEY needs an API key that was never supplied.
	expect(t, h.push("us-east-1", "PUT", base+"/channels/gcm", map[string]any{"DefaultAuthenticationMethod": "KEY"}), 400, "BadRequestException")
	gcm = h.pushOK("PUT", base+"/channels/gcm", map[string]any{"DefaultAuthenticationMethod": "KEY", "ApiKey": pushSecret(t), "Enabled": true}, 200)
	if gcm["DefaultAuthenticationMethod"] != "KEY" || gcm["HasFcmServiceCredentials"] != true || gcm["Enabled"] != true {
		t.Fatalf("gcm key %v", gcm)
	}
	if got := h.pushOK("GET", base+"/channels/gcm", nil, 200); fmt.Sprint(got) != fmt.Sprint(gcm) {
		t.Fatalf("get %v want %v", got, gcm)
	}

	token := map[string]any{"TokenKey": pushSecret(t), "TokenKeyId": "ABC123DEFG", "TeamId": "TEAM123456", "BundleId": "test.local.app"}
	apns := h.pushOK("PUT", base+"/channels/apns", token, 200)
	if apns["DefaultAuthenticationMethod"] != "TOKEN" || apns["HasTokenKey"] != true || apns["Platform"] != "APNS" {
		t.Fatalf("apns %v", apns)
	}
	expect(t, h.push("us-east-1", "PUT", base+"/channels/apns", map[string]any{"DefaultAuthenticationMethod": "CERTIFICATE"}), 400, "BadRequestException")
	apns = h.pushOK("PUT", base+"/channels/apns", map[string]any{"Certificate": pushSecret(t), "PrivateKey": pushSecret(t), "DefaultAuthenticationMethod": "certificate", "Enabled": false}, 200)
	if apns["DefaultAuthenticationMethod"] != "CERTIFICATE" || apns["HasTokenKey"] != true || apns["Enabled"] != false {
		t.Fatalf("apns certificate %v", apns)
	}
	cert := h.pushOK("PUT", "/v1/apps/"+pushApp(h, "cert")+"/channels/apns", map[string]any{"Certificate": pushSecret(t), "PrivateKey": pushSecret(t)}, 200)
	if cert["DefaultAuthenticationMethod"] != "CERTIFICATE" || cert["HasTokenKey"] != false {
		t.Fatalf("apns default %v", cert)
	}

	send := map[string]any{"TraceId": "trace-1", "Context": map[string]any{"campaign": "spring"},
		"MessageConfiguration": map[string]any{
			"DefaultMessage":                 map[string]any{"Body": "default"},
			"DefaultPushNotificationMessage": map[string]any{"Title": "Hello", "Body": "push body"},
			"GCMMessage":                     map[string]any{"Priority": "high", "Data": map[string]any{"k": "v"}},
		},
		"Addresses": map[string]any{
			"fcm-token-1":  map[string]any{"ChannelType": "GCM", "BodyOverride": "for you", "TitleOverride": "Hi there", "Context": map[string]any{"user": "1"}},
			"fcm-token-2":  map[string]any{"ChannelType": "GCM", "RawContent": `{"data":{"x":"1"}}`},
			"apns-token-1": map[string]any{"ChannelType": "APNS"},
		}}
	r := h.push("us-east-1", "POST", base+"/messages", send)
	expect(t, r, 200, "")
	result := r.body["Result"].(map[string]any)
	ok := result["fcm-token-1"].(map[string]any)
	failed := result["apns-token-1"].(map[string]any)
	if r.body["ApplicationId"] != app || r.body["RequestId"] == nil || ok["DeliveryStatus"] != "SUCCESSFUL" || ok["StatusCode"] != json.Number("200") || ok["MessageId"] == nil ||
		failed["DeliveryStatus"] != "PERMANENT_FAILURE" || failed["StatusCode"] != json.Number("400") || failed["MessageId"] != nil || len(result) != 3 {
		t.Fatalf("send %s", r.raw)
	}
	if !strings.Contains(r.raw, `"StatusCode":200`) {
		t.Fatalf("status code is not a JSON integer: %s", r.raw)
	}
	receipts, err := h.engine.PushSinkList(context.Background(), "us-east-1", app)
	if err != nil || len(receipts) != 3 {
		t.Fatalf("receipts %v %v", receipts, err)
	}
	byAddress := map[string]PushReceipt{}
	for _, receipt := range receipts {
		byAddress[receipt.Address] = receipt
	}
	var payload map[string]any
	_ = json.Unmarshal(byAddress["fcm-token-1"].Payload, &payload)
	if fmt.Sprint(payload) != "map[context:map[campaign:spring user:1] message:map[Body:for you Data:map[k:v] Priority:high Title:Hi there]]" || byAddress["fcm-token-1"].TraceID != "trace-1" || byAddress["fcm-token-1"].MessageID != ok["MessageId"] {
		t.Fatalf("payload %v %+v", payload, byAddress["fcm-token-1"])
	}
	_ = json.Unmarshal(byAddress["fcm-token-2"].Payload, &payload)
	if fmt.Sprint(payload["message"]) != `map[RawContent:{"data":{"x":"1"}}]` {
		t.Fatalf("raw payload %v", payload)
	}
	if byAddress["apns-token-1"].DeliveryStatus != "PERMANENT_FAILURE" || byAddress["apns-token-1"].RecordedAt != "2026-12-13T09:31:15.123Z" {
		t.Fatalf("failure receipt %+v", byAddress["apns-token-1"])
	}

	deleted := h.pushOK("DELETE", base+"/channels/apns", nil, 200)
	if deleted["Platform"] != "APNS" || deleted["Version"] != json.Number("2") {
		t.Fatalf("delete %v", deleted)
	}
	expect(t, h.push("us-east-1", "DELETE", base+"/channels/apns", nil), 404, "NotFoundException")
	expect(t, h.push("us-east-1", "GET", base+"/channels/apns", nil), 404, "NotFoundException")
	if err := h.engine.PushSinkClear(context.Background(), "us-east-1", app); err != nil {
		t.Fatal(err)
	}
	if receipts, _ := h.engine.PushSinkList(context.Background(), "us-east-1", app); len(receipts) != 0 {
		t.Fatal(receipts)
	}
	h.pushOK("POST", base+"/messages", send, 200)
	h.pushOK("DELETE", base, nil, 200)
	if pushCount(t, h.db, "aws_push_channels") != 1 || pushCount(t, h.db, "aws_push_messages") != 0 {
		t.Fatal("project delete left channels or records")
	}
	if _, err := h.engine.PushSinkList(context.Background(), "us-east-1", app); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	expect(t, h.push("us-east-1", "POST", base+"/messages", send), 404, "NotFoundException")
	expect(t, h.push("us-east-1", "PUT", base+"/channels/gcm", map[string]any{"ApiKey": "k"}), 404, "NotFoundException")
}

func TestPushRefusalsChangeNothing(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	app := pushApp(h, "shop")
	base := "/v1/apps/" + app
	h.pushOK("PUT", base+"/channels/gcm", map[string]any{"ApiKey": pushSecret(t)}, 200)
	h.pushOK("POST", base+"/messages", map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": map[string]any{"a": map[string]any{"ChannelType": "GCM"}}}, 200)
	before := pushSnapshot(t, h.db)
	addresses := func(n int) map[string]any {
		out := map[string]any{}
		for i := range n {
			out[fmt.Sprintf("token-%03d", i)] = map[string]any{"ChannelType": "GCM"}
		}
		return out
	}
	one := map[string]any{"token": map[string]any{"ChannelType": "GCM"}}
	message := func(config map[string]any, addr map[string]any, extra ...string) map[string]any {
		m := map[string]any{"MessageConfiguration": config, "Addresses": addr}
		for i := 0; i+1 < len(extra); i += 2 {
			var v any
			_ = json.Unmarshal([]byte(extra[i+1]), &v)
			m[extra[i]] = v
		}
		return m
	}
	empty := map[string]any{}
	for name, body := range map[string]map[string]any{
		"endpoints":       message(empty, one, "Endpoints", `{"e1":{}}`),
		"endpoints only":  message(empty, nil, "Endpoints", `{"e1":{}}`),
		"template":        message(empty, one, "TemplateConfiguration", `{"PushTemplate":{"Name":"t"}}`),
		"sms message":     message(map[string]any{"SMSMessage": map[string]any{"Body": "x"}}, one),
		"email message":   message(map[string]any{"EmailMessage": map[string]any{"Body": "x"}}, one),
		"substitutions":   message(map[string]any{"GCMMessage": map[string]any{"Substitutions": map[string]any{"a": []any{"b"}}}}, one),
		"address subst":   message(empty, map[string]any{"t": map[string]any{"ChannelType": "GCM", "Substitutions": map[string]any{"a": []any{"b"}}}}),
		"no address":      message(empty, map[string]any{}),
		"101 addresses":   message(empty, addresses(101)),
		"sms channel":     message(empty, map[string]any{"+15555550100": map[string]any{"ChannelType": "SMS"}}),
		"no channel":      message(empty, map[string]any{"t": map[string]any{}}),
		"blank address":   message(empty, map[string]any{" ": map[string]any{"ChannelType": "GCM"}}),
		"raw not json":    message(empty, map[string]any{"t": map[string]any{"ChannelType": "GCM", "RawContent": "{} {}"}}),
		"raw array":       message(map[string]any{"APNSMessage": map[string]any{"RawContent": "[]"}}, map[string]any{"t": map[string]any{"ChannelType": "APNS"}}),
		"oversize":        message(map[string]any{"GCMMessage": map[string]any{"Body": strings.Repeat("x", 4080)}}, one),
		"nul body":        message(map[string]any{"GCMMessage": map[string]any{"Body": "a\u0000b"}}, one),
		"control address": message(empty, map[string]any{"t\u0001": map[string]any{"ChannelType": "GCM"}}),
		"nul in list":     message(map[string]any{"GCMMessage": map[string]any{"Substitutions": map[string]any{"a": []any{"b\u0000"}}}}, one),
	} {
		r := h.push("us-east-1", "POST", base+"/messages", body)
		if r.status != 400 || r.code() != "BadRequestException" || !strings.Contains(r.raw, `"Message"`) {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	// The 4 KB bound counts the rendered payload: just under it is accepted.
	if r := h.push("us-east-1", "POST", base+"/messages", message(map[string]any{"GCMMessage": map[string]any{"Body": strings.Repeat("x", 4000)}}, one)); r.status != 200 {
		t.Fatalf("payload under 4 KB: %d %s", r.status, r.raw)
	}
	inside := pushSnapshot(t, h.db)
	for name, body := range map[string]map[string]any{
		"gcm bad method":    {"DefaultAuthenticationMethod": "CERTIFICATE"},
		"gcm empty key":     {"ApiKey": ""},
		"gcm json array":    {"ServiceJson": "[]", "DefaultAuthenticationMethod": "TOKEN"},
		"gcm two objects":   {"ServiceJson": "{} {}", "DefaultAuthenticationMethod": "TOKEN"},
		"gcm trailing text": {"ServiceJson": `{"a":1}]`, "DefaultAuthenticationMethod": "TOKEN"},
		"gcm nul":           {"ApiKey": "a\u0000"},
		"gcm empty json":    {"ServiceJson": ""},
	} {
		if r := h.push("us-east-1", "PUT", base+"/channels/gcm", body); r.status != 400 || r.code() != "BadRequestException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	for name, body := range map[string]map[string]any{
		"apns bad method":   {"DefaultAuthenticationMethod": "KEY", "Certificate": "c", "PrivateKey": "k"},
		"apns half cert":    {"Certificate": "c"},
		"apns empty cert":   {"Certificate": "", "PrivateKey": "k"},
		"apns half key":     {"PrivateKey": "k"},
		"apns partial tok":  {"TokenKey": "k", "TokenKeyId": "i", "TeamId": "t"},
		"apns empty bundle": {"TokenKey": "k", "TokenKeyId": "i", "TeamId": "t", "BundleId": ""},
		"apns nothing":      {"Enabled": true},
		"apns token method": {"DefaultAuthenticationMethod": "TOKEN", "Certificate": "c", "PrivateKey": "k"},
	} {
		if r := h.push("us-east-1", "PUT", base+"/channels/apns", body); r.status != 400 || r.code() != "BadRequestException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if after := pushSnapshot(t, h.db); after != inside || !strings.HasPrefix(inside, strings.SplitN(before, "\n", 2)[0]) {
		t.Fatalf("refused request changed state\n%s\n%s", inside, after)
	}
	expect(t, h.push("us-east-1", "POST", "/v1/apps", map[string]any{"Name": "a\u0000b"}), 400, "BadRequestException")
	for _, path := range []string{"/v1/apps?page-size=0", "/v1/apps?page-size=x", "/v1/apps?token=0", "/v1/apps?token=01", "/v1/apps?token=x"} {
		expect(t, h.push("us-east-1", "GET", path, nil), 400, "BadRequestException")
	}
}

func TestPushUnboundOperationsAreNotImplemented(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	app := pushApp(h, "shop")
	base := "/v1/apps/" + app
	for _, c := range [][3]string{
		{"PUT", base + "/endpoints/e1", `{"ChannelType":"GCM","Address":"t"}`},
		{"GET", base + "/endpoints/e1", ""},
		{"DELETE", base + "/endpoints/e1", ""},
		{"PUT", base + "/endpoints", `{"Item":[]}`},
		{"POST", base + "/users-messages", `{"MessageConfiguration":{},"Users":{}}`},
		{"PUT", base + "/channels/apns_sandbox", `{}`},
		{"PUT", base + "/channels/baidu", `{"ApiKey":"a","SecretKey":"b"}`},
		{"GET", base + "/channels", ""},
		{"POST", "/v1/tags/" + "arn%3Aaws%3Amobiletargeting%3Aus-east-1%3A000000000000%3Aapps%2F" + app, `{"tags":{"a":"b"}}`},
	} {
		req := httptest.NewRequest(c[0], c[1], strings.NewReader(c[2]))
		sign(req, "mobiletargeting", "us-east-1")
		expect(t, h.do(req), 501, "UnknownOperationException")
	}
}

func TestPushAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	app := pushApp(h, "shop")
	other := pushApp(h, "other")
	base := "/v1/apps/" + app
	arn := "arn:aws:mobiletargeting:us-east-1:000000000000:apps/" + app
	h.pushOK("PUT", base+"/channels/gcm", map[string]any{"ApiKey": pushSecret(t)}, 200)
	send := map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": map[string]any{"t": map[string]any{"ChannelType": "GCM"}}}
	cases := []struct {
		action, resource, method, path string
		body                           any
	}{
		{"GetApps", "arn:aws:mobiletargeting:us-east-1:000000000000:apps/*", "GET", "/v1/apps", nil},
		{"UpdateGcmChannel", arn + "/channels/gcm", "PUT", base + "/channels/gcm", map[string]any{"Enabled": false}},
		{"GetGcmChannel", arn + "/channels/gcm", "GET", base + "/channels/gcm", nil},
		{"DeleteGcmChannel", arn + "/channels/gcm", "DELETE", base + "/channels/gcm", nil},
		{"UpdateApnsChannel", arn + "/channels/apns", "PUT", base + "/channels/apns", map[string]any{"Certificate": "c", "PrivateKey": "k"}},
		{"GetApnsChannel", arn + "/channels/apns", "GET", base + "/channels/apns", nil},
		{"DeleteApnsChannel", arn + "/channels/apns", "DELETE", base + "/channels/apns", nil},
		{"SendMessages", arn + "/messages", "POST", base + "/messages", send},
	}
	for _, c := range cases {
		before := pushSnapshot(t, h.db)
		for _, key := range []string{"mobiletargeting:" + c.action, "mobiletargeting:" + c.action + " " + c.resource} {
			h.policy.deny = map[string]bool{key: true}
			h.policy.calls = nil
			r := h.push("us-east-1", c.method, c.path, c.body)
			if r.status != 403 || r.code() != "ForbiddenException" {
				t.Fatalf("%s denied by %q: %d %s", c.action, key, r.status, r.raw)
			}
			if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin mobiletargeting:"+c.action+" "+c.resource {
				t.Fatalf("%s authorized %v", c.action, h.policy.calls)
			}
			if after := pushSnapshot(t, h.db); after != before {
				t.Fatalf("%s denial changed state", c.action)
			}
		}
		// A denial of one project's resource leaves the other project usable,
		// and an unknown project is refused before its absence is disclosed.
		h.policy.deny = map[string]bool{"mobiletargeting:" + c.action + " " + c.resource: true}
		if c.action != "GetApps" {
			r := h.push("us-east-1", c.method, strings.Replace(c.path, app, other, 1), c.body)
			if r.status == 403 {
				t.Fatalf("%s on another project was denied", c.action)
			}
			missing := strings.Replace(c.path, app, "0123456789abcdef0123456789abcdef", 1)
			h.policy.deny = map[string]bool{"mobiletargeting:" + c.action: true}
			expect(t, h.push("us-east-1", c.method, missing, c.body), 403, "ForbiddenException")
		}
		h.policy.deny = map[string]bool{}
	}
}

func TestPushRegionsAreIsolated(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	app := pushApp(h, "shop")
	base := "/v1/apps/" + app
	h.pushOK("PUT", base+"/channels/gcm", map[string]any{"ApiKey": pushSecret(t)}, 200)
	send := map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": map[string]any{"t": map[string]any{"ChannelType": "GCM"}}}
	h.pushOK("POST", base+"/messages", send, 200)
	before := pushSnapshot(t, h.db)
	expect(t, h.push("ap-northeast-1", "GET", base+"/channels/gcm", nil), 404, "NotFoundException")
	expect(t, h.push("ap-northeast-1", "PUT", base+"/channels/gcm", map[string]any{"ApiKey": "k"}), 404, "NotFoundException")
	expect(t, h.push("ap-northeast-1", "DELETE", base+"/channels/gcm", nil), 404, "NotFoundException")
	expect(t, h.push("ap-northeast-1", "POST", base+"/messages", send), 404, "NotFoundException")
	if list := h.push("ap-northeast-1", "GET", "/v1/apps", nil); len(list.body["Item"].([]any)) != 0 {
		t.Fatalf("other Region lists %s", list.raw)
	}
	if _, err := h.engine.PushSinkList(context.Background(), "ap-northeast-1", app); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if err := h.engine.PushSinkClear(context.Background(), "ap-northeast-1", app); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "x", strings.ToUpper(app)} {
		if _, err := h.engine.PushSinkList(context.Background(), "us-east-1", bad); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(bad, err)
		}
	}
	if pushSnapshot(t, h.db) != before {
		t.Fatal("another Region changed state")
	}
	tokyo := h.push("ap-northeast-1", "POST", "/v1/apps", map[string]any{"Name": "tokyo"})
	tokyoID := tokyo.body["Id"].(string)
	if r := h.push("ap-northeast-1", "PUT", "/v1/apps/"+tokyoID+"/channels/gcm", map[string]any{"ApiKey": "k"}); r.status != 200 {
		t.Fatal(r.raw)
	}
	expect(t, h.push("us-east-1", "GET", "/v1/apps/"+tokyoID+"/channels/gcm", nil), 404, "NotFoundException")
}

func TestPushStatePersistsAcrossRestartAndOldProjectRowsLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	h, closeStore := pushHarness(t, path)
	// A project row exactly as the previous generic CreateApp stored it.
	old := "5f0c6c1e3a7b4d2e9f8a1b2c3d4e5f60"
	oldARN := "arn:aws:mobiletargeting:us-east-1:000000000000:apps/" + old
	app := pushApp(h, "shop")
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('pinpoint','us-east-1','app','','`+old+`','legacy','`+oldARN+`','{"Arn":"`+oldARN+`","CreationDate":"2026-11-20T01:02:03.456789Z","Id":"`+old+`","Name":"legacy"}','{}',1000,1)`)
	for _, id := range []string{old, app} {
		h.pushOK("PUT", "/v1/apps/"+id+"/channels/gcm", map[string]any{"ApiKey": pushSecret(t)}, 200)
		h.pushOK("POST", "/v1/apps/"+id+"/messages", map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": map[string]any{"t": map[string]any{"ChannelType": "GCM"}}}, 200)
	}
	before := pushSnapshot(t, h.db)
	closeStore()

	h, _ = pushHarness(t, path)
	if pushSnapshot(t, h.db) != before {
		t.Fatal("restart changed state")
	}
	list := h.pushOK("GET", "/v1/apps", nil, 200)["Item"].([]any)
	if len(list) != 2 || list[1].(map[string]any)["Id"] != old || list[1].(map[string]any)["CreationDate"] != "2026-11-20T01:02:03.456789Z" {
		t.Fatalf("apps %v", list)
	}
	for _, id := range []string{old, app} {
		if got := h.pushOK("GET", "/v1/apps/"+id+"/channels/gcm", nil, 200); got["Version"] != json.Number("1") {
			t.Fatal(got)
		}
		if receipts, err := h.engine.PushSinkList(context.Background(), "us-east-1", id); err != nil || len(receipts) != 1 || receipts[0].DeliveryStatus != "SUCCESSFUL" {
			t.Fatal(receipts, err)
		}
	}
}

func TestPushGetAppsPages(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	ids := []string{pushApp(h, "a"), pushApp(h, "b"), pushApp(h, "c")}
	seen := []string{}
	path := "/v1/apps?page-size=1"
	for pages := 0; ; pages++ {
		page := h.pushOK("GET", path, nil, 200)
		for _, item := range page["Item"].([]any) {
			seen = append(seen, item.(map[string]any)["Id"].(string))
		}
		next, ok := page["NextToken"].(string)
		if !ok {
			if pages != 2 {
				t.Fatalf("pages %d", pages)
			}
			break
		}
		if pages == 0 {
			// A project deleted after the first page is neither repeated nor
			// does it shift the remaining ones.
			h.pushOK("DELETE", "/v1/apps/"+ids[0], nil, 200)
		}
		path = "/v1/apps?page-size=1&token=" + next
	}
	if strings.Join(seen, ",") != strings.Join(ids, ",") {
		t.Fatalf("seen %v want %v", seen, ids)
	}
	all := h.pushOK("GET", "/v1/apps?page-size=2", nil, 200)
	if len(all["Item"].([]any)) != 2 || all["NextToken"] != nil {
		t.Fatalf("exact page %v", all)
	}
	if got := h.pushOK("GET", "/v1/apps", nil, 200); len(got["Item"].([]any)) != 2 || got["NextToken"] != nil {
		t.Fatal(got)
	}
}

func TestPushSinkKeepsTheNewestHundredRecordsPerProject(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	app, other := pushApp(h, "shop"), pushApp(h, "other")
	addresses := func(prefix string, n int) map[string]any {
		out := map[string]any{}
		for i := range n {
			out[fmt.Sprintf("%s-%03d", prefix, i)] = map[string]any{"ChannelType": "APNS"}
		}
		return out
	}
	h.pushOK("POST", "/v1/apps/"+other+"/messages", map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": addresses("other", 3)}, 200)
	h.pushOK("POST", "/v1/apps/"+app+"/messages", map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": addresses("first", 60)}, 200)
	h.pushOK("POST", "/v1/apps/"+app+"/messages", map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": addresses("second", 60)}, 200)
	receipts, err := h.engine.PushSinkList(context.Background(), "us-east-1", app)
	if err != nil || len(receipts) != 100 || receipts[0].Address != "second-059" || receipts[99].Address != "first-020" {
		t.Fatalf("%d %v", len(receipts), err)
	}
	if others, _ := h.engine.PushSinkList(context.Background(), "us-east-1", other); len(others) != 3 {
		t.Fatalf("other project lost records: %d", len(others))
	}
}

func TestPushConcurrentWritesDoNotFail(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	app := pushApp(h, "shop")
	base := "/v1/apps/" + app
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := range 16 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if r := h.push("us-east-1", "PUT", base+"/channels/gcm", map[string]any{"ApiKey": fmt.Sprint("key-", i)}); r.status != 200 {
				failures <- r.raw
			}
		}()
		go func() {
			defer wg.Done()
			r := h.push("us-east-1", "POST", base+"/messages", map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": map[string]any{fmt.Sprint("t", i): map[string]any{"ChannelType": "GCM"}}})
			if r.status != 200 {
				failures <- r.raw
			}
		}()
	}
	wg.Wait()
	close(failures)
	for f := range failures {
		t.Error(f)
	}
	if got := h.pushOK("GET", base+"/channels/gcm", nil, 200); got["Version"] != json.Number("16") {
		t.Fatalf("version %v", got)
	}
	if receipts, err := h.engine.PushSinkList(context.Background(), "us-east-1", app); err != nil || len(receipts) != 16 {
		t.Fatal(len(receipts), err)
	}
}

func TestPushDamagedRowsFailWithoutChange(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	app := pushApp(h, "shop")
	base := "/v1/apps/" + app
	h.pushOK("PUT", base+"/channels/gcm", map[string]any{"ApiKey": pushSecret(t)}, 200)
	h.pushOK("POST", base+"/messages", map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": map[string]any{"t": map[string]any{"ChannelType": "GCM"}}}, 200)
	inject(t, h.db, "UPDATE aws_push_messages SET status='OPT_OUT'")
	if _, err := h.engine.PushSinkList(context.Background(), "us-east-1", app); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	inject(t, h.db, "UPDATE aws_push_messages SET status='SUCCESSFUL', payload='[]'")
	if _, err := h.engine.PushSinkList(context.Background(), "us-east-1", app); err == nil {
		t.Fatal("accepted damaged payload")
	}
	inject(t, h.db, "UPDATE aws_push_channels SET method='TOKEN'")
	before := pushSnapshot(t, h.db)
	expect(t, h.push("us-east-1", "GET", base+"/channels/gcm", nil), 500, "")
	expect(t, h.push("us-east-1", "PUT", base+"/channels/gcm", map[string]any{"Enabled": false}), 500, "")
	expect(t, h.push("us-east-1", "POST", base+"/messages", map[string]any{"MessageConfiguration": map[string]any{}, "Addresses": map[string]any{"t": map[string]any{"ChannelType": "GCM"}}}), 500, "")
	if pushSnapshot(t, h.db) != before {
		t.Fatal("damaged channel was changed")
	}
}

// The API reference lists 403 ForbiddenException for every operation; the
// wire and the served reference must agree.
func TestPushDenialIsForbiddenOnTheWireAndInTheReference(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	h.policy.deny = map[string]bool{"mobiletargeting:CreateApp": true}
	r := h.push("us-east-1", "POST", "/v1/apps", map[string]any{"Name": "x"})
	if r.status != 403 || r.header.Get("X-Amzn-ErrorType") != "ForbiddenException" || r.body["Message"] == nil {
		t.Fatalf("%d %v %s", r.status, r.header, r.raw)
	}
	paths := h.engine.OpenAPI()["pinpoint"]["paths"].(map[string]any)
	for _, c := range [][2]string{{"/v1/apps", "post"}, {"/v1/apps", "get"}, {"/v1/apps/{application-id}/messages", "post"}, {"/v1/apps/{application-id}/channels/gcm", "put"}} {
		op := paths[c[0]].(map[string]any)[c[1]].(map[string]any)
		if fmt.Sprint(op["responses"].(map[string]any)["403"]) != "map[description:ForbiddenException.]" {
			t.Fatalf("%v %v", c, op["responses"])
		}
	}
	nf := h.push("us-east-1", "GET", "/v1/apps/0123456789abcdef0123456789abcdef/channels/gcm", nil)
	if nf.status != 404 || nf.header.Get("X-Amzn-ErrorType") != "NotFoundException" || nf.body["Message"] == nil {
		t.Fatalf("%d %s", nf.status, nf.raw)
	}
}

// "In each AWS Region, you can have up to 100 projects."
func TestPushProjectQuotaIsPerRegion(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	for i := range 100 {
		pushApp(h, fmt.Sprint("p", i))
	}
	expect(t, h.push("us-east-1", "POST", "/v1/apps", map[string]any{"Name": "extra"}), 400, "BadRequestException")
	if r := h.push("ap-northeast-1", "POST", "/v1/apps", map[string]any{"Name": "extra"}); r.status != 201 {
		t.Fatalf("other Region: %d %s", r.status, r.raw)
	}
	if got := h.pushOK("GET", "/v1/apps?page-size=1000", nil, 200)["Item"].([]any); len(got) != 100 {
		t.Fatal(len(got))
	}
}

// The console's generic project table lists through GetApps; its items sit
// inside the ApplicationsResponse payload, which is the whole body.
func TestPushGetAppsIsDescribedForTheConsole(t *testing.T) {
	h, _ := pushHarness(t, filepath.Join(t.TempDir(), "state.db"))
	for _, d := range h.engine.Describe() {
		if d.Model != "pinpoint" {
			continue
		}
		list := d.Resources[0].Ops["list"]
		if list.Name != "GetApps" || list.Items != "Item" || list.ItemID != "Id" || list.ItemARN != "Arn" || list.ItemName != "Name" {
			t.Fatalf("%+v", list)
		}
		app := pushApp(h, "shop")
		if items := h.pushOK("GET", list.URI, nil, 200)[list.Items].([]any); len(items) != 1 || items[0].(map[string]any)[list.ItemID] != app {
			t.Fatal(items)
		}
		return
	}
	t.Fatal("no pinpoint descriptor")
}
