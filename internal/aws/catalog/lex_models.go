package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Amazon Lex V2 model building: intents, custom slot types and slots of the
// DRAFT version of a bot locale, the build of a locale, and numbered bot
// versions. Bots, bot locales and bot aliases are shared catalog rows; the
// rest lives in the tables below. A build stores a snapshot of the locale's
// definition; a version copies built snapshots; the runtime
// (lex_runtime.go) reads only versions. No machine learning model exists:
// see lexMatch for the deterministic utterance matching.
const lexSchema = `CREATE TABLE IF NOT EXISTS aws_lex_elements(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, locale TEXT NOT NULL, kind TEXT NOT NULL, id TEXT NOT NULL,
	intent_id TEXT NOT NULL, name TEXT NOT NULL, doc TEXT NOT NULL, created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
	PRIMARY KEY(region, bot_id, locale, kind, id),
	UNIQUE(region, bot_id, locale, kind, intent_id, name));
CREATE TABLE IF NOT EXISTS aws_lex_builds(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, locale TEXT NOT NULL, definition TEXT NOT NULL,
	PRIMARY KEY(region, bot_id, locale));
CREATE TABLE IF NOT EXISTS aws_lex_versions(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, version INTEGER NOT NULL, doc TEXT NOT NULL, created_ms INTEGER NOT NULL,
	PRIMARY KEY(region, bot_id, version));
CREATE TABLE IF NOT EXISTS aws_lex_version_counters(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, last INTEGER NOT NULL, PRIMARY KEY(region, bot_id));
CREATE TABLE IF NOT EXISTS aws_lex_sessions(
	region TEXT NOT NULL, bot_id TEXT NOT NULL, alias_id TEXT NOT NULL, locale TEXT NOT NULL, session_id TEXT NOT NULL,
	state TEXT NOT NULL, touched_ms INTEGER NOT NULL,
	PRIMARY KEY(region, bot_id, alias_id, locale, session_id))`

const (
	// lexTransitionMS is how long a build and a new version take. It is a
	// simulator choice, not an AWS duration.
	lexTransitionMS = 3000
	// Quotas of the Amazon Lex V2 "Quotas" page. The larger intent, slot
	// and slot type quotas apply to English (US), English (GB) and English
	// (AU); every other locale has the smaller one.
	lexVersionsPerBot      = 100
	lexSlotsPerIntent      = 100
	lexUtterancesPerIntent = 1500
	lexUtteranceChars      = 500
	lexValuesPerLocale     = 50000
	lexValueChars          = 500
	// lexFallbackID is the identifier the simulator gives the built-in
	// AMAZON.FallbackIntent of every locale. It is served from code.
	lexFallbackID   = "FALLBCKINT"
	lexFallbackName = "FallbackIntent"
	lexNumberType   = "AMAZON.Number"
	// Stored beside the official members of a bot locale and never
	// projected: when the last build was submitted and why it failed.
	lexBuildSince   = "SimulatorBuildSubmitted"
	lexBuildFailure = "SimulatorBuildFailure"
)

var lexLargeLocales = map[string]bool{"en_US": true, "en_GB": true, "en_AU": true}

func lexIntentQuota(locale string) int {
	if lexLargeLocales[locale] {
		return 1000
	}
	return 250
}

func lexSlotQuota(locale string) int {
	if lexLargeLocales[locale] {
		return 4000
	}
	return 2000
}

func lexSlotTypeQuota(locale string) int {
	if lexLargeLocales[locale] {
		return 250
	}
	return 100
}

func lexTransition() time.Duration { return lexTransitionMS * time.Millisecond }

// lexElement is one intent, custom slot type or slot. Doc holds the
// official members the caller set; identity and times are columns.
type lexElement struct {
	ID       string         `json:"id"`
	IntentID string         `json:"intentId,omitempty"`
	Name     string         `json:"name"`
	Doc      map[string]any `json:"doc"`
	Created  int64          `json:"created"`
	Updated  int64          `json:"updated"`
}

// lexDefinition is the whole DRAFT content of one locale.
type lexDefinition struct {
	Intents   []lexElement `json:"intents"`
	SlotTypes []lexElement `json:"slotTypes"`
	Slots     []lexElement `json:"slots"`
}

func lexDecode(text string, into any) error {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	var rest json.RawMessage
	if err := decoder.Decode(&rest); err == nil {
		return errors.New("trailing data in a stored Lex document")
	}
	return nil
}

func lexEncode(value any) (string, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func (q *request) lexBotARN(bot string) string {
	return "arn:aws:lex:" + q.region + ":" + q.e.cfg.Account + ":bot/" + bot
}

func lexPrecondition(format string, args ...any) error {
	return &fault{kind: "conflict", code: "PreconditionFailedException", message: fmt.Sprintf(format, args...)}
}

func lexNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

func lexValidation(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...))
}

func lexConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func lexQuota(format string, args ...any) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...)}
}

// lexText refuses control characters in a stored text member.
func lexText(member, value string) error {
	for _, c := range value {
		if unicode.IsControl(c) {
			return lexValidation("%s must not contain control characters.", member)
		}
	}
	return nil
}

// lexLocaleRow reads the DRAFT locale of a bot. A missing bot or locale is
// a failed precondition, as the create operations model it.
func lexLocaleRow(db querier, region, bot, locale string) (row, error) {
	parent, err := findBy(db, "lexv2-models", region, "bot", "", bot, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, lexPrecondition("Bot %s does not exist.", bot)
	}
	if err != nil {
		return row{}, err
	}
	r, err := findBy(db, "lexv2-models", region, "botLocale", parent.ID, locale, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, lexPrecondition("Locale %s does not exist in bot %s.", locale, bot)
	}
	return r, err
}

// lexBuildState evaluates the last build of a locale at a time.
func lexBuildState(document map[string]any, now time.Time) (status string, failure string, built bool, err error) {
	text, present := document[lexBuildSince].(string)
	if !present {
		return "", "", false, nil
	}
	since, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return "", "", false, errors.New("stored Lex locale has an unreadable build time")
	}
	failure, _ = document[lexBuildFailure].(string)
	switch {
	case now.Sub(since) < lexTransition():
		return "Building", failure, false, nil
	case failure != "":
		return "Failed", failure, false, nil
	}
	return "Built", "", true, nil
}

// lexLocaleView writes the evaluated build status into a locale response.
func (q *request) lexLocaleView(r row, doc map[string]any) {
	if q.op.Kind == Delete {
		return
	}
	status, failure, _, err := lexBuildState(r.Document, q.now())
	if err != nil {
		q.lexErr = err
		return
	}
	if status == "" {
		return
	}
	doc["botLocaleStatus"] = status
	doc["lastBuildSubmittedDateTime"] = r.Document[lexBuildSince]
	if failure != "" {
		doc["failureReasons"] = []any{failure}
	}
}

// lexExecute runs a Lex operation and fails it when a returned record could
// not be evaluated.
func (q *request) lexExecute() (map[string]any, error) {
	var out map[string]any
	var err error
	if q.op.Handle != nil {
		out, err = q.op.Handle(q)
	} else {
		out, err = q.executeKind()
	}
	if err == nil && q.lexErr != nil {
		return nil, q.lexErr
	}
	return out, err
}

// lexDependents lists, per operation, the further actions the service
// authorization reference (Operations[].AuthorizedActions of lex.json) lists
// for it and names the bot resource for. Each is checked on the bot ARN the
// operation is authorized against, or for DeleteBotAlias on the alias ARN.
var lexDependents = map[string][]string{
	"DeleteBot":       {"DeleteBotChannel", "DeleteBotLocale", "DeleteBotVersion", "DeleteCustomVocabulary", "DeleteIntent", "DeleteResourcePolicy", "DeleteSlot", "DeleteSlotType"},
	"DeleteBotLocale": {"DeleteCustomVocabulary", "DeleteIntent", "DeleteSlot", "DeleteSlotType"},
	"DeleteBotAlias":  {"DeleteResourcePolicy"},
	"CreateBot":       {"DescribeBotVersion"},
	"DescribeBot":     {"DescribeBotVersion"},
	"UpdateBot":       {"DescribeBotVersion"},
}

// lexAliasDependents names the alias action the reference lists for an
// operation of a bot; the reference gives it only the bot alias resource, so
// it is checked on the ARN of every alias the bot has.
var lexAliasDependents = map[string]string{
	"CreateBot": "DescribeBotAlias", "DescribeBot": "DescribeBotAlias", "UpdateBot": "DescribeBotAlias",
	"DescribeBotVersion": "DescribeBotAlias", "DeleteBot": "DeleteBotAlias",
}

// lexAuthorize checks the operation's own action and then its dependent
// actions, all before anything is read for or changed by the request.
func (q *request) lexAuthorize(resource string) error {
	if err := q.authorizeAction("lex:"+q.op.action(), resource); err != nil {
		return err
	}
	for _, action := range lexDependents[q.op.Name] {
		if err := q.authorizeAction("lex:"+action, resource); err != nil {
			return err
		}
	}
	action, ok := lexAliasDependents[q.op.Name]
	bot, isBot := strings.CutPrefix(resource, q.lexBotARN(""))
	if !ok || !isBot || q.op.Name == "CreateBot" {
		// A bot being created has no aliases yet.
		return nil
	}
	aliases, err := lexAliasIDs(q.e.store.db, q.region, bot)
	if err != nil {
		return err
	}
	for _, alias := range aliases {
		if err := q.authorizeAction("lex:"+action, q.lexAliasARN(bot, alias)); err != nil {
			return err
		}
	}
	if q.op.Name == "DeleteBot" {
		q.lexAliases = aliases
	}
	return nil
}

func lexAliasIDs(db querier, region, bot string) ([]string, error) {
	rows, err := db.Query("SELECT id FROM aws_catalog_resources WHERE service='lexv2-models' AND region=? AND kind='botAlias' AND parent=? ORDER BY id", region, bot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// lexBotInUse refuses deleting a bot that has aliases unless
// skipResourceInUseCheck is true, and then only when the aliases are the ones
// lex:DeleteBotAlias was authorized on.
func lexBotInUse(q *request, tx querier, r row) error {
	aliases, err := lexAliasIDs(tx, r.Region, r.ID)
	if err != nil || len(aliases) == 0 {
		return err
	}
	if skip, _ := q.input["skipResourceInUseCheck"].(bool); !skip {
		return lexPrecondition("Bot %s has %d aliases; delete them first or set skipResourceInUseCheck to true.", r.ID, len(aliases))
	}
	if !slices.Equal(aliases, q.lexAliases) {
		return lexConflict("The aliases of bot %s changed while it was being deleted; retry the request.", r.ID)
	}
	return nil
}

// lexDeleting runs in the delete transaction of a bot, locale or alias row
// and removes what the Lex tables hold for it.
func lexDeleting(tx *sql.Tx, r row) error {
	if r.Service != "lexv2-models" {
		return nil
	}
	statements := map[string][]string{
		"bot": {"DELETE FROM aws_lex_elements WHERE region=? AND bot_id=?", "DELETE FROM aws_lex_builds WHERE region=? AND bot_id=?",
			"DELETE FROM aws_lex_versions WHERE region=? AND bot_id=?", "DELETE FROM aws_lex_version_counters WHERE region=? AND bot_id=?",
			"DELETE FROM aws_lex_sessions WHERE region=? AND bot_id=?"},
		"botLocale": {"DELETE FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=?", "DELETE FROM aws_lex_builds WHERE region=? AND bot_id=? AND locale=?"},
		"botAlias":  {"DELETE FROM aws_lex_sessions WHERE region=? AND bot_id=? AND alias_id=?"},
	}[r.Kind]
	for _, statement := range statements {
		args := []any{r.Region, r.Parent}
		switch r.Kind {
		case "bot":
			args = []any{r.Region, r.ID}
		case "botLocale":
			args = append(args, r.Name)
		case "botAlias":
			args = append(args, r.ID)
		}
		if _, err := tx.Exec(statement, args...); err != nil {
			return err
		}
	}
	return nil
}

// --- element storage

const lexElementColumns = "id, intent_id, name, doc, created_ms, updated_ms"

func scanLexElement(scan func(...any) error) (lexElement, error) {
	var e lexElement
	var doc string
	if err := scan(&e.ID, &e.IntentID, &e.Name, &doc, &e.Created, &e.Updated); err != nil {
		return e, err
	}
	if err := lexDecode(doc, &e.Doc); err != nil {
		return e, err
	}
	return e, nil
}

func lexElements(db querier, region, bot, locale, kind, intent string) ([]lexElement, error) {
	query := "SELECT " + lexElementColumns + " FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind=?"
	args := []any{region, bot, locale, kind}
	if intent != "" {
		query += " AND intent_id=?"
		args = append(args, intent)
	}
	rows, err := db.Query(query+" ORDER BY created_ms, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []lexElement{}
	for rows.Next() {
		e, err := scanLexElement(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func lexElementByID(db querier, region, bot, locale, kind, intent, id string) (lexElement, error) {
	return scanLexElement(db.QueryRow("SELECT "+lexElementColumns+" FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind=? AND intent_id=? AND id=?",
		region, bot, locale, kind, intent, id).Scan)
}

func lexCount(tx querier, query string, args ...any) (int, error) {
	var n int
	err := tx.QueryRow(query, args...).Scan(&n)
	return n, err
}

// lexDraftDefinition reads the whole DRAFT content of a locale.
func lexDraftDefinition(db querier, region, bot, locale string) (lexDefinition, error) {
	var d lexDefinition
	var err error
	if d.Intents, err = lexElements(db, region, bot, locale, "intent", ""); err != nil {
		return d, err
	}
	if d.SlotTypes, err = lexElements(db, region, bot, locale, "slotType", ""); err != nil {
		return d, err
	}
	d.Slots, err = lexElements(db, region, bot, locale, "slot", "")
	return d, err
}

// --- shared input rules

// lexMessages accepts a prompt or response made of exactly one message group
// with one plain-text message and no variations: the simulator sends that
// message and never chooses among several.
func lexMessages(member string, groups any) error {
	list, _ := groups.([]any)
	if len(list) != 1 {
		return lexValidation("%s must hold exactly one message group: the simulator does not choose among several.", member)
	}
	group, _ := list[0].(map[string]any)
	if variations, ok := group["variations"].([]any); ok && len(variations) > 0 {
		return lexValidation("%s: message variations are not supported by the simulator.", member)
	}
	message, _ := group["message"].(map[string]any)
	for key := range message {
		if key != "plainTextMessage" {
			return lexValidation("%s: only plainTextMessage messages are supported by the simulator.", member)
		}
	}
	text, _ := lookupPath(message, "plainTextMessage.value").(string)
	if text == "" {
		return lexValidation("%s needs a plainTextMessage.", member)
	}
	return lexText(member, text)
}

func lexOnly(member string, value any, allowed ...string) error {
	object, _ := value.(map[string]any)
	for key := range object {
		found := false
		for _, a := range allowed {
			found = found || key == a
		}
		if !found {
			return lexValidation("%s.%s is not supported by the simulator.", member, key)
		}
	}
	return nil
}

var lexSlotReference = regexp.MustCompile(`\{([^{}]*)\}`)
var lexNamePattern = regexp.MustCompile(`^([0-9a-zA-Z][_-]?){1,100}$`)

func lexIntentInput(input map[string]any) error {
	if err := refuseMembers(input, "ValidationException", "not supported by the simulator: it needs a confirmation, context, search or generative engine the simulator does not have.",
		"parentIntentSignature", "intentConfirmationSetting", "kendraConfiguration", "initialResponseSetting", "qnAIntentConfiguration", "qInConnectIntentConfiguration"); err != nil {
		return err
	}
	for _, member := range []string{"inputContexts", "outputContexts"} {
		if list, ok := input[member].([]any); ok && len(list) > 0 {
			return lexValidation("%s is not supported by the simulator: contexts are not tracked.", member)
		}
	}
	for _, member := range []string{"dialogCodeHook", "fulfillmentCodeHook"} {
		if hook, ok := input[member].(map[string]any); ok {
			if enabled, _ := hook["enabled"].(bool); enabled {
				return lexValidation("%s.enabled must be false: the simulator invokes no Lambda function.", member)
			}
			if err := lexOnly(member, hook, "enabled"); err != nil {
				return err
			}
		}
	}
	if closing, ok := input["intentClosingSetting"].(map[string]any); ok {
		if err := lexOnly("intentClosingSetting", closing, "closingResponse", "active"); err != nil {
			return err
		}
		if response, ok := closing["closingResponse"].(map[string]any); ok {
			if err := lexOnly("intentClosingSetting.closingResponse", response, "messageGroups", "allowInterrupt"); err != nil {
				return err
			}
			if err := lexMessages("intentClosingSetting.closingResponse", response["messageGroups"]); err != nil {
				return err
			}
		}
	}
	for _, member := range []string{"description", "intentDisplayName"} {
		if text, ok := input[member].(string); ok {
			if err := lexText(member, text); err != nil {
				return err
			}
		}
	}
	utterances, _ := input["sampleUtterances"].([]any)
	if len(utterances) > lexUtterancesPerIntent {
		return lexQuota("An intent holds at most %d sample utterances.", lexUtterancesPerIntent)
	}
	for _, value := range utterances {
		text, _ := lookupPath(value.(map[string]any), "utterance").(string)
		if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > lexUtteranceChars {
			return lexValidation("A sample utterance holds 1 to %d characters.", lexUtteranceChars)
		}
		if err := lexText("sampleUtterances", text); err != nil {
			return err
		}
		if strings.Count(text, "{") != strings.Count(text, "}") || len(lexSlotReference.FindAllString(text, -1)) != strings.Count(text, "{") {
			return lexValidation("Sample utterance %q has unbalanced braces.", text)
		}
		for _, match := range lexSlotReference.FindAllStringSubmatch(text, -1) {
			if !lexNamePattern.MatchString(match[1]) {
				return lexValidation("Sample utterance %q names an invalid slot {%s}.", text, match[1])
			}
		}
	}
	return nil
}

func lexSlotTypeInput(input map[string]any) error {
	if err := refuseMembers(input, "ValidationException", "not supported by the simulator.", "parentSlotTypeSignature", "externalSourceSetting", "compositeSlotTypeSetting"); err != nil {
		return err
	}
	if text, ok := input["description"].(string); ok {
		if err := lexText("description", text); err != nil {
			return err
		}
	}
	values, _ := input["slotTypeValues"].([]any)
	if len(values) == 0 {
		return lexValidation("A custom slot type needs slotTypeValues: the simulator resolves slot values only from them.")
	}
	for _, value := range values {
		entry := value.(map[string]any)
		texts := []any{lookupPath(entry, "sampleValue.value")}
		synonyms, _ := entry["synonyms"].([]any)
		for _, synonym := range synonyms {
			texts = append(texts, lookupPath(synonym.(map[string]any), "value"))
		}
		for _, text := range texts {
			value, _ := text.(string)
			if strings.TrimSpace(value) == "" || utf8.RuneCountInString(value) > lexValueChars {
				return lexValidation("A slot type value holds 1 to %d characters.", lexValueChars)
			}
			if err := lexText("slotTypeValues", value); err != nil {
				return err
			}
		}
	}
	// The quota of 10,000 values and synonyms per slot type cannot be
	// reached: a catalog request holds at most maxNodes JSON values.
	if setting, ok := input["valueSelectionSetting"].(map[string]any); ok {
		if err := lexOnly("valueSelectionSetting", setting, "resolutionStrategy"); err != nil {
			return err
		}
		if setting["resolutionStrategy"] == "Concatenation" {
			return lexValidation("valueSelectionSetting.resolutionStrategy Concatenation is not supported by the simulator.")
		}
	}
	return nil
}

func lexSlotInput(input map[string]any) error {
	if err := refuseMembers(input, "ValidationException", "not supported by the simulator.", "obfuscationSetting", "subSlotSetting"); err != nil {
		return err
	}
	if multiple, ok := input["multipleValuesSetting"].(map[string]any); ok {
		if allow, _ := multiple["allowMultipleValues"].(bool); allow {
			return lexValidation("multipleValuesSetting.allowMultipleValues is not supported by the simulator.")
		}
	}
	if text, ok := input["description"].(string); ok {
		if err := lexText("description", text); err != nil {
			return err
		}
	}
	slotType, _ := input["slotTypeId"].(string)
	if slotType == "" {
		return lexValidation("slotTypeId is required: the simulator resolves values only through a slot type.")
	}
	if strings.HasPrefix(slotType, "AMAZON.") && slotType != lexNumberType {
		return lexValidation("Built-in slot type %s is not supported by the simulator; use AMAZON.Number or a custom slot type.", slotType)
	}
	setting, _ := input["valueElicitationSetting"].(map[string]any)
	if err := lexOnly("valueElicitationSetting", setting, "slotConstraint", "promptSpecification"); err != nil {
		return err
	}
	prompt, hasPrompt := setting["promptSpecification"].(map[string]any)
	if setting["slotConstraint"] == "Required" && !hasPrompt {
		return lexValidation("A required slot needs valueElicitationSetting.promptSpecification.")
	}
	if hasPrompt {
		if err := lexOnly("valueElicitationSetting.promptSpecification", prompt, "messageGroups", "maxRetries", "allowInterrupt", "messageSelectionStrategy"); err != nil {
			return err
		}
		if err := lexMessages("valueElicitationSetting.promptSpecification", prompt["messageGroups"]); err != nil {
			return err
		}
	}
	return nil
}

// --- handlers for intents, slot types and slots

type lexElementKind struct {
	kind, idMember, nameMember, label string
	// output names the members of the official description the element
	// keeps in its document.
	members []string
}

var (
	lexIntentKind = lexElementKind{"intent", "intentId", "intentName", "Intent", []string{"intentDisplayName", "description", "sampleUtterances", "dialogCodeHook",
		"fulfillmentCodeHook", "slotPriorities", "intentClosingSetting"}}
	lexSlotTypeKind = lexElementKind{"slotType", "slotTypeId", "slotTypeName", "Slot type", []string{"description", "slotTypeValues", "valueSelectionSetting"}}
	lexSlotKind     = lexElementKind{"slot", "slotId", "slotName", "Slot", []string{"description", "slotTypeId", "valueElicitationSetting", "multipleValuesSetting"}}
)

func lexKindOf(op string) lexElementKind {
	switch {
	case strings.Contains(op, "SlotType"):
		return lexSlotTypeKind
	case strings.Contains(op, "Slot"):
		return lexSlotKind
	}
	return lexIntentKind
}

// lexElementOutput builds the official description of one element.
func (q *request) lexElementOutput(k lexElementKind, bot, version, locale string, e lexElement) map[string]any {
	out := map[string]any{k.idMember: e.ID, k.nameMember: e.Name, "botId": bot, "botVersion": version, "localeId": locale,
		"creationDateTime": time.UnixMilli(e.Created).UTC().Format(time.RFC3339Nano), "lastUpdatedDateTime": time.UnixMilli(e.Updated).UTC().Format(time.RFC3339Nano)}
	if k.kind == "slot" {
		out["intentId"] = e.IntentID
	}
	for _, member := range k.members {
		if value, ok := e.Doc[member]; ok && value != nil {
			out[member] = value
		}
	}
	if e.ID == lexFallbackID {
		out["parentIntentSignature"] = "AMAZON.FallbackIntent"
	}
	return out
}

func (q *request) lexProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	if q.official.Output == "" {
		return map[string]any{}, nil
	}
	raw, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode Lex output")
	}
	return raw.(map[string]any), nil
}

func lexFallback(created int64) lexElement {
	return lexElement{ID: lexFallbackID, Name: lexFallbackName, Doc: map[string]any{"description": "Default intent when no other intent matches"}, Created: created, Updated: created}
}

func lexMillis(document map[string]any, member string) int64 {
	text, _ := document[member].(string)
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return 0
	}
	return at.UnixMilli()
}

// lexElementOp implements the Create, Describe, List, Update and Delete
// operations of intents, slot types and slots in the DRAFT version.
func lexElementOp(q *request) (map[string]any, error) {
	k := lexKindOf(q.op.Name)
	bot, _ := q.input["botId"].(string)
	version, _ := q.input["botVersion"].(string)
	locale, _ := q.input["localeId"].(string)
	// intent is the owning intent of a slot; intents and slot types have none.
	intent := ""
	if k.kind == "slot" {
		intent, _ = q.input["intentId"].(string)
	}
	verb := ""
	for _, prefix := range []string{"Create", "Describe", "List", "Update", "Delete"} {
		if strings.HasPrefix(q.op.Name, prefix) {
			verb = prefix
		}
	}
	if err := q.authorize(q.lexBotARN(bot)); err != nil {
		return nil, err
	}
	// The model's pattern admits only DRAFT for the writes; a Describe or
	// List of a numbered version is refused.
	if version != "DRAFT" {
		return nil, lexNotFound("The simulator serves %ss of the DRAFT version only; version %s is readable through its aliases.", strings.ToLower(k.label), version)
	}
	switch verb {
	case "Describe":
		var out map[string]any
		err := q.lexRead(func(tx querier) error {
			locRow, err := lexLocaleRow(tx, q.region, bot, locale)
			if err != nil {
				return lexAsNotFound(err)
			}
			if k.kind == "slot" {
				if _, err := lexElementByID(tx, q.region, bot, locale, "intent", "", intent); errors.Is(err, sql.ErrNoRows) {
					return lexNotFound("Intent %s does not exist.", intent)
				} else if err != nil {
					return err
				}
			}
			id, _ := q.input[k.idMember].(string)
			if k.kind == "intent" && id == lexFallbackID {
				out = q.lexElementOutput(k, bot, version, locale, lexFallback(lexMillis(locRow.Document, "creationDateTime")))
				return nil
			}
			e, err := lexElementByID(tx, q.region, bot, locale, k.kind, intent, id)
			if errors.Is(err, sql.ErrNoRows) {
				return lexNotFound("%s %s does not exist.", k.label, id)
			}
			if err != nil {
				return err
			}
			out = q.lexElementOutput(k, bot, version, locale, e)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return q.lexProject(out)
	case "List":
		return q.lexListElements(k, bot, version, locale, intent)
	case "Delete":
		id, _ := q.input[k.idMember].(string)
		if k.kind == "intent" && id == lexFallbackID {
			return nil, lexValidation("The built-in AMAZON.FallbackIntent cannot be deleted.")
		}
		err := q.commit(func(tx *sql.Tx) error {
			if _, err := lexLocaleRow(tx, q.region, bot, locale); err != nil {
				return err
			}
			if _, err := lexElementByID(tx, q.region, bot, locale, k.kind, intent, id); errors.Is(err, sql.ErrNoRows) {
				return lexPrecondition("%s %s does not exist.", k.label, id)
			} else if err != nil {
				return err
			}
			switch k.kind {
			case "slotType":
				n, err := lexCount(tx, "SELECT count(*) FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind='slot' AND json_extract(doc,'$.slotTypeId')=?", q.region, bot, locale, id)
				if err != nil {
					return err
				}
				if skip, _ := q.input["skipResourceInUseCheck"].(bool); n > 0 && !skip {
					return lexPrecondition("Slot type %s is used by %d slots; set skipResourceInUseCheck to true to delete it anyway.", id, n)
				}
			case "intent":
				if _, err := tx.Exec("DELETE FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind='slot' AND intent_id=?", q.region, bot, locale, id); err != nil {
					return err
				}
			case "slot":
				if err := lexDropPriority(tx, q.region, bot, locale, intent, id, q.now()); err != nil {
					return err
				}
			}
			return exactlyOne(tx.Exec("DELETE FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind=? AND intent_id=? AND id=?", q.region, bot, locale, k.kind, intent, id))
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	}
	// Create or Update.
	name, _ := q.input[k.nameMember].(string)
	doc := map[string]any{}
	for _, member := range k.members {
		if value, ok := q.input[member]; ok {
			doc[member] = stored(value)
		}
	}
	var saved lexElement
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := lexLocaleRow(tx, q.region, bot, locale); err != nil {
			return err
		}
		if k.kind == "slot" {
			if _, err := lexElementByID(tx, q.region, bot, locale, "intent", "", intent); errors.Is(err, sql.ErrNoRows) {
				return lexPrecondition("Intent %s does not exist.", intent)
			} else if err != nil {
				return err
			}
			if slotType, _ := doc["slotTypeId"].(string); slotType != lexNumberType {
				if _, err := lexElementByID(tx, q.region, bot, locale, "slotType", "", slotType); errors.Is(err, sql.ErrNoRows) {
					return lexPrecondition("Slot type %s does not exist.", slotType)
				} else if err != nil {
					return err
				}
			}
		}
		if id, _ := q.input[k.idMember].(string); k.kind == "intent" && verb == "Update" && id == lexFallbackID {
			return lexValidation("The built-in AMAZON.FallbackIntent cannot be changed by the simulator.")
		}
		if k.kind == "intent" && name == lexFallbackName {
			return lexConflict("The intent name %s is used by the built-in AMAZON.FallbackIntent.", name)
		}
		now := q.now().UnixMilli()
		if verb == "Create" {
			if err := lexElementQuota(tx, k, q.region, bot, locale, intent, doc); err != nil {
				return err
			}
			id, err := lexID()
			if err != nil {
				return err
			}
			saved = lexElement{ID: id, IntentID: intent, Name: name, Doc: doc, Created: now, Updated: now}
		} else {
			id, _ := q.input[k.idMember].(string)
			previous, err := lexElementByID(tx, q.region, bot, locale, k.kind, intent, id)
			if errors.Is(err, sql.ErrNoRows) {
				return lexPrecondition("%s %s does not exist.", k.label, id)
			}
			if err != nil {
				return err
			}
			if k.kind == "intent" {
				if err := lexCheckPriorities(tx, q.region, bot, locale, id, doc["slotPriorities"]); err != nil {
					return err
				}
			}
			if k.kind == "slotType" {
				if err := lexValuesQuota(tx, q.region, bot, locale, id, doc); err != nil {
					return err
				}
			}
			saved = lexElement{ID: id, IntentID: intent, Name: name, Doc: doc, Created: previous.Created, Updated: now}
		}
		text, err := lexEncode(saved.Doc)
		if err != nil {
			return err
		}
		if verb == "Create" {
			err = exactlyOne(tx.Exec("INSERT INTO aws_lex_elements(region,bot_id,locale,kind,id,intent_id,name,doc,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?,?,?,?)",
				q.region, bot, locale, k.kind, saved.ID, intent, name, text, saved.Created, saved.Updated))
		} else {
			err = exactlyOne(tx.Exec("UPDATE aws_lex_elements SET name=?, doc=?, updated_ms=? WHERE region=? AND bot_id=? AND locale=? AND kind=? AND intent_id=? AND id=?",
				name, text, saved.Updated, q.region, bot, locale, k.kind, intent, saved.ID))
		}
		var f *fault
		if errors.As(err, &f) && f.kind == "conflict" {
			return lexConflict("%s name %s is already used in this %s.", k.label, name, map[bool]string{true: "intent", false: "locale"}[k.kind == "slot"])
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	out := q.lexElementOutput(k, bot, version, locale, saved)
	if verb == "Create" {
		delete(out, "lastUpdatedDateTime")
	}
	return q.lexProject(out)
}

// lexRead runs reads that join several rows in one transaction, so a
// concurrent delete gives the documented not-found error.
func (q *request) lexRead(read func(querier) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := read(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func lexAsNotFound(err error) error {
	var f *fault
	if errors.As(err, &f) && f.code == "PreconditionFailedException" {
		return lexNotFound("%s", f.message)
	}
	return err
}

func lexElementQuota(tx querier, k lexElementKind, region, bot, locale, intent string, doc map[string]any) error {
	switch k.kind {
	case "intent":
		n, err := lexCount(tx, "SELECT count(*) FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind='intent'", region, bot, locale)
		if err != nil {
			return err
		}
		// The built-in fallback intent counts as one of the locale's intents.
		if n+1 >= lexIntentQuota(locale) {
			return lexQuota("Locale %s holds at most %d intents.", locale, lexIntentQuota(locale))
		}
	case "slotType":
		n, err := lexCount(tx, "SELECT count(*) FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind='slotType'", region, bot, locale)
		if err != nil {
			return err
		}
		if n >= lexSlotTypeQuota(locale) {
			return lexQuota("Locale %s holds at most %d custom slot types.", locale, lexSlotTypeQuota(locale))
		}
		return lexValuesQuota(tx, region, bot, locale, "", doc)
	case "slot":
		n, err := lexCount(tx, "SELECT count(*) FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind='slot' AND intent_id=?", region, bot, locale, intent)
		if err != nil {
			return err
		}
		if n >= lexSlotsPerIntent {
			return lexQuota("An intent holds at most %d slots.", lexSlotsPerIntent)
		}
		total, err := lexCount(tx, "SELECT count(*) FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=? AND kind='slot'", region, bot, locale)
		if err != nil {
			return err
		}
		if total >= lexSlotQuota(locale) {
			return lexQuota("Locale %s holds at most %d slots.", locale, lexSlotQuota(locale))
		}
	}
	return nil
}

func lexValueCount(doc map[string]any) int {
	values, _ := doc["slotTypeValues"].([]any)
	n := 0
	for _, value := range values {
		synonyms, _ := value.(map[string]any)["synonyms"].([]any)
		n += 1 + len(synonyms)
	}
	return n
}

// lexValuesQuota applies the per-locale quota of custom slot type values and
// synonyms, counting every other slot type of the locale.
func lexValuesQuota(tx querier, region, bot, locale, except string, doc map[string]any) error {
	others, err := lexElements(tx, region, bot, locale, "slotType", "")
	if err != nil {
		return err
	}
	total := lexValueCount(doc)
	for _, other := range others {
		if other.ID != except {
			total += lexValueCount(other.Doc)
		}
	}
	if total > lexValuesPerLocale {
		return lexQuota("Locale %s holds at most %d slot type values and synonyms.", locale, lexValuesPerLocale)
	}
	return nil
}

// lexCheckPriorities requires every slotPriorities entry to name a slot of
// the intent, once.
func lexCheckPriorities(tx querier, region, bot, locale, intent string, priorities any) error {
	list, _ := priorities.([]any)
	seen := map[string]bool{}
	for _, entry := range list {
		id, _ := entry.(map[string]any)["slotId"].(string)
		if seen[id] {
			return lexValidation("Slot %s is listed twice in slotPriorities.", id)
		}
		seen[id] = true
		if _, err := lexElementByID(tx, region, bot, locale, "slot", intent, id); errors.Is(err, sql.ErrNoRows) {
			return lexPrecondition("Slot %s is not a slot of intent %s.", id, intent)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// lexDropPriority removes a deleted slot from its intent's slotPriorities.
func lexDropPriority(tx *sql.Tx, region, bot, locale, intent, slot string, now time.Time) error {
	e, err := lexElementByID(tx, region, bot, locale, "intent", "", intent)
	if err != nil {
		return err
	}
	list, _ := e.Doc["slotPriorities"].([]any)
	kept := []any{}
	for _, entry := range list {
		if id, _ := entry.(map[string]any)["slotId"].(string); id != slot {
			kept = append(kept, entry)
		}
	}
	if len(kept) == len(list) {
		return nil
	}
	e.Doc["slotPriorities"] = kept
	text, err := lexEncode(e.Doc)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE aws_lex_elements SET doc=?, updated_ms=? WHERE region=? AND bot_id=? AND locale=? AND kind='intent' AND id=?", text, now.UnixMilli(), region, bot, locale, intent))
}

// lexID generates a 10-character element identifier, the form the model's
// identifier patterns take.
func lexID() (string, error) { return newID("alnum:10", "") }

// lexListElements serves ListIntents, ListSlotTypes and ListSlots with the
// documented sort and filter members and an opaque page token.
func (q *request) lexListElements(k lexElementKind, bot, version, locale, intent string) (map[string]any, error) {
	var items []lexElement
	err := q.lexRead(func(tx querier) error {
		locRow, err := lexLocaleRow(tx, q.region, bot, locale)
		if err != nil {
			return lexAsNotFound(err)
		}
		if k.kind == "slot" {
			if _, err := lexElementByID(tx, q.region, bot, locale, "intent", "", intent); errors.Is(err, sql.ErrNoRows) {
				return lexNotFound("Intent %s does not exist.", intent)
			} else if err != nil {
				return err
			}
		}
		if items, err = lexElements(tx, q.region, bot, locale, k.kind, intent); err != nil {
			return err
		}
		if k.kind == "intent" {
			items = append([]lexElement{lexFallback(lexMillis(locRow.Document, "creationDateTime"))}, items...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if filters, ok := q.input["filters"].([]any); ok {
		filter := filters[0].(map[string]any)
		wanted := filter["values"].([]any)[0].(string)
		kept := items[:0]
		for _, e := range items {
			if filter["operator"] == "EQ" && e.Name == wanted || filter["operator"] == "CO" && strings.Contains(e.Name, wanted) {
				kept = append(kept, e)
			}
		}
		items = kept
	}
	if sortBy, ok := q.input["sortBy"].(map[string]any); ok {
		byName := strings.HasSuffix(sortBy["attribute"].(string), "Name")
		sort.SliceStable(items, func(i, j int) bool {
			a, b := items[i], items[j]
			if byName {
				return a.Name < b.Name
			}
			return a.Updated < b.Updated || a.Updated == b.Updated && a.ID < b.ID
		})
		if sortBy["order"] == "Descending" {
			slices.Reverse(items)
		}
	}
	scope := strings.Join([]string{bot, locale, intent, fmt.Sprint(q.input["filters"]), fmt.Sprint(q.input["sortBy"])}, "\x00")
	page, next, err := q.lexPage(len(items), scope)
	if err != nil {
		return nil, err
	}
	summaries := []any{}
	for _, e := range items[page[0]:page[1]] {
		full := q.lexElementOutput(k, bot, version, locale, e)
		if k.kind == "slot" {
			setting, _ := e.Doc["valueElicitationSetting"].(map[string]any)
			full["slotConstraint"] = setting["slotConstraint"]
			if prompt, ok := setting["promptSpecification"]; ok {
				full["valueElicitationPromptSpecification"] = prompt
			}
		}
		summaries = append(summaries, full)
	}
	out := map[string]any{"botId": bot, "botVersion": version, "localeId": locale, map[string]string{"intent": "intentSummaries", "slotType": "slotTypeSummaries", "slot": "slotSummaries"}[k.kind]: summaries}
	if k.kind == "slot" {
		out["intentId"] = intent
	}
	if next != "" {
		out["nextToken"] = next
	}
	return q.lexProject(out)
}

// lexPage applies maxResults (default 100, a simulator choice: the model
// states only the range 1 to 1000) and an opaque token bound to the
// operation, Region and request scope.
func (q *request) lexPage(total int, scope string) ([2]int, string, error) {
	size := 100
	if n, ok := q.input["maxResults"].(int64); ok {
		size = int(n)
	}
	start := 0
	if token, ok := q.input["nextToken"].(string); ok && token != "" {
		after, valid := pageAfter(token, q.op.Name, q.region, scope)
		// A valid token never points past the list, which is far below MaxInt32.
		if !valid || after > int64(total) || after > math.MaxInt32 {
			return [2]int{}, "", lexValidation("The nextToken is not valid for this request.")
		}
		start = int(after)
	}
	end := min(start+size, total)
	next := ""
	if end < total {
		next = pageToken(q.op.Name, q.region, scope, int64(end))
	}
	return [2]int{start, end}, next, nil
}

// --- build

// lexBuildLocale snapshots the DRAFT definition of a locale and checks what
// the runtime depends on. The build is Building for lexTransitionMS, then
// Built or Failed; a failure reason is decided now, from the snapshot.
func lexBuildLocale(q *request) (map[string]any, error) {
	bot, _ := q.input["botId"].(string)
	locale, _ := q.input["localeId"].(string)
	if err := q.authorize(q.lexBotARN(bot)); err != nil {
		return nil, err
	}
	// The model's pattern admits only DRAFT as botVersion.
	now := q.now()
	err := q.commit(func(tx *sql.Tx) error {
		r, err := lexLocaleRow(tx, q.region, bot, locale)
		if err != nil {
			return err
		}
		status, _, _, err := lexBuildState(r.Document, now)
		if err != nil {
			return err
		}
		if status == "Building" {
			return lexConflict("Locale %s is already building.", locale)
		}
		definition, err := lexDraftDefinition(tx, q.region, bot, locale)
		if err != nil {
			return err
		}
		failure := lexBuildCheck(definition)
		text, err := lexEncode(definition)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO aws_lex_builds(region,bot_id,locale,definition) VALUES(?,?,?,?)
			ON CONFLICT(region,bot_id,locale) DO UPDATE SET definition=excluded.definition`, q.region, bot, locale, text); err != nil {
			return err
		}
		r.Document[lexBuildSince] = now.Format(time.RFC3339Nano)
		r.Document[lexBuildFailure] = failure
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.lexProject(map[string]any{"botId": bot, "botVersion": "DRAFT", "localeId": locale, "botLocaleStatus": "Building",
		"lastBuildSubmittedDateTime": now.Format(time.RFC3339Nano)})
}

// lexBuildCheck reports the first reason the runtime could not use a
// definition: a sample utterance naming a slot the intent does not have.
func lexBuildCheck(d lexDefinition) string {
	types := map[string]bool{lexNumberType: true}
	for _, slotType := range d.SlotTypes {
		types[slotType.ID] = true
	}
	for _, slot := range d.Slots {
		if slotType, _ := slot.Doc["slotTypeId"].(string); !types[slotType] {
			return fmt.Sprintf("Slot %s uses slot type %s, which no longer exists.", slot.Name, slotType)
		}
	}
	for _, intent := range d.Intents {
		names := map[string]bool{}
		for _, slot := range d.Slots {
			if slot.IntentID == intent.ID {
				names[slot.Name] = true
			}
		}
		utterances, _ := intent.Doc["sampleUtterances"].([]any)
		for _, value := range utterances {
			text, _ := value.(map[string]any)["utterance"].(string)
			for _, match := range lexSlotReference.FindAllStringSubmatch(text, -1) {
				if !names[match[1]] {
					return fmt.Sprintf("Intent %s: sample utterance %q names slot %s, which the intent does not have.", intent.Name, text, match[1])
				}
			}
		}
	}
	return ""
}

// --- versions

type lexVersion struct {
	Number      int64                    `json:"-"`
	Created     int64                    `json:"-"`
	Description any                      `json:"description,omitempty"`
	Bot         map[string]any           `json:"bot"`
	Locales     map[string]lexDefinition `json:"locales"`
	Sources     map[string]string        `json:"sources"`
}

func lexVersionRow(db querier, region, bot string, number int64) (lexVersion, error) {
	var v lexVersion
	var doc string
	if err := db.QueryRow("SELECT doc, created_ms FROM aws_lex_versions WHERE region=? AND bot_id=? AND version=?", region, bot, number).Scan(&doc, &v.Created); err != nil {
		return v, err
	}
	v.Number = number
	return v, lexDecode(doc, &v)
}

func lexVersionStatus(v lexVersion, now time.Time) string {
	if now.Sub(time.UnixMilli(v.Created)) < lexTransition() {
		return "Creating"
	}
	return "Available"
}

var lexBotSnapshot = []string{"botName", "roleArn", "dataPrivacy", "idleSessionTTLInSeconds", "botType"}

func lexVersionNumber(text string) (int64, bool) {
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil && n > 0 && strconv.FormatInt(n, 10) == text
}

// lexVersionOp implements CreateBotVersion, DescribeBotVersion,
// ListBotVersions and DeleteBotVersion.
func lexVersionOp(q *request) (map[string]any, error) {
	bot, _ := q.input["botId"].(string)
	if err := q.authorize(q.lexBotARN(bot)); err != nil {
		return nil, err
	}
	now := q.now()
	switch q.op.Name {
	case "CreateBotVersion":
		var v lexVersion
		err := q.commit(func(tx *sql.Tx) error {
			parent, err := findBy(tx, "lexv2-models", q.region, "bot", "", bot, "id")
			if errors.Is(err, sql.ErrNoRows) {
				return lexPrecondition("Bot %s does not exist.", bot)
			}
			if err != nil {
				return err
			}
			live, err := lexCount(tx, "SELECT count(*) FROM aws_lex_versions WHERE region=? AND bot_id=?", q.region, bot)
			if err != nil {
				return err
			}
			if live >= lexVersionsPerBot {
				return lexQuota("A bot holds at most %d versions.", lexVersionsPerBot)
			}
			v = lexVersion{Description: q.input["description"], Bot: map[string]any{}, Locales: map[string]lexDefinition{}, Sources: map[string]string{}, Created: now.UnixMilli()}
			for _, member := range lexBotSnapshot {
				if value, ok := parent.Document[member]; ok {
					v.Bot[member] = value
				}
			}
			spec, _ := q.input["botVersionLocaleSpecification"].(map[string]any)
			for locale, value := range spec {
				source, _ := value.(map[string]any)["sourceBotVersion"].(string)
				definition, err := lexSourceDefinition(tx, q.region, parent, locale, source, now)
				if err != nil {
					return err
				}
				v.Locales[locale] = definition
				v.Sources[locale] = source
			}
			var last int64
			err = tx.QueryRow("SELECT last FROM aws_lex_version_counters WHERE region=? AND bot_id=?", q.region, bot).Scan(&last)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			v.Number = last + 1
			if _, err := tx.Exec(`INSERT INTO aws_lex_version_counters(region,bot_id,last) VALUES(?,?,?)
				ON CONFLICT(region,bot_id) DO UPDATE SET last=excluded.last`, q.region, bot, v.Number); err != nil {
				return err
			}
			text, err := lexEncode(v)
			if err != nil {
				return err
			}
			return exactlyOne(tx.Exec("INSERT INTO aws_lex_versions(region,bot_id,version,doc,created_ms) VALUES(?,?,?,?,?)", q.region, bot, v.Number, text, v.Created))
		})
		if err != nil {
			return nil, err
		}
		return q.lexProject(map[string]any{"botId": bot, "description": v.Description, "botVersion": strconv.FormatInt(v.Number, 10),
			"botVersionLocaleSpecification": q.input["botVersionLocaleSpecification"], "botStatus": "Creating", "creationDateTime": now.Format(time.RFC3339Nano)})
	case "ListBotVersions":
		return q.lexListVersions(bot)
	}
	text, _ := q.input["botVersion"].(string)
	number, ok := lexVersionNumber(text)
	if !ok {
		if q.op.Name == "DescribeBotVersion" {
			return nil, lexNotFound("Bot version %s does not exist: DescribeBotVersion serves numbered versions.", text)
		}
		return nil, lexValidation("botVersion must name a numbered version.")
	}
	if q.op.Name == "DescribeBotVersion" {
		var v lexVersion
		err := q.lexRead(func(tx querier) error {
			var err error
			v, err = lexVersionRow(tx, q.region, bot, number)
			if errors.Is(err, sql.ErrNoRows) {
				return lexNotFound("Version %s of bot %s does not exist.", text, bot)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		out := map[string]any{"botId": bot, "botVersion": text, "description": v.Description, "botStatus": lexVersionStatus(v, now),
			"creationDateTime": time.UnixMilli(v.Created).UTC().Format(time.RFC3339Nano)}
		for member, value := range v.Bot {
			out[member] = value
		}
		return q.lexProject(out)
	}
	// DeleteBotVersion
	skip, _ := q.input["skipResourceInUseCheck"].(bool)
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := lexVersionRow(tx, q.region, bot, number); errors.Is(err, sql.ErrNoRows) {
			return lexPrecondition("Version %s of bot %s does not exist.", text, bot)
		} else if err != nil {
			return err
		}
		if !skip {
			n, err := lexCount(tx, "SELECT count(*) FROM aws_catalog_resources WHERE service='lexv2-models' AND region=? AND kind='botAlias' AND parent=? AND json_extract(document,'$.botVersion')=?", q.region, bot, text)
			if err != nil {
				return err
			}
			if n > 0 {
				return lexPrecondition("Version %s is used by %d aliases; delete them first or set skipResourceInUseCheck.", text, n)
			}
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_lex_versions WHERE region=? AND bot_id=? AND version=?", q.region, bot, number))
	})
	if err != nil {
		return nil, err
	}
	return q.lexProject(map[string]any{"botId": bot, "botVersion": text, "botStatus": "Deleting"})
}

// lexSourceDefinition reads the definition a new version copies for one
// locale: the last successful build of the DRAFT locale, or the locale of a
// numbered version.
func lexSourceDefinition(tx querier, region string, bot row, locale, source string, now time.Time) (lexDefinition, error) {
	var d lexDefinition
	if source == "DRAFT" {
		r, err := findBy(tx, "lexv2-models", region, "botLocale", bot.ID, locale, "name")
		if errors.Is(err, sql.ErrNoRows) {
			return d, lexPrecondition("Locale %s does not exist in the DRAFT version.", locale)
		}
		if err != nil {
			return d, err
		}
		status, _, built, err := lexBuildState(r.Document, now)
		if err != nil {
			return d, err
		}
		if !built {
			if status == "" {
				status = "NotBuilt"
			}
			return d, lexPrecondition("Locale %s is %s; build it before creating a version.", locale, status)
		}
		var text string
		if err := tx.QueryRow("SELECT definition FROM aws_lex_builds WHERE region=? AND bot_id=? AND locale=?", region, bot.ID, locale).Scan(&text); err != nil {
			return d, err
		}
		return d, lexDecode(text, &d)
	}
	number, ok := lexVersionNumber(source)
	if !ok {
		return d, lexValidation("sourceBotVersion must be DRAFT or a numbered version.")
	}
	v, err := lexVersionRow(tx, region, bot.ID, number)
	if errors.Is(err, sql.ErrNoRows) {
		return d, lexPrecondition("Version %s does not exist.", source)
	}
	if err != nil {
		return d, err
	}
	d, ok = v.Locales[locale]
	if !ok {
		return d, lexPrecondition("Version %s has no locale %s.", source, locale)
	}
	return d, nil
}

func (q *request) lexListVersions(bot string) (map[string]any, error) {
	var versions []lexVersion
	err := q.lexRead(func(tx querier) error {
		if _, err := findBy(tx, "lexv2-models", q.region, "bot", "", bot, "id"); errors.Is(err, sql.ErrNoRows) {
			return lexValidation("Bot %s does not exist.", bot)
		} else if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT version FROM aws_lex_versions WHERE region=? AND bot_id=? ORDER BY version", q.region, bot)
		if err != nil {
			return err
		}
		var numbers []int64
		for rows.Next() {
			var n int64
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return err
			}
			numbers = append(numbers, n)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, n := range numbers {
			v, err := lexVersionRow(tx, q.region, bot, n)
			if err != nil {
				return err
			}
			versions = append(versions, v)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if sortBy, ok := q.input["sortBy"].(map[string]any); ok && sortBy["order"] == "Descending" {
		for i, j := 0, len(versions)-1; i < j; i, j = i+1, j-1 {
			versions[i], versions[j] = versions[j], versions[i]
		}
	}
	page, next, err := q.lexPage(len(versions), bot+"\x00"+fmt.Sprint(q.input["sortBy"]))
	if err != nil {
		return nil, err
	}
	summaries := []any{}
	for _, v := range versions[page[0]:page[1]] {
		summaries = append(summaries, map[string]any{"botName": v.Bot["botName"], "botVersion": strconv.FormatInt(v.Number, 10), "description": v.Description,
			"botStatus": lexVersionStatus(v, q.now()), "creationDateTime": time.UnixMilli(v.Created).UTC().Format(time.RFC3339Nano)})
	}
	out := map[string]any{"botId": bot, "botVersionSummaries": summaries}
	if next != "" {
		out["nextToken"] = next
	}
	return q.lexProject(out)
}

// --- bots and aliases

// lexCreateBot checks iam:PassRole on the role the bot would assume before
// the generic create authorizes the new bot.
func lexCreateBot(q *request) (map[string]any, error) {
	if role, ok := q.input["roleArn"].(string); ok {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	return q.executeKind()
}

// lexAliasInput refuses alias settings the simulator would not honour.
func lexAliasInput(input map[string]any) error {
	if err := refuseMembers(input, "ValidationException", "not supported by the simulator: no conversation log or sentiment analysis exists.", "conversationLogSettings"); err != nil {
		return err
	}
	if sentiment, ok := input["sentimentAnalysisSettings"].(map[string]any); ok {
		if detect, _ := sentiment["detectSentiment"].(bool); detect {
			return lexValidation("sentimentAnalysisSettings.detectSentiment is not supported by the simulator.")
		}
	}
	settings, _ := input["botAliasLocaleSettings"].(map[string]any)
	for locale, value := range settings {
		if err := lexOnly("botAliasLocaleSettings."+locale, value, "enabled"); err != nil {
			return err
		}
	}
	if text, ok := input["description"].(string); ok {
		return lexText("description", text)
	}
	return nil
}

func lexAliasUpdate(input map[string]any) error {
	if err := lexAliasInput(input); err != nil {
		return err
	}
	replaceOmitted(input, "description", "botVersion", "botAliasLocaleSettings", "sentimentAnalysisSettings")
	return nil
}

// lexAliasTarget checks, in the write transaction, that an alias names an
// existing version that holds every locale the alias enables.
func lexAliasTarget(tx querier, r row) error {
	text, _ := r.Document["botVersion"].(string)
	if text == "" {
		return nil
	}
	number, _ := lexVersionNumber(text)
	v, err := lexVersionRow(tx, r.Region, r.Parent, number)
	if errors.Is(err, sql.ErrNoRows) {
		return lexPrecondition("Version %s of bot %s does not exist.", text, r.Parent)
	}
	if err != nil {
		return err
	}
	settings, _ := r.Document["botAliasLocaleSettings"].(map[string]any)
	for locale := range settings {
		if _, ok := v.Locales[locale]; !ok {
			return lexPrecondition("Version %s has no locale %s.", text, locale)
		}
	}
	return nil
}

func lexAliasUpdating(tx querier, _, next row) error { return lexAliasTarget(tx, next) }
