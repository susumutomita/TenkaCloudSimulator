package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// progress tells the operator how far the stacks and builds are. A program that
// deploys an application often shows nothing for minutes, and a build that a
// stack or a state machine starts has no terminal at all.
type progress struct {
	routes *ServiceRoutes
	output io.Writer
	// tick is the time between two looks, pause the shortest one between two
	// lines about the same work, and silence the longest one.
	tick, pause, silence time.Duration
	// answer is the longest time that one look may take.
	answer time.Duration

	ctx  context.Context
	stop context.CancelFunc
	work sync.WaitGroup

	mu     sync.Mutex
	closed bool
	stacks map[string]bool // the IDs of the stacks that somebody watches
}

var errNoStack = errors.New("the AWS Emulator has no such stack")

// progressPatience is how many looks in a row may fail.
const progressPatience = 6

// ReportProgress writes to output how far each stack operation that passes this
// simulator is, and each build in a container. Call it before the first request.
func (r *ServiceRoutes) ReportProgress(output io.Writer) {
	p := &progress{routes: r, output: output, tick: 5 * time.Second, pause: 15 * time.Second, silence: time.Minute, answer: 30 * time.Second, stacks: map[string]bool{}}
	p.ctx, p.stop = context.WithCancel(context.Background())
	r.progress = p
}

// ReportPage tells the operator about a page and the command that opens it.
func (r *ServiceRoutes) ReportPage(address, command string) {
	if r.progress != nil {
		r.progress.tell("%s is published. A browser that reaches it: %s", address, command)
	}
}

func (p *progress) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.stop()
	p.work.Wait()
}

// tell writes one line. Names and reasons come from templates and services, so
// nothing in them may control the terminal.
func (p *progress) tell(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintln(p.output, "[progress] "+plainLine(fmt.Sprintf(format, args...)))
}

func plainLine(text string) string {
	const longest = 600
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) || r == ' ' }), " ")
	if runes := []rune(text); len(runes) > longest {
		text = string(runes[:longest]) + "…"
	}
	return text
}

func stopwatch(d time.Duration) string {
	return fmt.Sprintf("%d:%02d", int(d.Minutes()), int(d.Seconds())%60)
}

// watch looks at some work until it is done, or until it is lost because nobody
// answers. An empty text ends it without a line.
func (p *progress) watch(look func(context.Context) (name, text string, done bool, err error), lost func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.work.Go(func() {
		start, failures := time.Now(), 0
		var told time.Time
		var last string
		ticker := time.NewTicker(p.tick)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
			}
			asked, cancel := context.WithTimeout(p.ctx, p.answer)
			name, text, done, err := look(asked)
			cancel()
			if err != nil {
				if failures++; failures == progressPatience {
					lost()
					return
				}
				continue
			}
			failures = 0
			if rest := time.Since(told); text != "" && (done || text != last && rest >= p.pause || rest >= p.silence) {
				p.tell("%s, %s: %s", name, stopwatch(time.Since(start)), text)
				last, told = text, time.Now()
			}
			if done || text == "" {
				return
			}
		}
	})
}

// called looks after the stack of a call that the AWS Emulator has accepted.
func (p *progress) called(region string, form url.Values) {
	if p == nil || !slices.Contains(stackCalls, form.Get("Action")) {
		return
	}
	w := &watchedStack{progress: p, region: region, stack: form.Get("StackName"), change: form.Get("ChangeSetName")}
	p.watch(w.look, w.leave)
}

func (p *progress) ask(ctx context.Context, region string, question url.Values, answer any) error {
	data, status, err := p.routes.emulator.query(ctx, region, "cloudformation", question)
	switch {
	case err != nil:
	case unknownToStacks(question, status, data):
		err = errNoStack
	case status != http.StatusOK || xml.Unmarshal(data, answer) != nil:
		err = errUnread
	}
	return err
}

// watchedStack is one stack while an operation changes it.
type watchedStack struct {
	*progress
	region, stack, change string
	id                    string // set once this is the only one that watches the stack
	total                 int    // the resources in the template of a new stack
	reason                string
}

// progressStack is what DescribeStacks tells about the stack.
type progressStack struct {
	ID      string    `xml:"StackId"`
	Name    string    `xml:"StackName"`
	Status  string    `xml:"StackStatus"`
	Updated time.Time `xml:"LastUpdatedTime"`
}

type progressResource struct {
	stackResource
	Changed time.Time `xml:"LastUpdatedTimestamp"`
}

func (w *watchedStack) look(ctx context.Context) (name, text string, done bool, err error) {
	if w.stack == "" {
		// The ARN of a change set does not name the stack.
		question := cfnFields("DescribeChangeSet", "")
		question.Del("StackName")
		question.Set("ChangeSetName", w.change)
		var set struct {
			Stack string `xml:"DescribeChangeSetResult>StackId"`
		}
		if err := w.ask(ctx, w.region, question, &set); err != nil || set.Stack == "" {
			return "", "", false, errors.Join(err, errUnread)
		}
		w.stack = set.Stack
	}
	var answer struct {
		Stacks []progressStack `xml:"DescribeStacksResult>Stacks>member"`
	}
	err = w.ask(ctx, w.region, cfnFields("DescribeStacks", w.stack), &answer)
	if errors.Is(err, errNoStack) {
		// A short deletion ends before the first look, which knows only the name.
		if text, done, err = w.ownPart(ctx, progressStack{ID: w.id, Name: w.stack}); err != nil {
			return "", "", false, err
		}
		if text == "" {
			text = "does not exist now"
		}
		if done {
			w.leave()
		}
		return "Stack " + w.stack + " (" + w.region + ")", text, done, nil
	}
	if err != nil || len(answer.Stacks) != 1 || answer.Stacks[0].ID == "" {
		return "", "", false, errors.Join(err, errUnread)
	}
	stack := answer.Stacks[0]
	if w.id == "" {
		w.mu.Lock()
		taken := w.stacks[stack.ID]
		w.stacks[stack.ID] = true
		w.mu.Unlock()
		if taken {
			return "", "", true, nil // It tells about this operation, too.
		}
		// A deleted stack has only its ID.
		w.id, w.stack = stack.ID, stack.ID
	}
	name = "Stack " + stack.Name + " (" + w.region + ")"
	if done = !strings.HasSuffix(stack.Status, "_IN_PROGRESS"); done {
		if text, done, err = w.ownPart(ctx, stack); err != nil {
			return "", "", false, err
		}
	}
	if done {
		w.leave()
	}
	if text == "" {
		text, err = w.describe(ctx, stack, done)
	}
	return name, text, done, err
}

// ownPart says what Tenka still has to do for a composite stack of which the AWS
// Emulator has finished its part. Without such a part, the text is empty.
func (w *watchedStack) ownPart(ctx context.Context, stack progressStack) (text string, done bool, err error) {
	composite := w.routes.stacks
	if composite == nil {
		return "", true, nil
	}
	release, err := composite.mu.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer release()
	switch p := composite.unfinished(w.region, stack.ID, stack.Name); {
	case p == nil:
		return "", true, nil
	case p.failed:
		return "INCOMPLETE, because a part of it remains in the simulator. Delete the stack again", true, nil
	}
	return "INCOMPLETE, waits for the part that the simulator makes", false, nil
}

// leave lets the next operation have a report of its own.
func (w *watchedStack) leave() {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.stacks, w.id)
}

// describe says what a stack does, or how its operation ended.
func (w *watchedStack) describe(ctx context.Context, stack progressStack, done bool) (string, error) {
	failed := strings.Contains(stack.Status, "ROLLBACK") || strings.HasSuffix(stack.Status, "_FAILED")
	if failed && w.reason == "" {
		w.reason = w.firstFailure(ctx)
	}
	if done || failed {
		return stack.Status + w.reason, nil
	}
	resources, err := w.resources(ctx)
	if err != nil {
		return "", err
	}
	if w.total == 0 && stack.Status == "CREATE_IN_PROGRESS" {
		w.total = w.templateSize(ctx)
	}
	return stackProgress(stack, resources, w.total), nil
}

// stackProgress counts the resources that an operation has finished, and names
// one that it waits for.
func stackProgress(stack progressStack, resources []progressResource, total int) string {
	finished, waiting := 0, []stackResource{}
	for _, resource := range resources {
		switch {
		case strings.HasSuffix(resource.Status, "_IN_PROGRESS"):
			waiting = append(waiting, resource.stackResource)
		case strings.HasPrefix(stack.Status, "DELETE_") != strings.HasPrefix(resource.Status, "DELETE_"):
		case strings.HasPrefix(stack.Status, "UPDATE_") && resource.Changed.Before(stack.Updated):
		case strings.HasSuffix(resource.Status, "_COMPLETE"):
			finished++
		}
	}
	text := stack.Status
	switch total = max(total, len(resources)); {
	case strings.HasPrefix(stack.Status, "UPDATE_"):
		text += fmt.Sprintf(", %d resources changed", finished)
	case total > 0:
		text += fmt.Sprintf(", %d of %d resources", finished, total)
	}
	if len(waiting) > 0 {
		text += ", waits for " + waiting[0].Logical + " (" + waiting[0].Type + ")"
	}
	if len(waiting) > 1 {
		text += fmt.Sprintf(" and %d more", len(waiting)-1)
	}
	return text
}

func (w *watchedStack) resources(ctx context.Context) (all []progressResource, err error) {
	question := cfnFields("ListStackResources", w.stack)
	for seen := map[string]bool{}; ; {
		var page struct {
			Resources []progressResource `xml:"ListStackResourcesResult>StackResourceSummaries>member"`
			Next      string             `xml:"ListStackResourcesResult>NextToken"`
		}
		if err := w.ask(ctx, w.region, question, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Resources...)
		if page.Next == "" || seen[page.Next] {
			return all, nil
		}
		seen[page.Next] = true
		question.Set("NextToken", page.Next)
	}
}

// templateSize counts the resources of the template, also those that a condition
// leaves out. It is 0 if the template cannot be read.
func (w *watchedStack) templateSize(ctx context.Context) int {
	var answer struct {
		Text string `xml:"GetTemplateResult>TemplateBody"`
	}
	var template struct {
		Resources map[string]yaml.Node `yaml:"Resources"`
	}
	if w.ask(ctx, w.region, cfnFields("GetTemplate", w.stack), &answer) != nil || yaml.Unmarshal([]byte(answer.Text), &template) != nil {
		return 0
	}
	return len(template.Resources)
}

// firstFailure explains why the present operation of the stack failed. The later
// failures are mostly resources that CloudFormation cancelled because of it.
func (w *watchedStack) firstFailure(ctx context.Context) (reason string) {
	question := cfnFields("DescribeStackEvents", w.stack)
	for seen := map[string]bool{}; ; {
		var page struct {
			Events []struct {
				stackResource
				Reason string `xml:"ResourceStatusReason"`
			} `xml:"DescribeStackEventsResult>StackEvents>member"`
			Next string `xml:"DescribeStackEventsResult>NextToken"`
		}
		if w.ask(ctx, w.region, question, &page) != nil {
			return reason
		}
		for _, event := range page.Events { // the newest one first
			switch {
			case event.Physical == w.id && slices.Contains([]string{"CREATE_IN_PROGRESS", "UPDATE_IN_PROGRESS", "DELETE_IN_PROGRESS"}, event.Status):
				return reason
			case event.Physical != w.id && strings.HasSuffix(event.Status, "_FAILED") && !strings.Contains(event.Reason, "cancelled"):
				reason = ", because " + event.Logical + " (" + event.Type + ") failed: " + event.Reason
			}
		}
		if page.Next == "" || seen[page.Next] {
			return reason
		}
		seen[page.Next] = true
		question.Set("NextToken", page.Next)
	}
}

// watchedBuild is a build that runs in a container.
type watchedBuild struct {
	mu   sync.Mutex
	name string
	text string
	done bool
}

func (b *watchedBuild) set(text string, done bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.text, b.done = text, done
}

func (b *watchedBuild) look(context.Context) (name, text string, done bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.name, b.text, b.done, nil
}

// Reached tells the operator which phase the build is in.
func (h *buildHost) Reached(phase string) {
	p := h.builds.routes.progress
	if p == nil {
		return
	}
	if h.watched == nil {
		_, uuid, _ := strings.Cut(h.order.ID, ":")
		h.watched = &watchedBuild{name: "Build " + h.order.Project + " " + uuid[:min(8, len(uuid))]}
		defer p.watch(h.watched.look, func() {})
	}
	h.watched.set("phase "+phase, false)
}

// Ended tells the operator how the build ended.
func (h *buildHost) Ended(status, message string) {
	if h.watched == nil {
		return
	}
	if message != "" {
		status += ", because " + h.log.mask(message)
	}
	h.watched.set(status, true)
}
