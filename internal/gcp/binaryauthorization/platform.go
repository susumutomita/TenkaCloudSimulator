package binaryauthorization

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// platformPolicy has checks for the Pods of a cluster of GKE.
type platformPolicy struct {
	Name        string     `json:"name,omitempty"`
	Description string     `json:"description,omitempty"`
	GKE         *gkePolicy `json:"gkePolicy,omitempty"`
	Etag        string     `json:"etag,omitempty"`
	UpdateTime  string     `json:"updateTime,omitempty"`
}

type gkePolicy struct {
	Exempt *imageAllowlist `json:"imageAllowlist,omitempty"`
	Sets   []checkSet      `json:"checkSets,omitempty"`
}

type imageAllowlist struct {
	Patterns []string `json:"allowPattern,omitempty"`
}

type checkSet struct {
	DisplayName string          `json:"displayName,omitempty"`
	Scope       *scope          `json:"scope,omitempty"`
	Exempt      *imageAllowlist `json:"imageAllowlist,omitempty"`
	Checks      []check         `json:"checks,omitempty"`
}

type scope struct {
	ServiceAccount string `json:"kubernetesServiceAccount,omitempty"`
	Namespace      string `json:"kubernetesNamespace,omitempty"`
}

// check has one of the kinds of checks. The other ones of the API need data of
// a registry that the simulator does not have, so the shape refuses them.
type check struct {
	DisplayName string          `json:"displayName,omitempty"`
	Exempt      *imageAllowlist `json:"imageAllowlist,omitempty"`
	AlwaysDeny  *bool           `json:"alwaysDeny,omitempty"`
	Signed      *signedCheck    `json:"simpleSigningAttestationCheck,omitempty"`
	Directory   *directoryCheck `json:"trustedDirectoryCheck,omitempty"`
}

type signedCheck struct {
	Projects       []string        `json:"containerAnalysisAttestationProjects,omitempty"`
	Authenticators []authenticator `json:"attestationAuthenticators,omitempty"`
}

type authenticator struct {
	DisplayName string `json:"displayName,omitempty"`
	Set         *struct {
		Keys []publicKey `json:"pkixPublicKeys,omitempty"`
	} `json:"pkixPublicKeySet,omitempty"`
}

type directoryCheck struct {
	Patterns []string `json:"trustedDirPatterns,omitempty"`
}

func (l *imageAllowlist) check(where string) error {
	if l == nil {
		return nil
	}
	if len(l.Patterns) == 0 || len(l.Patterns) > maxPatterns {
		return rest.Invalid("%s.imageAllowlist requires 1 to %d of allowPattern.", where, maxPatterns)
	}
	for i, pattern := range l.Patterns {
		if err := checkPattern(fmt.Sprintf("%s.imageAllowlist.allowPattern[%d]", where, i), pattern); err != nil {
			return err
		}
	}
	return nil
}

// exempts returns the first pattern that image matches.
func (l *imageAllowlist) exempts(image string) *allowlistResult {
	if l != nil {
		if i := slices.IndexFunc(l.Patterns, func(pattern string) bool { return matches(pattern, image) }); i >= 0 {
			return &allowlistResult{l.Patterns[i]}
		}
	}
	return nil
}

func (p *platformPolicy) check(config rest.Config) error {
	p.Name, p.Etag, p.UpdateTime = "", "", ""
	if p.GKE == nil {
		return rest.Invalid("A platform policy for gke requires a gkePolicy.")
	}
	if err := p.GKE.Exempt.check("gkePolicy"); err != nil {
		return err
	}
	texts, count, earlier := []string{p.Description}, 0, map[string]bool{}
	for i := range p.GKE.Sets {
		set, where := &p.GKE.Sets[i], fmt.Sprintf("gkePolicy.checkSets[%d]", i)
		if err := set.Scope.check(where, i == len(p.GKE.Sets)-1, earlier); err != nil {
			return err
		}
		if err := set.Exempt.check(where); err != nil {
			return err
		}
		texts = append(texts, set.DisplayName)
		// A set counts too, so that a policy cannot have any number of empty ones.
		if count += len(set.Checks) + 1; count > 2*maxChecks {
			return rest.Invalid("A platform policy has at most %d checks and check sets together in the simulator.", 2*maxChecks)
		}
		for j := range set.Checks {
			c, where := &set.Checks[j], fmt.Sprintf("%s.checks[%d]", where, j)
			texts = append(texts, c.DisplayName)
			if err := c.check(where, config); err != nil {
				return err
			}
		}
	}
	return checkText("A description or a display name", texts...)
}

// check enforces the documented order: the first set that matches a Pod is the
// most specific one, and the last set matches every Pod.
func (s *scope) check(where string, last bool, earlier map[string]bool) error {
	if s == nil {
		s = &scope{}
	}
	all := s.Namespace == "" && s.ServiceAccount == ""
	of, _, _ := strings.Cut(s.ServiceAccount, ":")
	switch {
	case s.Namespace != "" && s.ServiceAccount != "":
		return rest.Invalid("%s.scope can have a kubernetesNamespace or a kubernetesServiceAccount, not both.", where)
	case len(s.Namespace) > 253 || len(s.ServiceAccount) > 512 || s.Namespace != "" && !namespace.MatchString(s.Namespace) || s.ServiceAccount != "" && !serviceAccount.MatchString(s.ServiceAccount):
		return rest.Invalid("%s.scope is not the name of a namespace, or of a service account as namespace:name.", where)
	case all != last:
		return rest.Invalid("%s: the last check set, and only that one, must have no scope.", where)
	case earlier[s.Namespace] && s.Namespace != "" || earlier[s.ServiceAccount] && s.ServiceAccount != "" || earlier[of] && of != "":
		return rest.Invalid("%s never matches, because an earlier check set has the same scope or a wider one.", where)
	}
	earlier[s.Namespace+s.ServiceAccount] = true
	return nil
}

func (s *scope) matches(p pod) bool {
	return s == nil || (s.Namespace == "" || s.Namespace == p.Namespace) && (s.ServiceAccount == "" || s.ServiceAccount == p.Namespace+":"+p.Account)
}

func (c *check) check(where string, config rest.Config) error {
	kinds := 0
	for _, given := range []bool{c.AlwaysDeny != nil, c.Signed != nil, c.Directory != nil} {
		if given {
			kinds++
		}
	}
	if kinds != 1 {
		return rest.Invalid("%s requires one of alwaysDeny, simpleSigningAttestationCheck and trustedDirectoryCheck.", where)
	}
	if err := c.Exempt.check(where); err != nil {
		return err
	}
	switch {
	case c.AlwaysDeny != nil:
		if !*c.AlwaysDeny {
			return rest.Invalid("%s.alwaysDeny cannot be false. Remove the check instead.", where)
		}
	case c.Directory != nil:
		if len(c.Directory.Patterns) == 0 || len(c.Directory.Patterns) > maxPatterns {
			return rest.Invalid("%s.trustedDirectoryCheck requires 1 to %d of trustedDirPatterns.", where, maxPatterns)
		}
		for i, pattern := range c.Directory.Patterns {
			if len(pattern) > maxURI || !directory.MatchString(pattern) {
				return rest.Invalid("%s.trustedDirectoryCheck.trustedDirPatterns[%d] must be a registry with a path, such as gcr.io/my-project. It can begin with *- or *. and end with * or ** after the registry.", where, i)
			}
		}
	default:
		if len(c.Signed.Projects) > maxProjects {
			return rest.Invalid("%s has at most %d projects.", where, maxProjects)
		}
		for _, project := range c.Signed.Projects {
			if project != "projects/"+config.Project {
				return rest.Invalid("%s: the simulator has attestations only in projects/%s.", where, config.Project)
			}
		}
		_, err := c.Signed.ring(where + ".simpleSigningAttestationCheck")
		return err
	}
	return nil
}

// ring checks the keys and sorts them by their IDs.
func (s *signedCheck) ring(where string) (keyring, error) {
	ring, count := keyring{}, 0
	for i, a := range s.Authenticators {
		where := fmt.Sprintf("%s.attestationAuthenticators[%d]", where, i)
		if err := checkText("The display name of an authenticator", a.DisplayName); err != nil {
			return nil, err
		}
		if a.Set == nil || len(a.Set.Keys) == 0 {
			return nil, rest.Invalid("%s requires pkixPublicKeys in a pkixPublicKeySet.", where)
		}
		if count += len(a.Set.Keys); count > maxKeys {
			return nil, rest.Invalid("A check has at most %d public keys in the simulator.", maxKeys)
		}
		for j := range a.Set.Keys {
			key := &a.Set.Keys[j]
			where := fmt.Sprintf("%s.pkixPublicKeySet.pkixPublicKeys[%d]", where, j)
			v, id, err := key.parse(where)
			if err != nil {
				return nil, err
			}
			if key.KeyID == "" {
				key.KeyID = id
			} else if err := checkKeyID(where+".keyId", key.KeyID); err != nil {
				return nil, err
			}
			ring[key.KeyID] = append(ring[key.KeyID], v)
		}
	}
	if count == 0 {
		return nil, rest.Invalid("%s requires attestationAuthenticators.", where)
	}
	return ring, nil
}

// directory is the documented form of a pattern of trusted directories.
var directory = regexp.MustCompile(`^(\*[.-])?[a-z0-9]+(-[a-z0-9]+)*(\.[a-z0-9]+(-[a-z0-9]+)*)+(:[0-9]+)?(/[A-Za-z0-9._-]+)*(/|/[A-Za-z0-9._-]*\*\*?)?$`)

// contains says whether image is directly in a directory that pattern matches.
func contains(pattern, image string) bool {
	image, _, _ = strings.Cut(image, "@")
	place := image[:max(strings.LastIndex(image, "/"), 0)]
	pattern = strings.TrimSuffix(pattern, "/")
	if registry, open := strings.CutPrefix(pattern, "*"); open {
		// The star stands for the beginning of the name of the registry only.
		registry, rest, _ := strings.Cut(registry, "/")
		of, path, _ := strings.Cut(place, "/")
		if len(of) <= len(registry) || !strings.HasSuffix(of, registry) {
			return false
		}
		pattern, place = rest, path
	}
	return matches(pattern, place)
}

func (e *Engine) shownPlatformPolicy(r record) (*platformPolicy, error) {
	p := &platformPolicy{}
	err := json.Unmarshal([]byte(r.spec), p)
	p.Name, p.Etag = e.name(platformPolicies, r.id), r.etag()
	_, p.UpdateTime = r.times()
	return p, err
}

func (e *Engine) createPlatformPolicy(q *rest.Request) (any, error) {
	id, p := q.Query.Get("policyId"), &platformPolicy{}
	if !isID(id) {
		return nil, rest.Invalid("The query parameter policyId is required. It has at most 100 letters, digits, dashes, underscores and dots.")
	}
	return e.savePlatformPolicy(q, id, p, nil)
}

func (e *Engine) replacePlatformPolicy(q *rest.Request) (any, error) {
	old, err := e.read(q.Context, e.db, platformPolicies, q.IDs[1])
	if err != nil {
		return nil, err
	}
	return e.savePlatformPolicy(q, old.id, &platformPolicy{}, &old)
}

func (e *Engine) savePlatformPolicy(q *rest.Request, id string, p *platformPolicy, old *record) (any, error) {
	if err := decode(q, "platformPolicy", p); err != nil {
		return nil, err
	}
	if err := e.named(platformPolicies, id, p.Name); err != nil {
		return nil, err
	}
	if old != nil {
		if err := old.current(p.Etag); err != nil {
			return nil, err
		}
	}
	if err := p.check(e.config); err != nil {
		return nil, err
	}
	r := record{id: id}
	if err := e.save(q, platformPolicies, &r, p, old, nil); err != nil {
		return nil, err
	}
	return e.shownPlatformPolicy(r)
}

func (e *Engine) getPlatformPolicy(q *rest.Request) (any, error) {
	r, err := e.read(q.Context, e.db, platformPolicies, q.IDs[1])
	if err != nil {
		return nil, err
	}
	return e.shownPlatformPolicy(r)
}

func (e *Engine) listPlatformPolicies(q *rest.Request) (any, error) {
	all, err := e.all(q.Context, platformPolicies)
	if err != nil {
		return nil, err
	}
	return page(q, "platformPolicies", all, e.shownPlatformPolicy)
}
