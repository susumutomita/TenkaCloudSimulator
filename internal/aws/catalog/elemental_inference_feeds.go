package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The quotas "Outputs per feed", "Enabled outputs per feed" and "Enabled
// function outputs per feed" of the user guide.
const (
	eiOutputs          = 30
	eiEnabledOutputs   = 5
	eiEnabledFunctions = 2
)

// eiTarget is the row of a dictionary, a question set, a version of one or a
// function that an output refers to.
type eiTarget struct{ kind, parent, id string }

// eiSources are the outputs that a function output can take its input from: the
// context that reads such an output, the member that names it, its type, the
// triggers which the context allows, and the trigger that needs the output
// whatever the function reads.
var eiSources = []struct {
	context, member, output string
	triggers                []string
	boundary                string
}{
	{"SUBTITLES", "subtitlingSettings", "subtitling", []string{"fixedInterval"}, ""},
	{"CONTEXTUAL_METADATA", "contextualMetadataSettings", "contextualMetadata", []string{"perScene", "perShot"}, "perScene"},
	{"CLIP_METADATA", "clippingSettings", "clipping", []string{"perClip", "fixedInterval"}, "perClip"},
}

func eiFeedStatus(document map[string]any, _ time.Time) {
	if document["status"] == "CREATING" {
		document["status"] = "AVAILABLE"
	}
}

func eiFeedRequest(in map[string]any) error {
	if err := eiTags(in); err != nil {
		return err
	}
	if outputs, _ := in["outputs"].([]any); len(outputs) == 0 {
		return invalid("outputs: a new feed needs at least one output.")
	}
	return nil
}

// eiReplaceFeed removes the role that an update leaves out: UpdateFeed replaces
// the role like the outputs, and a role that stays has passed iam:PassRole.
func eiReplaceFeed(document, supplied map[string]any) error {
	if supplied["accessRoleArn"] == nil {
		delete(document, "accessRoleArn")
	}
	return nil
}

// eiFeedReplaceable compares the outputs of an update with those they replace.
func eiFeedReplaceable(_ querier, previous, next row) error {
	if previous.Document["status"] == "ARCHIVED" {
		return invalid("The feed %s is ARCHIVED and cannot change.", previous.ID)
	}
	before := map[string]map[string]any{}
	for _, output := range eiOutputList(previous.Document) {
		before[dataText(output["name"])] = output
	}
	for _, output := range eiOutputList(next.Document) {
		name := dataText(output["name"])
		held, exists := before[name]
		if exists && eiMember(held["outputConfig"]) != eiMember(output["outputConfig"]) {
			return invalid("outputs: the type of output %s cannot change.", name)
		}
		if (output["fromAssociation"] == true) != (held["fromAssociation"] == true) {
			return invalid("outputs: fromAssociation of output %s must stay as it is.", name)
		}
	}
	return nil
}

func eiOutputList(document map[string]any) []map[string]any {
	items, _ := document["outputs"].([]any)
	outputs := make([]map[string]any, len(items))
	for i, item := range items {
		outputs[i], _ = item.(map[string]any)
	}
	return outputs
}

// eiMember is the name of the one member that a union has.
func eiMember(union any) string {
	members, _ := union.(map[string]any)
	for name := range members {
		return name
	}
	return ""
}

// eiKeepFeed completes a feed that is created or replaced and moves its references.
func eiKeepFeed(_ *request, tx *sql.Tx, r *row) error {
	r.Document["dataEndpoints"] = []any{fmt.Sprintf("https://%s.data.elemental-inference.%s.invalid", r.ID, r.Region)}
	targets, err := eiCheckOutputs(tx, *r)
	if err != nil {
		return err
	}
	return eiLink(tx, *r, targets)
}

// eiLink makes targets what a feed refers to, in place of what its stored
// outputs refer to. Every row that gains or loses the feed gets a new
// generation, so a deletion or an update that read it before is refused.
func eiLink(tx *sql.Tx, feed row, targets map[eiTarget]row) error {
	previous, err := findARN(tx, eiModel, feed.ARN)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	held := map[eiTarget]bool{}
	for _, output := range eiOutputList(previous.Document) {
		for _, target := range eiTargets(output) {
			_, stays := targets[target]
			done := held[target]
			if held[target] = true; stays || done {
				continue
			}
			r, err := findBy(tx, eiModel, feed.Region, target.kind, target.parent, target.id, "id")
			if err != nil {
				return err
			}
			references, _ := r.Document["references"].([]any)
			r.Document["references"] = slices.DeleteFunc(references, func(id any) bool { return id == feed.ID })
			if err := updateUnchecked(tx, r); err != nil {
				return err
			}
		}
	}
	for target, r := range targets {
		if held[target] {
			continue
		}
		references, _ := r.Document["references"].([]any)
		r.Document["references"] = append(references, feed.ID)
		if err := updateUnchecked(tx, r); err != nil {
			return err
		}
	}
	return nil
}

// eiTargets lists what an output refers to.
func eiTargets(output map[string]any) []eiTarget {
	config, _ := output["outputConfig"].(map[string]any)
	var targets []eiTarget
	if id := dataText(lookupPath(config, "subtitling.dictionary")); id != "" {
		targets = append(targets, eiTarget{"dictionary", "", id})
	}
	if arn := dataText(lookupPath(config, "function.functionArn")); config["function"] != nil {
		targets = append(targets, eiTarget{"function", "", arn[strings.LastIndex(arn, "/")+1:]})
	}
	for _, level := range []string{"shot", "scene"} {
		set, _ := lookupPath(config, "contextualMetadata.customQuestions."+level).(map[string]any)
		if id, version := dataText(set["questionSetId"]), dataText(set["version"]); version == eiDraft {
			targets = append(targets, eiTarget{"questionSet", "", id})
		} else if set != nil {
			targets = append(targets, eiTarget{"questionSetVersion", id, version})
		}
	}
	return targets
}

// eiCheckOutputs checks the outputs of a feed against each other and against
// what they refer to, which it returns.
func eiCheckOutputs(tx querier, feed row) (map[eiTarget]row, error) {
	outputs := eiOutputList(feed.Document)
	if len(outputs) > eiOutputs {
		return nil, &fault{kind: "limit", message: fmt.Sprintf("A feed has at most %d outputs.", eiOutputs)}
	}
	named, enabled := map[string]map[string]any{}, map[string]int{}
	clippings := 0
	for _, output := range outputs {
		name, kind := dataText(output["name"]), eiMember(output["outputConfig"])
		if named[name] != nil {
			return nil, invalid("outputs: the name %s is used twice.", name)
		}
		named[name] = output
		if output["status"] == "ENABLED" {
			enabled[""]++
			enabled[kind]++
		}
		if kind == "clipping" {
			clippings++
		}
	}
	if enabled[""] > eiEnabledOutputs || enabled["function"] > eiEnabledFunctions {
		return nil, &fault{kind: "limit", message: fmt.Sprintf("A feed has at most %d enabled outputs, of which %d are functions.", eiEnabledOutputs, eiEnabledFunctions)}
	}
	if enabled["function"] > 0 && enabled[""] == enabled["function"] {
		return nil, invalid("outputs: an enabled function output needs an enabled output of another type.")
	}
	if clippings > 1 {
		return nil, invalid("outputs: a feed has at most one clipping output.")
	}
	targets := map[eiTarget]row{}
	for _, output := range outputs {
		for _, target := range eiTargets(output) {
			found, err := findBy(tx, eiModel, feed.Region, target.kind, target.parent, target.id, "id")
			if errors.Is(err, sql.ErrNoRows) {
				return nil, invalid("outputs: the %s %s of output %s does not exist.", target.kind, strings.TrimPrefix(target.parent+" "+target.id, " "), output["name"])
			}
			if err != nil {
				return nil, err
			}
			targets[target] = found
		}
		if err := eiCheckOutput(feed, output, named, targets); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

func eiCheckOutput(feed row, output map[string]any, named map[string]map[string]any, targets map[eiTarget]row) error {
	name := dataText(output["name"])
	config, _ := output["outputConfig"].(map[string]any)
	settings, _ := config[eiMember(config)].(map[string]any)
	switch eiMember(config) {
	case "clipping":
		if settings["dataSourceConfiguration"] != nil {
			return invalid("outputs: the simulator has no sports data, so output %s cannot name a fixtureId.", name)
		}
	case "cropping":
		groups, _ := settings["templateGroups"].([]any)
		if len(groups) > 0 && feed.Document["accessRoleArn"] == nil {
			return invalid("accessRoleArn: output %s reads template images and needs a role.", name)
		}
		return eiCheckTemplates(name, groups)
	case "contextualMetadata":
		if settings["customQuestions"] != nil && len(eiTargets(output)) == 0 {
			return invalid("outputs: customQuestions of output %s needs shot or scene.", name)
		}
		if settings["customQuestions"] != nil && settings["extendedAnalysis"] != "DISABLED" {
			return invalid("outputs: output %s has customQuestions and needs extendedAnalysis DISABLED.", name)
		}
	case "subtitling":
		language, _, _ := strings.Cut(dataText(settings["language"]), "-")
		if filter := dataText(settings["profanityFilter"]); filter != "" && filter != "DISABLED" && !slices.Contains([]string{"eng", "spa", "ita"}, language) {
			return invalid("outputs: profanityFilter of output %s is only for English, Spanish and Italian.", name)
		}
		if ratio, _ := settings["aspectRatio"].(map[string]any); ratio != nil {
			width, _ := Number(ratio["width"])
			height, _ := Number(ratio["height"])
			if size := [2]float64{width, height}; size != [2]float64{16, 9} && size != [2]float64{9, 16} {
				return invalid("outputs: aspectRatio of output %s must be 16:9 or 9:16.", name)
			}
		}
		for _, target := range eiTargets(output) {
			if targets[target].Document["language"] != language {
				return invalid("outputs: the dictionary of output %s has another language.", name)
			}
		}
	case "function":
		return eiCheckFunction(feed, output, settings, named, targets[eiTargets(output)[0]])
	}
	return nil
}

// eiCheckTemplates applies the rules of "Configuring smart crop".
func eiCheckTemplates(output string, groups []any) error {
	seen := map[string]bool{}
	for _, item := range groups {
		group, _ := item.(map[string]any)
		images, _ := group["templateUris"].([]any)
		for _, value := range append([]any{group["name"]}, images...) {
			text := dataText(value)
			if seen[text] {
				return invalid("outputs: the template groups of output %s use %s twice.", output, text)
			}
			seen[text] = true
		}
	}
	return nil
}

// eiCheckFunction applies "Rules that Elemental Inference checks when you
// attach a function".
func eiCheckFunction(feed row, output, settings map[string]any, named map[string]map[string]any, function row) error {
	name := dataText(output["name"])
	if settings["functionArn"] != function.ARN {
		return invalid("outputs: functionArn of output %s must be %s.", name, function.ARN)
	}
	if lookupPath(function.Document, "target.bedrock") != nil && feed.Document["accessRoleArn"] == nil {
		return invalid("accessRoleArn: the function of output %s invokes a model and needs a role.", name)
	}
	trigger := eiMember(settings["trigger"])
	if seconds, _ := Number(lookupPath(settings, "trigger.fixedInterval.intervalSeconds")); trigger == "fixedInterval" && seconds < 4 && function.Document["eventBridgeDelivery"] == "ENABLED" {
		return invalid("outputs: the function of output %s delivers to EventBridge and needs an interval of at least 4 seconds.", name)
	}
	contexts, _ := function.Document["contextTypes"].([]any)
	for _, source := range eiSources {
		reads := slices.Contains(contexts, any(source.context))
		if reads && !slices.Contains(source.triggers, trigger) {
			return invalid("outputs: the function of output %s reads %s, which the trigger %s does not have.", name, source.context, trigger)
		}
		from := dataText(lookupPath(settings, source.member+".outputName"))
		if from == "" {
			if reads || trigger == source.boundary {
				return invalid("outputs: output %s needs %s.outputName.", name, source.member)
			}
			continue
		}
		if other := named[from]; other == nil || eiMember(other["outputConfig"]) != source.output || output["status"] == "ENABLED" && other["status"] != "ENABLED" {
			return invalid("outputs: %s.outputName of output %s must name a %s output of the feed that is enabled if this output is.", source.member, name, source.output)
		}
	}
	return nil
}

// errEIDryRun ends the transaction of a dry run that passed every check.
var errEIDryRun = errors.New("the dry run changes nothing")

// eiChangeFeed authorizes the caller and changes the feed in one transaction. A
// dry run does all of it and rolls back.
func eiChangeFeed(q *request, change func(tx *sql.Tx, feed *row) error) (map[string]any, error) {
	feed, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := eiCurrent(tx, feed)
		if err != nil {
			return err
		}
		eiFeedStatus(current.Document, q.now())
		if err := change(tx, &current); err != nil {
			return err
		}
		if err := updateRow(tx, current); err != nil {
			return err
		}
		if q.input["dryRun"] == true {
			return errEIDryRun
		}
		return nil
	})
	if err != nil && !errors.Is(err, errEIDryRun) {
		return nil, err
	}
	return map[string]any{"arn": feed.ARN, "id": feed.ID}, nil
}

func eiAssociate(q *request) (map[string]any, error) {
	return eiChangeFeed(q, func(tx *sql.Tx, feed *row) error {
		resource := dataText(q.input["associatedResourceName"])
		if strings.HasPrefix(resource, "arn:") {
			return invalid("associatedResourceName: expected a name, not an ARN.")
		}
		if feed.Document["status"] == "ARCHIVED" {
			return &fault{kind: "conflict", message: "The feed " + feed.ID + " is ARCHIVED."}
		}
		if held := dataText(lookupPath(feed.Document, "association.associatedResourceName")); held != "" && held != resource {
			return &fault{kind: "conflict", message: "The feed " + feed.ID + " is associated with another resource."}
		}
		var active int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='feed' AND id<>? AND json_extract(document,'$.status')='ACTIVE'", eiModel, feed.Region, feed.ID).Scan(&active); err != nil {
			return err
		}
		if limit := eiRegions[feed.Region]; active >= limit {
			return &fault{kind: "limit", message: fmt.Sprintf("At most %d feeds are ACTIVE in %s.", limit, feed.Region)}
		}
		names := map[string]bool{}
		for _, output := range eiOutputList(feed.Document) {
			names[dataText(output["name"])] = true
		}
		outputs, _ := feed.Document["outputs"].([]any)
		for _, output := range eiOutputList(q.input) {
			if names[dataText(output["name"])] {
				return &fault{kind: "conflict", message: "The feed " + feed.ID + " has an output " + dataText(output["name"]) + "."}
			}
			added := ibClone(output)
			added["fromAssociation"] = true
			outputs = append(outputs, added)
		}
		feed.Document["outputs"] = outputs
		feed.Document["association"] = map[string]any{"associatedResourceName": resource}
		feed.Document["status"] = "ACTIVE"
		return eiKeepFeed(q, tx, feed)
	})
}

func eiDisassociate(q *request) (map[string]any, error) {
	return eiChangeFeed(q, func(tx *sql.Tx, feed *row) error {
		if feed.Document["status"] != "ACTIVE" {
			return &fault{kind: "conflict", message: "The feed " + feed.ID + " is not ACTIVE."}
		}
		if lookupPath(feed.Document, "association.associatedResourceName") != q.input["associatedResourceName"] {
			return invalid("associatedResourceName: the feed is associated with another resource.")
		}
		// "The outputs keep their names and configuration", so the feed still
		// refers to what they use until it is deleted.
		for _, output := range eiOutputList(feed.Document) {
			output["status"] = "DISABLED"
		}
		delete(feed.Document, "association")
		feed.Document["status"] = "ARCHIVED"
		return deleteChildren(tx, eiModel, feed.Region, feed.ID, []string{"scheduleAction"})
	})
}
