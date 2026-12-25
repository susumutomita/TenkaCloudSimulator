package catalog

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// AWS Elemental MediaLive pull inputs and their attachment to channels. An
// input is a stored record: only a running channel reads its source, and only
// from the local Amazon S3. Its State and AttachedChannels are written in the same transaction
// as every channel create, update or delete that attaches or detaches it.

const (
	// mediaLiveInputLimit is a simulator choice: the quota pages that were
	// read give no number for inputs per Region.
	mediaLiveInputLimit = 50
	// mediaLiveAttachmentLimit is the documented constraint "You can attach
	// up to 20 inputs to a channel." (MediaLive limitations and rules).
	mediaLiveAttachmentLimit = 20
)

// mediaLivePullTypes are the input types whose sources are URLs the caller
// names; every push, device, MediaConnect, CDI, SRT, multicast, SMPTE 2110,
// SDI and router input needs endpoints or hardware the simulator lacks.
var mediaLivePullTypes = []string{"URL_PULL", "MP4_FILE", "TS_FILE", "RTMP_PULL"}

// mediaLiveInputRefused lists input members that only push, device, network
// or router inputs use, and RoleArn, which only MediaConnect inputs assume.
var mediaLiveInputRefused = []string{"Destinations", "InputDevices", "MediaConnectFlows", "RoleArn", "Vpc", "SrtSettings", "MulticastSettings",
	"Smpte2110ReceiverGroupSettings", "SdiSources", "RouterSettings", "SpecialRouterSettings", "InputSecurityGroups"}

func mediaLiveBad(format string, args ...any) error {
	return Failure("BadRequestException", fmt.Sprintf(format, args...))
}

// mediaLiveTags refuses the reserved aws: prefix in any letter case.
func mediaLiveTags(input map[string]any) error {
	tags, _ := input["Tags"].(map[string]any)
	for key := range tags {
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return mediaLiveBad("Tag keys may not start with the reserved prefix aws:.")
		}
	}
	return nil
}

// mediaLiveInput is the Check of CreateInput and UpdateInput.
func mediaLiveInput(input map[string]any) error {
	for _, member := range mediaLiveInputRefused {
		if _, ok := input[member]; ok {
			return mediaLiveBad("%s is not supported: the simulator serves only pull inputs (URL_PULL, MP4_FILE, TS_FILE, RTMP_PULL) and stores no push endpoint, device, flow, role or network.", member)
		}
	}
	if _, update := input["InputId"]; !update {
		kind, _ := input["Type"].(string)
		if !slices.Contains(mediaLivePullTypes, kind) {
			return mediaLiveBad("Type must be one of %s; other input types need endpoints or devices the simulator does not have.", strings.Join(mediaLivePullTypes, ", "))
		}
		if location, given := input["InputNetworkLocation"].(string); given && location != "AWS" {
			return mediaLiveBad("InputNetworkLocation ON_PREMISES needs a MediaLive Anywhere cluster, which the simulator does not have.")
		}
		if _, given := input["Sources"]; !given {
			return mediaLiveBad("A pull input needs one source (single-pipeline) or two sources (standard).")
		}
	}
	if sources, given := input["Sources"].([]any); given {
		if len(sources) < 1 || len(sources) > 2 {
			return mediaLiveBad("A pull input needs one source (single-pipeline) or two sources (standard).")
		}
		for _, item := range sources {
			source, _ := item.(map[string]any)
			if _, ok := source["Username"]; ok {
				return mediaLiveBad("Source user names and password parameters are not stored by the simulator.")
			}
			if _, ok := source["PasswordParam"]; ok {
				return mediaLiveBad("Source user names and password parameters are not stored by the simulator.")
			}
			url, _ := source["Url"].(string)
			scheme, rest, found := strings.Cut(url, "://")
			if !found || scheme == "" || rest == "" || strings.ContainsFunc(url, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
				return mediaLiveBad("Every source needs a Url of the form scheme://location without control characters.")
			}
			if strings.Contains(url, "$urlPath$") {
				return mediaLiveBad("Dynamic inputs ($urlPath$) are not supported: no input switch can supply a path in the simulator.")
			}
		}
		input["InputClass"] = "SINGLE_PIPELINE"
		if len(sources) == 2 {
			input["InputClass"] = "STANDARD"
		}
	}
	return mediaLiveTags(input)
}

// mediaLiveAttachments validates the input attachments of a channel in the
// write transaction: each names an existing input of the Region that no other
// channel attaches, names are unique, and a STANDARD channel attaches only
// STANDARD inputs ("Standard channel – You can attach only standard-class
// inputs.").
func mediaLiveAttachments(tx querier, channel row) error {
	if err := mediaLiveCheckAttachments(tx, channel); err != nil {
		return err
	}
	return mediaLiveSync(tx, channel.Region, channel.ID, nil, mediaLiveAttachedIDs(channel))
}

func mediaLiveCheckAttachments(tx querier, channel row) error {
	attachments, _ := channel.Document["InputAttachments"].([]any)
	if len(attachments) > mediaLiveAttachmentLimit {
		return mediaLiveInvalid("inputAttachments", fmt.Sprintf("A channel attaches at most %d inputs.", mediaLiveAttachmentLimit))
	}
	class, _ := channel.Document["ChannelClass"].(string)
	channels, err := list(tx, "medialive", channel.Region, "channel", "")
	if err != nil {
		return err
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for i, item := range attachments {
		path := fmt.Sprintf("inputAttachments[%d]", i)
		attachment, _ := item.(map[string]any)
		id, _ := attachment["InputId"].(string)
		if id == "" {
			return mediaLiveInvalid(path+".inputId", "Every input attachment needs an InputId.")
		}
		if ids[id] {
			return mediaLiveInvalid(path+".inputId", "The input "+id+" is attached twice.")
		}
		ids[id] = true
		if name, _ := attachment["InputAttachmentName"].(string); name != "" {
			if names[name] {
				return mediaLiveInvalid(path+".inputAttachmentName", "The attachment name "+name+" is used twice.")
			}
			names[name] = true
		}
		input, err := findBy(tx, "medialive", channel.Region, "input", "", id, "id")
		if err == sql.ErrNoRows {
			return mediaLiveInvalid(path+".inputId", "The input "+id+" does not exist.")
		}
		if err != nil {
			return err
		}
		if class == "STANDARD" && input.Document["InputClass"] != "STANDARD" {
			return mediaLiveInvalid(path+".inputId", "A STANDARD channel attaches only STANDARD inputs; the input "+id+" is SINGLE_PIPELINE.")
		}
		for _, other := range channels {
			if other.ARN != channel.ARN && slices.Contains(mediaLiveAttachedIDs(other), id) {
				return mediaLiveInvalid(path+".inputId", "The input "+id+" is already attached to channel "+other.ID+"; an input can be attached to only one channel.")
			}
		}
	}
	return nil
}

func mediaLiveInvalid(path, message string) error {
	return &fault{kind: "validation", code: "UnprocessableEntityException", message: message,
		fields: map[string]any{"ValidationErrors": []any{map[string]any{"ElementPath": path, "ErrorMessage": message}}}}
}

func mediaLiveAttachedIDs(channel row) []string {
	var ids []string
	attachments, _ := channel.Document["InputAttachments"].([]any)
	for _, item := range attachments {
		attachment, _ := item.(map[string]any)
		if id, _ := attachment["InputId"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// mediaLiveChannelUpdate is the CheckUpdate of UpdateChannel: the new
// attachments must hold, a STANDARD channel keeps only STANDARD inputs, and an
// attachment an input switch action of the schedule names cannot be removed.
func mediaLiveChannelUpdate(tx querier, previous, next row) error {
	if !mlIdle(previous) {
		return mlConflict("The channel %s is %v; stop it before you change it.", previous.ID, previous.Document["State"])
	}
	if err := mediaLiveCheckAttachments(tx, next); err != nil {
		return err
	}
	kept := map[string]bool{}
	attachments, _ := next.Document["InputAttachments"].([]any)
	for _, item := range attachments {
		attachment, _ := item.(map[string]any)
		if name, _ := attachment["InputAttachmentName"].(string); name != "" {
			kept[name] = true
		}
	}
	actions, err := mediaLiveScheduleActions(tx, previous.Seq)
	if err != nil {
		return err
	}
	for _, action := range actions {
		if reference := mediaLiveSwitchReference(action.document); reference != "" && !kept[reference] {
			return mediaLiveInvalid("inputAttachments", "The schedule action "+action.name+" switches to the attachment "+reference+"; delete it before removing the attachment.")
		}
	}
	return mediaLiveSync(tx, next.Region, next.ID, mediaLiveAttachedIDs(previous), mediaLiveAttachedIDs(next))
}

// mediaLiveInputDeletable is the CheckInUse of DeleteInput.
func mediaLiveInputDeletable(_ *request, tx querier, input row) error {
	channels, err := list(tx, "medialive", input.Region, "channel", "")
	if err != nil {
		return err
	}
	for _, channel := range channels {
		if slices.Contains(mediaLiveAttachedIDs(channel), input.ID) {
			return &fault{kind: "conflict", code: "ConflictException", message: "The input " + input.ID + " is attached to channel " + channel.ID + "; detach it before deleting it."}
		}
	}
	return nil
}

// mediaLiveInputUpdate is the CheckUpdate of UpdateInput: "you can edit the
// input only if the channel is idle", and an input attached to a STANDARD
// channel cannot become SINGLE_PIPELINE.
func mediaLiveInputUpdate(tx querier, _, next row) error {
	channels, err := list(tx, "medialive", next.Region, "channel", "")
	if err != nil {
		return err
	}
	for _, channel := range channels {
		if !slices.Contains(mediaLiveAttachedIDs(channel), next.ID) {
			continue
		}
		if !mlIdle(channel) {
			return mlConflict("The input %s is attached to the channel %s, which is %v; stop it before you change the input.", next.ID, channel.ID, channel.Document["State"])
		}
		if channel.Document["ChannelClass"] == "STANDARD" && next.Document["InputClass"] != "STANDARD" {
			return mediaLiveBad("The input %s is attached to the STANDARD channel %s, which needs two sources.", next.ID, channel.ID)
		}
	}
	return nil
}

// mediaLiveSync records on each input whether a channel attaches it, in the
// channel's write transaction, so a read never derives it from other rows.
// Inputs in before but not in after are detached; inputs in after are
// attached to the channel.
func mediaLiveSync(tx querier, region, channel string, before, after []string) error {
	write, ok := tx.(*sql.Tx)
	if !ok {
		return fmt.Errorf("a MediaLive attachment change needs its write transaction")
	}
	for _, id := range before {
		if !slices.Contains(after, id) {
			if err := mediaLiveMark(write, region, id, "DETACHED", []any{}); err != nil {
				return err
			}
		}
	}
	for _, id := range after {
		if err := mediaLiveMark(write, region, id, "ATTACHED", []any{channel}); err != nil {
			return err
		}
	}
	return nil
}

func mediaLiveMark(tx *sql.Tx, region, id, state string, channels []any) error {
	// Attachments are checked in the same transaction and an attached input
	// cannot be deleted, so a missing input here is damaged state.
	input, err := findBy(tx, "medialive", region, "input", "", id, "id")
	if err != nil {
		return err
	}
	input.Document["State"] = state
	input.Document["AttachedChannels"] = channels
	return updateRow(tx, input)
}

// mediaLivePassRole checks iam:PassRole on the role a channel assumes, as
// the service authorization reference lists for CreateChannel and
// UpdateChannel, before anything is read.
func (q *request) mediaLivePassRole() error {
	if q.op.Name != "CreateChannel" && q.op.Name != "UpdateChannel" {
		return nil
	}
	role, _ := q.input["RoleArn"].(string)
	if role == "" {
		return nil
	}
	return q.authorizeAction("iam:PassRole", role)
}

// mediaLiveKeepNoRole is the Merged of UpdateChannel: "If you do not specify
// this on an update call but the role was previously set that role will be
// removed." So nobody runs a channel that they changed with a role that they
// may not pass.
func mediaLiveKeepNoRole(channel, supplied map[string]any) error {
	if _, given := supplied["RoleArn"]; !given {
		delete(channel, "RoleArn")
	}
	return nil
}

// mediaLiveResponses adds the statuses the MediaLive operations answer beside
// the served reference's common ones, so the reference matches the wire.
func mediaLiveResponses(name string, responses map[string]any) {
	switch name {
	case "StartChannel", "StopChannel", "DeleteChannel", "UpdateInput":
		responses["409"] = map[string]any{"description": "ConflictException: the operation does not fit the state of the channel."}
	case "CreateChannel", "UpdateChannel", "BatchUpdateSchedule":
		responses["422"] = map[string]any{"description": "UnprocessableEntityException with ValidationErrors: an input attachment or schedule action the simulator refuses."}
		if name == "UpdateChannel" {
			responses["409"] = map[string]any{"description": "ConflictException: the channel is running."}
		}
	case "DeleteInput":
		responses["409"] = map[string]any{"description": "ConflictException: the input is attached to a channel."}
	}
}
