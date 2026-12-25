package catalog

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
)

// What a MediaLive channel does while it runs. The simulator encodes nothing:
// a channel can start when every output passes Dolby audio through
// (AudioCodecSettings.PassThroughSettings, the one codec setting of MediaLive
// that does not transcode) into an audio-only HLS output in local Amazon S3.
// A setting that would need anything else refuses the start by its path.

const (
	// Simulator choices: the segments a LIVE output may keep, its longest
	// segment, and what MediaLive's console, not its reference, gives defaults.
	mlMaxKeep, mlMaxSegment       = 500, 60
	mlSegment, mlIndex, mlKeep    = 10, 10, 21
	mlMaxOutputs, mlTimestampTime = 20, 600
	mlMaxRate                     = 240 // segments a minute of one channel by SegmentLength, which 20 outputs of two pipelines write by default
	mlScope                       = "passes Dolby audio through to audio-only HLS outputs in Amazon S3 and encodes nothing"
)

// mlMembers lists, for each structure of a channel, the members the simulator
// implements: nil for one that it reads, else the values that it accepts
// because they ask for nothing. An empty string or number is such a value.
var mlMembers = map[string]map[string][]any{
	"Channel": {"Name": nil, "Tags": nil, "RoleArn": nil, "ChannelClass": nil, "Destinations": nil, "EncoderSettings": nil, "InputAttachments": nil,
		"InputSpecification": nil, "LogLevel": {"DISABLED"}, "CdiInputSpecification": {mjEmpty}, "Maintenance": nil,
		"Id": nil, "Arn": nil, "State": nil, "PipelinesRunningCount": nil, "PipelineDetails": nil, "EgressEndpoints": nil},
	"InputAttachment": {"InputId": nil, "InputAttachmentName": nil, "InputSettings": nil, "AutomaticInputFailoverSettings": {mjEmpty}, "LogicalInterfaceNames": {mjEmpty}},
	// The filters and the video selector are for video, which no output has.
	"InputSettings": {"AudioSelectors": nil, "SourceEndBehavior": nil, "NetworkInputSettings": nil, "CaptionSelectors": {mjEmpty},
		"DeblockFilter": {"DISABLED"}, "DenoiseFilter": {"DISABLED"}, "InputFilter": {"AUTO", "DISABLED"}, "FilterStrength": {1},
		"Smpte2038DataPreference": {"IGNORE"}, "VideoSelector": {mjEmpty}},
	"NetworkInputSettings":   {"HlsInputSettings": nil},
	"HlsInputSettings":       {"Bandwidth": nil, "BufferSegments": nil},
	"AudioSelector":          {"Name": nil, "SelectorSettings": nil},
	"AudioSelectorSettings":  {"AudioPidSelection": nil, "AudioLanguageSelection": nil, "AudioTrackSelection": nil},
	"AudioPidSelection":      {"Pid": nil},
	"AudioLanguageSelection": {"LanguageCode": nil, "LanguageSelectionPolicy": {"STRICT"}},
	"AudioTrackSelection":    {"Tracks": nil},
	"AudioTrack":             {"Track": nil},
	"EncoderSettings": {"AudioDescriptions": nil, "OutputGroups": nil, "GlobalConfiguration": nil, "VideoDescriptions": {mjEmpty}, "CaptionDescriptions": {mjEmpty},
		"TimecodeConfig": nil, "AvailBlanking": {mjEmpty}, "AvailConfiguration": {mjEmpty}, "BlackoutSlate": {mjEmpty}, "FeatureActivations": {mjEmpty},
		"MotionGraphicsConfiguration": {mjEmpty}, "NielsenConfiguration": {mjEmpty}, "ThumbnailConfiguration": {mjEmpty}, "ColorCorrectionSettings": {mjEmpty}},
	// No output of the simulator carries a timecode, so its source has no effect.
	"TimecodeConfig": {"Source": nil},
	"GlobalConfiguration": {"InitialAudioGain": {0}, "InputEndAction": {"NONE"}, "InputLossBehavior": {mjEmpty}, "OutputLockingMode": {"DISABLED"},
		"OutputTimingSource": {"SYSTEM_CLOCK"}, "SupportLowFramerateInputs": {"DISABLED"}, "OutputLockingSettings": {mjEmpty}},
	"AudioDescription": {"Name": nil, "AudioSelectorName": nil, "CodecSettings": nil, "LanguageCode": nil, "LanguageCodeControl": nil,
		"AudioTypeControl": {"FOLLOW_INPUT"}, "AudioNormalizationSettings": {mjEmpty}, "AudioWatermarkingSettings": {mjEmpty}, "RemixSettings": {mjEmpty}, "AudioDashRoles": {mjEmpty}},
	"AudioCodecSettings":  {"PassThroughSettings": nil},
	"OutputGroup":         {"Name": nil, "OutputGroupSettings": nil, "Outputs": nil},
	"OutputGroupSettings": {"HlsGroupSettings": nil},
	"HlsGroupSettings": {"Destination": nil, "Mode": nil, "SegmentLength": nil, "IndexNSegments": nil, "KeepSegments": nil, "OutputSelection": nil,
		"ProgramDateTime": nil, "ProgramDateTimePeriod": nil, "ProgramDateTimeClock": {"SYSTEM_CLOCK"}, "ManifestDurationFormat": nil, "DiscontinuityTags": nil,
		"IncompleteSegmentBehavior": nil, "ClientCache": nil, "InputLossAction": nil, "HlsCdnSettings": nil,
		"AdMarkers": {mjEmpty}, "BaseUrlContent": {""}, "BaseUrlContent1": {""}, "BaseUrlManifest": {""}, "BaseUrlManifest1": {""}, "CaptionLanguageMappings": {mjEmpty},
		"CaptionLanguageSetting": {"OMIT"}, "CodecSpecification": nil, "DirectoryStructure": {"SINGLE_DIRECTORY"}, "HlsId3SegmentTagging": {"DISABLED"},
		"IFrameOnlyPlaylists": {"DISABLED"}, "IvInManifest": {"EXCLUDE"}, "IvSource": {"FOLLOWS_SEGMENT_NUMBER"}, "ManifestCompression": {"NONE"},
		"MinSegmentLength": {0}, "RedundantManifest": {"DISABLED"}, "SegmentationMode": {"USE_SEGMENT_DURATION"}, "SegmentsPerSubdirectory": nil,
		"StreamInfResolution": nil, "TimedMetadataId3Frame": {"NONE"}, "TimedMetadataId3Period": {0}, "TimestampDeltaMilliseconds": {0}, "TsFileMode": {"SEGMENTED_FILES"}},
	"HlsCdnSettings":       {"HlsS3Settings": {mjEmpty}},
	"Output":               {"OutputName": nil, "AudioDescriptionNames": nil, "OutputSettings": nil, "CaptionDescriptionNames": {mjEmpty}, "VideoDescriptionName": {""}},
	"OutputSettings":       {"HlsOutputSettings": nil},
	"HlsOutputSettings":    {"HlsSettings": nil, "NameModifier": nil, "SegmentModifier": nil, "H265PackagingType": nil},
	"HlsSettings":          {"AudioOnlyHlsSettings": nil},
	"AudioOnlyHlsSettings": {"AudioGroupId": nil, "AudioTrackType": nil, "SegmentType": {"AAC"}},
	"OutputDestination": {"Id": nil, "Settings": nil, "MediaPackageSettings": {mjEmpty}, "MultiplexSettings": {mjEmpty}, "SrtSettings": {mjEmpty},
		"LogicalInterfaceNames": {mjEmpty}},
	"OutputDestinationSettings": {"Url": nil},
	"InputSwitchSettings":       {"InputAttachmentNameReference": nil, "InputClippingSettings": {mjEmpty}},
}

func mlOnly(shape, at string, value any) (map[string]any, error) {
	return onlyMembers(mlMembers[shape], mlScope, at, value)
}

// mlPlan is what a channel does. The pipelines are apart only in the source
// they read and the destination they write.
type mlPlan struct {
	role, region string
	pipelines    int
	inputs       []mlInput
	audio        []mlAudio
	groups       []mlGroup
}

type mlInput struct {
	name      string
	sources   []mlSource // one for each pipeline
	loop      bool
	selectors map[string]mlSelector
	tracks    []mlSelector // the different selections that the outputs use
	track     []int        // the one of each audio description that an output uses
	bandwidth int64        // of the wanted variant, or 0
	buffer    int          // segments from the end of a live playlist, or 0
}

// mlSource is a transport stream file in S3, or a playlist when hls is set: in
// S3, or at an origin endpoint of the local MediaPackage.
type mlSource struct {
	mjObject
	hls      bool
	url      string
	endpoint mpAddress
}

// mlAudio is an audio description. Players show its name, because the catalog
// stores no StreamName (mediaLiveSecrets).
type mlAudio struct {
	name, selector, language string
	follow                   bool // the language of the input comes first
}

type mlGroup struct {
	at                                                         string
	bases                                                      []mjObject // one for each pipeline
	length, period                                             int64
	index, keep                                                int
	vod, main, media, dates, whole, breaks, cached, incomplete bool
	outputs                                                    []mlOutput
}

type mlOutput struct {
	name, segment, kind, group string
	audio                      int
}

// mlPlanChannel reads the configuration of a channel. input returns a stored
// input by its identifier.
func mlPlanChannel(channel row, input func(id string) (row, error)) (p *mlPlan, err error) {
	all, err := mlOnly("Channel", "", channel.Document)
	if err != nil {
		return nil, err
	}
	p = &mlPlan{role: dataText(all["RoleArn"]), region: channel.Region, pipelines: 2}
	if all["ChannelClass"] == "SINGLE_PIPELINE" {
		p.pipelines = 1
	}
	if p.role == "" {
		return nil, invalid("RoleArn is required to start a channel: it reads the inputs and writes the outputs.")
	}
	encoder, err := mlOnly("EncoderSettings", "EncoderSettings.", all["EncoderSettings"])
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"TimecodeConfig", "GlobalConfiguration"} {
		if _, err := mlOnly(name, "EncoderSettings."+name+".", encoder[name]); err != nil {
			return nil, err
		}
	}
	if err := p.planAudio(mjList(encoder["AudioDescriptions"])); err != nil {
		return nil, err
	}
	if err := p.planInputs(mjList(all["InputAttachments"]), input); err != nil {
		return nil, err
	}
	destinations := map[string][]any{}
	for i, value := range mjList(all["Destinations"]) {
		destination, err := mlOnly("OutputDestination", fmt.Sprintf("Destinations[%d].", i), value)
		if err != nil {
			return nil, err
		}
		destinations[dataText(destination["Id"])] = mjList(destination["Settings"])
	}
	if err := p.planGroups(mjList(encoder["OutputGroups"]), destinations); err != nil {
		return nil, err
	}
	for i := range p.inputs {
		p.inputs[i].planTracks(p)
	}
	return p, nil
}

// shortest is the least audio that an input must have. Each round of a looped
// input ends a segment of every output, so that a round that is too short would
// write more segments than mlMaxRate.
func (p *mlPlan) shortest(in *mlInput) int64 {
	outputs := 0
	for _, group := range p.groups {
		outputs += len(group.outputs)
	}
	if !in.loop {
		return mlShortest
	}
	return max(mlShortest, int64(outputs*p.pipelines)*60*mlSecond/mlMaxRate)
}

// planTracks finds what is read of an input: each selection once, and none
// that only an unused audio description names.
func (in *mlInput) planTracks(p *mlPlan) {
	in.track = make([]int, len(p.audio))
	for _, group := range p.groups {
		for _, output := range group.outputs {
			selection := in.selectors[p.audio[output.audio].selector]
			if !slices.Contains(in.tracks, selection) {
				in.tracks = append(in.tracks, selection)
			}
			in.track[output.audio] = slices.Index(in.tracks, selection)
		}
	}
}

func (p *mlPlan) planAudio(descriptions []any) error {
	if len(descriptions) > mlMaxOutputs {
		return invalid("EncoderSettings.AudioDescriptions: the simulator runs at most %d audio descriptions in a channel.", mlMaxOutputs)
	}
	for i, value := range descriptions {
		at := fmt.Sprintf("EncoderSettings.AudioDescriptions[%d].", i)
		description, err := mlOnly("AudioDescription", at, value)
		if err != nil {
			return err
		}
		codec, err := mlOnly("AudioCodecSettings", at+"CodecSettings.", description["CodecSettings"])
		if err != nil {
			return err
		}
		if codec["PassThroughSettings"] == nil {
			return invalid("%sCodecSettings must be PassThroughSettings: the simulator, which %s, cannot make another codec.", at, mlScope)
		}
		audio := mlAudio{name: dataText(description["Name"]), selector: dataText(description["AudioSelectorName"]), language: dataText(description["LanguageCode"]),
			follow: description["LanguageCodeControl"] != "USE_CONFIGURED"}
		if mlQuoted(audio.name, audio.language) {
			return invalid("%sName and LanguageCode take no quotation mark and no control character, because they appear in a manifest.", at)
		}
		if slices.ContainsFunc(p.audio, func(other mlAudio) bool { return other.name == audio.name }) {
			return invalid("%sName is used twice.", at)
		}
		p.audio = append(p.audio, audio)
	}
	return nil
}

func (p *mlPlan) planInputs(attachments []any, stored func(id string) (row, error)) error {
	if len(attachments) == 0 {
		return invalid("A channel needs an input attachment to start.")
	}
	for i, value := range attachments {
		at := fmt.Sprintf("InputAttachments[%d].", i)
		attachment, err := mlOnly("InputAttachment", at, value)
		if err != nil {
			return err
		}
		settings, err := mlOnly("InputSettings", at+"InputSettings.", attachment["InputSettings"])
		if err != nil {
			return err
		}
		network, err := mlOnly("NetworkInputSettings", at+"InputSettings.NetworkInputSettings.", settings["NetworkInputSettings"])
		if err != nil {
			return err
		}
		hls, err := mlOnly("HlsInputSettings", at+"InputSettings.NetworkInputSettings.HlsInputSettings.", network["HlsInputSettings"])
		if err != nil {
			return err
		}
		in := mlInput{name: dataText(attachment["InputAttachmentName"]), loop: settings["SourceEndBehavior"] == "LOOP", selectors: map[string]mlSelector{},
			bandwidth: int64(mjInt(hls["Bandwidth"])), buffer: mjInt(hls["BufferSegments"])}
		if len(in.name) > mlMaxName {
			return invalid("%sInputAttachmentName has at most %d bytes in a running channel of the simulator.", at, mlMaxName)
		}
		for j, value := range mjList(settings["AudioSelectors"]) {
			at := fmt.Sprintf("%sInputSettings.AudioSelectors[%d].", at, j)
			selector, err := mlOnly("AudioSelector", at, value)
			if err != nil {
				return err
			}
			name := dataText(selector["Name"])
			if _, twice := in.selectors[name]; twice {
				return invalid("%sName is used twice.", at)
			}
			if in.selectors[name], err = mlPlanSelector(at+"SelectorSettings.", selector["SelectorSettings"]); err != nil {
				return err
			}
		}
		for _, audio := range p.audio {
			if _, known := in.selectors[audio.selector]; !known && len(in.selectors) > 0 {
				return invalid("%sInputSettings.AudioSelectors has no selector named %q, which the audio description %q uses.", at, audio.selector, audio.name)
			}
		}
		record, err := stored(dataText(attachment["InputId"]))
		if err != nil {
			return err
		}
		sources := mjList(record.Document["Sources"])
		for j := range p.pipelines {
			if j >= len(sources) {
				return invalid("%sInputId needs a source for each pipeline.", at)
			}
			source, _ := sources[j].(map[string]any)
			from, ok := mlSourceOf(record.Document["Type"], dataText(source["Url"]))
			if !ok {
				return invalid("%sInputId: the input %s is a %s at %s. A channel of the simulator contacts no other server: it reads a TS_FILE at s3ssl://bucket/key, and a URL_PULL at s3ssl://bucket/key.m3u8 or at the URL of an origin endpoint of its own MediaPackage. The bucket has no dots.",
					at, record.ID, record.Document["Type"], source["Url"])
			}
			if !from.hls && len(hls) > 0 {
				return invalid("%sInputSettings.NetworkInputSettings.HlsInputSettings is for a URL_PULL input.", at)
			}
			in.sources = append(in.sources, from)
		}
		p.inputs = append(p.inputs, in)
	}
	return nil
}

func mlSourceOf(kind any, text string) (s mlSource, ok bool) {
	s.url = text
	if object, local := mlS3(text); local {
		s.mjObject, s.hls = object, kind == "URL_PULL"
		return s, kind == "TS_FILE" || s.hls && strings.HasSuffix(s.Key, ".m3u8")
	}
	address, err := url.Parse(text)
	if err != nil || kind != "URL_PULL" || address.Scheme != "http" && address.Scheme != "https" || address.RawQuery != "" || !strings.HasPrefix(address.Path, mpStreamPath) {
		return s, false
	}
	if ip := net.ParseIP(address.Hostname()); address.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return s, false
	}
	s.hls = true
	s.endpoint, ok = mpAddressOf(address.Path)
	return s, ok && s.endpoint.kind == mpEgressKind
}

func mlPlanSelector(at string, value any) (s mlSelector, err error) {
	settings, err := mlOnly("AudioSelectorSettings", at, value)
	if err != nil {
		return s, err
	}
	if len(settings) > 1 {
		return s, invalid("%s takes one selection.", strings.TrimSuffix(at, "."))
	}
	for kind, value := range settings {
		selection, err := mlOnly(kind, at+kind+".", value)
		if err != nil {
			return s, err
		}
		switch kind {
		case "AudioPidSelection":
			s.byPID, s.pid = true, mjInt(selection["Pid"])
		case "AudioLanguageSelection":
			s.language = dataText(selection["LanguageCode"])
		case "AudioTrackSelection":
			tracks := mjList(selection["Tracks"])
			if len(tracks) != 1 {
				return s, invalid("%sAudioTrackSelection.Tracks must name one track: the simulator does not combine tracks.", at)
			}
			track, err := mlOnly("AudioTrack", at+"AudioTrackSelection.Tracks[0].", tracks[0])
			if err != nil {
				return s, err
			}
			s.track = mjInt(track["Track"])
		}
	}
	return s, nil
}

// mlQuoted reports text that a quoted string of a playlist cannot hold.
func mlQuoted(texts ...string) bool {
	return strings.ContainsFunc(strings.Join(texts, ""), func(r rune) bool { return r == '"' || r < 0x20 || r == 0x7f })
}

// mlS3 reads the s3ssl:// and s3:// locations that MediaLive uses.
func mlS3(url string) (mjObject, bool) {
	rest, ok := strings.CutPrefix(url, "s3ssl://")
	if !ok {
		rest, ok = strings.CutPrefix(url, "s3://")
	}
	bucket, key, _ := strings.Cut(rest, "/")
	return mjObject{bucket, key}, ok && bucket != "" && key != "" && !strings.HasSuffix(key, "/") && !strings.Contains(bucket, ".")
}

func (p *mlPlan) planGroups(groups []any, destinations map[string][]any) error {
	names, outputs, rate := map[mjObject]bool{}, 0, int64(0)
	if len(groups) == 0 {
		return invalid("A channel needs an output group to start.")
	}
	for i, value := range groups {
		at := fmt.Sprintf("EncoderSettings.OutputGroups[%d].", i)
		group, err := mlOnly("OutputGroup", at, value)
		if err != nil {
			return err
		}
		kind, err := mlOnly("OutputGroupSettings", at+"OutputGroupSettings.", group["OutputGroupSettings"])
		if err != nil {
			return err
		}
		g, err := p.planHLS(at+"OutputGroupSettings.HlsGroupSettings.", kind["HlsGroupSettings"], destinations)
		if err != nil {
			return err
		}
		list := mjList(group["Outputs"])
		if outputs += len(list); len(list) == 0 || outputs > mlMaxOutputs {
			return invalid("%sOutputs: every output group needs an output, and the simulator runs at most %d outputs in a channel.", at, mlMaxOutputs)
		}
		if rate += int64(len(list)*p.pipelines) * 60 * mlSecond / g.length; rate > mlMaxRate {
			return invalid("%sSegmentLength: the channel would write %d segments a minute. The simulator writes at most %d for a channel: use longer segments or fewer outputs.", g.at, rate, mlMaxRate)
		}
		for j, value := range list {
			at := fmt.Sprintf("%sOutputs[%d].", at, j)
			output, err := p.planOutput(at, value)
			if err != nil {
				return err
			}
			g.outputs = append(g.outputs, output)
		}
		if err := g.checkRenditions(at, p.audio); err != nil {
			return err
		}
		for _, base := range g.bases {
			files := []string{".m3u8"}
			for _, output := range g.outputs {
				files = append(files, output.name+".m3u8", output.name+output.segment+"_") // the segments differ after it
			}
			for _, name := range files {
				file := mjObject{base.Bucket, base.Key + name}
				if names[file] {
					return invalid("%s: two manifests or two outputs of the channel have files at the same location %s.", strings.TrimSuffix(at, "."), file.uri())
				}
				names[file] = true
			}
		}
		p.groups = append(p.groups, g)
	}
	return nil
}

func (p *mlPlan) planHLS(at string, value any, destinations map[string][]any) (g mlGroup, err error) {
	hls, err := mlOnly("HlsGroupSettings", at, value)
	if err != nil {
		return g, err
	}
	if _, err := mlOnly("HlsCdnSettings", at+"HlsCdnSettings.", hls["HlsCdnSettings"]); err != nil {
		return g, err
	}
	if hls["InputLossAction"] != "PAUSE_OUTPUT" {
		return g, invalid("%sInputLossAction must be PAUSE_OUTPUT: with EMIT_OUTPUT, the default, MediaLive encodes content of its own when the input is lost.", at)
	}
	number := func(name string, fallback, least, most int) int {
		n := fallback
		if given := hls[name]; given != nil {
			n = mjInt(given)
		}
		if (n < least || n > most) && err == nil {
			err = invalid("%s%s must be between %d and %d in the simulator.", at, name, least, most)
		}
		return n
	}
	g = mlGroup{at: at, vod: hls["Mode"] == "VOD", main: hls["OutputSelection"] == nil || hls["OutputSelection"] == "MANIFESTS_AND_SEGMENTS",
		media: hls["OutputSelection"] != "SEGMENTS_ONLY", dates: hls["ProgramDateTime"] == "INCLUDE", whole: hls["ManifestDurationFormat"] == "INTEGER",
		breaks: hls["DiscontinuityTags"] != "NEVER_INSERT", cached: hls["ClientCache"] != "DISABLED", incomplete: hls["IncompleteSegmentBehavior"] != "SUPPRESS",
		length: mlSecond * int64(number("SegmentLength", mlSegment, 1, mlMaxSegment)), period: mlSecond * int64(number("ProgramDateTimePeriod", mlTimestampTime, 0, 3600))}
	if !g.vod {
		g.index, g.keep = number("IndexNSegments", mlIndex, 3, mlMaxKeep-1), number("KeepSegments", mlKeep, 1, mlMaxKeep)
		if g.keep <= g.index && err == nil {
			err = invalid("%sKeepSegments must be greater than IndexNSegments.", at)
		}
	}
	if err != nil {
		return g, err
	}
	reference, _ := hls["Destination"].(map[string]any)
	name := dataText(reference["DestinationRefId"])
	targets, known := destinations[name]
	if !known || len(targets) != p.pipelines {
		return g, invalid("%sDestination must name one of the Destinations of the channel with a Url for each of its %d pipelines.", at, p.pipelines)
	}
	for i, value := range targets {
		at := fmt.Sprintf("Destinations[%s].Settings[%d].", name, i)
		target, err := mlOnly("OutputDestinationSettings", at, value)
		if err != nil {
			return g, err
		}
		base, ok := mlS3(dataText(target["Url"]))
		if !ok || strings.Contains(base.Key, "$") {
			return g, invalid("%sUrl must be s3ssl://bucket/path/baseFilename without a dot in the bucket name and without variable data ($): the simulator writes only to its own Amazon S3.", at)
		}
		g.bases = append(g.bases, base)
	}
	return g, nil
}

func (p *mlPlan) planOutput(at string, value any) (o mlOutput, err error) {
	output, err := mlOnly("Output", at, value)
	if err != nil {
		return o, err
	}
	path, member := at+"OutputSettings.", output["OutputSettings"]
	var hls map[string]any
	for _, shape := range []string{"OutputSettings", "HlsOutputSettings", "HlsSettings", "AudioOnlyHlsSettings"} {
		structure, err := mlOnly(shape, path, member)
		if err != nil {
			return o, err
		}
		if structure == nil {
			return o, invalid("%s is required: every output of the simulator is an audio-only HLS output.", strings.TrimSuffix(path, "."))
		}
		if shape == "HlsOutputSettings" {
			hls = structure
		}
		next := map[string]string{"OutputSettings": "HlsOutputSettings", "HlsOutputSettings": "HlsSettings", "HlsSettings": "AudioOnlyHlsSettings"}[shape]
		if next == "" {
			o.group, o.kind = dataText(structure["AudioGroupId"]), dataText(structure["AudioTrackType"])
			break
		}
		path, member = path+next+".", structure[next]
	}
	o.name, o.segment = dataText(hls["NameModifier"]), dataText(hls["SegmentModifier"])
	if o.name == "" || strings.Contains(o.name+o.segment, "$") {
		return o, invalid("%sOutputSettings.HlsOutputSettings needs a NameModifier, and the simulator does not implement variable data ($) in it or in SegmentModifier.", at)
	}
	if strings.Contains(o.name+o.segment, "/") {
		return o, invalid("%sOutputSettings.HlsOutputSettings: all files of an output go to one folder of Amazon S3, so NameModifier and SegmentModifier take no slash.", at)
	}
	if o.kind == "" || mlQuoted(o.group) {
		return o, invalid("%sAudioTrackType is required, and AudioGroupId takes no quotation mark and no control character.", path)
	}
	names := mjList(output["AudioDescriptionNames"])
	if o.audio = slices.IndexFunc(p.audio, func(a mlAudio) bool { return len(names) == 1 && a.name == names[0] }); o.audio < 0 {
		return o, invalid("%sAudioDescriptionNames must name one audio description: an audio-only output has one audio encode.", at)
	}
	return o, nil
}

const (
	mlVariant = "AUDIO_ONLY_VARIANT_STREAM"
	mlDefault = "ALTERNATE_AUDIO_AUTO_SELECT_DEFAULT"
)

// checkRenditions refuses a main manifest that no player could use.
func (g *mlGroup) checkRenditions(at string, audio []mlAudio) error {
	variants := map[string]bool{}
	for _, output := range g.outputs {
		if output.kind == mlVariant {
			variants[output.group] = true
		}
	}
	if len(variants) == 0 {
		return invalid("%sOutputs needs an output with AudioTrackType %s: without a stream to play the main manifest has no use.", at, mlVariant)
	}
	seen := map[string]bool{}
	for i, output := range g.outputs {
		if output.kind == mlVariant {
			continue
		}
		if output.group == "" || !variants[output.group] {
			return invalid("%sOutputs[%d]: an alternate audio needs the AudioGroupId of an output with AudioTrackType %s.", at, i, mlVariant)
		}
		// HLS allows a name, and a default, once in a group.
		name, fallback := output.group+"\x00"+audio[output.audio].name, output.group+"\x00\x00"
		if seen[name] || output.kind == mlDefault && seen[fallback] {
			return invalid("%sOutputs[%d]: two alternate audios of one AudioGroupId have the same audio description, or both are the default.", at, i)
		}
		seen[name], seen[fallback] = true, seen[fallback] || output.kind == mlDefault
	}
	return nil
}
