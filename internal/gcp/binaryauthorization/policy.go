package binaryauthorization

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// enum is the name of an enum value, empty for the unspecified one.
type enum[N interface{ names() []string }] string

func (e *enum[N]) UnmarshalJSON(raw []byte) error {
	var of N
	names := of.names()
	name, err := rest.Enum(raw, "This enum value", names)
	if name == names[0] {
		name = ""
	}
	*e = enum[N](name)
	return err
}

type (
	systemModes      struct{}
	evaluationModes  struct{}
	enforcementModes struct{}
)

func (systemModes) names() []string {
	return []string{"GLOBAL_POLICY_EVALUATION_MODE_UNSPECIFIED", "ENABLE", "DISABLE"}
}
func (evaluationModes) names() []string {
	return []string{"EVALUATION_MODE_UNSPECIFIED", "ALWAYS_ALLOW", "REQUIRE_ATTESTATION", "ALWAYS_DENY"}
}
func (enforcementModes) names() []string {
	return []string{"ENFORCEMENT_MODE_UNSPECIFIED", "ENFORCED_BLOCK_AND_AUDIT_LOG", "DRYRUN_AUDIT_LOG_ONLY"}
}

// policy is the one of the project.
type policy struct {
	Name            string            `json:"name,omitempty"`
	Description     string            `json:"description,omitempty"`
	System          enum[systemModes] `json:"globalPolicyEvaluationMode,omitempty"`
	Exempt          []namePattern     `json:"admissionWhitelistPatterns,omitempty"`
	Clusters        admissionRules    `json:"clusterAdmissionRules,omitempty"`
	Namespaces      admissionRules    `json:"kubernetesNamespaceAdmissionRules,omitempty"`
	ServiceAccounts admissionRules    `json:"kubernetesServiceAccountAdmissionRules,omitempty"`
	Identities      admissionRules    `json:"istioServiceIdentityAdmissionRules,omitempty"`
	Default         *admissionRule    `json:"defaultAdmissionRule,omitempty"`
	Etag            string            `json:"etag,omitempty"`
	UpdateTime      string            `json:"updateTime,omitempty"`
}

type namePattern struct {
	NamePattern string `json:"namePattern"`
}

type admissionRule struct {
	Evaluation  enum[evaluationModes]  `json:"evaluationMode,omitempty"`
	Attestors   []string               `json:"requireAttestationsBy,omitempty"`
	Enforcement enum[enforcementModes] `json:"enforcementMode,omitempty"`
}

// admissionRules has the rules by a cluster, a namespace or an identity. It
// reads them itself, because the shared decoder does not look into a map.
type admissionRules map[string]*admissionRule

func (r *admissionRules) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	open, err := d.Token()
	if err == nil && open == nil {
		return nil // null
	}
	if err != nil || open != json.Delim('{') {
		return jsonwire.Refusal("Admission rules must be an object of rules.")
	}
	shape := jsonwire.ShapeOf(reflect.TypeFor[admissionRule]())
	*r = admissionRules{}
	for d.More() {
		if len(*r) == maxRules {
			return jsonwire.Refusal(fmt.Sprintf("A policy has at most %d admission rules in the simulator.", maxRules))
		}
		// The syntax is correct: the decoder checked it before this call.
		key, _ := d.Token()
		name, _ := key.(string)
		var given json.RawMessage
		if err := d.Decode(&given); err != nil {
			return err
		}
		if _, twice := (*r)[name]; twice {
			return jsonwire.Refusal("Two admission rules have the same name.")
		}
		rule := &admissionRule{}
		if err := shape.Decode(given, fmt.Sprintf("admission rule %.100q", name), notServed, rule); err != nil {
			return err
		}
		(*r)[name] = rule
	}
	return nil
}

// The documented forms of what a rule can be for.
var (
	cluster        = regexp.MustCompile(`^[a-z]+(?:-[a-z0-9]+)*\.[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	namespace      = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	serviceAccount = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?:[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	identity       = regexp.MustCompile(`^(spiffe://)?[a-z0-9.-]+/ns/[a-z0-9.-]+/sa/[a-z0-9.-]+$`)
)

// pattern has at most one or two stars at its end, and those not in the registry.
var pattern = regexp.MustCompile(`^[A-Za-z0-9._:@/-]+$`)

func checkPattern(where, text string) error {
	if len(text) <= maxURI {
		plain := strings.TrimSuffix(strings.TrimSuffix(text, "*"), "*")
		if pattern.MatchString(plain) && (plain == text || strings.Contains(plain, "/")) {
			return nil
		}
	}
	return rest.Invalid("%s must be the path of an image, such as gcr.io/my-project/my-image. Only its end can be * or **, after the registry.", where)
}

// matches says whether image is exempt. As documented, a star at the end stands
// for the rest of a name, two for the rest of a path.
func matches(pattern, image string) bool {
	plain, star := strings.CutSuffix(pattern, "*")
	if !star {
		return pattern == image
	}
	path, stars := strings.CutSuffix(plain, "*")
	after, found := strings.CutPrefix(image, path)
	return found && (stars || !strings.Contains(after, "/"))
}

// check returns the IDs of the attestors that p names.
func (p *policy) check(config rest.Config) (map[string]bool, error) {
	if err := checkText("The description", p.Description); err != nil {
		return nil, err
	}
	if len(p.Exempt) > maxPatterns {
		return nil, rest.Invalid("admissionWhitelistPatterns has at most %d patterns in the simulator.", maxPatterns)
	}
	for i, exempt := range p.Exempt {
		if err := checkPattern(fmt.Sprintf("admissionWhitelistPatterns[%d].namePattern", i), exempt.NamePattern); err != nil {
			return nil, err
		}
	}
	ids, references, maps := map[string]bool{}, 0, 0
	rule := func(where string, r *admissionRule) error {
		if r == nil || r.Evaluation == "" || r.Enforcement == "" {
			return rest.Invalid("%s requires an evaluationMode and an enforcementMode.", where)
		}
		if (r.Evaluation == "REQUIRE_ATTESTATION") != (len(r.Attestors) > 0) {
			return rest.Invalid("%s must have requireAttestationsBy with the evaluationMode REQUIRE_ATTESTATION, and only then.", where)
		}
		if references += len(r.Attestors); references > maxReferences {
			return rest.Invalid("A policy names at most %d attestors.", maxReferences)
		}
		for _, name := range r.Attestors {
			id, ours := config.Name("attestors", name)
			if !ours || !isID(id) {
				return rest.Invalid("%s: an attestor in requireAttestationsBy must be one of this project, projects/%s/attestors/ID.", where, config.Project)
			}
			ids[id] = true
		}
		return nil
	}
	for _, kind := range []struct {
		member string
		rules  admissionRules
		form   *regexp.Regexp
	}{{"clusterAdmissionRules", p.Clusters, cluster}, {"kubernetesNamespaceAdmissionRules", p.Namespaces, namespace},
		{"kubernetesServiceAccountAdmissionRules", p.ServiceAccounts, serviceAccount}, {"istioServiceIdentityAdmissionRules", p.Identities, identity}} {
		if len(kind.rules) > 0 {
			maps++
		}
		for name, r := range kind.rules {
			if len(name) > 512 || !kind.form.MatchString(name) {
				return nil, rest.Invalid("%s: %.100q does not have the form of a name for these rules.", kind.member, name)
			}
			if err := rule(kind.member+"."+name, r); err != nil {
				return nil, err
			}
		}
	}
	if maps > 1 {
		return nil, rest.Invalid("A policy can have only one of clusterAdmissionRules, kubernetesNamespaceAdmissionRules, kubernetesServiceAccountAdmissionRules and istioServiceIdentityAdmissionRules.")
	}
	return ids, rule("defaultAdmissionRule", p.Default)
}

// defaultPolicy is the documented one of a project without a policy.
func (e *Engine) defaultPolicy() *policy {
	return &policy{Name: e.name(projectPolicies, ""), System: "ENABLE", Default: &admissionRule{Evaluation: "ALWAYS_ALLOW", Enforcement: "ENFORCED_BLOCK_AND_AUDIT_LOG"}}
}

func (e *Engine) shownPolicy(r record) (*policy, error) {
	p := &policy{}
	err := json.Unmarshal([]byte(r.spec), p)
	p.Name, p.Etag = e.name(projectPolicies, ""), r.etag()
	_, p.UpdateTime = r.times()
	return p, err
}

func (e *Engine) getPolicy(q *rest.Request) (any, error) {
	r, err := e.read(q.Context, e.db, projectPolicies, "")
	if missing(err) {
		return e.defaultPolicy(), nil
	}
	if err != nil {
		return nil, err
	}
	return e.shownPolicy(r)
}

func missing(err error) bool {
	var refusal *rest.Error
	return errors.As(err, &refusal) && refusal.Code == 404
}

func (e *Engine) updatePolicy(q *rest.Request) (any, error) {
	p := &policy{}
	if err := decode(q, "policy", p); err != nil {
		return nil, err
	}
	if err := e.named(projectPolicies, "", p.Name); err != nil {
		return nil, err
	}
	ids, err := p.check(e.config)
	if err != nil {
		return nil, err
	}
	var old *record
	stored, err := e.read(q.Context, e.db, projectPolicies, "")
	if err == nil {
		old = &stored
	} else if !missing(err) {
		return nil, err
	}
	if err := stored.current(p.Etag); err != nil {
		return nil, err
	}
	p.Name, p.Etag, p.UpdateTime = "", "", ""
	r := record{}
	err = e.save(q, projectPolicies, &r, p, old, func(tx *sql.Tx) error {
		for id := range ids {
			if _, err := e.read(q.Context, tx, attestors, id); err != nil {
				if missing(err) {
					return rest.Invalid("The policy names the attestor %s, which does not exist.", id)
				}
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return e.shownPolicy(r)
}
