package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// AWS Elemental MediaConvert jobs. CreateJob checks every setting and stores
// the job with a work row in one transaction. RunMediaConvert takes one job at
// a time. It reads the input, converts it and writes the outputs in separate
// steps, and holds no transaction while it converts. The outputs, the end of the
// job and the removal of its work row are one transaction, so a job that is
// interrupted has written nothing and runs again after a restart, and a job that
// is canceled while it runs writes nothing.

// aws_mediaconvert_work holds the jobs that have not ended. attempts counts
// the starts: a job is SUBMITTED at 0 and PROGRESSING above it. The UPDATE lets
// a queue Default run that was created, and paused, before it was the system
// queue: nothing else could make it ACTIVE again.
const mediaConvertSchema = `CREATE TABLE IF NOT EXISTS aws_mediaconvert_work(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 job TEXT NOT NULL UNIQUE REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 region TEXT NOT NULL, queue TEXT NOT NULL, priority INTEGER NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0, plan TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_mediaconvert_work_queue ON aws_mediaconvert_work(queue);
UPDATE aws_catalog_resources SET document=json_set(document, '$.Status', 'ACTIVE')
 WHERE service='mediaconvert' AND kind='queue' AND name='Default' AND json_valid(document);`

const (
	mjMaxFile     = 8 << 20  // bytes of the input and of each output: the object limit of the local S3
	mjMaxOutputs  = 4        // outputs of a job
	mjMaxDocument = 16 << 10 // bytes of a stored job
	mjMaxWaiting  = 100      // jobs of a Region that have not ended
	mjMaxKept     = 100      // ended jobs of a Region that a new job leaves in place
	mjMaxAttempts = 3

	mjDefaultQueue = "Default"
)

// MediaConvertIO lets a job use the native IAM and S3 stores as its role. Role
// answers a role that MediaConvert cannot assume with a *MediaConvertFailure.
type MediaConvertIO struct {
	Role    func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	Objects B2BIObjects
}

// mjObject is one S3 object.
type mjObject struct{ Bucket, Key string }

func (o mjObject) uri() string { return "s3://" + o.Bucket + "/" + o.Key }
func (o mjObject) arn() string { return "arn:aws:s3:::" + o.Bucket + "/" + o.Key }

// mjPlan is what a job does, fixed when it is created: a preset or template
// that changes later does not change the job.
type mjPlan struct {
	Role    string
	Input   mjObject
	Track   int // a selected track other than the one a WAV file has
	Outputs []mjOutput
}

type mjOutput struct {
	mjObject
	wavTarget
	Group int
}

// mjMembers lists, for each structure of a job, the members the simulator
// reads (nil) and those it accepts only with a value that asks for nothing.
// mjEmpty is an empty structure or list. Every other member is refused.
var mjMembers = map[string]map[string][]any{
	"CreateJob": {"Role": nil, "Settings": nil, "Queue": nil, "Priority": nil, "JobTemplate": nil, "UserMetadata": nil, "ClientRequestToken": nil,
		"AccelerationSettings": nil, "HopDestinations": {mjEmpty}, "SimulateReservedQueue": {"DISABLED"}},
	"AccelerationSettings": {"Mode": {"DISABLED"}},
	"Settings":             {"Inputs": nil, "OutputGroups": nil, "TimecodeConfig": nil, "AdAvailOffset": {0}, "FollowSource": {1}},
	"TimecodeConfig":       {"Source": {"EMBEDDED", "ZEROBASED"}},
	"Input": {"FileInput": nil, "AudioSelectors": nil, "TimecodeSource": {"EMBEDDED", "ZEROBASED"}, "VideoSelector": {mjEmpty},
		"CaptionSelectors": {mjEmpty}, "AudioSelectorGroups": {mjEmpty}, "InputClippings": {mjEmpty}},
	"AudioSelector":       {"DefaultSelection": nil, "Tracks": nil, "SelectorType": {"TRACK"}, "Offset": {0}, "ProgramSelection": {0, 1}},
	"OutputGroup":         {"Name": nil, "CustomName": nil, "OutputGroupSettings": nil, "Outputs": nil},
	"OutputGroupSettings": {"Type": {"FILE_GROUP_SETTINGS"}, "FileGroupSettings": nil},
	"FileGroupSettings":   {"Destination": nil, "DestinationSettings": {mjEmpty}},
	"Output":              {"NameModifier": nil, "Extension": nil, "Preset": nil, "ContainerSettings": nil, "AudioDescriptions": nil, "CaptionDescriptions": {mjEmpty}},
	"PresetSettings":      {"ContainerSettings": nil, "AudioDescriptions": nil, "CaptionDescriptions": {mjEmpty}},
	"ContainerSettings":   {"Container": {"RAW"}},
	"AudioDescription": {"AudioSourceName": nil, "CodecSettings": nil, "StreamName": nil,
		"AudioTypeControl": {"FOLLOW_INPUT"}, "LanguageCodeControl": {"FOLLOW_INPUT"}},
	"CodecSettings": {"Codec": {"WAV"}, "WavSettings": nil},
	"WavSettings":   {"BitDepth": {16, 24}, "Channels": {1, 2}, "Format": {"RIFF", "EXTENSIBLE"}, "SampleRate": nil},
}

const mjEmpty = "an empty value"

// mjOnly refuses the first member of a structure that the simulator does not
// implement, by its path.
func mjOnly(shape, at string, value any) (map[string]any, error) {
	return onlyMembers(mjMembers[shape], "converts PCM WAV audio only", at, value)
}

func onlyMembers(members map[string][]any, scope, at string, value any) (map[string]any, error) {
	object, _ := value.(map[string]any)
	names := make([]string, 0, len(object))
	for name := range object {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		accepted, known := members[name]
		if !known {
			return nil, invalid("%s%s is not implemented by the simulator, which %s.", at, name, scope)
		}
		if accepted == nil {
			continue
		}
		if !slices.ContainsFunc(accepted, func(want any) bool {
			if want == mjEmpty {
				fields, isMap := object[name].(map[string]any)
				items, isList := object[name].([]any)
				return isMap && len(fields) == 0 || isList && len(items) == 0
			}
			return fmt.Sprint(want) == fmt.Sprint(object[name])
		}) {
			return nil, invalid("%s%s is implemented by the simulator only with %v.", at, name, accepted)
		}
	}
	return object, nil
}

func mjList(value any) []any { items, _ := value.([]any); return items }

func mjInt(value any) int { n, _ := Number(value); return int(n) }

// mjLocation splits an s3:// URI.
func mjLocation(at, uri string) (mjObject, error) {
	rest, ok := strings.CutPrefix(uri, "s3://")
	bucket, key, _ := strings.Cut(rest, "/")
	if !ok || bucket == "" {
		return mjObject{}, invalid("%s must be an s3:// location: the simulator reads and writes only its own Amazon S3.", at)
	}
	return mjObject{bucket, key}, nil
}

// mjPlanJob checks the settings of a job and makes its plan. preset returns
// the settings of a stored preset.
func mjPlanJob(settings any, preset func(name string) (any, error)) (p mjPlan, err error) {
	const at = "Settings."
	all, err := mjOnly("Settings", at, settings)
	if err != nil {
		return p, err
	}
	if _, err = mjOnly("TimecodeConfig", at+"TimecodeConfig.", all["TimecodeConfig"]); err != nil {
		return p, err
	}
	inputs, groups := mjList(all["Inputs"]), mjList(all["OutputGroups"])
	if len(inputs) != 1 || len(groups) == 0 {
		return p, invalid("The simulator runs jobs with exactly one input and at least one output group.")
	}
	input, err := mjOnly("Input", at+"Inputs[0].", inputs[0])
	if err != nil {
		return p, err
	}
	if p.Input, err = mjLocation(at+"Inputs[0].FileInput", dataText(input["FileInput"])); err != nil {
		return p, err
	}
	if p.Input.Key == "" {
		return p, invalid("%sInputs[0].FileInput must name an object.", at)
	}
	selectors, _ := input["AudioSelectors"].(map[string]any)
	fallback := ""
	for name, value := range selectors {
		selector, err := mjOnly("AudioSelector", at+"Inputs[0].AudioSelectors["+name+"].", value)
		if err != nil {
			return p, err
		}
		if selector["DefaultSelection"] == "DEFAULT" {
			if fallback != "" {
				return p, invalid("Only one audio selector can be the default.")
			}
			fallback = name
		}
	}
	names := map[mjObject]bool{}
	for i, value := range groups {
		at := fmt.Sprintf("%sOutputGroups[%d].", at, i)
		group, err := mjOnly("OutputGroup", at, value)
		if err != nil {
			return p, err
		}
		kind, err := mjOnly("OutputGroupSettings", at+"OutputGroupSettings.", group["OutputGroupSettings"])
		if err != nil {
			return p, err
		}
		if kind["Type"] == nil {
			return p, invalid("%sOutputGroupSettings.Type must be FILE_GROUP_SETTINGS.", at)
		}
		file, err := mjOnly("FileGroupSettings", at+"OutputGroupSettings.FileGroupSettings.", kind["FileGroupSettings"])
		if err != nil {
			return p, err
		}
		base, err := mjLocation(at+"OutputGroupSettings.FileGroupSettings.Destination", dataText(file["Destination"]))
		if err != nil {
			return p, err
		}
		if base.Key == "" || strings.HasSuffix(base.Key, "/") {
			name := path.Base(p.Input.Key)
			base.Key += strings.TrimSuffix(name, path.Ext(name))
		}
		outputs := mjList(group["Outputs"])
		if len(outputs) == 0 || len(p.Outputs)+len(outputs) > mjMaxOutputs {
			return p, invalid("Every output group needs an output, and the simulator writes at most %d outputs for a job.", mjMaxOutputs)
		}
		for j, value := range outputs {
			at := fmt.Sprintf("%sOutputs[%d].", at, j)
			output, err := mjOnly("Output", at, value)
			if err != nil {
				return p, err
			}
			out := mjOutput{mjObject: base, Group: i}
			modifier, extension := dataText(output["NameModifier"]), dataText(output["Extension"])
			if modifier == "" && len(outputs) > 1 {
				return p, invalid("%sNameModifier is required because the output group has several outputs.", at)
			}
			if extension == "" {
				extension = "wav"
			}
			// Only what the caller writes here is a pattern: a $ in the name of the input is not.
			if strings.Contains(dataText(file["Destination"])+modifier+extension, "$") {
				return p, invalid("%s: the simulator does not implement format identifiers such as $dt$ in Destination, NameModifier or Extension.", strings.TrimSuffix(at, "."))
			}
			out.Key += modifier + "." + extension
			if names[out.mjObject] {
				return p, invalid("Two outputs of the job have the same location %s.", out.uri())
			}
			names[out.mjObject] = true
			if name := dataText(output["Preset"]); name != "" {
				if output["ContainerSettings"] != nil || output["AudioDescriptions"] != nil {
					return p, invalid("%sPreset cannot be used with ContainerSettings or AudioDescriptions.", at)
				}
				stored, err := preset(name)
				if err != nil {
					return p, err
				}
				at = "The settings of preset " + name + ": "
				if output, err = mjOnly("PresetSettings", at, stored); err != nil {
					return p, err
				}
			}
			source, err := out.encode(at, output)
			if err != nil {
				return p, err
			}
			if selectors[source] == nil {
				source = fallback
			}
			selector, _ := selectors[source].(map[string]any)
			if selector == nil {
				return p, invalid("%sAudioDescriptions[0].AudioSourceName names no audio selector of the input, and no selector is the default.", at)
			}
			for _, track := range mjList(selector["Tracks"]) {
				if n := mjInt(track); n != 1 {
					p.Track = n
				}
			}
			p.Outputs = append(p.Outputs, out)
		}
	}
	return p, nil
}

// encode reads the container and codec of an output and returns the name of
// the audio selector it uses.
func (o *mjOutput) encode(at string, output map[string]any) (source string, err error) {
	container, err := mjOnly("ContainerSettings", at+"ContainerSettings.", output["ContainerSettings"])
	if err != nil {
		return "", err
	}
	if container["Container"] == nil {
		return "", invalid("%sContainerSettings.Container must be RAW, the setting for a WAV file.", at)
	}
	tracks := mjList(output["AudioDescriptions"])
	if len(tracks) != 1 {
		return "", invalid("%sAudioDescriptions must hold exactly one audio track.", at)
	}
	at += "AudioDescriptions[0]."
	track, err := mjOnly("AudioDescription", at, tracks[0])
	if err != nil {
		return "", err
	}
	codec, err := mjOnly("CodecSettings", at+"CodecSettings.", track["CodecSettings"])
	if err != nil {
		return "", err
	}
	if codec["Codec"] == nil {
		return "", invalid("%sCodecSettings.Codec must be WAV.", at)
	}
	wav, err := mjOnly("WavSettings", at+"CodecSettings.WavSettings.", codec["WavSettings"])
	if err != nil {
		return "", err
	}
	o.wavTarget = wavTarget{Bits: mjInt(wav["BitDepth"]), Channels: mjInt(wav["Channels"]), Rate: mjInt(wav["SampleRate"]), Extensible: wav["Format"] == "EXTENSIBLE"}
	if source = dataText(track["AudioSourceName"]); source == "" {
		source = "Audio Selector 1"
	}
	return source, nil
}

// mediaConvertARN is the ARN of a queue, template or preset that a request names by its
// name or by its ARN.
func (q *request) mediaConvertARN(kind, name string) string {
	if strings.HasPrefix(name, "arn:") {
		return name
	}
	return q.formatARN(q.b.spec.resource(kind), name, name, nil)
}

func (q *request) mediaConvertFind(db querier, kind, name string) (row, error) {
	r, err := findARN(db, q.b.spec.Model, q.mediaConvertARN(kind, name))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != q.region) {
		return r, &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist in this Region.", kind, name)}
	}
	return r, err
}

// mediaConvertPrepare completes a CreateJob request with its template and its
// queue. The template is read only by a caller who may create a job from it.
func mediaConvertPrepare(q *request) error {
	if q.op.Name != "CreateJob" {
		return nil
	}
	token := dataText(q.input["ClientRequestToken"])
	if len(token) > 64 {
		return invalid("ClientRequestToken can have at most 64 characters.")
	}
	// A retry is compared as it was sent: its template may have changed since.
	q.tokenDigest = fingerprint(q.input, "ClientRequestToken")
	if token != "" {
		var arn string
		err := q.e.store.db.QueryRowContext(q.ctx, "SELECT arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND fingerprint=? AND created>?",
			q.b.spec.Model, q.region, q.op.Name, token, q.tokenDigest, q.now().Unix()-tokenLifetime(q.b.spec.Model, q.op.Name)).Scan(&arn)
		if err == nil {
			job, err := findARN(q.e.store.db, q.b.spec.Model, arn)
			if err == nil {
				// The caller needs the permissions of the first request again.
				if name := dataText(q.input["JobTemplate"]); name != "" {
					if err := q.authorizeAction("mediaconvert:CreateJob", q.mediaConvertARN("jobTemplate", name)); err != nil {
						return err
					}
				}
				q.input["Queue"], q.input["Settings"] = job.Document["Queue"], job.Document["Settings"]
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if name := dataText(q.input["JobTemplate"]); name != "" {
		if err := q.authorizeAction("mediaconvert:CreateJob", q.mediaConvertARN("jobTemplate", name)); err != nil {
			return err
		}
		template, err := q.mediaConvertFind(q.e.store.db, "jobTemplate", name)
		if err != nil {
			return err
		}
		for _, member := range []string{"AccelerationSettings", "HopDestinations", "Priority", "Queue", "StatusUpdateInterval"} {
			if value, has := template.Document[member]; has && q.input[member] == nil {
				q.input[member] = value
			}
		}
		settings, _ := q.input["Settings"].(map[string]any)
		stored, _ := template.Document["Settings"].(map[string]any)
		for member, value := range stored {
			if member == "Inputs" && len(mjList(value)) == 0 {
				continue
			}
			if settings[member] != nil {
				return invalid("Settings.%s is in the job and in its template. The simulator does not merge the two.", member)
			}
			settings[member] = value
		}
	}
	if _, err := mjOnly("CreateJob", "", q.input); err != nil {
		return err
	}
	if _, err := mjOnly("AccelerationSettings", "AccelerationSettings.", q.input["AccelerationSettings"]); err != nil {
		return err
	}
	queue := dataText(q.input["Queue"])
	if queue == "" {
		queue = mjDefaultQueue
	}
	q.input["Queue"] = q.mediaConvertARN("queue", queue)
	return nil
}

// mediaConvertUses lists the resources that CreateJob needs permission on.
func mediaConvertUses(q *request) []string {
	arns := []string{dataText(q.input["Queue"])}
	groups := lookupPath(q.input, "Settings.OutputGroups")
	for _, group := range mjList(groups) {
		group, _ := group.(map[string]any)
		for _, output := range mjList(group["Outputs"]) {
			output, _ := output.(map[string]any)
			if name := dataText(output["Preset"]); name != "" && !slices.Contains(arns, q.mediaConvertARN("preset", name)) {
				arns = append(arns, q.mediaConvertARN("preset", name))
			}
		}
	}
	return arns
}

var mjTagText = regexp.MustCompile(`^[\p{L}\p{N} _.:/=+\-@]{0,256}$`)

// mjMetadata applies the restrictions the User Guide states for the metadata
// tags of a job.
func mjMetadata(value any) error {
	tags, _ := value.(map[string]any)
	if len(tags) > 10 {
		return invalid("UserMetadata has more than 10 tags.")
	}
	for key, value := range tags {
		text := dataText(value)
		if utf8.RuneCountInString(key) > 128 || !mjTagText.MatchString(key) || !mjTagText.MatchString(text) ||
			strings.HasPrefix(key, "aws:") || strings.HasPrefix(text, "aws:") {
			return invalid("A UserMetadata key has at most 128 characters and a value 256: letters, numbers, spaces and _ . : / = + - @, without the prefix aws:.")
		}
	}
	return nil
}

// mediaConvertSubmit plans a new job, stores its work and forgets the oldest
// jobs that ended.
func mediaConvertSubmit(q *request, tx *sql.Tx, job *row) error {
	var waiting int
	if err := tx.QueryRow("SELECT count(*) FROM aws_mediaconvert_work WHERE region=?", q.region).Scan(&waiting); err != nil {
		return err
	}
	if waiting >= mjMaxWaiting {
		return &fault{kind: "limit", message: fmt.Sprintf("The simulator holds at most %d jobs per Region that have not ended.", mjMaxWaiting)}
	}
	if err := mjMetadata(job.Document["UserMetadata"]); err != nil {
		return err
	}
	if _, err := q.mediaConvertFind(tx, "queue", dataText(job.Document["Queue"])); err != nil {
		return err
	}
	plan, err := mjPlanJob(job.Document["Settings"], func(name string) (any, error) {
		preset, err := q.mediaConvertFind(tx, "preset", name)
		return preset.Document["Settings"], err
	})
	if err != nil {
		return err
	}
	plan.Role = dataText(job.Document["Role"])
	if token := dataText(q.input["ClientRequestToken"]); token != "" {
		job.Document["ClientRequestToken"] = token
	}
	document, err := json.Marshal(job.Document)
	if err != nil {
		return err
	}
	if len(document) > mjMaxDocument {
		return invalid("The simulator stores at most %d bytes of settings and metadata for a job.", mjMaxDocument)
	}
	work, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM aws_catalog_resources WHERE arn IN (SELECT arn FROM aws_catalog_resources
		WHERE service='mediaconvert' AND region=? AND kind='job' AND json_valid(document) AND arn NOT IN (SELECT job FROM aws_mediaconvert_work)
		ORDER BY json_extract(document, '$.Timing.FinishTime') DESC, seq DESC LIMIT -1 OFFSET ?)`, q.region, mjMaxKept); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO aws_mediaconvert_work(job, region, queue, priority, plan) VALUES(?,?,?,?,?)",
		job.ARN, q.region, job.Document["Queue"], mjInt(job.Document["Priority"]), string(work))
	return err
}

// mediaConvertCancel takes the work of a job away, so that nothing of it is
// written any more. A job that has ended has no work.
func mediaConvertCancel(q *request, tx *sql.Tx, job *row) error {
	result, err := tx.Exec("DELETE FROM aws_mediaconvert_work WHERE job=?", job.ARN)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return &fault{kind: "conflict", message: "The job has ended. Only a SUBMITTED or PROGRESSING job can be canceled."}
	}
	mjTime(job, "FinishTime", q.now())
	return nil
}

func mjTime(job *row, member string, now time.Time) {
	timing, _ := job.Document["Timing"].(map[string]any)
	if timing == nil {
		timing = map[string]any{}
	}
	timing[member] = now.UTC().Format(time.RFC3339Nano)
	job.Document["Timing"] = timing
}

// mediaConvertListed applies the Queue and InputFile filters of ListJobs and
// SearchJobs.
func mediaConvertListed(input, job map[string]any) bool {
	queue, stored := dataText(input["Queue"]), dataText(job["Queue"])
	if queue != "" && queue != stored && !strings.HasSuffix(stored, ":queues/"+queue) {
		return false
	}
	file := dataText(input["InputFile"])
	return file == "" || slices.ContainsFunc(mjList(lookupPath(job, "Settings.Inputs")), func(value any) bool {
		input, _ := value.(map[string]any)
		return strings.Contains(dataText(input["FileInput"]), file)
	})
}

// mediaConvertQueueScope is the queue whose jobs a request lists.
func mediaConvertQueueScope(q *request, _ string) string {
	if queue := dataText(q.input["Queue"]); queue != "" {
		return q.mediaConvertARN("queue", queue)
	}
	return q.mediaConvertARN("queue", "*")
}

// mediaConvertSystem marks the queue that every account has.
func mediaConvertSystem(queue map[string]any, _ time.Time) {
	if queue["Name"] == mjDefaultQueue {
		queue["Type"] = "SYSTEM"
	}
}

func mediaConvertQueueChange(queue, _ map[string]any) error {
	if queue["Type"] == "SYSTEM" {
		return invalid("The queue %s is a system queue, which cannot be modified or deleted.", mjDefaultQueue)
	}
	return nil
}

func mediaConvertQueueInUse(_ *request, db querier, queue row) error {
	if err := mediaConvertQueueChange(queue.Document, nil); err != nil {
		return err
	}
	var jobs int
	if err := db.QueryRow("SELECT count(*) FROM aws_mediaconvert_work WHERE queue=?", queue.ARN).Scan(&jobs); err != nil {
		return err
	}
	if jobs > 0 {
		return &fault{kind: "dependents", message: fmt.Sprintf("The queue has %d unprocessed jobs. Cancel them or let them end first.", jobs)}
	}
	return nil
}

// mediaConvertCounts reports how many jobs of a queue wait and run now.
func (q *request) mediaConvertCounts(queue string, out map[string]any) {
	var waiting, running int
	if err := q.e.store.db.QueryRow("SELECT count(*) FILTER (WHERE attempts=0), count(*) FILTER (WHERE attempts>0) FROM aws_mediaconvert_work WHERE queue=?", queue).Scan(&waiting, &running); err != nil {
		delete(out, "SubmittedJobsCount")
		delete(out, "ProgressingJobsCount")
		return
	}
	out["SubmittedJobsCount"], out["ProgressingJobsCount"] = waiting, running
}

// RunMediaConvert runs submitted jobs until ctx ends.
func (e *Engine) RunMediaConvert(ctx context.Context) {
	if e.cfg.MediaConvert.Role == nil {
		return
	}
	worker := &transcoder{e: e, unreadable: map[string]bool{}}
	everyTick(ctx, time.Second, func() {
		for worker.next(ctx) {
		}
	})
}

// transcoder is the one loop that runs jobs. unreadable holds the jobs it has
// already reported as damaged.
type transcoder struct {
	e          *Engine
	unreadable map[string]bool
}

// transcodeJob is one started job.
type transcodeJob struct {
	arn, region string
	attempt     int
	plan        mjPlan
	millis      int64 // length of the audio
}

// next runs one job and reports whether it ended. A job whose end cannot be
// stored keeps its work row and is started again by a later tick.
func (w *transcoder) next(ctx context.Context) bool {
	job, err := w.start(ctx)
	if err == nil && job == nil {
		return false
	}
	if err == nil {
		var files [][]byte
		files, err = w.convert(ctx, job)
		err = w.finish(ctx, job, files, err)
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("mediaconvert: a job waits for another attempt: %v", err)
	}
	return err == nil
}

// start picks an interrupted job, or else the waiting job of an ACTIVE queue
// with the highest priority that was submitted first, and marks it PROGRESSING.
func (w *transcoder) start(ctx context.Context) (*transcodeJob, error) {
	tx, err := w.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT w.job, w.region, w.attempts, w.plan FROM aws_mediaconvert_work w JOIN aws_catalog_resources q ON q.arn=w.queue
		WHERE w.attempts>0 OR CASE WHEN json_valid(q.document) THEN json_extract(q.document,'$.Status')='ACTIVE' END
		ORDER BY w.attempts=0, w.priority DESC, w.seq`)
	if err != nil {
		return nil, err
	}
	var jobs []transcodeJob
	var plans []string
	for rows.Next() {
		var job transcodeJob
		var plan string
		if err := rows.Scan(&job.arn, &job.region, &job.attempt, &plan); err != nil {
			rows.Close()
			return nil, err
		}
		jobs, plans = append(jobs, job), append(plans, plan)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for i := range jobs {
		job := &jobs[i]
		r, err := findARN(tx, "mediaconvert", job.arn)
		if err = errors.Join(err, json.Unmarshal([]byte(plans[i]), &job.plan)); err != nil {
			if !w.unreadable[job.arn] {
				w.unreadable[job.arn] = true
				log.Printf("mediaconvert: leaving the unreadable stored job %q in place: %v", job.arn, err)
			}
			continue
		}
		if job.attempt > 0 {
			r.Document["RetryCount"] = min(job.attempt, mjMaxAttempts-1)
		} else {
			mjTime(&r, "StartTime", w.e.cfg.Now())
		}
		r.Document["Status"] = "PROGRESSING"
		job.attempt++
		if err := exactlyOne(tx.Exec("UPDATE aws_mediaconvert_work SET attempts=? WHERE job=?", job.attempt, job.arn)); err != nil {
			return nil, err
		}
		if err := updateUnchecked(tx, r); err != nil {
			return nil, err
		}
		return job, tx.Commit()
	}
	return nil, nil
}

// convert makes the outputs of a job. A *MediaConvertFailure ends the job.
func (w *transcoder) convert(ctx context.Context, job *transcodeJob) ([][]byte, error) {
	if job.attempt > mjMaxAttempts {
		return nil, mjFail(1999, "Unexpected system error: the simulator could not finish the job in %d attempts.", mjMaxAttempts)
	}
	for _, output := range job.plan.Outputs {
		if output.mjObject == job.plan.Input {
			return nil, mjFail(1040, "Duplicate input and output path [%s] found in job.", output.uri())
		}
	}
	file, err := w.read(ctx, job)
	if err != nil {
		return nil, err
	}
	audio, err := parseWAV(file)
	if err != nil {
		return nil, err
	}
	if job.plan.Track != 0 {
		return nil, mjFail(1040, "Invalid audio track specified for audio_selector [1]. Audio track [%d] not found in input container.", job.plan.Track)
	}
	job.millis = int64(audio.frames()) * 1000 / int64(audio.rate)
	files := make([][]byte, len(job.plan.Outputs))
	for i := range job.plan.Outputs {
		target, err := job.plan.Outputs[i].resolve(audio)
		if err != nil {
			return nil, err
		}
		if size := target.size(audio); size > mjMaxFile {
			return nil, mjFail(1040, "The output %s would have %d bytes. The simulator writes at most %d.", job.plan.Outputs[i].uri(), size, mjMaxFile)
		}
		files[i] = target.write(audio)
	}
	return files, nil
}

// read gets the input as the role of the job.
func (w *transcoder) read(ctx context.Context, job *transcodeJob) ([]byte, error) {
	tx, err := w.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	input := job.plan.Input
	var limits string
	err = tx.QueryRow("SELECT document FROM aws_catalog_resources WHERE service='mediaconvert' AND region=? AND kind='policy'", job.region).Scan(&limits)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var policy struct{ S3Inputs string }
	if err == nil {
		if err := json.Unmarshal([]byte(limits), &policy); err != nil {
			return nil, err
		}
	}
	if policy.S3Inputs == "DISALLOWED" {
		return nil, mjFail(3457, "You specified an input location that your policy disallows: '%s'. Specify an allowed input location and resubmit your job.", input.uri())
	}
	allowed, err := w.e.cfg.MediaConvert.Role(ctx, tx, job.plan.Role)
	if err != nil {
		return nil, err
	}
	if !allowed("s3:GetObject", input.arn()) {
		return nil, mjFail(1401, "Unable to open input file [%s]: [Access Denied]. The role of the job is not allowed s3:GetObject.", input.uri())
	}
	file, err := w.e.cfg.MediaConvert.Objects.Read(ctx, tx, job.region, input.Bucket, input.Key, mjMaxFile)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mjFail(1404, "Unable to open input file [%s]: [Not Found]. The simulator reads objects of at most %d bytes in the Region of the job.", input.uri(), mjMaxFile)
	}
	return file, err
}

// finish ends a job. When an output is refused nothing of the job is written,
// and the job ends with the reason of the refusal.
func (w *transcoder) finish(ctx context.Context, job *transcodeJob, files [][]byte, reason error) error {
	var failure *MediaConvertFailure
	if reason != nil && !errors.As(reason, &failure) {
		return reason
	}
	if failure == nil {
		if err := w.end(ctx, job, files, nil); !errors.As(err, &failure) {
			return err
		}
	}
	return w.end(ctx, job, nil, failure)
}

// end stores the outputs and the result of a job in one transaction. The work
// row is gone when the job was canceled while it ran.
func (w *transcoder) end(ctx context.Context, job *transcodeJob, files [][]byte, failure *MediaConvertFailure) error {
	tx, err := w.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := exactlyOne(tx.Exec("DELETE FROM aws_mediaconvert_work WHERE job=?", job.arn)); errors.Is(err, errNotOneRow) {
		return nil
	} else if err != nil {
		return err
	}
	r, err := findARN(tx, "mediaconvert", job.arn)
	if err != nil {
		return err
	}
	if failure != nil {
		r.Document["Status"], r.Document["ErrorCode"], r.Document["ErrorMessage"] = "ERROR", failure.Code, failure.Message
	} else {
		if err := w.store(ctx, tx, job, files); err != nil {
			return err
		}
		groups := make([]any, job.plan.Outputs[len(files)-1].Group+1)
		for _, output := range job.plan.Outputs {
			group, _ := groups[output.Group].(map[string]any)
			if group == nil {
				group = map[string]any{"OutputDetails": []any{}}
				groups[output.Group] = group
			}
			group["OutputDetails"] = append(group["OutputDetails"].([]any), map[string]any{"DurationInMs": job.millis})
		}
		r.Document["Status"], r.Document["JobPercentComplete"], r.Document["OutputGroupDetails"] = "COMPLETE", 100, groups
	}
	mjTime(&r, "FinishTime", w.e.cfg.Now())
	if err := updateUnchecked(tx, r); err != nil {
		return err
	}
	return tx.Commit()
}

// store writes the outputs as the role of the job, which is checked again.
func (w *transcoder) store(ctx context.Context, tx *sql.Tx, job *transcodeJob, files [][]byte) error {
	allowed, err := w.e.cfg.MediaConvert.Role(ctx, tx, job.plan.Role)
	if err != nil {
		return err
	}
	for i, output := range job.plan.Outputs {
		if !allowed("s3:PutObject", output.arn()) {
			return mjFail(1401, "Unable to write to output file [%s]: [Access Denied]. The role of the job is not allowed s3:PutObject.", output.uri())
		}
		var missing, refused *ObjectRefusal
		if err := w.e.cfg.MediaConvert.Objects.Bucket(ctx, tx, job.region, output.Bucket); errors.As(err, &missing) {
			return mjFail(1404, "Unable to write to output file [%s]: [Not Found]. %s", output.uri(), missing.Message)
		} else if err != nil {
			return err
		}
		if err := w.e.cfg.MediaConvert.Objects.Write(ctx, tx, job.region, output.Bucket, output.Key, files[i]); errors.As(err, &refused) {
			return mjFail(1517, "Unable to write to output file [%s]: [%s]", output.uri(), refused.Message)
		} else if err != nil {
			return err
		}
	}
	return nil
}
