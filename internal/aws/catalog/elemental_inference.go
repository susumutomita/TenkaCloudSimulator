package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// AWS Elemental Inference (elementalinference, signed as elemental-inference):
// dictionaries, question sets with versions, functions, and feeds with their
// outputs, association and schedule. They are settings. No video is
// received and no model runs, so a feed never has metadata. The games are
// synthetic records of the operator.
// docs/aws-elemental-inference.md lists every choice.
const (
	eiModel = "elementalinference"
	// The entries of a dictionary are in rows of their own, in parts that fit a
	// row. No operation returns such a row, so it is not a Resource.
	eiEntriesKind = "dictionaryEntries"
	// Characters of dictionary entries in one row. A character takes at most six
	// bytes in the stored JSON, so a part always fits the limit of a row.
	eiEntriesPart = 10240
)

// eiRegions are those of "AWS Elemental Inference endpoints and quotas", with
// the quota "Active feeds" of each.
var eiRegions = map[string]int{"us-east-1": 2, "us-west-2": 2, "ap-southeast-2": 2, "ap-south-1": 1, "eu-west-1": 1}

// eiAnyResource is the resource of the actions that the service authorization
// reference gives no resource type.
func eiAnyResource(*request, string) string { return "*" }

var elementalInference = &Service{
	Model: eiModel, Title: "AWS Elemental Inference", IAMPrefix: "elemental-inference", Issues: []int{219}, Preflight: eiDue,
	Resources: []*Resource{
		{Kind: "dictionary", Shape: "GetDictionaryResponse", Summary: "DictionarySummary", ARN: "arn:{partition}:elemental-inference:{region}:{account}:dictionary/{id}",
			ID: "alnum:19", ARNMember: "arn", IDMember: "id", NameMember: "name", IdentityOnly: true, Limit: 10, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "CREATING"}, InitDocument: eiUnreferenced, At: eiStatus, Beside: []string{"entries"}},

		// The row of a question set is its DRAFT. A published version is a child row.
		{Kind: "questionSet", Shape: "GetQuestionSetResponse", Summary: "QuestionSetSummary", ARN: "arn:{partition}:elemental-inference:{region}:{account}:question-set/{id}",
			ID: "alnum:19", ARNMember: "arn", IDMember: "id", NameMember: "name", IdentityOnly: true, Limit: 50, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"version": eiDraft, "lastModifiedAt": "$now"}, InitDocument: eiNewQuestionSet},
		{Kind: "questionSetVersion", Shape: "QuestionSetVersionSummary", Parent: "questionSet", ID: "name", IDMember: "version",
			ARN: "arn:{partition}:elemental-inference:{region}:{account}:question-set/{parent}/version/{id}", Limit: eiPublishedVersions},

		{Kind: "function", Shape: "GetFunctionResponse", Summary: "FunctionSummary", ARN: "arn:{partition}:elemental-inference:{region}:{account}:function/{id}",
			ID: "alnum:19", ARNMember: "arn", IDMember: "id", NameMember: "name", IdentityOnly: true, Limit: 100, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "CREATING", "eventBridgeDelivery": "DISABLED"}, InitDocument: eiNewFunction, At: eiStatus},

		{Kind: "feed", Shape: "GetFeedResponse", Summary: "FeedSummary", ARN: "arn:{partition}:elemental-inference:{region}:{account}:feed/{id}",
			ID: "alnum:19", ARNMember: "arn", IDMember: "id", NameMember: "name", IdentityOnly: true, Limit: 1000, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "CREATING"}, At: eiFeedStatus},
		{Kind: "scheduleAction", Shape: "ScheduleAction", Parent: "feed", ID: "name", NameMember: "actionName", Limit: 100, CheckCreate: eiActionNameFree,
			ARN:      "arn:{partition}:elemental-inference:{region}:{account}:feed/{parent}/schedule-action/{name}",
			Generate: map[string]any{"status": "PENDING"}},
		{Kind: "feedPolicy", Shape: "PutFeedPolicyRequest", Parent: "feed", ID: "name", NameMember: "id", Limit: 1,
			ARN: "arn:{partition}:elemental-inference:{region}:{account}:feed/{parent}/policy"},

		// A game of the operator's file. The service authorization reference has
		// no resource type for it, and no answer has its ARN.
		{Kind: "fixture", Shape: "GetFixtureResponse", Summary: "FixtureSummary", ID: "name", IDMember: "fixtureId", NameMember: "name", Supplied: eiSuppliedGames,
			ARN: "arn:{partition}:elemental-inference:{region}:{account}:fixture/{id}", Missing: "ValidationException"},
	},
	Ops: []Op{
		{Name: "CreateDictionary", Kind: Create, Resource: "dictionary", Check: eiTags, Record: eiKeepEntries},
		{Name: "GetDictionary", Kind: Read, Resource: "dictionary", Lookup: "id"},
		{Name: "ListDictionaries", Kind: List, Resource: "dictionary", ListRequiresWildcard: true},
		{Name: "UpdateDictionary", Kind: Update, Resource: "dictionary", Lookup: "id", Fields: []string{"name", "language", "entries"},
			CheckUpdate: eiSameLanguage, Record: eiKeepEntries},
		{Name: "DeleteDictionary", Kind: Delete, Resource: "dictionary", Lookup: "id", CheckDelete: eiReleased, Set: map[string]any{"status": "DELETING"},
			Record: func(_ *request, tx *sql.Tx, r *row) error { return eiDropEntries(tx, *r) }},
		{Name: "ExportDictionaryEntries", Kind: Read, Resource: "dictionary", Lookup: "id", Handle: eiExport},

		{Name: "CreateQuestionSet", Kind: Create, Resource: "questionSet", Check: eiQuestionRequest},
		{Name: "GetQuestionSet", Kind: Read, Resource: "questionSet", Lookup: "id", Handle: eiGetQuestionSet, Described: true},
		{Name: "ListQuestionSets", Kind: List, Resource: "questionSet", ListRequiresWildcard: true},
		{Name: "UpdateQuestionSet", Kind: Update, Resource: "questionSet", Lookup: "id", Fields: []string{"name", "yesNo", "yesNoPerOption", "chooseOne"},
			Merged: eiDraftChanged, Record: eiDraftTime},
		{Name: "DeleteQuestionSet", Kind: Delete, Resource: "questionSet", Lookup: "id", CheckDelete: eiSetReleased},
		{Name: "CreateQuestionSetVersion", Kind: Update, Resource: "questionSet", Lookup: "id", Handle: eiPublish},
		{Name: "ListQuestionSetVersions", Kind: List, Resource: "questionSetVersion", Parent: "id", AuthorizeParent: true, Handle: eiListVersions, Described: true},
		{Name: "DeleteQuestionSetVersion", Kind: Delete, Resource: "questionSetVersion", Parent: "id", Lookup: "questionSetVersion", By: "id", AuthorizeParent: true,
			CheckDelete: eiReleased},

		{Name: "CreateFunction", Kind: Create, Resource: "function", Check: eiFunctionRequest},
		{Name: "GetFunction", Kind: Read, Resource: "function", Lookup: "id"},
		{Name: "ListFunctions", Kind: List, Resource: "function", ListRequiresWildcard: true},
		{Name: "UpdateFunction", Kind: Update, Resource: "function", Lookup: "id",
			Fields: []string{"name", "target", "requestExpression", "responseExpression", "description", "eventBridgeDelivery"},
			Merged: func(document, _ map[string]any) error { return eiDeriveFunction(document) }, CheckUpdate: eiFunctionInUse},
		{Name: "DeleteFunction", Kind: Delete, Resource: "function", Lookup: "id", CheckDelete: eiReleased, Set: map[string]any{"status": "DELETING"}},

		{Name: "CreateFeed", Kind: Create, Resource: "feed", Check: eiFeedRequest, PassRoles: []string{"accessRoleArn"}, Record: eiKeepFeed},
		{Name: "GetFeed", Kind: Read, Resource: "feed", Lookup: "id"},
		{Name: "ListFeeds", Kind: List, Resource: "feed", ListRequiresWildcard: true},
		{Name: "UpdateFeed", Kind: Update, Resource: "feed", Lookup: "id", Fields: []string{"name", "accessRoleArn", "outputs"}, PassRoles: []string{"accessRoleArn"},
			Replaces: true, CheckUpdate: eiFeedReplaceable, Record: eiKeepFeed},
		{Name: "DeleteFeed", Kind: Delete, Resource: "feed", Lookup: "id", Set: map[string]any{"status": "DELETING"},
			Record: func(_ *request, tx *sql.Tx, r *row) error { return eiLink(tx, *r, nil) }},
		{Name: "AssociateFeed", Kind: Update, Resource: "feed", Lookup: "id", Handle: eiAssociate},
		{Name: "DisassociateFeed", Kind: Update, Resource: "feed", Lookup: "id", Handle: eiDisassociate},

		{Name: "CreateScheduleAction", Kind: Create, Resource: "scheduleAction", Parent: "id", AuthorizeParent: true, Record: eiPlanAction},
		{Name: "ListScheduleActions", Kind: List, Resource: "scheduleAction", Parent: "id", AuthorizeParent: true, DefaultPage: 10},
		{Name: "DeleteScheduleAction", Kind: Delete, Resource: "scheduleAction", Parent: "id", Lookup: "actionName", By: "id", AuthorizeParent: true, CheckDelete: eiActionPending},

		{Name: "PutFeedPolicy", Kind: Put, Resource: "feedPolicy", Parent: "id", Lookup: "id", AuthorizeParent: true, Check: eiPolicy},
		{Name: "GetFeedPolicy", Kind: Read, Resource: "feedPolicy", Parent: "id", Lookup: "id", AuthorizeParent: true},
		{Name: "DeleteFeedPolicy", Kind: Delete, Resource: "feedPolicy", Parent: "id", Lookup: "id", AuthorizeParent: true},

		{Name: "SearchFixtures", Kind: List, Resource: "fixture", ListRequiresWildcard: true, Check: eiSearchRequest,
			Keep: eiGameFound, Accept: []string{"sport", "startDate", "endDate", "filters"}},
		{Name: "GetFixture", Kind: Read, Resource: "fixture", Lookup: "fixtureId", AuthorizeResource: eiAnyResource},

		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: eiTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", AuthorizeResource: eiAnyResource},
	},
	Bounds: []string{
		"Dictionaries, question sets, functions and feeds are settings. The simulator receives no video, runs no model, evaluates no question and calls no function, so a feed never has metadata, events or metrics. PutMedia and GetMetadata, which are not in the AWS SDKs, have no entrance here.",
		"The dataEndpoints of a feed are names below .invalid, which never resolve. They are there because the API requires the member.",
		"The games that SearchFixtures and GetFixture answer, which the API calls fixtures, belong to a sports data source. The simulator has none of its own: it reads synthetic games from the file that the operator names with --elemental-inference-fixtures-file, and without the file a search finds nothing. A game can be attached to a clipping output, but no output ever reports a play of it. A fixtureId that the file does not have returns ValidationException. A COMPETITOR filter compares the whole name and ignores the case, a simulator choice.",
		"The entries of a dictionary must be a JSON array of objects with a content and optional sounds_like strings in the script of the language, at most 40,960 characters. An empty string means no entries, a simulator choice. The language cannot change while a feed refers to the dictionary, a simulator choice.",
		"sha256 of a question set is a digest that the simulator computes from its name and questions. It tells whether two versions are equal, but its value differs from that of AWS. Numbers of deleted versions are not used again.",
		"The expressions of a function are not evaluated and their JSONata syntax is not checked, except that strings, comments and brackets must end. contextTypes lists the paths media.frames, media.transcript, media.contextual and media.clip that a request expression writes out; a path through a variable or a block is not seen.",
		"accessRoleArn needs iam:PassRole. The role, its trust policy, the model of a function and the images of a template group are not looked up. Whether the frames of a function output fit one model request is not checked.",
		"A resource that AssociateFeed names is not looked up. AWS Elemental MediaLive and MediaConvert of the simulator do not associate feeds. A second resource on an ACTIVE feed and any resource on an ARCHIVED feed return ConflictException, a simulator choice.",
		"A schedule action that is due is applied before the next request about its feed, with all of its operations or none. A failed one has the error INVALID_ACTION_TARGET and changes nothing. AWS applies an action some minutes after its time. A finished action is deleted 48 hours after its time.",
		"A feed policy is checked with the documented policy requirements and stored as text. It can only allow or deny GetMetadata, which has no entrance here, so it gives nobody access and is never evaluated. A Resource that is not the ARN of the feed is stored as it is.",
		"Quotas per Region: 10 dictionaries, 50 question sets, 1,000 feeds and 2 ACTIVE feeds (1 in eu-west-1); per feed 30 outputs, 5 enabled outputs, 2 enabled function outputs and 100 schedule actions; 98 published versions per question set. 100 functions per Region is a simulator limit. One more returns ServiceQuotaExceededException with HTTP 402. So does a feed whose settings take more than 64 KiB as JSON, a simulator limit. Request rates are not limited.",
		"IAM condition keys (aws:RequestTag, aws:ResourceTag, aws:TagKeys) are not evaluated. The service is served in the Regions where AWS has an endpoint for it.",
	},
}

func eiTags(in map[string]any) error { return reservedTags(in["tags"]) }

func eiUnreferenced(document map[string]any) { document["references"] = []any{} }

// eiStatus derives the status of a dictionary or a function. Its creation
// answers CREATING, and every later request finds it as it is.
func eiStatus(document map[string]any, _ time.Time) {
	document["status"] = "AVAILABLE"
	if eiFeeds(document) > 0 {
		document["status"] = "REFERENCED"
	}
}

// eiFeeds counts the feeds that refer to a resource.
func eiFeeds(document map[string]any) int {
	feeds, _ := document["references"].([]any)
	return len(feeds)
}

// eiReleased keeps what a feed refers to.
func eiReleased(_ querier, r row) error {
	return eiInUse(r, eiFeeds(r.Document))
}

func eiInUse(r row, feeds int) error {
	if feeds == 0 {
		return nil
	}
	return &fault{kind: "conflict", message: fmt.Sprintf("%s %s is in use by %d feed(s).", r.Kind, r.ID, feeds)}
}

// eiDropEntries deletes the stored entries of a dictionary.
func eiDropEntries(tx *sql.Tx, dictionary row) error {
	return deleteChildren(tx, eiModel, dictionary.Region, dictionary.ID, []string{eiEntriesKind})
}

// eiSameLanguage keeps the language that the subtitles of a feed rely on.
func eiSameLanguage(_ querier, previous, next row) error {
	if eiFeeds(previous.Document) > 0 && previous.Document["language"] != next.Document["language"] {
		return invalid("language: a feed refers to the dictionary.")
	}
	return nil
}

// eiKeepEntries checks the entries of a dictionary and moves them out of its
// row, which could not hold them.
func eiKeepEntries(_ *request, tx *sql.Tx, r *row) error {
	text, sent := r.Document["entries"].(string)
	delete(r.Document, "entries")
	if !sent {
		var err error
		if text, err = eiEntries(tx, *r); err != nil {
			return err
		}
	}
	if err := eiCheckEntries(text, dataText(r.Document["language"])); err != nil || !sent {
		return err
	}
	if err := eiDropEntries(tx, *r); err != nil {
		return err
	}
	rest := []rune(text)
	for part := 0; len(rest) > 0; part++ {
		n := min(len(rest), eiEntriesPart)
		id := strconv.Itoa(part)
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := insertUnchecked(tx, row{Service: r.Service, Region: r.Region, Kind: eiEntriesKind, Parent: r.ID, ID: id, Name: id, ARN: r.ARN + "/entries/" + id,
			Seq: seq, Tags: map[string]string{}, Document: map[string]any{"part": id, "entries": string(rest[:n])}}); err != nil {
			return err
		}
		rest = rest[n:]
	}
	return nil
}

// eiEntries joins the stored entries of a dictionary.
func eiEntries(db querier, dictionary row) (string, error) {
	parts, err := list(db, eiModel, dictionary.Region, eiEntriesKind, dictionary.ID)
	var text strings.Builder
	for _, part := range parts {
		text.WriteString(dataText(part.Document["entries"]))
	}
	return text.String(), err
}

func eiExport(q *request) (map[string]any, error) {
	dictionary, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	text, err := eiEntries(q.readStore(), dictionary)
	return map[string]any{"entries": text}, err
}

// eiCheckEntries applies "Dictionary validation rules" of the user guide.
func eiCheckEntries(text, language string) error {
	if text == "" {
		return nil
	}
	var entries []struct {
		Content    string   `json:"content"`
		SoundsLike []string `json:"sounds_like"`
	}
	if err := json.Unmarshal([]byte(text), &entries); err != nil || entries == nil {
		return invalid("entries: expected a JSON array of objects with a content and an optional list sounds_like.")
	}
	script := unicode.Latin
	if language == "ara" {
		script = unicode.Arabic
	}
	for i, entry := range entries {
		if strings.TrimSpace(entry.Content) == "" {
			return invalid("entries: entry %d has no content.", i)
		}
		for _, sound := range entry.SoundsLike {
			if strings.TrimSpace(sound) == "" {
				return invalid("entries: entry %d has a blank sounds_like.", i)
			}
			if strings.ContainsFunc(sound, func(c rune) bool { return !unicode.In(c, script, unicode.Common, unicode.Inherited) }) {
				return invalid("entries: a sounds_like of entry %d has characters outside the script of the language %s.", i, language)
			}
		}
	}
	return nil
}
