package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// A Pod that matches an ACTIVE Fargate profile when it is created runs once in
// the contained interpreter, as an Amazon ECS task on Fargate does. Any other
// Pod stays Pending: a cluster has no nodes here. The profile column is what
// schedules a Pod: it is empty until a profile is looked for and NULL when none
// matched. The phase column repeats the phase of the document for the worker.
const (
	// Limits of the simulator.
	kubeClusterPods = 100
	kubeAllPods     = 300
	// kubeKilled is the exit code that Kubernetes shows for a container that it
	// killed (128 + SIGKILL).
	kubeKilled = 137
	// kubeNotStarted is the one for a container that its runtime could not start.
	kubeNotStarted = 128
)

type kubePod struct {
	Kind       string        `json:"kind"`
	APIVersion string        `json:"apiVersion"`
	Metadata   kubeMeta      `json:"metadata"`
	Spec       kubePodSpec   `json:"spec"`
	Status     kubePodStatus `json:"status"`
	cluster    string        // the ARN of its cluster
	profile    string        // the Fargate profile that it is scheduled on, if any
}

type kubePodSpec struct {
	Containers    []kubeContainer `json:"containers"`
	RestartPolicy string          `json:"restartPolicy"`
}

type kubeContainer struct {
	Name            string                             `json:"name"`
	Image           string                             `json:"image"`
	Command         []string                           `json:"command,omitempty"`
	Args            []string                           `json:"args,omitempty"`
	Env             []kubeVariable                     `json:"env,omitempty"`
	Resources       map[string]map[string]kubeQuantity `json:"resources,omitempty"`
	ImagePullPolicy string                             `json:"imagePullPolicy,omitempty"`
}

type kubeVariable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// kubeQuantity is an amount of cpu or memory, which JSON may also give as a number.
type kubeQuantity string

var kubeQuantityForm = regexp.MustCompile(`^[0-9]{1,18}(\.[0-9]{1,9})?(m|k|M|G|T|P|E|Ki|Mi|Gi|Ti|Pi|Ei)?$`)

func (q *kubeQuantity) UnmarshalJSON(data []byte) error {
	text := string(bytes.Trim(data, `"`))
	if !kubeQuantityForm.MatchString(text) {
		return fmt.Errorf("%s is not a quantity such as 250m, 0.5 or 512Mi", data)
	}
	*q = kubeQuantity(text)
	return nil
}

type kubePodStatus struct {
	Phase             string                `json:"phase"`
	StartTime         string                `json:"startTime,omitempty"`
	Conditions        []kubeCondition       `json:"conditions"`
	ContainerStatuses []kubeContainerStatus `json:"containerStatuses,omitempty"`
}

type kubeCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime"`
}

type kubeContainerStatus struct {
	Name         string                        `json:"name"`
	Image        string                        `json:"image"`
	ImageID      string                        `json:"imageID"`
	Ready        bool                          `json:"ready"`
	RestartCount int                           `json:"restartCount"`
	State        map[string]kubeContainerState `json:"state"`
}

type kubeContainerState struct {
	Reason     string `json:"reason,omitempty"`
	Message    string `json:"message,omitempty"`
	ExitCode   *int   `json:"exitCode,omitempty"`
	StartedAt  string `json:"startedAt,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

// program is what the simulator runs of the container, or why it cannot. The
// image python has no entrypoint, so args without command are the whole command.
func (c kubeContainer) program() (args []string, environment map[string]string, err error) {
	args = append(slices.Clone(c.Command), c.Args...)
	if refusal := containerRefusal(c.Image, args); refusal != "" {
		return nil, nil, errors.New(refusal)
	}
	var variables []any
	texts := slices.Clone(args)
	for _, v := range c.Env {
		variables, texts = append(variables, map[string]any{"name": v.Name, "value": v.Value}), append(texts, v.Value)
	}
	if slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(text, "$(") || strings.Contains(text, "$$") }) {
		return nil, nil, errors.New("The simulator does not expand $(NAME) and $$, which Kubernetes does in command, args and env.")
	}
	environment, err = containerEnvironment(variables)
	return args, environment, err
}

// check refuses what the simulator does not do with a Pod. What is left is read
// into the Pod, so nothing that was given is dropped.
func (p *kubePod) check(given map[string]any) error {
	var problems kubeProblems
	problems.unread("", given, nil, "kind", "apiVersion", "metadata", "spec")
	problems.checkMeta(p.Metadata, given)
	if !kubePodName(p.Metadata.Name) {
		problems.add("metadata.name", "A Pod needs a name of lowercase letters, digits, hyphens and dots, at most 253 characters.")
	}
	problems.unread("spec", given["spec"], map[string]any{"dnsPolicy": "ClusterFirst", "schedulerName": "default-scheduler", "terminationGracePeriodSeconds": float64(30), "enableServiceLinks": true},
		"containers", "restartPolicy")
	if p.Spec.RestartPolicy != "Never" {
		problems.add("spec.restartPolicy", "The simulator runs a Pod once and supports only Never. Kubernetes uses Always when none is given.")
	}
	containers := refItems(given, "spec.containers[]")
	if len(p.Spec.Containers) != 1 || len(containers) != 1 {
		problems.add("spec.containers", "The simulator runs only a Pod of one container.")
		return problems.refusal("Pod", p.Metadata.Name)
	}
	const field = "spec.containers[0]"
	container, _ := containers[0].(map[string]any)
	c := p.Spec.Containers[0]
	problems.unread(field, container, map[string]any{"terminationMessagePath": "/dev/termination-log", "terminationMessagePolicy": "File"},
		"name", "image", "command", "args", "env", "resources", "imagePullPolicy")
	for _, variable := range refItems(container, "env[]") {
		problems.unread(field+".env", variable, nil, "name", "value")
	}
	problems.unread(field+".resources", container["resources"], nil, "requests", "limits")
	for _, part := range []string{"requests", "limits"} {
		problems.unread(field+".resources."+part, lookupPath(container, "resources."+part), nil, "cpu", "memory")
	}
	if !kubeLabelName.MatchString(c.Name) {
		problems.add(field+".name", "A container needs a name of lowercase letters, digits and hyphens, at most 63 characters.")
	}
	if !slices.Contains([]string{"", "Always", "IfNotPresent"}, c.ImagePullPolicy) {
		problems.add(field+".imagePullPolicy", "The simulator supports only Always and IfNotPresent: no node has the image already.")
	}
	if _, _, err := c.program(); err != nil {
		problems.add(field, "%v", err)
	}
	return problems.refusal("Pod", p.Metadata.Name)
}

// condition records a condition, and since when it has its status.
func (s *kubePodStatus) condition(kind string, holds bool, reason, message, now string) {
	c := kubeCondition{Type: kind, Status: "False", Reason: reason, Message: message, LastTransitionTime: now}
	if holds {
		c.Status = "True"
	}
	i := slices.IndexFunc(s.Conditions, func(old kubeCondition) bool { return old.Type == kind })
	if i < 0 {
		s.Conditions = append(s.Conditions, c)
		return
	}
	if s.Conditions[i].Status == c.Status {
		c.LastTransitionTime = s.Conditions[i].LastTransitionTime
	}
	s.Conditions[i] = c
}

func (p *kubePod) container(ready bool, state string, detail kubeContainerState) {
	c := p.Spec.Containers[0]
	p.Status.ContainerStatuses = []kubeContainerStatus{{Name: c.Name, Image: c.Image, Ready: ready, State: map[string]kubeContainerState{state: detail}}}
}

// unplaced is the status of a Pod before a Fargate profile is looked for.
func unplaced() kubePodStatus { return kubePodStatus{Phase: "Pending", Conditions: []kubeCondition{}} }

// place schedules a Pod on a Fargate profile, or leaves it pending without one.
func (p *kubePod) place(profile, now string) {
	p.profile, p.Status = profile, unplaced()
	if profile == "" {
		// The words of kube-scheduler in a cluster without nodes.
		p.Status.condition("PodScheduled", false, "Unschedulable", "no nodes available to schedule pods", now)
		return
	}
	if p.Metadata.Labels == nil {
		p.Metadata.Labels = map[string]string{}
	}
	p.Metadata.Labels[eksFargateLabel] = profile
	p.Status.condition("PodScheduled", true, "", "", now)
	p.container(false, "waiting", kubeContainerState{Reason: "ContainerCreating"})
}

func (p *kubePod) start(now string) {
	p.Status.Phase, p.Status.StartTime = "Running", now
	for _, kind := range []string{"Initialized", "ContainersReady", "Ready"} {
		p.Status.condition(kind, true, "", "", now)
	}
	p.container(true, "running", kubeContainerState{StartedAt: now})
}

// finish records how the run of a Pod ended.
func (p *kubePod) finish(end containerEnd, now string) {
	p.Status.Phase = "Failed"
	ended, condition := kubeContainerState{Reason: "Error", ExitCode: end.exit, StartedAt: p.Status.StartTime, FinishedAt: now, Message: end.describe(ecsReasonMax)}, "PodFailed"
	switch {
	case !end.began:
		code := kubeNotStarted
		ended.Reason, ended.ExitCode = "StartError", &code
	case end.exit == nil:
		code := kubeKilled
		ended.ExitCode = &code
	case *end.exit == 0:
		p.Status.Phase, ended.Reason, condition = "Succeeded", "Completed", "PodCompleted"
	}
	for _, kind := range []string{"ContainersReady", "Ready"} {
		p.Status.condition(kind, false, condition, "", now)
	}
	p.container(false, "terminated", ended)
}

// kubePods reads the Pods that a condition selects, oldest first.
func kubePods(db querier, where string, args ...any) ([]kubePod, error) {
	rows, err := db.Query("SELECT cluster, COALESCE(profile,''), document FROM aws_eks_pods WHERE "+where+" ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pods []kubePod
	for rows.Next() {
		var p kubePod
		var document []byte
		if err := rows.Scan(&p.cluster, &p.profile, &document); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(document, &p); err != nil {
			return nil, err
		}
		pods = append(pods, p)
	}
	return pods, rows.Err()
}

// save stores a Pod that changed, with the output of its program if it has one.
func (p *kubePod) save(tx *sql.Tx, output []byte) error {
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	p.Metadata.ResourceVersion = strconv.FormatInt(seq, 10)
	document, err := kubeDocument(p)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("UPDATE aws_eks_pods SET profile=NULLIF(?,''), phase=?, document=?, log=? WHERE uid=?", p.profile, p.Status.Phase, document, output, p.Metadata.UID))
}

func (k *kubeRequest) createPod() (any, error) {
	p := &kubePod{Kind: "Pod", APIVersion: "v1", Status: unplaced(), cluster: k.cluster.ARN}
	given, err := k.decode("Pod", &struct {
		Metadata *kubeMeta
		Spec     *kubePodSpec
	}{&p.Metadata, &p.Spec})
	if err != nil {
		return nil, err
	}
	if p.Metadata.Namespace != "" && p.Metadata.Namespace != k.namespace {
		return nil, kubeBad("the namespace of the provided object does not match the namespace sent on the request")
	}
	if err := p.check(given); err != nil {
		return nil, err
	}
	if _, err := k.getNamespace(); err != nil {
		return nil, err
	}
	name := p.Metadata.Name
	p.Metadata.Namespace = k.namespace
	var same, cluster, all int
	if err := k.tx.QueryRow("SELECT count(*) FILTER (WHERE cluster=?1 AND namespace=?2 AND name=?3), count(*) FILTER (WHERE cluster=?1), count(*) FROM aws_eks_pods",
		k.cluster.ARN, k.namespace, name).Scan(&same, &cluster, &all); err != nil {
		return nil, err
	}
	if same != 0 {
		return nil, kubeRefuse(http.StatusConflict, "AlreadyExists", "pods %q already exists", name)
	}
	if cluster >= kubeClusterPods || all >= kubeAllPods {
		return nil, kubeRefuse(http.StatusForbidden, "Forbidden", "pods %q is forbidden: the simulator keeps at most %d Pods for a cluster and %d for all clusters, with those that have ended. Delete some of them.", name, kubeClusterPods, kubeAllPods)
	}
	seq, err := k.create(&p.Metadata)
	if err != nil {
		return nil, err
	}
	document, err := kubeDocument(p)
	if err != nil {
		return nil, err
	}
	k.created = p
	return p, exactlyOne(k.tx.Exec("INSERT INTO aws_eks_pods(uid,seq,cluster,namespace,name,profile,phase,document) VALUES(?,?,?,?,?,'',?,?)",
		p.Metadata.UID, seq, k.cluster.ARN, k.namespace, name, p.Status.Phase, document))
}

// placeEKSPod looks for the Fargate profile of a Pod that has none yet. When the
// profile that it found is deleted meanwhile, the worker looks again.
func (e *Engine) placeEKSPod(ctx context.Context, p *kubePod) error {
	of := strings.Split(p.cluster, ":")
	q, cluster := &request{e: e, region: of[3], ctx: ctx}, strings.TrimPrefix(of[5], "cluster/")
	profile, err := q.eksProfileFor(cluster, p.Metadata.Namespace, p.Metadata.Labels)
	if err != nil {
		return err
	}
	placed, err := e.changePod(ctx, p.Metadata.UID, nil, func(tx *sql.Tx, stored *kubePod, now string) error {
		if stored.profile != "" {
			return errContainerWithdrawn // The worker was faster.
		}
		if profile.Name != "" {
			live, err := q.eksLive(tx, eksFargateProfiles.kind, cluster, profile.Name)
			if err != nil {
				return missingAs(err, errContainerWithdrawn)
			}
			if live.ID != profile.ID || !q.eksSchedules(live) {
				return errContainerWithdrawn
			}
		}
		stored.place(profile.Name, now)
		return nil
	})
	if errors.Is(err, errContainerWithdrawn) {
		return nil
	}
	if err == nil {
		*p = *placed
	}
	return err
}

func (k *kubeRequest) pod() (kubePod, error) {
	found, err := kubePods(k.tx, "cluster=? AND namespace=? AND name=?", k.cluster.ARN, k.namespace, k.name)
	if err == nil && len(found) == 0 {
		return kubePod{}, kubeMissing("pods", k.name)
	}
	if err != nil {
		return kubePod{}, err
	}
	return found[0], nil
}

func (k *kubeRequest) getPod() (any, error) { return k.pod() }

func (k *kubeRequest) listPods() (any, error) {
	pods, err := kubePods(k.tx, "cluster=? AND ? IN ('',namespace)", k.cluster.ARN, k.namespace)
	if err != nil {
		return nil, err
	}
	return kubeList(k, "Pod", pods, func(p kubePod) kubeMeta { return p.Metadata }, func(p kubePod) string { return p.Status.Phase })
}

func (k *kubeRequest) deletePod() (any, error) {
	if err := k.deleteOptions(); err != nil {
		return nil, err
	}
	p, err := k.pod()
	if err != nil {
		return nil, err
	}
	k.stopped = []string{p.Metadata.UID}
	return p, exactlyOne(k.tx.Exec("DELETE FROM aws_eks_pods WHERE uid=?", p.Metadata.UID))
}

// podLog answers the output of a program that ended.
func (k *kubeRequest) podLog() (any, error) {
	for _, name := range []string{"follow", "previous"} {
		if on, err := strconv.ParseBool(k.query.Get(name)); k.query.Get(name) != "" && (err != nil || on) {
			return nil, kubeBad("The simulator does not support %s for a log.", name)
		}
	}
	limits := map[string]int{"tailLines": -1, "limitBytes": -1}
	for name := range limits {
		if text := k.query.Get(name); text != "" {
			n, err := strconv.Atoi(text)
			if err != nil || n < 0 || n == 0 && name == "limitBytes" {
				return nil, kubeBad("%s must be a positive number.", name)
			}
			limits[name] = n
		}
	}
	p, err := k.pod()
	if err != nil {
		return nil, err
	}
	container := p.Spec.Containers[0].Name
	if given := k.query.Get("container"); given != "" && given != container {
		return nil, kubeBad("container %s is not valid for pod %s", given, p.Metadata.Name)
	}
	switch p.Status.Phase {
	case "Pending":
		return nil, kubeBad("container %q in pod %q is waiting to start: ContainerCreating", container, p.Metadata.Name)
	case "Running":
		return nil, kubeRefuse(http.StatusServiceUnavailable, "ServiceUnavailable", "The simulator has the log of a container when its program has ended. Ask again then.")
	}
	var output []byte
	if err := k.tx.QueryRow("SELECT log FROM aws_eks_pods WHERE uid=?", p.Metadata.UID).Scan(&output); err != nil {
		return nil, err
	}
	if n := limits["tailLines"]; n >= 0 {
		lines := bytes.SplitAfter(output, []byte("\n"))
		if len(lines[len(lines)-1]) == 0 {
			lines = lines[:len(lines)-1]
		}
		output = bytes.Join(lines[max(0, len(lines)-n):], nil)
	}
	if n := limits["limitBytes"]; n >= 0 {
		output = output[:min(n, len(output))]
	}
	return kubeText(output), nil
}

// kubeLeaveProfile takes the Pods that have not ended off a Fargate profile that
// is being deleted. AWS deletes these Pods. Here a new Pod takes the place of
// each, for the worker to place. It has its own UID, so that kubeStop with the
// old one never ends its program.
func (q *request) kubeLeaveProfile(tx *sql.Tx, profile row) (stopped []string, err error) {
	pods, err := kubePods(tx, "cluster=? AND profile=? AND phase IN ('Pending','Running')", q.eksClusterARN(profile.Parent), profile.Name)
	if err != nil {
		return nil, err
	}
	for _, p := range pods {
		stopped = append(stopped, p.Metadata.UID)
		delete(p.Metadata.Labels, eksFargateLabel)
		p.Metadata.UID, p.Status = newID("uuid", ""), unplaced()
		document, err := kubeDocument(p)
		if err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_eks_pods SET uid=?, profile='', phase=?, document=? WHERE uid=?", p.Metadata.UID, p.Status.Phase, document, stopped[len(stopped)-1])); err != nil {
			return nil, err
		}
	}
	return stopped, nil
}

// kubeStop ends the program of these Pods if one of them has the interpreter or
// waits for it.
func (e *Engine) kubeStop(pods []string) {
	e.eksGuest.stop(func(g *containerGuest) bool { return slices.Contains(pods, g.arn) })
}

// RunEKSPods runs the Pods that a Fargate profile schedules, the oldest first and
// one at a time, until ctx ends. Their creation wakes it.
func (e *Engine) RunEKSPods(ctx context.Context) {
	if e == nil || e.cfg.ContainerPython == nil || len(e.bySigning["eks"]) == 0 {
		return
	}
	workWhenWoken(ctx, e.eksWake, "Amazon EKS could not run its next Pod", e.runEKSPod)
}

// runEKSPod runs the next Pod and reports whether there may be another.
func (e *Engine) runEKSPod(ctx context.Context) (bool, error) {
	pod, err := e.takeEKSPod(ctx)
	if err != nil || pod == nil {
		return false, err
	}
	if pod.profile == "" {
		return true, e.placeEKSPod(ctx, pod)
	}
	uid := pod.Metadata.UID
	var output string
	var end containerEnd
	if args, environment, refusal := pod.Spec.Containers[0].program(); refusal != nil {
		// The release of the simulator that accepted the Pod could run it.
		end = containerEnd{reason: refusal.Error(), final: true}
	} else {
		output, end = e.runContainer(ctx, &e.eksGuest, row{ARN: uid}, args, environment, func(ctx context.Context) error {
			_, err := e.changePod(ctx, uid, nil, func(_ *sql.Tx, p *kubePod, now string) error { p.start(now); return nil })
			return err
		})
	}
	if !end.began && !end.final {
		return ctx.Err() == nil, nil // It was deleted, or it waits again.
	}
	if len(output) >= pythonruntime.MaxLogBytes {
		end.note = fmt.Sprintf("The log has at most the first %d bytes of the output.", pythonruntime.MaxLogBytes)
	}
	// The end of a run is recorded even while the simulator is stopping.
	_, err = e.changePod(context.WithoutCancel(ctx), uid, []byte(output), func(_ *sql.Tx, p *kubePod, now string) error { p.finish(end, now); return nil })
	if errors.Is(err, errContainerWithdrawn) {
		err = nil // The Pod was deleted, or it left its profile.
	}
	return true, err
}

// takeEKSPod ends the run that a stop of the simulator interrupted, and returns
// a Pod to place or else the scheduled Pod that waited longest.
func (e *Engine) takeEKSPod(ctx context.Context) (*kubePod, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	lost, err := kubePods(tx, "phase='Running'")
	if err != nil {
		return nil, err
	}
	for _, p := range lost {
		// The worker comes here only between two runs.
		p.finish(containerEnd{began: true, reason: containerLost}, kubeTime(e.cfg.Now()))
		if err := p.save(tx, nil); err != nil {
			return nil, err
		}
	}
	waiting, err := kubePods(tx, "uid=(SELECT uid FROM aws_eks_pods WHERE phase='Pending' AND profile IS NOT NULL ORDER BY profile<>'', seq LIMIT 1)")
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil || len(waiting) == 0 {
		return nil, err
	}
	return &waiting[0], nil
}

// changePod changes a stored Pod and returns it. The worker alone changes the
// phase of a UID. A Pod that is no longer there answers errContainerWithdrawn.
func (e *Engine) changePod(ctx context.Context, uid string, output []byte, change func(tx *sql.Tx, p *kubePod, now string) error) (*kubePod, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	found, err := kubePods(tx, "uid=?", uid)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, errContainerWithdrawn
	}
	if err := change(tx, &found[0], kubeTime(e.cfg.Now())); err != nil {
		return nil, err
	}
	if err := found[0].save(tx, output); err != nil {
		return nil, err
	}
	return &found[0], tx.Commit()
}
