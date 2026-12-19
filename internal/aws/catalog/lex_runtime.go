package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Amazon Lex V2 runtime: RecognizeText, GetSession and DeleteSession on a
// bot alias that points to a numbered version. The dialog is computed from
// the version's stored definition by fixed rules, with no machine learning
// model:
//
//   - With no intent in progress, the input is matched against the sample
//     utterances of the version's intents (lexMatch). The first intent in
//     name order with a matching utterance is chosen; no match chooses
//     AMAZON.FallbackIntent.
//   - While a slot is being elicited, the whole input must resolve to a
//     value of the slot's type. A value that does not resolve is asked for
//     again until the prompt's maxRetries is used up; then the dialog moves to
//     AMAZON.FallbackIntent, as the "AMAZON.FallbackIntent" page documents.
//   - The next required slot without a value, in slotPriorities order and
//     then in creation order, is elicited with its prompt (ElicitSlot,
//     intent state InProgress).
//   - When every required slot has a value, the intent is ReadyForFulfillment
//     and the dialog action is Close. The simulator invokes no Lambda
//     function and fulfils nothing, so it never reports Fulfilled and never
//     sends a closing response, which the model sends "when the intent is
//     successfully fulfilled". The next input starts a new intent.

var lexRuntime = &Service{
	Model: "lexv2-runtime", Title: "Amazon Lex Runtime V2", IAMPrefix: "lex", Issues: []int{175},
	Ops: []Op{
		{Name: "RecognizeText", Kind: Native, Handle: lexRecognize},
		{Name: "GetSession", Kind: Native, Handle: lexSessionOp},
		{Name: "DeleteSession", Kind: Native, Handle: lexSessionOp},
	},
	Bounds: []string{
		"RecognizeText runs a fixed, documented dialog over the definition of the bot version an alias points to; no machine learning model exists. An input selects the first intent (in name order) one of whose sample utterances it matches word for word, ignoring letter case, spaces and the punctuation . , ! ? ; : around words, where each {Slot} in an utterance takes one or more words that resolve to a value of the slot's type; otherwise AMAZON.FallbackIntent. Slot values resolve only by exact match (ignoring case) to a custom slot type value or synonym, or to a number written in digits for AMAZON.Number; nothing is similar, inferred or converted from words.",
		"While a slot is elicited, the whole input must resolve to its value; otherwise the same prompt is sent again until its maxRetries is used up, and then the dialog moves to AMAZON.FallbackIntent. Required slots are elicited in slotPriorities order, then in creation order, with the slot's one plain-text prompt (dialog action ElicitSlot, intent state InProgress). When every required slot has a value the intent is ReadyForFulfillment with dialog action Close: no Lambda function runs, so no intent is ever Fulfilled and no closing response is sent. AMAZON.FallbackIntent is also ReadyForFulfillment with Close and no message. Interpretations hold the chosen intent only, without nluConfidence or sentiment. Slots without a value are left out of the intent's slots map (AWS lists them with null), and confirmationState is always None.",
		"Sessions are kept per bot, alias, locale and session ID and expire idleSessionTTLInSeconds (of the bot when its version was created) after their last use, evaluated on read; an expired session is gone for GetSession and DeleteSession and a RecognizeText starts it again. Expired sessions of a bot are removed by its next RecognizeText, and every session is removed with its alias or bot. GetSession returns the last state and messages. RecognizeText accepts sessionState.sessionAttributes, which it stores and returns, and requestAttributes, which it returns (keys starting with x-amz-lex: are refused); any other sessionState member is refused, so a caller cannot set the dialog.",
		"The alias must exist in the Region, name a numbered version and enable the locale in botAliasLocaleSettings, or the request fails with ResourceNotFoundException (HTTP 404); the API reference text also mentions BadRequestException, which its Errors section does not list. TestBotAlias (TSTALIASID) and the DRAFT version cannot be used. Requests are authorized as lex:RecognizeText, lex:GetSession and lex:DeleteSession on arn:aws:lex:region:account:bot-alias/botId/botAliasId before anything is read. PutSession, RecognizeUtterance and StartConversation need speech or caller-set dialogs and return UnknownOperationException with HTTP 501.",
	},
}

// --- slot resolution and utterance matching

var lexDigits = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// lexWords splits text into words without the punctuation around them.
func lexWords(text string) []string {
	var words []string
	for _, field := range strings.Fields(text) {
		if word := strings.Trim(field, ".,!?;:"); word != "" {
			words = append(words, word)
		}
	}
	return words
}

type lexValue struct {
	original, interpreted, resolved string
}

// lexResolve resolves words to a value of a slot type.
func lexResolve(d lexDefinition, slotType string, words []string) (lexValue, bool) {
	original := strings.Join(words, " ")
	if slotType == lexNumberType {
		if len(words) == 1 && lexDigits.MatchString(words[0]) {
			return lexValue{original, words[0], words[0]}, true
		}
		return lexValue{}, false
	}
	for _, t := range d.SlotTypes {
		if t.ID != slotType {
			continue
		}
		strategy, _ := lookupPath(t.Doc, "valueSelectionSetting.resolutionStrategy").(string)
		values, _ := t.Doc["slotTypeValues"].([]any)
		for _, value := range values {
			entry := value.(map[string]any)
			sample, _ := lookupPath(entry, "sampleValue.value").(string)
			candidates := []string{sample}
			synonyms, _ := entry["synonyms"].([]any)
			for _, synonym := range synonyms {
				text, _ := synonym.(map[string]any)["value"].(string)
				candidates = append(candidates, text)
			}
			for _, candidate := range candidates {
				if strings.EqualFold(strings.Join(lexWords(candidate), " "), original) {
					interpreted := original
					if strategy == "TopResolution" {
						interpreted = sample
					}
					return lexValue{original, interpreted, sample}, true
				}
			}
		}
	}
	return lexValue{}, false
}

func lexSlotsOf(d lexDefinition, intent string) []lexElement {
	var out []lexElement
	for _, slot := range d.Slots {
		if slot.IntentID == intent {
			out = append(out, slot)
		}
	}
	return out
}

// lexMatch matches input words against one utterance template; a {Slot}
// takes the fewest words, from one up, that resolve to its type.
func lexMatch(d lexDefinition, slots map[string]lexElement, template, input []string, filled map[string]lexValue) bool {
	if len(template) == 0 {
		return len(input) == 0
	}
	head := template[0]
	if strings.HasPrefix(head, "{") && strings.HasSuffix(head, "}") {
		// A built definition names only the intent's own slots.
		slot := slots[head[1:len(head)-1]]
		slotType, _ := slot.Doc["slotTypeId"].(string)
		for n := 1; n <= len(input); n++ {
			value, ok := lexResolve(d, slotType, input[:n])
			if !ok {
				continue
			}
			filled[slot.Name] = value
			if lexMatch(d, slots, template[1:], input[n:], filled) {
				return true
			}
			delete(filled, slot.Name)
		}
		return false
	}
	return len(input) > 0 && strings.EqualFold(head, input[0]) && lexMatch(d, slots, template[1:], input[1:], filled)
}

// lexRecognizeIntent chooses the intent of a new input.
func lexRecognizeIntent(d lexDefinition, words []string) (lexElement, map[string]lexValue, bool) {
	intents := append([]lexElement{}, d.Intents...)
	sort.SliceStable(intents, func(i, j int) bool { return intents[i].Name < intents[j].Name })
	for _, intent := range intents {
		slots := map[string]lexElement{}
		for _, slot := range lexSlotsOf(d, intent.ID) {
			slots[slot.Name] = slot
		}
		utterances, _ := intent.Doc["sampleUtterances"].([]any)
		for _, value := range utterances {
			text, _ := value.(map[string]any)["utterance"].(string)
			filled := map[string]lexValue{}
			if lexMatch(d, slots, lexWords(text), words, filled) {
				return intent, filled, true
			}
		}
	}
	return lexElement{}, nil, false
}

// lexOrder lists an intent's slots in elicitation order.
func lexOrder(d lexDefinition, intent lexElement) []lexElement {
	slots := lexSlotsOf(d, intent.ID)
	rank := map[string]int{}
	priorities, _ := intent.Doc["slotPriorities"].([]any)
	for i, entry := range priorities {
		id, _ := entry.(map[string]any)["slotId"].(string)
		rank[id] = i + 1
	}
	sort.SliceStable(slots, func(i, j int) bool {
		a, b := rank[slots[i].ID], rank[slots[j].ID]
		switch {
		case a != 0 && b != 0:
			return a < b
		case a != 0 || b != 0:
			return a != 0
		}
		return false
	})
	return slots
}

func lexPrompt(slot lexElement) (string, int64) {
	prompt, _ := lookupPath(slot.Doc, "valueElicitationSetting.promptSpecification").(map[string]any)
	groups, _ := prompt["messageGroups"].([]any)
	text := ""
	if len(groups) > 0 {
		text, _ = lookupPath(groups[0].(map[string]any), "message.plainTextMessage.value").(string)
	}
	retries, _ := Number(prompt["maxRetries"])
	return text, int64(retries)
}

// lexSession is the stored dialog of one session.
type lexSession struct {
	Intent     string               `json:"intent"`
	IntentID   string               `json:"intentId"`
	State      string               `json:"state"`
	Action     string               `json:"action"`
	SlotToAsk  string               `json:"slotToElicit,omitempty"`
	Attempts   int64                `json:"attempts"`
	Slots      map[string]lexValue  `json:"-"`
	Values     map[string][3]string `json:"slots"`
	Attributes map[string]any       `json:"sessionAttributes,omitempty"`
	Messages   []string             `json:"messages"`
}

func (s *lexSession) pack() {
	s.Values = map[string][3]string{}
	for name, v := range s.Slots {
		s.Values[name] = [3]string{v.original, v.interpreted, v.resolved}
	}
}

func (s *lexSession) unpack() {
	s.Slots = map[string]lexValue{}
	for name, v := range s.Values {
		s.Slots[name] = lexValue{v[0], v[1], v[2]}
	}
}

func lexFallbackSession(s *lexSession) {
	s.Intent, s.IntentID, s.State, s.Action, s.SlotToAsk, s.Attempts = lexFallbackName, lexFallbackID, "ReadyForFulfillment", "Close", "", 0
	s.Slots = map[string]lexValue{}
	s.Messages = nil
}

// lexAdvance moves the dialog to its next step after the chosen intent's
// slots were updated.
func lexAdvance(d lexDefinition, s *lexSession) {
	var intent lexElement
	for _, candidate := range d.Intents {
		if candidate.ID == s.IntentID {
			intent = candidate
		}
	}
	for _, slot := range lexOrder(d, intent) {
		if lookupPath(slot.Doc, "valueElicitationSetting.slotConstraint") != "Required" {
			continue
		}
		if _, filled := s.Slots[slot.Name]; filled {
			continue
		}
		text, _ := lexPrompt(slot)
		if s.SlotToAsk != slot.Name {
			s.Attempts = 0
		}
		s.State, s.Action, s.SlotToAsk, s.Messages = "InProgress", "ElicitSlot", slot.Name, []string{text}
		return
	}
	s.State, s.Action, s.SlotToAsk, s.Attempts, s.Messages = "ReadyForFulfillment", "Close", "", 0, nil
}

// lexDialog computes the next session state for an input.
func lexDialog(d lexDefinition, s *lexSession, text string) {
	words := lexWords(text)
	if s.Action == "ElicitSlot" && s.State == "InProgress" {
		var slot lexElement
		for _, candidate := range lexSlotsOf(d, s.IntentID) {
			if candidate.Name == s.SlotToAsk {
				slot = candidate
			}
		}
		slotType, _ := slot.Doc["slotTypeId"].(string)
		if value, ok := lexResolve(d, slotType, words); ok {
			s.Slots[slot.Name] = value
			s.Attempts = 0
			lexAdvance(d, s)
			return
		}
		_, retries := lexPrompt(slot)
		if s.Attempts >= retries {
			lexFallbackSession(s)
			return
		}
		s.Attempts++
		prompt, _ := lexPrompt(slot)
		s.Messages = []string{prompt}
		return
	}
	intent, filled, ok := lexRecognizeIntent(d, words)
	if !ok {
		lexFallbackSession(s)
		return
	}
	s.Intent, s.IntentID, s.Slots, s.SlotToAsk, s.Attempts = intent.Name, intent.ID, filled, "", 0
	lexAdvance(d, s)
}

// --- wire

func (q *request) lexAliasARN(bot, alias string) string {
	return "arn:aws:lex:" + q.region + ":" + q.e.cfg.Account + ":bot-alias/" + bot + "/" + alias
}

func lexMissing(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

// lexTarget resolves an alias, its version and the locale's definition in
// the caller's transaction.
func (q *request) lexTarget(tx querier, bot, alias, locale string) (lexDefinition, int64, error) {
	var d lexDefinition
	parent, err := findBy(tx, "lexv2-models", q.region, "bot", "", bot, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return d, 0, lexMissing("Bot %s does not exist.", bot)
	}
	if err != nil {
		return d, 0, err
	}
	r, err := findBy(tx, "lexv2-models", q.region, "botAlias", parent.ID, alias, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return d, 0, lexMissing("Alias %s of bot %s does not exist.", alias, bot)
	}
	if err != nil {
		return d, 0, err
	}
	text, _ := r.Document["botVersion"].(string)
	number, ok := lexVersionNumber(text)
	if !ok {
		return d, 0, lexMissing("Alias %s names no bot version.", alias)
	}
	enabled, _ := lookupPath(r.Document, "botAliasLocaleSettings."+locale+".enabled").(bool)
	if !enabled {
		return d, 0, lexMissing("Locale %s is not enabled for alias %s.", locale, alias)
	}
	v, err := lexVersionRow(tx, q.region, bot, number)
	if errors.Is(err, sql.ErrNoRows) {
		return d, 0, lexMissing("Version %s of bot %s does not exist.", text, bot)
	}
	if err != nil {
		return d, 0, err
	}
	d, ok = v.Locales[locale]
	if !ok {
		return d, 0, lexMissing("Version %s has no locale %s.", text, locale)
	}
	ttl, _ := Number(v.Bot["idleSessionTTLInSeconds"])
	return d, int64(ttl), nil
}

func lexLoadSession(tx querier, region, bot, alias, locale, id string, now time.Time, ttl int64) (lexSession, bool, error) {
	var s lexSession
	var state string
	var touched int64
	err := tx.QueryRow("SELECT state, touched_ms FROM aws_lex_sessions WHERE region=? AND bot_id=? AND alias_id=? AND locale=? AND session_id=?",
		region, bot, alias, locale, id).Scan(&state, &touched)
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	if ttl > 0 && now.UnixMilli()-touched >= ttl*1000 {
		return s, false, nil
	}
	if err := lexDecode(state, &s); err != nil {
		return s, false, err
	}
	s.unpack()
	return s, true, nil
}

// lexState renders the official SessionState, messages and interpretations
// of a stored session.
func lexState(d lexDefinition, s lexSession) (map[string]any, []any, []any) {
	state := map[string]any{"dialogAction": map[string]any{"type": s.Action}}
	if s.SlotToAsk != "" {
		state["dialogAction"].(map[string]any)["slotToElicit"] = s.SlotToAsk
	}
	if s.Attributes != nil {
		state["sessionAttributes"] = s.Attributes
	}
	slots := map[string]any{}
	for _, slot := range lexSlotsOf(d, s.IntentID) {
		if v, ok := s.Slots[slot.Name]; ok {
			slots[slot.Name] = map[string]any{"value": map[string]any{"originalValue": v.original, "interpretedValue": v.interpreted, "resolvedValues": []any{v.resolved}}}
		}
		// A slot without a value is left out: the projection of the official
		// map shape carries no null entries.
	}
	intent := map[string]any{"name": s.Intent, "state": s.State, "confirmationState": "None", "slots": slots}
	state["intent"] = intent
	messages := []any{}
	for _, text := range s.Messages {
		messages = append(messages, map[string]any{"content": text, "contentType": "PlainText"})
	}
	return state, messages, []any{map[string]any{"intent": intent, "interpretationSource": "Lex"}}
}

func lexRuntimeInput(q *request) (bot, alias, locale, id string) {
	bot, _ = q.input["botId"].(string)
	alias, _ = q.input["botAliasId"].(string)
	locale, _ = q.input["localeId"].(string)
	id, _ = q.input["sessionId"].(string)
	return
}

func lexRecognize(q *request) (map[string]any, error) {
	bot, alias, locale, id := lexRuntimeInput(q)
	text, _ := q.input["text"].(string)
	if err := lexText("text", text); err != nil {
		return nil, err
	}
	if len(lexWords(text)) == 0 {
		return nil, lexValidation("text must hold at least one word.")
	}
	var attributes map[string]any
	if state, ok := q.input["sessionState"].(map[string]any); ok {
		if err := lexOnly("sessionState", state, "sessionAttributes"); err != nil {
			return nil, err
		}
		attributes, _ = state["sessionAttributes"].(map[string]any)
	}
	requested, _ := q.input["requestAttributes"].(map[string]any)
	for key := range requested {
		if strings.HasPrefix(key, "x-amz-lex:") {
			return nil, lexValidation("Request attribute %s uses the reserved x-amz-lex: namespace, which the simulator does not support.", key)
		}
	}
	if err := q.authorize(q.lexAliasARN(bot, alias)); err != nil {
		return nil, err
	}
	now := q.now()
	var d lexDefinition
	var s lexSession
	err := q.commit(func(tx *sql.Tx) error {
		var ttl int64
		var err error
		if d, ttl, err = q.lexTarget(tx, bot, alias, locale); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_lex_sessions WHERE region=? AND bot_id=? AND touched_ms<=?", q.region, bot, now.UnixMilli()-ttl*1000); err != nil {
			return err
		}
		found := false
		if s, found, err = lexLoadSession(tx, q.region, bot, alias, locale, id, now, ttl); err != nil {
			return err
		}
		if !found {
			s = lexSession{Slots: map[string]lexValue{}}
		}
		if s.Action == "Close" {
			// The previous intent is complete: the next input is a new one.
			s.Action, s.State = "", ""
		}
		if attributes != nil {
			s.Attributes = attributes
		}
		lexDialog(d, &s, text)
		s.pack()
		state, err := lexEncode(s)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO aws_lex_sessions(region,bot_id,alias_id,locale,session_id,state,touched_ms) VALUES(?,?,?,?,?,?,?)
			ON CONFLICT(region,bot_id,alias_id,locale,session_id) DO UPDATE SET state=excluded.state, touched_ms=excluded.touched_ms`,
			q.region, bot, alias, locale, id, state, now.UnixMilli())
		return err
	})
	if err != nil {
		return nil, err
	}
	state, messages, interpretations := lexState(d, s)
	out := map[string]any{"sessionState": state, "messages": messages, "interpretations": interpretations, "sessionId": id}
	if requested != nil {
		out["requestAttributes"] = requested
	}
	return q.lexProject(out)
}

func lexSessionOp(q *request) (map[string]any, error) {
	bot, alias, locale, id := lexRuntimeInput(q)
	if err := q.authorize(q.lexAliasARN(bot, alias)); err != nil {
		return nil, err
	}
	now := q.now()
	var d lexDefinition
	var s lexSession
	err := q.commit(func(tx *sql.Tx) error {
		var ttl int64
		var err error
		if d, ttl, err = q.lexTarget(tx, bot, alias, locale); err != nil {
			return err
		}
		found := false
		if s, found, err = lexLoadSession(tx, q.region, bot, alias, locale, id, now, ttl); err != nil {
			return err
		}
		if !found {
			return lexMissing("Session %s does not exist.", id)
		}
		if q.op.Name == "DeleteSession" {
			return exactlyOne(tx.Exec("DELETE FROM aws_lex_sessions WHERE region=? AND bot_id=? AND alias_id=? AND locale=? AND session_id=?", q.region, bot, alias, locale, id))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if q.op.Name == "DeleteSession" {
		return q.lexProject(map[string]any{"botId": bot, "botAliasId": alias, "localeId": locale, "sessionId": id})
	}
	state, messages, interpretations := lexState(d, s)
	return q.lexProject(map[string]any{"sessionId": id, "messages": messages, "interpretations": interpretations, "sessionState": state})
}
