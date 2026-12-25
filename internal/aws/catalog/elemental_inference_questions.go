package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	eiDraft = "DRAFT"
	// "Versions per question set: 99", which includes DRAFT.
	eiPublishedVersions = 98
)

var eiQuestionLists = []string{"yesNo", "yesNoPerOption", "chooseOne"}

func eiQuestionRequest(in map[string]any) error {
	if err := eiTags(in); err != nil {
		return err
	}
	return eiCheckQuestions(in)
}

// eiCheckQuestions applies "Limits for question sets" of the user guide.
func eiCheckQuestions(document map[string]any) error {
	scored, names := 0, map[string]bool{}
	for _, list := range eiQuestionLists {
		questions, _ := document[list].([]any)
		for _, item := range questions {
			question, _ := item.(map[string]any)
			name := dataText(question["name"])
			if names[name] {
				return invalid("%s: the question name %s is used twice.", list, name)
			}
			names[name] = true
			if len(dataText(question["question"])) > 256 {
				return invalid("%s: the text of question %s is longer than 256 bytes.", list, name)
			}
			options, _ := question["options"].([]any)
			if err := eiCheckOptions(name, options); err != nil {
				return err
			}
			// Each option of yesNoPerOption is a question of its own.
			if list == "yesNoPerOption" {
				scored += len(options)
			} else {
				scored++
			}
		}
	}
	if scored == 0 {
		return invalid("A question set needs at least one question.")
	}
	if scored > 100 {
		return invalid("A question set has at most 100 scored items; this one has %d.", scored)
	}
	return nil
}

func eiCheckOptions(question string, options []any) error {
	names, texts := map[string]bool{}, map[string]bool{}
	for _, item := range options {
		option, _ := item.(map[string]any)
		name, text := dataText(option["name"]), dataText(option["text"])
		if len(text) > 16 {
			return invalid("The text of option %s of question %s is longer than 16 bytes.", name, question)
		}
		if names[name] || texts[strings.ToLower(text)] {
			return invalid("The options of question %s must have different names and texts.", question)
		}
		names[name], texts[strings.ToLower(text)] = true, true
	}
	return nil
}

// eiDigest drops the empty lists of a question set and stores its digest.
func eiDigest(document map[string]any) {
	content := map[string]any{"name": document["name"]}
	for _, list := range eiQuestionLists {
		if questions, _ := document[list].([]any); len(questions) > 0 {
			content[list] = questions
		} else {
			delete(document, list)
		}
	}
	// Strings, lists and maps always encode, with sorted keys.
	text, _ := json.Marshal(content)
	sum := sha256.Sum256(text)
	document["sha256"] = hex.EncodeToString(sum[:])
}

func eiNewQuestionSet(document map[string]any) {
	eiUnreferenced(document)
	eiDigest(document)
}

// eiDraftChanged checks a changed draft. It drops the time of the last change
// if there is one, and eiDraftTime notes the new time.
func eiDraftChanged(document, _ map[string]any) error {
	if err := eiCheckQuestions(document); err != nil {
		return err
	}
	previous := document["sha256"]
	if eiDigest(document); document["sha256"] != previous {
		delete(document, "lastModifiedAt")
	}
	return nil
}

func eiDraftTime(q *request, _ *sql.Tx, r *row) error {
	if r.Document["lastModifiedAt"] == nil {
		r.Document["lastModifiedAt"] = q.now().Format(time.RFC3339Nano)
	}
	return nil
}

// eiSetReleased keeps a question set while a feed uses any version of it.
func eiSetReleased(tx querier, set row) error {
	versions, err := list(tx, eiModel, set.Region, "questionSetVersion", set.ID)
	if err != nil {
		return err
	}
	feeds := map[any]bool{}
	for _, r := range append(versions, set) {
		references, _ := r.Document["references"].([]any)
		for _, id := range references {
			feeds[id] = true
		}
	}
	return eiInUse(set, len(feeds))
}

// eiPublish makes a version of the draft. An unchanged draft answers with the
// latest version, as the API reference documents.
func eiPublish(q *request) (map[string]any, error) {
	set, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	var version row
	err = q.commit(func(tx *sql.Tx) error {
		if set, err = eiCurrent(tx, set); err != nil {
			return err
		}
		digest := set.Document["sha256"]
		if wanted, sent := q.input["sha256"]; sent && wanted != digest {
			return &fault{kind: "conflict", message: "sha256: the DRAFT has changed; its digest is " + dataText(digest) + "."}
		}
		latest := dataText(set.Document["latestVersion"])
		version, err = findBy(tx, eiModel, set.Region, "questionSetVersion", set.ID, latest, "id")
		if err == nil && version.Document["sha256"] == digest || err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		held, err := countKind(tx, eiModel, set.Region, "questionSetVersion", set.ID)
		if err != nil {
			return err
		}
		if held >= eiPublishedVersions {
			return &fault{kind: "limit", message: fmt.Sprintf("A question set has at most %d published versions besides the DRAFT.", eiPublishedVersions)}
		}
		// latestVersion stays when that version is deleted, so no number returns.
		before, _ := strconv.Atoi(latest)
		number := strconv.Itoa(before + 1)
		version = row{Service: eiModel, Region: set.Region, Kind: "questionSetVersion", Parent: set.ID, ID: number, Name: number, ARN: set.ARN + "/version/" + number, Tags: map[string]string{},
			Document: map[string]any{"version": number, "lastModifiedAt": q.now().Format(time.RFC3339Nano), "references": []any{}}}
		for _, member := range append([]string{"arn", "id", "name", "sha256"}, eiQuestionLists...) {
			version.Document[member] = set.Document[member]
		}
		if description, sent := q.input["description"]; sent {
			version.Document["description"] = description
		}
		if version.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertUnchecked(tx, version); err != nil {
			return err
		}
		set.Document["latestVersion"] = number
		return updateRow(tx, set)
	})
	if err != nil {
		return nil, err
	}
	return eiVersionAnswer(q, set, version), nil
}

// eiVersionAnswer describes a version with what only its question set holds.
func eiVersionAnswer(q *request, set, version row) map[string]any {
	version.Document["latestVersion"], version.Tags = set.Document["latestVersion"], set.Tags
	return q.output(version, nil)
}

func eiGetQuestionSet(q *request) (map[string]any, error) {
	set, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	wanted := dataText(q.input["questionSetVersion"])
	if wanted == "" || wanted == eiDraft {
		return q.output(set, nil), nil
	}
	version, err := findBy(q.readStore(), eiModel, set.Region, "questionSetVersion", set.ID, wanted, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, q.missingResource("questionSetVersion", wanted, fmt.Sprintf("Question set %s has no version %s.", set.ID, wanted))
	}
	if err != nil {
		return nil, err
	}
	return eiVersionAnswer(q, set, version), nil
}

// eiListVersions lists the DRAFT and then the versions from the highest number
// to the lowest. A page token holds the number that the page before ended with.
func eiListVersions(q *request) (map[string]any, error) {
	set, err := q.parentRow(q.resource())
	if err != nil {
		return nil, err
	}
	if err := q.authorizeTarget("", set); err != nil {
		return nil, err
	}
	versions, err := list(q.readStore(), eiModel, set.Region, "questionSetVersion", set.ID)
	if err != nil {
		return nil, err
	}
	versions = append(versions, *set)
	slices.Reverse(versions)
	if token := dataText(q.input["nextToken"]); token != "" {
		after, ok := pageAfter(token, q.op.Name, q.region, set.ID)
		if !ok {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
		versions = slices.DeleteFunc(versions[1:], func(r row) bool { return after > 0 && eiNumber(r) >= after })
	}
	limit := 100
	if n, sent := q.input["maxResults"].(int64); sent {
		limit = int(n)
	}
	next := ""
	if len(versions) > limit {
		versions = versions[:limit]
		next = pageToken(q.op.Name, q.region, set.ID, eiNumber(versions[limit-1]))
	}
	items := make([]any, len(versions))
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	for i, r := range versions {
		items[i], _ = enc.project("QuestionSetVersionSummary", r.Document, 0)
	}
	out := map[string]any{"versions": items}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

// eiNumber is the number of a published version, and 0 for the DRAFT.
func eiNumber(r row) int64 {
	n, _ := strconv.ParseInt(dataText(r.Document["version"]), 10, 64)
	return n
}

// eiCurrent reads an authorized row again inside the transaction that changes it.
func eiCurrent(tx *sql.Tx, r row) (row, error) {
	current, err := findARN(tx, r.Service, r.ARN)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist.", r.Kind, r.ID)}
	}
	return current, err
}
