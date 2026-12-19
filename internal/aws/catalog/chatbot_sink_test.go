package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func chatbotChime(name string, topics []any, tags bool) map[string]any {
	input := map[string]any{"ConfigurationName": name, "WebhookDescription": "ops room", "WebhookUrl": "https://hooks.chime.aws/incomingwebhooks/abc?token=x",
		"SnsTopicArns": topics, "IamRoleArn": "arn:aws:iam::000000000000:role/chat"}
	if tags {
		input["Tags"] = []any{map[string]any{"TagKey": "team", "TagValue": "a"}}
	}
	return input
}

// decide answers decision for one action and allows the rest.
func (h *harness) decide(action, decision string) {
	h.engine.cfg.Authorize = func(_ context.Context, principal, a, resource string) (string, error) {
		h.policy.calls = append(h.policy.calls, principal+" "+a+" "+resource)
		if a == action {
			return decision, nil
		}
		return "allowed", nil
	}
}

// CreateChimeWebhookConfiguration and UpdateChimeWebhookConfiguration need
// iam:PassRole on the role, and a create with tags needs chatbot:TagResource,
// as the service authorization reference lists; a refused request stores
// nothing.
func TestChatbotChecksPassRoleAndTagResource(t *testing.T) {
	topics := []any{"arn:aws:sns:us-east-1:000000000000:alerts"}
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		for _, action := range []string{"iam:PassRole", "chatbot:TagResource"} {
			h := opsHarness(t)
			h.decide(action, decision)
			r := h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("a", topics, true))
			if r.status != 403 || r.code() != "AccessDeniedException" || opsRows(t, h, "chatbot") != 0 {
				t.Fatalf("%s %s: %d %s rows %d", action, decision, r.status, r.raw, opsRows(t, h, "chatbot"))
			}
			if action == "chatbot:TagResource" {
				// Without tags, TagResource is not needed.
				expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("a", topics, false)), 201, "")
				r = h.rest("chatbot", "POST", "/create-custom-action", map[string]any{"ActionName": "x", "Definition": map[string]any{"CommandText": "echo"},
					"Tags": []any{map[string]any{"TagKey": "k", "TagValue": "v"}}})
				if r.status != 403 {
					t.Fatalf("custom action with tags under %s: %s", decision, r.raw)
				}
				expect(t, h.rest("chatbot", "POST", "/create-custom-action", map[string]any{"ActionName": "x", "Definition": map[string]any{"CommandText": "echo"}}), 201, "")
				continue
			}
			// PassRole on an update only when the role is supplied.
			h.decide("", "")
			expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("a", topics, false)), 201, "")
			h.decide(action, decision)
			arn := "arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/a"
			expect(t, h.rest("chatbot", "POST", "/update-chime-webhook-configuration", map[string]any{"ChatConfigurationArn": arn, "LoggingLevel": "INFO"}), 200, "")
			r = h.rest("chatbot", "POST", "/update-chime-webhook-configuration", map[string]any{"ChatConfigurationArn": arn, "IamRoleArn": "arn:aws:iam::000000000000:role/other", "LoggingLevel": "ERROR"})
			if r.status != 403 {
				t.Fatalf("update role %s: %s", decision, r.raw)
			}
			got := h.rest("chatbot", "POST", "/describe-chime-webhook-configurations", map[string]any{"ChatConfigurationArn": arn}).body["WebhookConfigurations"].([]any)[0].(map[string]any)
			if got["IamRoleArn"] != "arn:aws:iam::000000000000:role/chat" || got["LoggingLevel"] != "INFO" {
				t.Fatalf("a refused update changed the configuration: %v", got)
			}
		}
	}
	h := opsHarness(t)
	expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("a", topics, true)), 201, "")
	want := map[string]bool{"chatbot:CreateChimeWebhookConfiguration": false, "chatbot:TagResource": false, "iam:PassRole": false}
	for _, call := range h.policy.calls {
		for action := range want {
			if strings.Contains(call, " "+action+" ") {
				want[action] = true
			}
		}
		if strings.Contains(call, " iam:PassRole ") && !strings.HasSuffix(call, " arn:aws:iam::000000000000:role/chat") {
			t.Fatalf("PassRole on the wrong resource: %s", call)
		}
	}
	for action, seen := range want {
		if !seen {
			t.Fatalf("%s was not checked: %v", action, h.policy.calls)
		}
	}
}

func chatbotSinkTables(t *testing.T, h *harness) {
	t.Helper()
	inject(t, h.db, `CREATE TABLE aws_sns_messages(id TEXT PRIMARY KEY, topic_arn TEXT NOT NULL, message TEXT NOT NULL, subject TEXT NOT NULL DEFAULT '', published REAL NOT NULL)`)
}

func chatbotDeliver(t *testing.T, h *harness, topic, id string) error {
	t.Helper()
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO aws_sns_messages VALUES(?,?,?,'',1.5)`, id, topic, "body "+id); err != nil {
		t.Fatal(err)
	}
	if err := ChatbotDeliver(context.Background(), tx, topic, id); err != nil {
		return err
	}
	return tx.Commit()
}

// A publication reaches exactly the Chime configurations that name its topic,
// once each; deleting a configuration removes its deliveries.
func TestChatbotDeliverMatchesConfigurationTopics(t *testing.T) {
	h := opsHarness(t)
	chatbotSinkTables(t, h)
	a, b := "arn:aws:sns:us-east-1:000000000000:a", "arn:aws:sns:us-east-1:000000000000:b"
	expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("one", []any{a}, false)), 201, "")
	expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("two", []any{a, b}, false)), 201, "")
	// A custom action row never receives a notification.
	expect(t, h.rest("chatbot", "POST", "/create-custom-action", map[string]any{"ActionName": "x", "Definition": map[string]any{"CommandText": "echo"}}), 201, "")
	for i, topic := range []string{a, b, "arn:aws:sns:us-east-1:000000000000:c", a + "x"} {
		if err := chatbotDeliver(t, h, topic, "m"+string(rune('0'+i))); err != nil {
			t.Fatal(err)
		}
	}
	got := func(name string) string {
		list, more, err := h.engine.ChatbotSinkList(context.Background(), name)
		if err != nil || more {
			t.Fatalf("%s: %v %v", name, err, more)
		}
		var ids []string
		for _, d := range list {
			ids = append(ids, d.MessageID+"@"+d.TopicARN[len(d.TopicARN)-1:])
		}
		return strings.Join(ids, " ")
	}
	if got("one") != "m0@a" || got("two") != "m1@b m0@a" {
		t.Fatalf("one %q two %q", got("one"), got("two"))
	}
	for _, name := range []string{"", "x y", "nope", strings.Repeat("a", 129)} {
		if _, _, err := h.engine.ChatbotSinkList(context.Background(), name); err != sql.ErrNoRows {
			t.Fatalf("%q: %v", name, err)
		}
	}
	expect(t, h.rest("chatbot", "POST", "/delete-chime-webhook-configuration", map[string]any{"ChatConfigurationArn": "arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/two"}), 204, "")
	var left int
	if err := h.db.QueryRow(`SELECT count(*) FROM aws_chatbot_deliveries`).Scan(&left); err != nil || left != 1 {
		t.Fatalf("deliveries left: %d %v", left, err)
	}
}

// A database without the chatbot sink records nothing; a stored configuration
// whose document is not JSON fails the publication instead of skipping it, and
// a delivery that lost its message fails the read.
func TestChatbotDeliverRefusesDamagedState(t *testing.T) {
	plain := newHarness(t, resourceExplorer)
	tx, err := plain.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := ChatbotDeliver(context.Background(), tx, "arn:aws:sns:us-east-1:000000000000:a", "m"); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()

	h := opsHarness(t)
	chatbotSinkTables(t, h)
	topic := "arn:aws:sns:us-east-1:000000000000:a"
	expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("one", []any{topic}, false)), 201, "")
	if err := chatbotDeliver(t, h, topic, "m1"); err != nil {
		t.Fatal(err)
	}
	// Deleting the topic deletes its SNS messages; the delivery keeps its copy.
	inject(t, h.db, `DELETE FROM aws_sns_messages`)
	if list, _, err := h.engine.ChatbotSinkList(context.Background(), "one"); err != nil || len(list) != 1 || list[0].Message != "body m1" || list[0].TopicARN != topic || list[0].Published != 1.5 {
		t.Fatalf("a delivery depends on the SNS message row: %v %v", list, err)
	}
	// More kept rows than the bound is damaged state, reported instead of cut.
	for i := range chatbotSinkKeep {
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_chatbot_deliveries(config_arn,message_id,topic_arn,subject,message,published) VALUES('arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/one','x%d','t','','m',1)`, i))
	}
	if _, _, err := h.engine.ChatbotSinkList(context.Background(), "one"); err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("over-bound deliveries: %v", err)
	}
	inject(t, h.db, `UPDATE aws_catalog_resources SET document='not json' WHERE service='chatbot'`)
	if err := chatbotDeliver(t, h, topic, "m2"); err == nil {
		t.Fatal("a damaged configuration was skipped")
	}
}

// The served reference routes an unsigned Scalar Send to Chatbot, and the
// examples of the two list operations are requests the simulator accepts.
func TestChatbotReferenceRoutesUnsignedSend(t *testing.T) {
	h := opsHarness(t)
	paths := h.engine.OpenAPI()["chatbot"]["paths"].(map[string]any)
	for path, item := range paths {
		header := item.(map[string]any)["post"].(map[string]any)["parameters"].([]any)[0].(map[string]any)
		if header["name"] != "X-Simulator-Service" || header["required"] != true || header["example"] != "chatbot" || header["schema"].(map[string]any)["default"] != "chatbot" {
			t.Fatalf("%s route header: %v", path, header)
		}
	}
	for _, path := range []string{"/describe-chime-webhook-configurations", "/list-custom-actions"} {
		example := paths[path].(map[string]any)["post"].(map[string]any)["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["example"]
		if example == nil || len(example.(map[string]any)) != 0 {
			t.Fatalf("%s example: %v", path, example)
		}
		expect(t, h.rest("chatbot", "POST", path, example), 200, "")
	}
	if other := h.engine.OpenAPI()["account"]["paths"].(map[string]any); other["/getContactInformation"].(map[string]any)["post"].(map[string]any)["parameters"].([]any)[0].(map[string]any)["required"] != false {
		t.Fatal("the required route header must stay specific to the services that need it")
	}
}

// Every storage failure while recording a delivery fails the publication and
// leaves the database as it was; every storage failure while reading the sink
// is reported.
func TestChatbotSinkStorageFailures(t *testing.T) {
	prepare := func(t *testing.T, db *sql.DB) *Engine {
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{chatbot})
		if err != nil {
			t.Fatal(err)
		}
		h := &harness{t: t, db: db, engine: e, policy: &policy{deny: map[string]bool{}}}
		chatbotSinkTables(t, h)
		expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("one", []any{"arn:aws:sns:us-east-1:000000000000:a"}, false)), 201, "")
		if err := chatbotDeliver(t, h, "arn:aws:sns:us-east-1:000000000000:a", "m0"); err != nil {
			t.Fatal(err)
		}
		return e
	}
	deliver := func(t *testing.T, db *sql.DB) func(context.Context) error {
		prepare(t, db)
		inject(t, db, `INSERT INTO aws_sns_messages VALUES('m1','arn:aws:sns:us-east-1:000000000000:a','body m1','',2.5)`)
		return func(ctx context.Context) error {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := ChatbotDeliver(ctx, tx, "arn:aws:sns:us-east-1:000000000000:a", "m1"); err != nil {
				return err
			}
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM aws_chatbot_deliveries WHERE message_id='m1'`).Scan(&n); err != nil || n != 1 {
				return fmt.Errorf("delivery not recorded: %d %v", n, err)
			}
			return tx.Commit()
		}
	}
	list := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e := prepare(t, db)
		return func(ctx context.Context) error {
			_, _, err := e.ChatbotSinkList(ctx, "one")
			return err
		}
	}
	t.Run("deliver", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, deliver) })
	t.Run("list", func(t *testing.T) { sweepFaultsMode(t, faultReported, list) })
}

// A configuration keeps its newest chatbotSinkKeep deliveries and says that
// older ones were discarded; a publication whose copies would exceed the byte
// bound fails without recording anything.
func TestChatbotSinkKeepsTheNewestDeliveriesWithinItsBounds(t *testing.T) {
	h := opsHarness(t)
	chatbotSinkTables(t, h)
	topic := "arn:aws:sns:us-east-1:000000000000:a"
	expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("one", []any{topic}, false)), 201, "")
	expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("two", []any{topic}, false)), 201, "")
	for i := range chatbotSinkKeep {
		if err := chatbotDeliver(t, h, topic, fmt.Sprintf("m%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	list, dropped, err := h.engine.ChatbotSinkList(context.Background(), "one")
	if err != nil || len(list) != chatbotSinkKeep || dropped {
		t.Fatalf("at the bound: %d %v %v", len(list), dropped, err)
	}
	for i := range 3 {
		if err := chatbotDeliver(t, h, topic, fmt.Sprintf("n%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"one", "two"} {
		list, dropped, err = h.engine.ChatbotSinkList(context.Background(), name)
		if err != nil || len(list) != chatbotSinkKeep || !dropped || list[0].MessageID != "n2" || list[chatbotSinkKeep-1].MessageID != "m003" {
			t.Fatalf("%s past the bound: %d %v %v", name, len(list), dropped, err)
		}
	}
	var dropCount int
	if err := h.db.QueryRow(`SELECT dropped FROM aws_chatbot_sink_state WHERE config_arn LIKE '%/one'`).Scan(&dropCount); err != nil || dropCount != 3 {
		t.Fatalf("dropped %d %v", dropCount, err)
	}
	// Deleting the configuration clears its state; a new one starts clean.
	expect(t, h.rest("chatbot", "POST", "/delete-chime-webhook-configuration", map[string]any{"ChatConfigurationArn": "arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/one"}), 204, "")
	expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("one", []any{topic}, false)), 201, "")
	if list, dropped, err := h.engine.ChatbotSinkList(context.Background(), "one"); err != nil || len(list) != 0 || dropped {
		t.Fatalf("recreated: %v %v %v", list, dropped, err)
	}

	saved := chatbotSinkBytes
	t.Cleanup(func() { chatbotSinkBytes = saved })
	var before int
	if err := h.db.QueryRow(`SELECT count(*) FROM aws_chatbot_deliveries`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	chatbotSinkBytes = int64(before) * int64(len("body m000")) // already at the limit
	if err := chatbotDeliver(t, h, topic, "big"); !errors.Is(err, ErrChatbotSinkFull) {
		t.Fatalf("over the byte bound: %v", err)
	}
	var after int
	if err := h.db.QueryRow(`SELECT count(*) FROM aws_chatbot_deliveries`).Scan(&after); err != nil || after != before {
		t.Fatalf("a refused publication changed the deliveries: %d -> %d %v", before, after, err)
	}
}

// chatbotSinkSchemaV1 is the sink schema exactly as the first release
// (e5c18bd) created it.
const chatbotSinkSchemaV1 = `CREATE TABLE IF NOT EXISTS aws_chatbot_deliveries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 config_arn TEXT NOT NULL,
 message_id TEXT NOT NULL,
 UNIQUE(config_arn, message_id));
CREATE TRIGGER IF NOT EXISTS aws_chatbot_deliveries_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='chatbot' AND OLD.kind='chimeWebhookConfiguration'
 BEGIN DELETE FROM aws_chatbot_deliveries WHERE config_arn=OLD.arn; END`

// Deliveries written by the first release, which only referenced the SNS
// message, are upgraded at start-up: a delivery whose message exists is
// copied with it, one whose message was deleted with its topic is counted as
// discarded, and a second start changes nothing.
func TestChatbotSinkUpgradesFirstReleaseDeliveries(t *testing.T) {
	h := opsHarness(t)
	chatbotSinkTables(t, h)
	topic := "arn:aws:sns:us-east-1:000000000000:a"
	expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("one", []any{topic}, false)), 201, "")
	one := "arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/one"
	inject(t, h.db, `DROP TRIGGER aws_chatbot_deliveries_cleanup`, `DROP TABLE aws_chatbot_deliveries`, `DROP TABLE aws_chatbot_sink_state`, chatbotSinkSchemaV1,
		`INSERT INTO aws_sns_messages VALUES('kept','`+topic+`','still here','Subj',7.25)`,
		`INSERT INTO aws_chatbot_deliveries(config_arn, message_id) VALUES('`+one+`','gone'),('`+one+`','kept')`)
	restart := func() *Engine {
		cfg := h.engine.cfg
		cfg.ResourceExplorerInventory = nil
		e, err := New(h.db, cfg, []*Service{chatbot})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := restart()
	list, dropped, err := e.ChatbotSinkList(context.Background(), "one")
	if err != nil || len(list) != 1 || !dropped || list[0].MessageID != "kept" || list[0].Message != "still here" || list[0].Subject != "Subj" || list[0].TopicARN != topic || list[0].Published != 7.25 || list[0].Sequence != 2 {
		t.Fatalf("upgraded: %+v %v %v", list, dropped, err)
	}
	// New deliveries continue after the upgraded ones; the cleanup trigger is back.
	if err := chatbotDeliver(t, &harness{t: t, db: h.db, engine: e}, topic, "after"); err != nil {
		t.Fatal(err)
	}
	e = restart()
	if list, _, err := e.ChatbotSinkList(context.Background(), "one"); err != nil || len(list) != 2 || list[0].MessageID != "after" || list[0].Sequence <= 2 {
		t.Fatalf("after a second start: %+v %v", list, err)
	}
	h.engine = e
	expect(t, h.rest("chatbot", "POST", "/delete-chime-webhook-configuration", map[string]any{"ChatConfigurationArn": one}), 204, "")
	var left int
	if err := h.db.QueryRow(`SELECT (SELECT count(*) FROM aws_chatbot_deliveries)+(SELECT count(*) FROM aws_chatbot_sink_state)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("cleanup after the upgrade left %d rows: %v", left, err)
	}
	// A first-release database without the SNS store counts every delivery as discarded.
	bare := opsHarness(t)
	expect(t, bare.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("one", []any{topic}, false)), 201, "")
	inject(t, bare.db, `DROP TRIGGER aws_chatbot_deliveries_cleanup`, `DROP TABLE aws_chatbot_deliveries`, `DROP TABLE aws_chatbot_sink_state`, chatbotSinkSchemaV1,
		`INSERT INTO aws_chatbot_deliveries(config_arn, message_id) VALUES('`+one+`','m')`)
	cfg := bare.engine.cfg
	e, err = New(bare.db, cfg, []*Service{chatbot})
	if err != nil {
		t.Fatal(err)
	}
	if list, dropped, err := e.ChatbotSinkList(context.Background(), "one"); err != nil || len(list) != 0 || !dropped {
		t.Fatalf("without SNS messages: %v %v %v", list, dropped, err)
	}
}

// A storage failure during the upgrade leaves the first-release tables as
// they were, and the next start upgrades them.
func TestChatbotSinkUpgradeStorageFailures(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{chatbot})
		if err != nil {
			t.Fatal(err)
		}
		h := &harness{t: t, db: db, engine: e, policy: &policy{deny: map[string]bool{}}}
		chatbotSinkTables(t, h)
		expect(t, h.rest("chatbot", "POST", "/create-chime-webhook-configuration", chatbotChime("one", []any{"arn:aws:sns:us-east-1:000000000000:a"}, false)), 201, "")
		inject(t, db, `DROP TRIGGER aws_chatbot_deliveries_cleanup`, `DROP TABLE aws_chatbot_deliveries`, `DROP TABLE aws_chatbot_sink_state`, chatbotSinkSchemaV1,
			`INSERT INTO aws_sns_messages VALUES('kept','arn:aws:sns:us-east-1:000000000000:a','m','',1)`,
			`INSERT INTO aws_chatbot_deliveries(config_arn, message_id) VALUES('arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/one','gone'),('arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/one','kept')`)
		return func(context.Context) error { return chatbotSinkMigrate(db) }
	}
	t.Run("atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("recover", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}
