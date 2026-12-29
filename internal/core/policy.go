package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// Identity policies are simulator state, not connection authentication.
// The caller chooses a principal explicitly; this is not a multi-tenant security boundary.
const Administrator = "simulator-admin"

type StringList []string

func (s *StringList) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*s = []string{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return err
	}
	*s = many
	return nil
}

type Statement struct {
	Sid       string           `json:"Sid,omitempty"`
	Effect    string           `json:"Effect"`
	Action    StringList       `json:"Action"`
	Resource  StringList       `json:"Resource"`
	Condition PolicyConditions `json:"Condition,omitempty"`
}
type Statements []Statement

func (s *Statements) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '{' {
		var one Statement
		if err := strictJSON(data, &one); err != nil {
			return err
		}
		*s = []Statement{one}
		return nil
	}
	var many []Statement
	if err := strictJSON(data, &many); err != nil {
		return err
	}
	*s = many
	return nil
}

type Policy struct {
	Version   string     `json:"Version"`
	Statement Statements `json:"Statement"`
	// Boundary holds the statements of the permissions boundary of a role. A
	// provider writes it into the combined policy that it saves for the role; no
	// document of a user can contain it. An action is allowed only if both allow it.
	Boundary Statements `json:"Boundary,omitempty"`
}

func strictJSON(data []byte, target any) error {
	if err := rejectPolicyDuplicateKeys(data); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

// ParsePolicy reads the document of a user.
func ParsePolicy(data []byte) (Policy, error) {
	var document struct {
		Version   string
		Statement Statements
	}
	if err := strictJSON(data, &document); err != nil {
		return Policy{}, fmt.Errorf("unsupported or invalid policy: %w", err)
	}
	return Policy{Version: document.Version, Statement: document.Statement}.checked()
}

// ParseRolePolicy reads the combined policy that a provider saved for a role.
func ParseRolePolicy(data []byte) (Policy, error) {
	var p Policy
	if err := strictJSON(data, &p); err != nil {
		return p, fmt.Errorf("unsupported or invalid policy: %w", err)
	}
	return p.checked()
}

func (p Policy) checked() (Policy, error) {
	// A role without policies still has its boundary, which can deny what a resource
	// policy allows.
	if p.Version != "2012-10-17" || len(p.Statement) == 0 && p.Boundary == nil || len(p.Statement) > 100 || len(p.Boundary) > 100 || p.Boundary != nil && len(p.Boundary) == 0 {
		return p, fmt.Errorf("use Version 2012-10-17 and 1–100 identity-policy statements")
	}
	for _, s := range slices.Concat(p.Statement, p.Boundary) {
		if s.Effect != "Allow" && s.Effect != "Deny" {
			return p, fmt.Errorf("Effect must be Allow or Deny")
		}
		for _, resource := range s.Resource {
			if !supportedPolicyVariables(resource) {
				return p, fmt.Errorf("unsupported resource policy variable")
			}
		}
		for _, action := range s.Action {
			if strings.Contains(action, "${") {
				return p, fmt.Errorf("policy variables are unsupported in Action")
			}
		}
		if err := s.Condition.validate(); err != nil {
			return p, err
		}
		for _, list := range []StringList{s.Action, s.Resource} {
			if len(list) == 0 || len(list) > 100 {
				return p, fmt.Errorf("Action and Resource require 1–100 values")
			}
			for _, v := range list {
				if len(v) == 0 || len(v) > 1024 {
					return p, fmt.Errorf("policy patterns must be 1–1024 bytes")
				}
			}
		}
	}
	return p, nil
}
func wildcard(pattern, value string) bool {
	quoted := regexp.QuoteMeta(pattern)
	quoted = strings.ReplaceAll(quoted, `\*`, ".*")
	quoted = strings.ReplaceAll(quoted, `\?`, ".")
	return regexp.MustCompile("(?s)^" + quoted + "$").MatchString(value)
}
func Evaluate(policy Policy, action, resource string) string {
	return EvaluateWithContext(policy, action, resource, nil)
}

// EvaluateWithContext accepts only provider-derived context, never request-supplied
// tags or a caller-selected user ID. Missing context does not satisfy conditions.
//
// nil means the provider has not implemented trusted context, so no condition or
// variable can be evaluated. Every other context is complete: a key that is not
// in it is absent from the request.
func EvaluateWithContext(policy Policy, action, resource string, values PolicyContext) string {
	return evaluate(policy, action, resource, values, func(string) bool { return values != nil })
}

// EvaluateKnown is for a provider that knows some keys of a request: those in
// values, and those in absent, which the request does not have. A name in absent
// that ends with a slash, such as aws:ResourceTag/, stands for every key that
// begins with it and is not in values. Any other key is unknown.
func EvaluateKnown(policy Policy, action, resource string, values PolicyContext, absent ...string) string {
	return evaluate(policy, action, resource, values, func(key string) bool {
		_, found := contextValue(values, key)
		return found || slices.ContainsFunc(absent, func(name string) bool {
			return strings.EqualFold(name, key) || strings.HasSuffix(name, "/") && len(key) > len(name) && strings.EqualFold(name, key[:len(name)])
		})
	})
}

// BoundaryDeny is the decision for an action that the permissions boundary of a
// role neither allows nor denies. Only a resource policy that names everyone can
// still allow it; one that names the role cannot, unlike after implicitDeny.
// https://docs.aws.amazon.com/IAM/latest/UserGuide/access_policies_boundaries.html
const BoundaryDeny = "boundaryDeny"

// evaluate decides each statement by itself. One whose action, resource or known
// condition keys do not fit does not apply, whatever else it contains. If it may
// apply but an unknown key or an unsupported part decides that, an Allow grants
// nothing and a Deny is an explicit deny. So an allowed request is allowed for
// every value of what is unknown. The caller may combine implicitDeny with a grant
// from elsewhere, such as a resource policy. An explicit deny stops every grant.
func evaluate(policy Policy, action, resource string, values PolicyContext, known func(string) bool) string {
	decision := decide(policy.Statement, action, resource, values, known)
	if policy.Boundary == nil || decision == "explicitDeny" {
		return decision
	}
	switch decide(policy.Boundary, action, resource, values, known) {
	case "allowed":
		return decision
	case "explicitDeny":
		return "explicitDeny"
	}
	return BoundaryDeny
}

// About keeps the statements that can apply to one action. It is for a caller that
// asks about that action and many resources: the decisions are the same.
func (p Policy) About(action string) Policy {
	keep := func(statements Statements) Statements {
		kept := Statements{}
		for _, s := range statements {
			if patterns := actionFit(s.Action, action); patterns.does {
				s.Action = StringList{action}
				kept = append(kept, s)
			} else if patterns.may {
				kept = append(kept, s)
			}
		}
		return kept
	}
	about := Policy{Version: p.Version, Statement: keep(p.Statement)}
	if p.Boundary != nil {
		about.Boundary = keep(p.Boundary)
	}
	return about
}

func actionFit(patterns StringList, action string) (f fit) {
	for _, a := range patterns {
		pattern := policyVariable.ReplaceAllLiteralString(a, "*")
		f.add(wildcard(strings.ToLower(pattern), strings.ToLower(action)), pattern == a)
	}
	return f
}

func decide(statements Statements, action, resource string, values PolicyContext, known func(string) bool) string {
	allowed := false
	for _, s := range statements {
		met, sure := s.Condition.evaluate(values, known)
		actions, resources := actionFit(s.Action, action), fit{}
		for _, r := range s.Resource {
			evaluated := !strings.Contains(r, "${") || supportedPolicyVariables(r) && known("aws:userid")
			if !evaluated {
				r = policyVariable.ReplaceAllLiteralString(r, "*")
			}
			resources.add(policyValueMatch(r, resource, values, true), evaluated)
		}
		if !met || !actions.may || !resources.may {
			continue
		}
		if s.Effect == "Deny" {
			return "explicitDeny"
		}
		if s.Effect == "Allow" && sure && actions.does && resources.does {
			allowed = true
		}
	}
	if allowed {
		return "allowed"
	}
	return "implicitDeny"
}

// fit is what a list of patterns says about one name: one of them may cover it,
// or one of them does.
type fit struct{ may, does bool }

func (f *fit) add(match, evaluated bool) {
	f.may = f.may || match
	f.does = f.does || match && evaluated
}

// policyVariable matches a policy variable, also one that is not closed.
var policyVariable = regexp.MustCompile(`\$\{[^}]*\}?`)

type Identities struct{ store *Store }

func NewIdentities(store *Store) *Identities { return &Identities{store: store} }
func (i *Identities) Set(name string, p Policy) error {
	return i.save(name, p, false)
}

// Create never replaces an existing identity, including a concurrent creator.
func (i *Identities) Create(name string, p Policy) error {
	return i.save(name, p, true)
}

func (i *Identities) save(name string, p Policy, createOnly bool) error {
	if name == Administrator {
		return fmt.Errorf("the simulator administrator is reserved")
	}
	tx, err := i.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err = tx.QueryRow("SELECT count(*) FROM identity_policies").Scan(&n); err != nil {
		return err
	}
	if n >= 1000 {
		var exists int
		if err = tx.QueryRow("SELECT 1 FROM identity_policies WHERE name=?", name).Scan(&exists); err == sql.ErrNoRows {
			return Fail("ServiceUnavailable", "Simulator principal limit reached.")
		} else if err != nil {
			return err
		}
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	query := "INSERT INTO identity_policies(name,document) VALUES(?,?) ON CONFLICT(name) DO UPDATE SET document=excluded.document"
	if createOnly {
		query = "INSERT INTO identity_policies(name,document) VALUES(?,?) ON CONFLICT(name) DO NOTHING"
	}
	result, err := tx.Exec(query, name, string(data))
	if err != nil {
		return err
	}
	if createOnly {
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return Fail("PreconditionFailed", "An identity with this name already exists.")
		}
	}
	return tx.Commit()
}
func (i *Identities) Delete(name string) error {
	_, err := i.store.db.Exec("DELETE FROM identity_policies WHERE name=?", name)
	return err
}
func (i *Identities) Policy(name string) (Policy, bool, error) {
	return i.PolicyContext(context.Background(), name)
}
func (i *Identities) PolicyContext(ctx context.Context, name string) (Policy, bool, error) {
	var data []byte
	err := i.store.db.QueryRowContext(ctx, "SELECT document FROM identity_policies WHERE name=?", name).Scan(&data)
	if err == sql.ErrNoRows {
		return Policy{}, false, nil
	}
	if err != nil {
		return Policy{}, false, err
	}
	p, err := ParseRolePolicy(data)
	return p, err == nil, err
}
func (i *Identities) Names() ([]string, error) {
	rows, err := i.store.db.Query("SELECT name FROM identity_policies ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{Administrator}
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// DecisionKnown is DecisionContext for a provider that knows some condition keys
// of the request. See EvaluateKnown.
func (i *Identities) DecisionKnown(ctx context.Context, name, action, resource string, values PolicyContext, absent ...string) (string, error) {
	if name == Administrator {
		return "allowed", nil
	}
	p, ok, err := i.PolicyContext(ctx, name)
	if err != nil || !ok {
		return "implicitDeny", err
	}
	return EvaluateKnown(p, action, resource, values, absent...), nil
}

// DecisionSnapshot reads one principal policy for a group of related checks.
func (i *Identities) DecisionSnapshot(ctx context.Context, name string) (func(action, resource string) string, error) {
	if name == Administrator {
		return func(string, string) string { return "allowed" }, nil
	}
	policy, found, err := i.PolicyContext(ctx, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return func(string, string) string { return "implicitDeny" }, nil
	}
	return func(action, resource string) string { return Evaluate(policy, action, resource) }, nil
}

func (i *Identities) Decision(name, action, resource string) (string, error) {
	return i.DecisionContext(context.Background(), name, action, resource)
}
func (i *Identities) DecisionContext(ctx context.Context, name, action, resource string) (string, error) {
	return i.DecisionKnown(ctx, name, action, resource, nil)
}
