package binaryauthorization

import (
	"encoding/json"
	"fmt"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

type attestor struct {
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Note        *userOwnedNote `json:"userOwnedGrafeasNote,omitempty"`
	Etag        string         `json:"etag,omitempty"`
	UpdateTime  string         `json:"updateTime,omitempty"`
}

type userOwnedNote struct {
	Reference string        `json:"noteReference,omitempty"`
	Keys      []attestorKey `json:"publicKeys,omitempty"`
	// Account is an output. The simulator has no account that reads attestations.
	Account string `json:"delegationServiceAccountEmail,omitempty"`
}

type attestorKey struct {
	ID      string     `json:"id,omitempty"`
	Comment string     `json:"comment,omitempty"`
	PKIX    *publicKey `json:"pkixPublicKey,omitempty"`
}

// check also completes the IDs of the keys and leaves out what is only output.
func (a *attestor) check(config rest.Config) error {
	a.Name, a.Etag, a.UpdateTime = "", "", ""
	if err := checkText("The description", a.Description); err != nil {
		return err
	}
	if a.Note == nil {
		return rest.Invalid("An attestor requires a userOwnedGrafeasNote.")
	}
	if id, ours := config.Name("notes", a.Note.Reference); !ours || !isID(id) {
		return rest.Invalid("noteReference must be a note of this project, projects/%s/notes/ID.", config.Project)
	}
	a.Note.Account = ""
	if len(a.Note.Keys) > maxKeys {
		return rest.Invalid("An attestor has at most %d public keys in the simulator.", maxKeys)
	}
	seen := map[string]bool{}
	for i := range a.Note.Keys {
		k, where := &a.Note.Keys[i], fmt.Sprintf("publicKeys[%d]", i)
		if err := checkText("The comment of a public key", k.Comment); err != nil {
			return err
		}
		_, id, err := k.PKIX.parse(where + ".pkixPublicKey")
		if err != nil {
			return err
		}
		if k.ID == "" {
			k.ID = id
		} else if err := checkKeyID(where+".id", k.ID); err != nil {
			return err
		}
		if k.PKIX.KeyID != "" && k.PKIX.KeyID != k.ID {
			return rest.Invalid("%s.pkixPublicKey.keyId must be the id of the public key, or empty.", where)
		}
		if seen[k.ID] {
			return rest.Invalid("%s has the ID of another public key of the attestor.", where)
		}
		seen[k.ID] = true
	}
	return nil
}

func (e *Engine) shownAttestor(r record) (*attestor, error) {
	a := &attestor{}
	err := json.Unmarshal([]byte(r.spec), a)
	a.Name, a.Etag = e.name(attestors, r.id), r.etag()
	_, a.UpdateTime = r.times()
	return a, err
}

func (e *Engine) createAttestor(q *rest.Request) (any, error) {
	id, a := q.Query.Get("attestorId"), &attestor{}
	if !isID(id) {
		return nil, rest.Invalid("The query parameter attestorId is required. It has at most 100 letters, digits, dashes, underscores and dots.")
	}
	if err := decode(q, "attestor", a); err != nil {
		return nil, err
	}
	if err := e.named(attestors, id, a.Name); err != nil {
		return nil, err
	}
	if err := a.check(e.config); err != nil {
		return nil, err
	}
	r := record{id: id}
	if err := e.save(q, attestors, &r, a, nil, nil); err != nil {
		return nil, err
	}
	return e.shownAttestor(r)
}

func (e *Engine) updateAttestor(q *rest.Request) (any, error) {
	id, a := q.IDs[0], &attestor{}
	if err := decode(q, "attestor", a); err != nil {
		return nil, err
	}
	if err := e.named(attestors, id, a.Name); err != nil {
		return nil, err
	}
	old, err := e.read(q.Context, e.db, attestors, id)
	if err != nil {
		return nil, err
	}
	if err := old.current(a.Etag); err != nil {
		return nil, err
	}
	if err := a.check(e.config); err != nil {
		return nil, err
	}
	before, err := e.shownAttestor(old)
	if err != nil {
		return nil, err
	}
	if a.Note.Reference != before.Note.Reference {
		return nil, rest.Invalid("The noteReference of an attestor cannot change. It is %s.", before.Note.Reference)
	}
	r := record{id: id}
	if err := e.save(q, attestors, &r, a, &old, nil); err != nil {
		return nil, err
	}
	return e.shownAttestor(r)
}

func (e *Engine) getAttestor(q *rest.Request) (any, error) {
	r, err := e.read(q.Context, e.db, attestors, q.IDs[0])
	if err != nil {
		return nil, err
	}
	return e.shownAttestor(r)
}

func (e *Engine) listAttestors(q *rest.Request) (any, error) {
	all, err := e.all(q.Context, attestors)
	if err != nil {
		return nil, err
	}
	return page(q, "attestors", all, e.shownAttestor)
}

// validate says whether one key of an attestor made the attestation, which need
// not be stored.
func (e *Engine) validate(q *rest.Request) (any, error) {
	var given struct {
		Attestation *attestation `json:"attestation"`
		Note        string       `json:"occurrenceNote"`
		Resource    string       `json:"occurrenceResourceUri"`
	}
	if err := decode(q, "request", &given); err != nil {
		return nil, err
	}
	if err := given.Attestation.check("attestation"); err != nil {
		return nil, err
	}
	if given.Note == "" || given.Resource == "" || len(given.Resource) > maxURI {
		return nil, rest.Invalid("The request requires an occurrenceNote and an occurrenceResourceUri of at most %d bytes.", maxURI)
	}
	r, err := e.read(q.Context, e.db, attestors, q.IDs[0])
	if err != nil {
		return nil, err
	}
	a, err := e.shownAttestor(r)
	if err != nil {
		return nil, err
	}
	reply := map[string]string{"result": "ATTESTATION_NOT_VERIFIABLE"}
	if given.Note != a.Note.Reference {
		reply["denialReason"] = "The occurrence belongs to a note that is not the one of the attestor."
		return reply, nil
	}
	ring := keyring{}
	for _, k := range a.Note.Keys {
		key, _, err := k.PKIX.parse("The stored key")
		if err != nil {
			return nil, err
		}
		ring[k.ID] = append(ring[k.ID], key)
	}
	reason, err := (&work{Context: q.Context}).refuses(given.Attestation, digestOf(given.Resource), ring)
	if err != nil {
		return nil, err
	}
	if reason != "" {
		reply["denialReason"] = reason
		return reply, nil
	}
	return map[string]string{"result": "VERIFIED"}, nil
}
