package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// A feed policy and the games of a sports data source. Neither has an effect on
// video: no caller can read metadata of a feed, and no output reports a play.

// eiPolicyAction is "the only supported action" of a feed policy. The simulator
// has no entrance for it, so a stored policy grants nothing.
const eiPolicyAction = "elemental-inference:GetMetadata"

// eiPolicy applies "Policy requirements" of the user guide.
func eiPolicy(in map[string]any) error {
	decoder := json.NewDecoder(strings.NewReader(dataText(in["policy"])))
	var policy map[string]any
	if err := decoder.Decode(&policy); err != nil || policy == nil || decoder.Decode(new(any)) != io.EOF {
		return invalid("policy: expected one JSON object.")
	}
	if version := policy["Version"]; version != "2012-10-17" && version != "2008-10-17" {
		return invalid("policy: Version must be 2012-10-17 or 2008-10-17.")
	}
	statements, ok := policy["Statement"].([]any)
	if one, single := policy["Statement"].(map[string]any); single {
		statements, ok = []any{one}, true
	}
	if !ok || len(statements) == 0 {
		return invalid("policy: Statement needs at least one statement.")
	}
	for name := range policy {
		if !slices.Contains([]string{"Version", "Id", "Statement"}, name) {
			return invalid("policy: the element %s is not supported.", name)
		}
	}
	seen := map[string]bool{}
	for i, item := range statements {
		statement, _ := item.(map[string]any)
		for name := range statement {
			if !slices.Contains([]string{"Sid", "Effect", "Principal", "Action", "Resource", "Condition"}, name) {
				return invalid("policy: statement %d has the element %s, which a feed policy cannot use.", i+1, name)
			}
		}
		sid := dataText(statement["Sid"])
		if sid == "" || seen[sid] {
			return invalid("policy: statement %d needs a Sid of its own.", i+1)
		}
		seen[sid] = true
		if effect := statement["Effect"]; effect != "Allow" && effect != "Deny" {
			return invalid("policy: Effect of %s must be Allow or Deny.", sid)
		}
		if actions := eiTexts(statement["Action"]); len(actions) == 0 || slices.ContainsFunc(actions, func(action string) bool { return !strings.EqualFold(action, eiPolicyAction) }) {
			return invalid("policy: Action of %s can only be %s.", sid, eiPolicyAction)
		}
		if len(eiTexts(statement["Resource"])) == 0 {
			return invalid("policy: Resource of %s must be an ARN or a list of ARNs.", sid)
		}
		if condition, sent := statement["Condition"]; sent {
			if _, ok := condition.(map[string]any); !ok {
				return invalid("policy: Condition of %s must be an object.", sid)
			}
		}
		principals, _ := statement["Principal"].(map[string]any)
		if len(principals) == 0 {
			return invalid("policy: Principal of %s must name accounts, identities or services, and not everyone.", sid)
		}
		for kind, value := range principals {
			names := eiTexts(value)
			if len(names) == 0 || !slices.Contains([]string{"AWS", "Service", "Federated", "CanonicalUser"}, kind) {
				return invalid("policy: Principal of %s is not valid.", sid)
			}
			for _, name := range names {
				if strings.Contains(name, "*") || strings.Contains(name, ":group/") {
					return invalid("policy: Principal of %s cannot be a wildcard or a group.", sid)
				}
			}
		}
	}
	return nil
}

// eiTexts reads an element that is one string or a list of strings.
func eiTexts(value any) []string {
	items, ok := value.([]any)
	if !ok {
		items = []any{value}
	}
	texts := make([]string, len(items))
	for i, item := range items {
		if texts[i] = dataText(item); texts[i] == "" {
			return nil
		}
	}
	return texts
}

// eiMaxGames bounds the games of the operator's file, a simulator choice.
const eiMaxGames = 500

// ElementalInferenceGames is the validated content of the operator's file. The
// API calls a game a fixture.
type ElementalInferenceGames struct{ records []map[string]any }

func eiSuppliedGames(cfg *Config) []map[string]any {
	if cfg.ElementalInference == nil {
		return nil
	}
	return cfg.ElementalInference.records
}

// LoadElementalInferenceGames reads and validates the operator's file. A file
// with any invalid content is refused whole: nothing is loaded from it.
func LoadElementalInferenceGames(path string) (*ElementalInferenceGames, error) {
	const what = "Elemental Inference fixtures file"
	document, err := readOperatorDocument(what, path)
	if err != nil {
		return nil, err
	}
	games, err := parseElementalInferenceGames(document)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return games, nil
}

func parseElementalInferenceGames(document map[string]any) (*ElementalInferenceGames, error) {
	model, err := loadModel(eiModel)
	if err != nil {
		return nil, err
	}
	items, ok := document["fixtures"].([]any)
	if !ok || len(document) != 1 || len(items) > eiMaxGames {
		return nil, fmt.Errorf("the only member of the file is fixtures, a list of at most %d games (names are exact and case-sensitive)", eiMaxGames)
	}
	games, seen := &ElementalInferenceGames{}, map[any]bool{}
	for i, item := range items {
		at := fmt.Sprintf("fixtures[%d]", i)
		entry, _ := item.(map[string]any)
		sport, _ := entry["sport"].(string)
		delete(entry, "sport")
		if !slices.Contains(model.Shapes["DataSourceSport"].Enum, sport) {
			return nil, fmt.Errorf("%s: sport must be one of %s", at, strings.Join(model.Shapes["DataSourceSport"].Enum, ", "))
		}
		decoded, err := (&decoder{model: model}).decode("FixtureSummary", item, at, 0)
		if err != nil {
			return nil, err
		}
		game := decoded.(map[string]any)
		if game["scheduledStart"] == nil {
			return nil, fmt.Errorf("%s: scheduledStart is required, because a search is by day", at)
		}
		if seen[game["fixtureId"]] {
			return nil, fmt.Errorf("%s: %v is listed twice", at, game["fixtureId"])
		}
		seen[game["fixtureId"]], game["sport"] = true, sport
		games.records = append(games.records, stored(game).(map[string]any))
	}
	return games, nil
}

// eiWindow reads the days of a search: "The window from startDate through
// endDate must not exceed seven days."
func eiWindow(in map[string]any) (from, until time.Time, err error) {
	first := dataText(in["startDate"])
	last := dataText(in["endDate"])
	if last == "" {
		last = first
	}
	from, err = time.Parse(time.DateOnly, first)
	end, other := time.Parse(time.DateOnly, last)
	return from, end.AddDate(0, 0, 1), errors.Join(err, other)
}

func eiSearchRequest(in map[string]any) error {
	from, until, err := eiWindow(in)
	if err != nil || !until.After(from) || until.After(from.AddDate(0, 0, 7)) {
		return invalid("startDate, endDate: expected dates as YYYY-MM-DD, with at most seven days from the first through the last.")
	}
	return nil
}

// eiGameFound reports whether a game is on one of the days and satisfies every
// filter with one of its values.
func eiGameFound(in, game map[string]any) bool {
	from, until, err := eiWindow(in)
	start, wrong := time.Parse(time.RFC3339Nano, dataText(game["scheduledStart"]))
	if err != nil || wrong != nil || start.Before(from) || !start.Before(until) || game["sport"] != in["sport"] {
		return false
	}
	filters, _ := in["filters"].([]any)
	competitors, _ := game["competitors"].([]any)
	for _, item := range filters {
		filter, _ := item.(map[string]any)
		values, _ := filter["values"].([]any)
		if !slices.ContainsFunc(competitors, func(competitor any) bool {
			name := dataText(competitor.(map[string]any)["name"])
			return slices.ContainsFunc(values, func(value any) bool { return strings.EqualFold(name, dataText(value)) })
		}) {
			return false
		}
	}
	return true
}

// eiCheckGame refuses a game that the operator's file does not have.
func (q *request) eiCheckGame(id any) error {
	if !slices.ContainsFunc(eiSuppliedGames(&q.e.cfg), func(game map[string]any) bool { return game["fixtureId"] == id }) {
		return invalid("fixtureId: there is no fixture %v.", id)
	}
	return nil
}
