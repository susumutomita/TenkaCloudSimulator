package catalog

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Running MediaLive channels. The State of the channel record is the only
// truth: StartChannel and StopChannel change it, and one loop does the work.
// What a pipeline is playing lives only in that loop, so after a restart of the
// simulator a RUNNING channel recovers as MediaLive documents for a failed
// one: it starts again on the input that the schedule names now.

const (
	// Simulator choices.
	mlMaxRunning = 5
	mlLate       = 30 * mlSecond   // a longer pause of the simulator is a failure of the channel
	mlRetry      = 10 * mlSecond   // between attempts to read an input
	mlMaxRounds  = 100             // inputs that may begin in one pass
	mlShortest   = mlSecond        // of an input, so that a chain of them does not read all the time
	mlMaxPart    = mjMaxFile - 128 // of the frames in a segment, which with its tag must be an object that Amazon S3 takes

	// "You can query for alerts from when the alert is first set until the
	// alert has been in a CLEARED state for approximately 5 minutes."
	mlAlertKept = 5 * time.Minute

	// mlMaxName bounds the names of actions and input attachments, which a
	// running channel reads every second.
	mlMaxName = 255
)

// aws_medialive_starts holds the channels that began a short time ago, with how
// often the simulator ended before they had run for a while: an input that ends
// the process does not end it at every start.
const medialiveRunSchema = `CREATE TABLE IF NOT EXISTS aws_medialive_starts(channel_seq INTEGER PRIMARY KEY, attempts INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_medialive_alerts(
 channel_seq INTEGER NOT NULL, number INTEGER NOT NULL, pipeline INTEGER NOT NULL, type TEXT NOT NULL, message TEXT NOT NULL,
 set_ms INTEGER NOT NULL, cleared_ms INTEGER,
 PRIMARY KEY(channel_seq, number));`

// MediaLiveIO is trusted composition supplied by the AWS provider: what the
// role of a channel allows, and the native S3 store. A role that cannot be used
// and a change the store refuses are an *ObjectRefusal.
type MediaLiveIO struct {
	Role    func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	Objects B2BIObjects
	Delete  func(ctx context.Context, tx *sql.Tx, region, bucket, key string) error
}

func mlTicks(t time.Time) int64 { return t.UnixMicro() * 9 / 100 }

func mlTime(ticks int64) time.Time { return time.UnixMicro(ticks * 100 / 9).UTC() }

// --- The loop -------------------------------------------------------------------

// RunMediaLive runs the started channels until ctx ends.
func (e *Engine) RunMediaLive(ctx context.Context) {
	if e.cfg.MediaLive.Role == nil {
		return
	}
	w := newMLWorker(e)
	everyTick(ctx, time.Second, func() { w.pass(ctx) })
	// The simulator is stopped on purpose, which is no failure of a channel.
	if _, err := e.store.db.Exec("DELETE FROM aws_medialive_starts"); err != nil {
		log.Printf("medialive: %v", err)
	}
}

type mlWorker struct {
	e     *Engine
	live  map[int64]*mlChannel // by the sequence number of the channel
	begun map[int64]bool       // the channels whose start this process has counted
}

func newMLWorker(e *Engine) *mlWorker {
	return &mlWorker{e: e, live: map[int64]*mlChannel{}, begun: map[int64]bool{}}
}

type mlChannel struct {
	plan         *mlPlan
	pipes        []*mlPipe
	start, clock int64 // of the first and of the last step
	proven       bool  // it has run for a while
}

func (w *mlWorker) pass(ctx context.Context) {
	rows, err := w.e.store.db.QueryContext(ctx, `SELECT seq, arn FROM aws_catalog_resources WHERE service='medialive' AND kind='channel'
		AND CASE WHEN json_valid(document) THEN json_extract(document,'$.State') IN ('STARTING','RUNNING','RECOVERING','STOPPING') END ORDER BY seq`)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("medialive: %v", err)
		}
		return
	}
	started := map[int64]string{}
	var order []int64
	for rows.Next() {
		var seq int64
		var arn string
		if err = rows.Scan(&seq, &arn); err != nil {
			break
		}
		started[seq], order = arn, append(order, seq)
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		if ctx.Err() == nil {
			log.Printf("medialive: %v", err)
		}
		return
	}
	for seq := range w.begun {
		if started[seq] == "" {
			delete(w.live, seq)
			delete(w.begun, seq)
		}
	}
	for _, seq := range order {
		if err := w.run(ctx, seq, started[seq]); err != nil && ctx.Err() == nil {
			// What the loop knows may be ahead of what was stored: the channel recovers.
			delete(w.live, seq)
			log.Printf("medialive: the channel %s recovers: %v", started[seq], err)
		}
	}
}

// run brings a channel up to now. An input is read outside the transaction
// that writes the outputs, so each new input is another round.
func (w *mlWorker) run(ctx context.Context, seq int64, arn string) error {
	now := mlTicks(w.e.cfg.Now())
	for range mlMaxRounds {
		if live := w.live[seq]; live != nil {
			for _, p := range live.pipes {
				if p.leg.wants(now) {
					if err := w.read(ctx, live.plan, p.leg, p.number, now); err != nil {
						return err
					}
				}
			}
		}
		if again, err := w.step(ctx, seq, arn, now); err != nil || !again {
			return err
		}
	}
	return nil
}

// read loads what a pipeline needs of its input next.
func (w *mlWorker) read(ctx context.Context, plan *mlPlan, leg *mlLeg, pipeline int, now int64) error {
	source := leg.input.sources[pipeline]
	fetch := func(name string, limit int) ([]byte, error) { return w.fetch(ctx, plan, source, name, limit) }
	var err error
	if source.hls {
		err = leg.pull(fetch, path.Base(source.Key+source.endpoint.file), now)
	} else if file, failed := fetch(path.Base(source.Key), mjMaxFile); failed != nil {
		err = failed
	} else {
		err = leg.load(file, false)
		leg.complete = err == nil
	}
	if least := plan.shortest(leg.input); err == nil && !leg.loaded && leg.length < least && (leg.complete || leg.hls.over) {
		if !leg.complete && leg.held() < mlMaxHeld {
			return nil // the rest of the playlist is read first
		}
		err = &mlProblem{mlNoAudio, fmt.Sprintf("the selected audio has %.2f seconds of frames that can be read, and the simulator needs at least %.2f: a second, and for an input that is repeated a quarter of a second for each output of each pipeline",
			float64(leg.length)/mlSecond, float64(least)/mlSecond)}
		if !leg.complete {
			err = &mlProblem{mlNoAudio, fmt.Sprintf("the first %.2f seconds of the selected audio have more than %d MiB, the most that the simulator reads before it plays an input, and the input needs at least %.2f seconds",
				float64(leg.length)/mlSecond, mlMaxHeld>>20, float64(least)/mlSecond)}
		}
	}
	var problem *mlProblem
	if errors.As(err, &problem) {
		if !leg.loaded {
			// The next attempt reads the input from its beginning.
			leg.tracks, leg.length, leg.complete, leg.hls = nil, 0, false, mlPull{}
		}
		leg.retry, leg.problem = now+mlRetry, &mlProblem{problem.alert, fmt.Sprintf("%s (input attachment %q): %s", source.url, leg.input.name, problem.message)}
		return nil
	}
	if err == nil && !leg.loaded {
		if leg.loaded = true; leg.problem != nil {
			leg.start = now
		}
	}
	leg.problem = nil
	return err
}

// fetch reads a file beside the source of an input as the role of the channel.
func (w *mlWorker) fetch(ctx context.Context, plan *mlPlan, source mlSource, name string, limit int) ([]byte, error) {
	tx, err := w.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	s, object := &mlStep{ctx: ctx, tx: tx, io: w.e.cfg.MediaLive, plan: plan}, mjObject{source.Bucket, source.Key[:strings.LastIndex(source.Key, "/")+1] + name}
	if source.endpoint.id != "" {
		return w.fetchEndpoint(s, source.endpoint, name, limit)
	}
	if refusal, err := s.may("s3:GetObject", object.arn()); err != nil {
		return nil, err
	} else if refusal != "" {
		return nil, &mlProblem{mlInaccessible, refusal}
	}
	file, err := s.io.Objects.Read(ctx, tx, plan.region, object.Bucket, object.Key, limit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &mlProblem{mlInaccessible, fmt.Sprintf("the object %s does not exist in the Region of the channel or has more than %d bytes", object.uri(), limit)}
	}
	return file, err
}

// fetchEndpoint reads a file of a local MediaPackage origin endpoint, which
// answers in this process.
func (w *mlWorker) fetchEndpoint(s *mlStep, address mpAddress, name string, limit int) ([]byte, error) {
	address.file = path.Join(path.Dir(address.file), name)
	r, err := http.NewRequestWithContext(s.ctx, http.MethodGet, mpStreamPath, nil)
	if err != nil {
		return nil, err
	}
	r.RemoteAddr = "127.0.0.1:0"
	q := &request{e: w.e, b: w.e.mpStreamBinding(r), region: address.region, ctx: s.ctx, header: r.Header}
	if q.b == nil {
		return nil, &mlProblem{mlNoGet, "this simulator does not serve MediaPackage"}
	}
	refusal, err := s.may(mpEgressAction, q.mpARN(mpModel, "origin_endpoints", address.id))
	// The endpoint reads the one connection of the store itself.
	if err = errors.Join(err, s.tx.Rollback()); err != nil {
		return nil, err
	}
	if refusal != "" {
		return nil, &mlProblem{mlNoGet, refusal}
	}
	endpoint, err := q.mpAddressed("originEndpoint", address)
	answer := &mlAnswer{header: http.Header{}, status: http.StatusOK}
	if err == nil {
		err = q.mpDeliver(answer, r, endpoint, address.file)
	}
	var refused *mtFailure
	if errors.As(err, &refused) {
		return nil, &mlProblem{mlNoGet, refused.Error()}
	}
	if err == nil && answer.status != http.StatusOK {
		return nil, &mlProblem{mlNoGet, "the endpoint answered " + http.StatusText(answer.status)}
	}
	if answer.body.Len() > limit {
		return nil, &mlProblem{mlNoGet, fmt.Sprintf("%s has more than %d bytes", name, limit)}
	}
	return answer.body.Bytes(), err
}

// mlAnswer keeps an answer of this process in memory.
type mlAnswer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *mlAnswer) Header() http.Header            { return a.header }
func (a *mlAnswer) WriteHeader(status int)         { a.status = status }
func (a *mlAnswer) Write(data []byte) (int, error) { return a.body.Write(data) }

// step brings a channel up to now in one transaction. again reports that an
// input has to be read first.
func (w *mlWorker) step(ctx context.Context, seq int64, arn string, now int64) (again bool, err error) {
	tx, err := w.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	r, err := findARN(tx, "medialive", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Seq != seq {
		delete(w.live, seq)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	actions, err := mediaLiveScheduleActions(tx, seq)
	if err != nil {
		return false, err
	}
	live, state, before := w.live[seq], r.Document["State"], mlShown(r)
	switch {
	case state == "STOPPING":
		if err := mlClear(tx, seq, now); err != nil {
			return false, err
		}
		if live != nil {
			s := &mlStep{ctx: ctx, tx: tx, io: w.e.cfg.MediaLive, plan: live.plan, now: now}
			for _, p := range live.pipes {
				if err := p.stop(s); err != nil {
					return false, err
				}
				// Nothing writes the last files again, so this alert stays.
				if refusal := p.refusal(); refusal != "" {
					if err := mlAlert(tx, seq, p.number, mlNoWrite, refusal, now); err != nil {
						return false, err
					}
				}
			}
		}
		state, live = "IDLE", nil
	case live == nil || now-live.clock > mlLate || live.clock-now > mlLate:
		if state == "RUNNING" {
			state = "RECOVERING"
		}
		if err := mlClear(tx, seq, now); err != nil {
			return false, err
		}
		attempts := 0
		if !w.begun[seq] {
			if err := tx.QueryRow(`INSERT INTO aws_medialive_starts(channel_seq, attempts) VALUES(?,1)
				ON CONFLICT(channel_seq) DO UPDATE SET attempts=attempts+1 RETURNING attempts`, seq).Scan(&attempts); err != nil {
				return false, err
			}
		}
		if attempts > mjMaxAttempts {
			state, live = "IDLE", nil
			err = mlAlert(tx, seq, 0, mlInaccessible, fmt.Sprintf("The simulator ended %d times shortly after it began the channel, so it does not begin it again. Look at the size and the content of the inputs before you start the channel.", mjMaxAttempts), now)
			break
		}
		plan, err := mlPlanChannel(r, func(id string) (row, error) { return findBy(tx, "medialive", r.Region, "input", "", id, "id") })
		var refused *fault
		if errors.As(err, &refused) {
			// A record of another release: StartChannel checks the same plan.
			state, live = "IDLE", nil
			if err := mlAlert(tx, seq, 0, mlInaccessible, refused.message, now); err != nil {
				return false, err
			}
			break
		}
		if err != nil {
			return false, err
		}
		live, again = newMLChannel(plan, mlDue(actions, now), now), true
	default:
		if !live.proven && now-live.start > mlLate {
			if _, err := tx.Exec("DELETE FROM aws_medialive_starts WHERE channel_seq=?", seq); err != nil {
				return false, err
			}
			live.proven = true
		}
		s := &mlStep{ctx: ctx, tx: tx, io: w.e.cfg.MediaLive, plan: live.plan, now: now}
		ready, failed := true, false
		for _, p := range live.pipes {
			if !p.running && p.leg.loaded {
				p.running, p.epoch = true, p.leg.start
			}
			more, err := p.advance(s, actions, now)
			if err != nil {
				return false, err
			}
			again, ready, failed = again || more, ready && p.running, failed || !p.running && p.leg.problem != nil
			if more {
				continue // an input that is about to be read has no alert yet
			}
			if err := p.alert(tx, seq, now); err != nil {
				return false, err
			}
		}
		if ready {
			state = "RUNNING"
		} else if failed && state == "STARTING" {
			// "the input and the channel fails immediately. You must resolve
			// the problem and restart the channel."
			state, live, again = "IDLE", nil, false
		}
	}
	if err != nil {
		return false, err
	}
	r.Document["State"] = state
	running, details := 0, []any{}
	if live != nil {
		live.clock = now
		for _, p := range live.pipes {
			if p.running {
				running++
				details = append(details, mlDetail(p.number, p.leg.input.name, p.leg.action))
			}
		}
	}
	r.Document["PipelinesRunningCount"], r.Document["PipelineDetails"] = running, details
	if mlShown(r) != before {
		if err := updateUnchecked(tx, r); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if live == nil {
		delete(w.live, seq)
		delete(w.begun, seq)
	} else {
		w.live[seq], w.begun[seq] = live, true
	}
	return again, nil
}

// mlShown is what a step may change of a channel record.
func mlShown(r row) string {
	details := ""
	for _, item := range mjList(r.Document["PipelineDetails"]) {
		detail, _ := item.(map[string]any)
		details += fmt.Sprint(detail["PipelineId"], "\x00", detail["ActiveInputAttachmentName"], "\x00", detail["ActiveInputSwitchActionName"], "\x00")
	}
	return fmt.Sprint(r.Document["State"], mjInt(r.Document["PipelinesRunningCount"]), details)
}

// mlStep is the transaction of one step with what the role of the channel
// allows in it.
type mlStep struct {
	ctx      context.Context
	tx       *sql.Tx
	io       MediaLiveIO
	plan     *mlPlan
	now      int64
	allowed  func(action, resource string) bool
	unusable string
}

// may returns why the role may not do an action, or "".
func (s *mlStep) may(action, resource string) (refusal string, err error) {
	if s.allowed == nil && s.unusable == "" {
		var refused *ObjectRefusal
		if s.allowed, err = s.io.Role(s.ctx, s.tx, s.plan.role); errors.As(err, &refused) {
			s.unusable = refused.Message
		} else if err != nil {
			return "", err
		}
	}
	if s.unusable != "" {
		return s.unusable, nil
	}
	if !s.allowed(action, resource) {
		return "The role of the channel is not allowed " + action + ".", nil
	}
	return "", nil
}

func (s *mlStep) put(object mjObject, data []byte) (refusal string, err error) {
	if refusal, err = s.may("s3:PutObject", object.arn()); refusal == "" && err == nil {
		refusal, err = s.io.Objects.store(s.ctx, s.tx, s.plan.region, object.Bucket, object.Key, data)
	}
	if refusal != "" {
		refusal = object.uri() + ": " + refusal
	}
	return refusal, err
}

func (s *mlStep) remove(object mjObject) (refusal string, err error) {
	if refusal, err = s.may("s3:DeleteObject", object.arn()); refusal == "" && err == nil {
		refusal, err = refusable(s.ctx, s.tx, func() error { return s.io.Delete(s.ctx, s.tx, s.plan.region, object.Bucket, object.Key) })
	}
	if refusal != "" {
		refusal = object.uri() + ": " + refusal
	}
	return refusal, err
}

// --- Schedule --------------------------------------------------------------------

// mlSwitch is an input switch with the time from which it is due.
type mlSwitch struct {
	due, ord      int64
	action, input string
}

func (s mlSwitch) after(other mlSwitch) bool {
	return s.due > other.due || s.due == other.due && s.ord > other.ord
}

// mlDue is the most recent fixed or immediate switch. An immediate switch is
// due from the time it was put in the schedule.
func mlDue(actions []mediaLiveAction, now int64) (last mlSwitch) {
	for _, a := range actions {
		start, _ := a.document["ScheduleActionStartSettings"].(map[string]any)
		s := mlSwitch{ord: a.ord, action: a.name, input: mediaLiveSwitchReference(a.document), due: mlTicks(time.UnixMilli(a.created))}
		if fixed, ok := start["FixedModeScheduleActionStartSettings"].(map[string]any); ok {
			at, err := time.Parse(time.RFC3339, dataText(fixed["Time"]))
			if err != nil {
				continue
			}
			s.due = mlTicks(at)
		} else if start["ImmediateModeScheduleActionStartSettings"] == nil {
			continue
		}
		if s.input != "" && s.due <= now && s.after(last) {
			last = s
		}
	}
	return last
}

// mlFollower is the switch that starts when the input of an action ends.
func mlFollower(actions []mediaLiveAction, action string) (mlSwitch, bool) {
	for _, a := range actions {
		if action != "" && mediaLiveFollowReference(a.document) == action {
			return mlSwitch{action: a.name, input: mediaLiveSwitchReference(a.document)}, true
		}
	}
	return mlSwitch{}, false
}

// mlProtected are the actions that cannot be deleted while a channel runs:
// the most recent fixed or immediate switch and its follow chain.
func mlProtected(actions []mediaLiveAction, now int64) map[string]bool {
	kept := map[string]bool{}
	for next, ok := mlDue(actions, now), true; ok && next.action != "" && !kept[next.action]; next, ok = mlFollower(actions, next.action) {
		kept[next.action] = true
	}
	return kept
}

// mlExecutable refuses an action that a running channel would not carry out.
func mlExecutable(action map[string]any) error {
	name, _ := action["ActionName"].(string)
	settings, _ := action["ScheduleActionSettings"].(map[string]any)
	if settings["InputSwitchSettings"] == nil {
		return invalid("The schedule action %s is not an input switch, the only kind of action that a channel of the simulator carries out.", name)
	}
	if _, err := mlOnly("InputSwitchSettings", "The schedule action "+name+": InputSwitchSettings.", settings["InputSwitchSettings"]); err != nil {
		return err
	}
	if len(name) > mlMaxName {
		return invalid("The name of a schedule action of a running channel has at most %d bytes in the simulator.", mlMaxName)
	}
	start, _ := action["ScheduleActionStartSettings"].(map[string]any)
	if follow, ok := start["FollowModeScheduleActionStartSettings"].(map[string]any); ok && follow["FollowPoint"] != "END" {
		return invalid("The schedule action %s must have the FollowPoint END: a follow switch starts when the previous input has ended.", name)
	}
	return nil
}

// --- Pipelines -------------------------------------------------------------------

type mlPipe struct {
	number  int
	running bool
	epoch   int64    // the time of the timestamp 0
	clock   int64    // the outputs are complete up to here
	base    mlSwitch // the last fixed or immediate switch that was carried out
	leg     *mlLeg
	outs    []*mlOut
	mains   []mlMain          // one for each group
	shown   map[string]string // the alerts that are set
}

// mlLeg is one input while a pipeline ingests it.
type mlLeg struct {
	input    *mlInput
	action   string
	start    int64     // when its first frame is due
	length   int64     // of what has been read
	tracks   []mlTrack // one for each selection of the input
	origin   int64     // the stamp of its first frame
	loaded   bool      // the first frames are there
	complete bool      // and also the last ones
	ended    bool      // and they have been played
	lost     bool      // a live source gave nothing in time
	problem  *mlProblem
	retry    int64
	hls      mlPull
}

type mlTrack struct {
	codec, language string
	frames          []mlFrame
	clock           mlClock
}

func (l *mlLeg) wants(now int64) bool {
	return !l.complete && (l.problem == nil || now >= l.retry) && (!l.loaded || l.hls.due(l, now))
}

// next is the time of the frame that is played next.
func (l *mlLeg) next() (at int64, ok bool) {
	for _, track := range l.tracks {
		if len(track.frames) > 0 && (!ok || track.frames[0].at < at) {
			at, ok = track.frames[0].at, true
		}
	}
	return l.start + at, ok
}

func newMLChannel(plan *mlPlan, base mlSwitch, now int64) *mlChannel {
	live := &mlChannel{plan: plan, start: now, clock: now}
	for number := range plan.pipelines {
		p := &mlPipe{number: number, clock: now, base: base, mains: make([]mlMain, len(plan.groups)), shown: map[string]string{}}
		for i := range plan.groups {
			group := &plan.groups[i]
			for j := range group.outputs {
				p.outs = append(p.outs, &mlOut{group: group, output: &group.outputs[j], base: group.bases[number], audio: &plan.audio[group.outputs[j].audio]})
			}
		}
		p.leg = &mlLeg{input: plan.input(base.input), action: base.action, start: now}
		live.pipes = append(live.pipes, p)
	}
	return live
}

// input finds an attachment, or gives the first one: a channel without a due
// switch "starts ingesting the first input attachment listed in the channel".
func (p *mlPlan) input(name string) *mlInput {
	return &p.inputs[max(0, slices.IndexFunc(p.inputs, func(in mlInput) bool { return name != "" && in.name == name }))]
}

// load appends the audio that the selectors choose out of a file, of every
// track or of none. A file after a discontinuity goes on where the last one
// ended, whatever its stamps say.
func (l *mlLeg) load(file []byte, broken bool) error {
	streams, err := mlProgram(file)
	if err != nil {
		return err
	}
	// Selections of the same stream share its access units, but not their times.
	chosen, read, room, first := make([]mlStream, len(l.input.tracks)), map[mlStream][]mlUnit{}, mlMaxFrames, int64(-1)
	for i, selection := range l.input.tracks {
		if chosen[i], err = selection.find(streams); err != nil {
			return err
		}
		stream := chosen[i].content()
		if units, shared := read[stream]; shared {
			if room -= len(units); room < 0 {
				return mlTooLong()
			}
			continue
		}
		content, err := mlExtract(file, stream.pid)
		if err != nil {
			return err
		}
		units, err := content.units(stream.codec, room)
		if err != nil {
			return err
		}
		read[stream], room = units, room-len(units)
		if stamped := slices.IndexFunc(units, func(u mlUnit) bool { return u.pts >= 0 }); stamped >= 0 && (first < 0 || mlSpan(first, units[stamped].pts) < 0) {
			first = units[stamped].pts
		}
	}
	origin, length, tracks := l.origin, l.length, slices.Clone(l.tracks)
	if tracks == nil {
		origin, tracks = first, make([]mlTrack, len(chosen))
		for i := range tracks {
			tracks[i].codec = chosen[i].codec
		}
	}
	for i := range tracks {
		track := &tracks[i]
		if track.codec != chosen[i].codec {
			return &mlProblem{mlNoAudio, "the selected audio changes its codec within the input"}
		}
		track.language, track.clock.broken = chosen[i].language, broken && track.clock.started
		before := len(track.frames)
		for _, unit := range read[chosen[i].content()] {
			if unit.pts >= 0 {
				track.clock.stamp(unit.pts, origin)
			}
			if track.clock.started {
				track.frames = append(track.frames, track.clock.play(unit))
			}
		}
		if len(track.frames) == before {
			return &mlProblem{mlNoAudio, "the selected audio has no frame that can be read"}
		}
		length = max(length, track.frames[len(track.frames)-1].end)
	}
	l.origin, l.length, l.tracks = origin, length, tracks
	return nil
}

func mlDetail(pipeline int, input, action string) map[string]any {
	detail := map[string]any{"PipelineId": strconv.Itoa(pipeline)}
	if input != "" {
		detail["ActiveInputAttachmentName"] = input
	}
	if action != "" {
		detail["ActiveInputSwitchActionName"] = action
	}
	return detail
}

// begin changes the input. The segment that is open ends with the old one.
func (p *mlPipe) begin(s *mlStep, to mlSwitch, start int64) error {
	for _, o := range p.outs {
		if err := o.cut(s, p.epoch); err != nil {
			return err
		}
		o.broken = o.broken || o.number > 0
	}
	p.leg, p.clock = &mlLeg{input: s.plan.input(to.input), action: to.action, start: start}, start
	return nil
}

// advance makes the output up to now and carries out the switches until then.
// It stops with again set at an input that is not read yet.
func (p *mlPipe) advance(s *mlStep, actions []mediaLiveAction, now int64) (again bool, err error) {
	due, until := mlDue(actions, now), now
	interrupted := due.after(p.base)
	if interrupted {
		until = min(now, max(due.due, p.clock))
	}
	if next, ok := p.leg.next(); p.leg.lost && ok {
		p.leg.lost, p.leg.start = false, p.leg.start+p.clock-next
		for _, o := range p.outs {
			o.broken = o.broken || o.number > 0
		}
	}
	if ended, err := p.play(s, until); err != nil {
		return false, err
	} else if ended {
		if !p.leg.lost {
			p.clock = p.leg.start + p.leg.length
		}
		if p.leg.input.loop {
			return true, p.begin(s, mlSwitch{action: p.leg.action, input: p.leg.input.name}, p.clock)
		}
		p.leg.ended = true
	}
	if _, more := p.leg.next(); p.leg.loaded && !p.leg.complete && !more && until > p.leg.start+p.leg.length+mlSecond {
		p.leg.lost = true
		if err := p.pause(s); err != nil {
			return false, err
		}
	}
	if p.leg.ended {
		if next, ok := mlFollower(actions, p.leg.action); ok {
			return true, p.begin(s, next, p.clock)
		}
		if err := p.pause(s); err != nil {
			return false, err
		}
	}
	if interrupted {
		p.base = due
		return true, p.begin(s, due, until)
	}
	p.clock = now
	return false, p.publish(s)
}

// play gives the outputs every frame that ends until a time.
func (p *mlPipe) play(s *mlStep, until int64) (ended bool, err error) {
	leg, left := p.leg, false
	if !leg.loaded || leg.ended {
		return false, nil
	}
	for i := range leg.tracks {
		track := &leg.tracks[i]
		for ; len(track.frames) > 0 && leg.start+track.frames[0].end <= until; track.frames = track.frames[1:] {
			for _, o := range p.outs {
				if leg.input.track[o.output.audio] != i {
					continue
				}
				if err := o.add(s, p.epoch, leg, track, track.frames[0]); err != nil {
					return false, err
				}
			}
		}
		left = left || len(track.frames) > 0
	}
	return !left && leg.complete, nil
}

// pause is the loss of the input: "whether to include the final (incomplete)
// segment in the media output when the pipeline stops producing output because
// of a channel stop, a channel pause or a loss of input".
func (p *mlPipe) pause(s *mlStep) error {
	for _, o := range p.outs {
		if !o.group.incomplete {
			o.part = nil
		}
		if o.part != nil {
			o.segments.retry, o.manifest.retry = 0, 0 // no later write would come
		}
		if err := o.cut(s, p.epoch); err != nil {
			return err
		}
	}
	return nil
}

func (p *mlPipe) stop(s *mlStep) error {
	for _, w := range p.writers() {
		*w = mlWriter{}
	}
	if err := p.pause(s); err != nil {
		return err
	}
	for _, o := range p.outs {
		o.over, o.stale = true, true
	}
	return p.publish(s)
}

// publish writes the manifests that changed.
func (p *mlPipe) publish(s *mlStep) error {
	for _, o := range p.outs {
		if o.stale && o.group.media && o.number > 0 {
			if written, err := o.manifest.put(s, o.file(".m3u8"), []byte(o.playlist())); err != nil {
				return err
			} else if !written {
				continue
			}
		}
		o.stale = false
	}
	for i := range s.plan.groups {
		if !s.plan.groups[i].main {
			continue
		}
		text, main := p.main(&s.plan.groups[i]), &p.mains[i]
		if text == "" || text == main.text {
			continue
		}
		base := s.plan.groups[i].bases[p.number]
		if written, err := main.put(s, mjObject{base.Bucket, base.Key + ".m3u8"}, []byte(text)); err != nil {
			return err
		} else if written {
			main.text = text
		}
	}
	return nil
}

func (p *mlPipe) writers() (all []*mlWriter) {
	for i := range p.mains {
		all = append(all, &p.mains[i].mlWriter)
	}
	for _, o := range p.outs {
		all = append(all, &o.segments, &o.manifest)
	}
	return all
}

// refusal is why a file could not be written, or "".
func (p *mlPipe) refusal() (why string) {
	for _, w := range p.writers() {
		why = cmp.Or(w.refusal, why)
	}
	return why
}

// alert stores the alerts that begin and end.
func (p *mlPipe) alert(tx *sql.Tx, seq, now int64) error {
	want := map[string]string{}
	if refusal := p.refusal(); refusal != "" {
		want[mlNoWrite] = refusal
	}
	for _, o := range p.outs {
		if o.deleting != "" {
			want[mlNoDelete] = o.deleting
		}
	}
	if p.leg.problem != nil {
		want[p.leg.problem.alert] = p.leg.problem.message
	}
	if p.running && (!p.leg.loaded || p.leg.lost || p.leg.ended) {
		want[mlPaused] = "The output groups are paused, because the input has ended or cannot be read."
	}
	if p.leg.hls.unbuffered {
		want[mlNoBuffer] = "The playlist is live, so MediaLive starts at its oldest segment. Set BufferSegments in the HlsInputSettings of the input attachment."
	}
	for kind := range p.shown {
		if want[kind] != "" {
			continue
		}
		if _, err := tx.Exec("UPDATE aws_medialive_alerts SET cleared_ms=? WHERE channel_seq=? AND pipeline=? AND type=? AND cleared_ms IS NULL", mlTime(now).UnixMilli(), seq, p.number, kind); err != nil {
			return err
		}
		delete(p.shown, kind)
	}
	for kind, message := range want {
		if p.shown[kind] != "" {
			continue
		}
		if err := mlAlert(tx, seq, p.number, kind, message, now); err != nil {
			return err
		}
		p.shown[kind] = message
	}
	return nil
}

func mlAlert(tx *sql.Tx, seq int64, pipeline int, kind, message string, now int64) error {
	at := mlTime(now)
	if _, err := tx.Exec("DELETE FROM aws_medialive_alerts WHERE channel_seq=? AND cleared_ms<?", seq, at.Add(-mlAlertKept).UnixMilli()); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO aws_medialive_alerts(channel_seq, number, pipeline, type, message, set_ms)
		SELECT ?, coalesce(max(number),0)+1, ?, ?, ?, ? FROM aws_medialive_alerts WHERE channel_seq=?`, seq, pipeline, kind, message, at.UnixMilli(), seq)
	return err
}

func mlClear(tx *sql.Tx, seq, now int64) error {
	_, err := tx.Exec("UPDATE aws_medialive_alerts SET cleared_ms=? WHERE channel_seq=? AND cleared_ms IS NULL", mlTime(now).UnixMilli(), seq)
	return err
}

// --- Outputs ---------------------------------------------------------------------

// mlExtensions is a simulator choice, with names that FFmpeg plays by default.
var mlExtensions = map[string]string{"ac-3": ".ac3", "ec-3": ".eac3"}

// mlWriter writes files of one kind. After a refusal, such as that of an
// Amazon S3 without room, it waits before the next attempt.
type mlWriter struct {
	refusal string
	retry   int64
}

func (w *mlWriter) put(s *mlStep, object mjObject, data []byte) (written bool, err error) {
	if s.now < w.retry {
		return false, nil
	}
	if w.refusal, err = s.put(object, data); w.refusal != "" {
		w.retry = s.now + mlRetry
	}
	return w.refusal == "" && err == nil, err
}

type mlMain struct {
	mlWriter
	text string // as it was written
}

// mlOut is one output of one pipeline.
type mlOut struct {
	group  *mlGroup
	output *mlOutput
	audio  *mlAudio
	base   mjObject

	segments, manifest mlWriter
	number             int // of the last segment that was written
	list               []mlListed
	breaks             int   // discontinuities that have left the playlist
	dated              int64 // the time of the last EXT-X-PROGRAM-DATE-TIME
	part               *mlPart
	broken             bool // the next segment does not go on from the last one
	stale, over        bool
	codecs             []string
	language           string
	bandwidth          int64
	deleting           string // why the last deletion was refused
}

type mlListed struct {
	number        int
	start, length int64
	broken, dated bool
	extension     string
}

// mlPart is the segment that is being filled, until a frame reaches limit.
type mlPart struct {
	start, end, limit int64
	extension         string
	frames            [][]byte
	size              int
}

func (o *mlOut) file(suffix string) mjObject {
	return mjObject{o.base.Bucket, o.base.Key + o.output.name + suffix}
}

func (o *mlOut) segment(number int, extension string) mjObject {
	return o.file(fmt.Sprintf("%s_%05d%s", o.output.segment, number, extension))
}

// add appends a frame. Segments end on the same times in every output and in
// both pipelines, counted from the start of the input. A segment that would
// get too large ends earlier.
func (o *mlOut) add(s *mlStep, epoch int64, leg *mlLeg, track *mlTrack, frame mlFrame) error {
	if o.part != nil && (leg.start+frame.at >= o.part.limit || o.part.size+len(frame.data) > mlMaxPart) {
		gap := leg.start+frame.at > o.part.end+mlSecond/20
		if err := o.cut(s, epoch); err != nil {
			return err
		}
		o.broken = o.broken || gap
	}
	if o.part == nil {
		o.part = &mlPart{start: leg.start + frame.at, limit: leg.start + (frame.at/o.group.length+1)*o.group.length, extension: mlExtensions[track.codec]}
		if !slices.Contains(o.codecs, track.codec) {
			o.codecs = append(o.codecs, track.codec)
		}
		if o.language = o.audio.language; o.audio.follow && track.language != "" {
			o.language = track.language
		}
	}
	o.part.end, o.part.frames, o.part.size = leg.start+frame.end, append(o.part.frames, frame.data), o.part.size+len(frame.data)
	return nil
}

// cut writes the open segment. A segment that cannot be written is lost, and
// the next one takes its number after a discontinuity.
func (o *mlOut) cut(s *mlStep, epoch int64) error {
	part := o.part
	if o.part = nil; part == nil {
		return nil
	}
	data := mlPackedAudio(part.start-epoch, part.frames)
	if written, err := o.segments.put(s, o.segment(o.number+1, part.extension), data); err != nil {
		return err
	} else if !written {
		o.broken = true
		return nil
	}
	o.number++
	listed := mlListed{number: o.number, start: part.start, length: part.end - part.start, broken: o.broken && o.group.breaks, extension: part.extension}
	if o.group.dates && (o.dated == 0 || listed.broken || listed.start-o.dated >= o.group.period) {
		listed.dated, o.dated = true, listed.start
	}
	o.broken, o.stale, o.list = false, true, append(o.list, listed)
	o.bandwidth = max(o.bandwidth, int64(math.Ceil(float64(len(data)*8*mlSecond)/float64(listed.length))))
	if o.group.vod {
		return nil
	}
	for len(o.list) > o.group.keep {
		refusal, err := s.remove(o.segment(o.list[0].number, o.list[0].extension))
		if err != nil {
			return err
		}
		o.deleting = refusal
		o.list = o.list[1:]
	}
	if hidden := len(o.list) - o.group.index - 1; hidden >= 0 && o.list[hidden].broken {
		o.breaks++
	}
	return nil
}

// playlist is the media playlist of an output (RFC 8216).
func (o *mlOut) playlist() string {
	list := o.list
	if !o.group.vod {
		list = list[max(0, len(list)-o.group.index):]
	}
	target := o.group.length / mlSecond
	for _, listed := range list {
		target = max(target, (listed.length+mlSecond/2)/mlSecond)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", target, list[0].number)
	if o.breaks > 0 {
		fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", o.breaks)
	}
	if o.group.vod {
		b.WriteString("#EXT-X-PLAYLIST-TYPE:" + map[bool]string{false: "EVENT", true: "VOD"}[o.over] + "\n")
	}
	if !o.group.cached {
		b.WriteString("#EXT-X-ALLOW-CACHE:NO\n")
	}
	for _, listed := range list {
		if listed.broken {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if listed.dated {
			b.WriteString("#EXT-X-PROGRAM-DATE-TIME:" + mlTime(listed.start).Format("2006-01-02T15:04:05.000Z") + "\n")
		}
		if o.group.whole {
			fmt.Fprintf(&b, "#EXTINF:%d,\n", (listed.length+mlSecond/2)/mlSecond)
		} else {
			fmt.Fprintf(&b, "#EXTINF:%.5f,\n", float64(listed.length)/mlSecond)
		}
		b.WriteString(mlURI(o.segment(listed.number, listed.extension)) + "\n")
	}
	if o.over {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.String()
}

// mlURI names a file beside a manifest. A colon in the first part of a relative
// reference would end a scheme (RFC 3986, section 4.2).
func mlURI(object mjObject) string {
	name := url.PathEscape(path.Base(object.Key))
	if strings.Contains(name, ":") {
		return "./" + name
	}
	return name
}

// main is the main manifest of a group, or "" until every output has media.
func (p *mlPipe) main(group *mlGroup) string {
	var outs []*mlOut
	for _, o := range p.outs {
		if o.group == group {
			if o.number == 0 {
				return ""
			}
			outs = append(outs, o)
		}
	}
	var media, variants strings.Builder
	for _, o := range outs {
		if o.output.kind != mlVariant {
			fmt.Fprintf(&media, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=%q,", o.output.group, o.audio.name)
			if o.language != "" {
				fmt.Fprintf(&media, "LANGUAGE=%q,", o.language)
			}
			yes := map[bool]string{false: "NO", true: "YES"}
			fmt.Fprintf(&media, "DEFAULT=%s,AUTOSELECT=%s,URI=\"%s\"\n", yes[o.output.kind == mlDefault], yes[o.output.kind != "ALTERNATE_AUDIO_NOT_AUTO_SELECT"], mlURI(o.file(".m3u8")))
			continue
		}
		bandwidth, codecs, alternates := o.bandwidth, slices.Clone(o.codecs), false
		for _, other := range outs {
			if other.output.kind == mlVariant || other.output.group != o.output.group {
				continue
			}
			alternates, bandwidth = true, max(bandwidth, other.bandwidth)
			for _, codec := range other.codecs {
				if !slices.Contains(codecs, codec) {
					codecs = append(codecs, codec)
				}
			}
		}
		fmt.Fprintf(&variants, "#EXT-X-STREAM-INF:BANDWIDTH=%d,CODECS=\"%s\"", bandwidth, strings.Join(codecs, ","))
		if alternates {
			fmt.Fprintf(&variants, ",AUDIO=%q", o.output.group)
		}
		variants.WriteString("\n" + mlURI(o.file(".m3u8")) + "\n")
	}
	return "#EXTM3U\n#EXT-X-VERSION:3\n" + media.String() + variants.String()
}

// --- Operations ------------------------------------------------------------------

func mlIdle(channel row) bool { return channel.Document["State"] == "IDLE" }

func mlConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

// mediaLiveStart is the CheckUpdate of StartChannel: everything the channel
// would do is checked before it starts. Whether the inputs can be read shows
// only then.
func mediaLiveStart(tx querier, previous, _ row) error {
	if !mlIdle(previous) {
		return mlConflict("The channel %s is %v; only an IDLE channel can be started.", previous.ID, previous.Document["State"])
	}
	write, ok := tx.(*sql.Tx)
	if !ok {
		return errors.New("a MediaLive channel start needs its write transaction")
	}
	var running int
	if err := tx.QueryRow(`SELECT count(*) FROM aws_catalog_resources WHERE service='medialive' AND kind='channel'
		AND CASE WHEN json_valid(document) THEN json_extract(document,'$.State')!='IDLE' END`).Scan(&running); err != nil {
		return err
	}
	if running >= mlMaxRunning {
		return &fault{kind: "limit", code: "TooManyRequestsException", message: fmt.Sprintf("The simulator runs at most %d MediaLive channels at a time; stop one first.", mlMaxRunning)}
	}
	plan, err := mlPlanChannel(previous, func(id string) (row, error) { return findBy(tx, "medialive", previous.Region, "input", "", id, "id") })
	if err != nil {
		return err
	}
	// The record must have room for what it shows while the channel runs.
	for _, in := range plan.inputs {
		detail := mlDetail(0, in.name, strings.Repeat("<", mlMaxName)) // JSON writes no character longer
		full := maps.Clone(previous.Document)
		full["State"], full["PipelinesRunningCount"], full["PipelineDetails"] = "RECOVERING", plan.pipelines, slices.Repeat([]any{detail}, plan.pipelines)
		if text, err := json.Marshal(full); err != nil {
			return err
		} else if len(text) > maxDocumentBytes {
			return invalid("The configuration is too large to run: with the PipelineDetails of a running channel it has %d bytes, and the simulator stores at most %d.", len(text), maxDocumentBytes)
		}
	}
	actions, err := mediaLiveScheduleActions(tx, previous.Seq)
	if err != nil {
		return err
	}
	for _, action := range actions {
		if err := mlExecutable(action.document); err != nil {
			return err
		}
	}
	// "The rollover of IDs for one channel is reset each time the channel restarts."
	if _, err = write.Exec("DELETE FROM aws_medialive_alerts WHERE channel_seq=?", previous.Seq); err != nil {
		return err
	}
	_, err = write.Exec("DELETE FROM aws_medialive_starts WHERE channel_seq=?", previous.Seq)
	return err
}

// mediaLiveStop is the CheckUpdate of StopChannel.
func mediaLiveStop(_ querier, previous, _ row) error {
	if mlIdle(previous) || previous.Document["State"] == "STOPPING" {
		return mlConflict("The channel %s is %v; it is not running.", previous.ID, previous.Document["State"])
	}
	return nil
}

// mediaLiveListAlerts lists the alerts of a channel, oldest first.
func mediaLiveListAlerts(q *request) (map[string]any, error) {
	if err := q.authorize(q.mediaLiveScheduleARN()); err != nil {
		return nil, err
	}
	limit := mediaLiveSchedulePage
	if n, given := q.input["MaxResults"].(int64); given {
		if n < 1 {
			return nil, mediaLiveBad("MaxResults must be at least 1.")
		}
		limit = int(min(n, int64(limit)))
	}
	filter, _ := q.input["StateFilter"].(string)
	if !slices.Contains([]string{"", "ALL", "SET", "CLEARED"}, filter) {
		return nil, mediaLiveBad("StateFilter must be SET, CLEARED or ALL.")
	}
	db := q.readStore()
	channel, err := q.mediaLiveScheduleChannel(db)
	if err != nil {
		return nil, err
	}
	scope, after := fmt.Sprint(channel.Seq, filter), int64(0)
	if text, given := q.input["NextToken"].(string); given && text != "" {
		var ok bool
		if after, ok = pageAfter(text, q.op.Name, q.region, scope); !ok {
			return nil, mediaLiveBad("Invalid NextToken for the alerts of this channel.")
		}
	}
	rows, err := db.Query(`SELECT number, pipeline, type, message, set_ms, cleared_ms FROM aws_medialive_alerts
		WHERE channel_seq=? AND number>? AND (cleared_ms IS NULL AND ?!='CLEARED' OR cleared_ms>=? AND ?!='SET') ORDER BY number LIMIT ?`,
		channel.Seq, after, filter, q.now().Add(-mlAlertKept).UnixMilli(), filter, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	alerts, out := []any{}, map[string]any{}
	for rows.Next() {
		var number, pipeline, set int64
		var kind, message string
		var cleared sql.NullInt64
		if err := rows.Scan(&number, &pipeline, &kind, &message, &set, &cleared); err != nil {
			return nil, err
		}
		if len(alerts) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		after = number
		id := sha256.Sum256(fmt.Appendf(nil, "%d %d", number, set))
		alert := map[string]any{"Id": hex.EncodeToString(id[:16]), "AlertType": kind, "Message": message, "PipelineId": strconv.FormatInt(pipeline, 10),
			"State": "SET", "SetTimestamp": time.UnixMilli(set)}
		if cleared.Valid {
			alert["State"], alert["ClearedTimestamp"] = "CLEARED", time.UnixMilli(cleared.Int64)
		}
		alerts = append(alerts, q.mediaLiveProject("ChannelAlert", alert))
	}
	out["Alerts"] = alerts
	return out, rows.Err()
}
