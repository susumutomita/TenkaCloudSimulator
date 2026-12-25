package binaryauthorization

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The verdicts of an image, a Pod and a request.
const (
	conformant    = "CONFORMANT"
	nonConformant = "NON_CONFORMANT"
)

type evaluation struct {
	Verdict string `json:"verdict"`
	Results []pod  `json:"results"`
}

// pod is a Pod of the request and its result.
type pod struct {
	Name      string        `json:"podName,omitempty"`
	Namespace string        `json:"kubernetesNamespace"`
	Account   string        `json:"kubernetesServiceAccount"`
	Verdict   string        `json:"verdict"`
	Images    []imageResult `json:"imageResults"`
}

type imageResult struct {
	URI         string           `json:"imageUri"`
	Verdict     string           `json:"verdict"`
	Allowlist   *allowlistResult `json:"allowlistResult,omitempty"`
	Set         *checkSetResult  `json:"checkSetResult,omitempty"`
	Explanation string           `json:"explanation,omitempty"`
}

type allowlistResult struct {
	Pattern string `json:"matchedPattern"`
}

type checkSetResult struct {
	Index       int64            `json:"index,omitempty,string"`
	DisplayName string           `json:"displayName,omitempty"`
	Scope       scope            `json:"scope"`
	Allowlist   *allowlistResult `json:"allowlistResult,omitempty"`
	Checks      *checkResults    `json:"checkResults,omitempty"`
	Explanation string           `json:"explanation,omitempty"`
}

type checkResults struct {
	Results []checkResult `json:"results"`
}

type checkResult struct {
	Index       int64            `json:"index,omitempty,string"`
	DisplayName string           `json:"displayName,omitempty"`
	Type        string           `json:"type"`
	Allowlist   *allowlistResult `json:"allowlistResult,omitempty"`
	Evaluation  *checkVerdict    `json:"evaluationResult,omitempty"`
	Explanation string           `json:"explanation,omitempty"`
}

type checkVerdict struct {
	Verdict string `json:"verdict"`
}

// evaluate says whether the images of a Kubernetes resource conform to a
// platform policy, and why.
func (e *Engine) evaluate(q *rest.Request) (any, error) {
	var given struct {
		Resource json.RawMessage `json:"resource"`
	}
	if err := q.Decode("request", notServed, &given); err != nil {
		return nil, err
	}
	r, err := e.read(q.Context, e.db, platformPolicies, q.IDs[1])
	if err != nil {
		return nil, err
	}
	p, err := e.shownPlatformPolicy(r)
	if err != nil {
		return nil, err
	}
	reply := &evaluation{Verdict: conformant}
	if reply.Results, err = podsOf(given.Resource); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(q.Context, maxEvaluation)
	defer cancel()
	j := judge{e: e, work: &work{Context: ctx}, attestations: map[string][]*attestation{}, rings: map[*signedCheck]keyring{}}
	for i := range reply.Results {
		one := &reply.Results[i]
		one.Verdict = conformant
		for k := range one.Images {
			if err := j.image(p.GKE, *one, &one.Images[k]); err != nil {
				return nil, err
			}
			if one.Images[k].Verdict == nonConformant {
				one.Verdict, reply.Verdict = nonConformant, nonConformant
			}
		}
	}
	return reply, nil
}

// resultBytes is about the size of a result without the texts of the policy.
const resultBytes = 500

func (r *allowlistResult) pattern() string {
	if r == nil {
		return ""
	}
	return r.Pattern
}

// judge evaluates the images of one request. It reads attestations and keys once.
type judge struct {
	*work
	e            *Engine
	attestations map[string][]*attestation // by the digest of the image
	rings        map[*signedCheck]keyring
}

func (j *judge) image(p *gkePolicy, of pod, r *imageResult) error {
	r.Verdict = conformant
	if err := j.spend(0, resultBytes+maxURI); err != nil {
		return err
	}
	if r.Allowlist = p.Exempt.exempts(r.URI); r.Allowlist != nil {
		r.Explanation = "The image is exempt from the policy."
		return nil
	}
	i := slices.IndexFunc(p.Sets, func(s checkSet) bool { return s.Scope.matches(of) })
	if i < 0 { // only without check sets: the last one matches every Pod
		r.Explanation = "The policy has no check sets, so it allows every image."
		return nil
	}
	set := &p.Sets[i]
	r.Set = &checkSetResult{Index: int64(i), DisplayName: set.DisplayName}
	if set.Scope != nil {
		r.Set.Scope = *set.Scope
	}
	if r.Set.Allowlist = set.Exempt.exempts(r.URI); r.Set.Allowlist != nil {
		r.Set.Explanation = "The image is exempt from the check set."
		return nil
	}
	if len(set.Checks) == 0 {
		r.Set.Explanation = "The check set has no checks, so it allows every image."
		return nil
	}
	r.Set.Checks = &checkResults{}
	for k := range set.Checks {
		c := &set.Checks[k]
		result, err := j.check(c, r.URI)
		if err == nil {
			err = j.spend(0, resultBytes+len(c.DisplayName)+len(result.Allowlist.pattern()))
		}
		if err != nil {
			return err
		}
		result.Index, result.DisplayName = int64(k), c.DisplayName
		if result.Evaluation != nil && result.Evaluation.Verdict == nonConformant {
			r.Verdict = nonConformant
		}
		r.Set.Checks.Results = append(r.Set.Checks.Results, result)
	}
	return nil
}

func (j *judge) check(c *check, image string) (checkResult, error) {
	r := checkResult{Type: "AlwaysDenyCheck"}
	if c.Directory != nil {
		r.Type = "TrustedDirectoryCheck"
	} else if c.Signed != nil {
		r.Type = "SimpleSigningAttestationCheck"
	}
	if r.Allowlist = c.Exempt.exempts(image); r.Allowlist != nil {
		r.Explanation = "The image is exempt from the check."
		return r, nil
	}
	passes := false
	switch {
	case c.Directory != nil:
		// The two texts are those of the guide of Google.
		if passes = slices.ContainsFunc(c.Directory.Patterns, func(pattern string) bool { return contains(pattern, image) }); passes {
			r.Explanation = "Image is in a trusted directory"
		} else {
			r.Explanation = "Image isn't in a trusted directory"
		}
	case c.Signed != nil:
		reason, err := j.signed(c.Signed, image)
		if err != nil {
			return r, err
		}
		if passes = reason == ""; passes {
			reason = "The image has a valid attestation."
		}
		r.Explanation = reason
	default:
		r.Explanation = "The check denies every image."
	}
	r.Evaluation = &checkVerdict{nonConformant}
	if passes {
		r.Evaluation.Verdict = conformant
	}
	return r, nil
}

// signed says why no attestation shows that a key of the check signed image.
func (j *judge) signed(c *signedCheck, image string) (string, error) {
	digest := digestOf(image)
	if digest == "" {
		return "The image has no sha256 digest, so no attestation can be for it.", nil
	}
	all, known := j.attestations[digest]
	if !known {
		var err error
		if all, err = j.e.attestationsOf(j.Context, j.work, digest); err != nil {
			return "", err
		}
		j.attestations[digest] = all
	}
	ring := j.rings[c]
	if ring == nil {
		var err error
		if ring, err = c.ring("The stored check"); err != nil {
			return "", err
		}
		j.rings[c] = ring
	}
	last := ""
	for _, a := range all {
		reason, err := j.refuses(a, digest, ring)
		if reason == "" || err != nil {
			return "", err
		}
		last = reason
	}
	if last == "" {
		return "The image has no attestation.", nil
	}
	return fmt.Sprintf("None of the %d attestations of the image is valid. The last one: %s", len(all), last), nil
}

// image is the form of the name of an image, with a registry, a tag and a digest or not.
var image = regexp.MustCompile(`^([A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*(:[0-9]+)?/)?[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[0-9a-f]{64})?$`)

// podsOf returns the Pods of a Kubernetes resource: a Pod, a list of resources,
// or a workload with a template of a Pod. Members are found by their exact
// names, as Kubernetes does: encoding/json into a struct would also take
// "Containers", and with it another image than the one that runs.
func podsOf(raw json.RawMessage) ([]pod, error) {
	var resource any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &resource); err != nil {
			return nil, err
		}
	}
	pods, images := []pod{}, 0
	var add func(resource any, kind string, inList bool) error
	add = func(resource any, kind string, inList bool) error {
		if text(resource, "kind") != "" {
			kind = text(resource, "kind")
		}
		path := []string{"spec", "template", "spec"}
		switch kind {
		case "Pod":
			path = []string{"spec"}
		case "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Job", "ReplicationController":
		case "CronJob":
			path = []string{"spec", "jobTemplate", "spec", "template", "spec"}
		case "List", "PodList":
			items, ok := member(resource, "items").([]any)
			if inList || !ok {
				return rest.Invalid("resource: a list requires items, and none of them can be a list.")
			}
			if len(items) > maxPods {
				return rest.Invalid("resource: the simulator evaluates at most %d Pods in one request.", maxPods)
			}
			for _, item := range items {
				if err := add(item, map[string]string{"PodList": "Pod"}[kind], true); err != nil {
					return err
				}
			}
			return nil
		default:
			return rest.Invalid("resource must be a Kubernetes Pod, a workload with a template of a Pod, or a list of them, with its kind.")
		}
		spec := member(resource, path...)
		p := pod{Name: text(resource, "metadata", "name"), Namespace: text(resource, "metadata", "namespace"), Account: text(spec, "serviceAccountName"), Images: []imageResult{}}
		if p.Namespace == "" {
			p.Namespace = "default" // as Kubernetes does
		}
		if p.Account == "" {
			p.Account = "default"
		}
		for _, name := range []any{member(resource, "metadata", "name"), member(resource, "metadata", "namespace"), member(spec, "serviceAccountName")} {
			if text, ok := name.(string); name != nil && (!ok || len(text) > 253) {
				return rest.Invalid("resource: a name of Kubernetes must be a text of at most 253 characters.")
			}
		}
		for _, list := range []string{"initContainers", "containers", "ephemeralContainers"} {
			containers, ok := member(spec, list).([]any)
			if !ok && (member(spec, list) != nil || list == "containers") || ok && len(containers) == 0 && list == "containers" {
				return rest.Invalid("resource: the %s of a Pod must be a list of containers.", list)
			}
			for _, container := range containers {
				uri := text(container, "image")
				if len(uri) > maxURI || !image.MatchString(uri) {
					return rest.Invalid("resource: each container requires an image such as gcr.io/my-project/my-image@sha256:…")
				}
				if slices.ContainsFunc(p.Images, func(r imageResult) bool { return r.URI == uri }) {
					continue
				}
				if images++; images > maxImages {
					return rest.Invalid("resource: the simulator evaluates at most %d images in one request.", maxImages)
				}
				p.Images = append(p.Images, imageResult{URI: uri})
			}
		}
		pods = append(pods, p)
		return nil
	}
	return pods, add(resource, "", false)
}

// member returns what is at a path in a JSON value, nil when nothing is.
func member(value any, path ...string) any {
	for _, name := range path {
		object, _ := value.(map[string]any)
		value = object[name]
	}
	return value
}

func text(value any, path ...string) string {
	text, _ := member(value, path...).(string)
	return text
}
