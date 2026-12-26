package catalog

import (
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Security Incident Response keeps customer-driven, self-managed cases in the
// shared catalog table. AWS-supported cases need AWS responders, who do not
// exist locally, so every state a responder would set is simply never stored.
const (
	// securityIRActiveCaseQuota is the documented default number of active
	// self-managed cases per Region (quota "Active self managed cases").
	securityIRActiveCaseQuota = 100
	// securityIRStoredCaseLimit bounds all cases of a Region, closed ones
	// included, because a closed case is never deleted. A simulator limit.
	securityIRStoredCaseLimit = 1000

	securityIRClosed = "Closed"
)

// securityIRTransitions lists the self-managed transitions that
// UpdateCaseStatus documents. Closing goes through CloseCase.
var securityIRTransitions = map[string][]string{
	"Submitted":                             {"Detection and Analysis"},
	"Detection and Analysis":                {"Containment, Eradication and Recovery", "Post-incident Activities"},
	"Containment, Eradication and Recovery": {"Detection and Analysis", "Post-incident Activities"},
	"Post-incident Activities":              {"Containment, Eradication and Recovery", "Detection and Analysis"},
}

// securityIRList is one set-like case member and the UpdateCase members that
// add to and delete from it. identity names an element for comparison.
type securityIRList struct {
	member, add, del string
	identity         func(any) string
	max              int
}

func securityIRText(key string) func(any) string {
	return func(v any) string {
		if object, ok := v.(map[string]any); ok {
			text, _ := object[key].(string)
			return text
		}
		text, _ := v.(string)
		return text
	}
}

var securityIRLists = []securityIRList{
	{"watchers", "watchersToAdd", "watchersToDelete", func(v any) string { return strings.ToLower(securityIRText("email")(v)) }, 30},
	{"threatActorIpAddresses", "threatActorIpAddressesToAdd", "threatActorIpAddressesToDelete", func(v any) string {
		return securityIRText("ipAddress")(v) + "\x00" + securityIRText("userAgent")(v)
	}, 200},
	{"impactedServices", "impactedServicesToAdd", "impactedServicesToDelete", securityIRText(""), 600},
	{"impactedAwsRegions", "impactedAwsRegionsToAdd", "impactedAwsRegionsToDelete", securityIRText("region"), 50},
	{"impactedAccounts", "impactedAccountsToAdd", "impactedAccountsToDelete", securityIRText(""), 200},
}

func securityIRRefusal(code, message string) error {
	return &fault{kind: "validation", code: code, message: message, fields: map[string]any{"reason": "OTHER"}}
}

func securityIRConflict(message, id string) error {
	return &fault{kind: "conflict", code: "ConflictException", message: message, fields: map[string]any{"resourceId": id, "resourceType": "case"}}
}

func securityIRItems(v any) []any {
	items, _ := v.([]any)
	return items
}

// duplicate reports the first repeated element of a list.
func (l securityIRList) duplicate(items []any) (string, bool) {
	seen := map[string]bool{}
	for _, item := range items {
		key := l.identity(item)
		if seen[key] {
			return key, true
		}
		seen[key] = true
	}
	return "", false
}

// checkSecurityIRCreate refuses what a customer call cannot truthfully drive:
// a case that AWS responders would resolve, and repeated list elements.
func checkSecurityIRCreate(input map[string]any) error {
	if input["resolverType"] != "Self" {
		return securityIRRefusal("ValidationException", "The simulator has no AWS incident responders, so only resolverType Self (a self-managed case) can be created.")
	}
	for _, l := range securityIRLists {
		if _, repeated := l.duplicate(securityIRItems(input[l.member])); repeated {
			return securityIRRefusal("ValidationException", "The list "+l.member+" repeats an element.")
		}
	}
	return nil
}

// checkSecurityIRUpdate refuses the metadata edit, whose merge rule the
// official reference does not state, and ambiguous add and delete lists.
func checkSecurityIRUpdate(input map[string]any) error {
	if _, ok := input["caseMetadata"]; ok {
		return securityIRRefusal("ValidationException", "The simulator does not store case metadata entries.")
	}
	for _, l := range securityIRLists {
		added, removed := securityIRItems(input[l.add]), securityIRItems(input[l.del])
		for _, items := range [][]any{added, removed} {
			if _, repeated := l.duplicate(items); repeated {
				return securityIRRefusal("ValidationException", "The lists "+l.add+" and "+l.del+" must not repeat an element.")
			}
		}
		for _, item := range added {
			for _, other := range removed {
				if l.identity(item) == l.identity(other) {
					return securityIRRefusal("ValidationException", "The same "+l.member+" element is both added and deleted.")
				}
			}
		}
	}
	return nil
}

// checkSecurityIRCaseCreate runs in the creating transaction: the Region needs
// an Active membership, and at most 100 self-managed cases may be active.
func checkSecurityIRCaseCreate(tx querier, r row) error {
	memberships, err := list(tx, r.Service, r.Region, "membership", "")
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(memberships, func(m row) bool { return m.Document["membershipStatus"] == "Active" }) {
		return securityIRRefusal("SecurityIncidentResponseNotActiveException", "This Region has no active Security Incident Response membership.")
	}
	cases, err := list(tx, r.Service, r.Region, "case", "")
	if err != nil {
		return err
	}
	active := 0
	for _, c := range cases {
		if c.Document["caseStatus"] != securityIRClosed {
			active++
		}
	}
	if active >= securityIRActiveCaseQuota {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "This Region already has 100 active self-managed cases; close one first.",
			fields: map[string]any{"resourceId": r.Region, "resourceType": "case", "serviceCode": "security-ir"}}
	}
	return nil
}

// errorMembers adds the modeled exception members that the official shapes
// require beside message, for Security Incident Response, Outposts, Entity
// Resolution, AWS Data Exchange and Amazon Security Lake only. Members a
// failure cannot truthfully fill are left out.
func (b *binding) errorMembers(code string, f *fault) map[string]any {
	shape := b.model.Shapes[code]
	if b.spec.Model == wsiModel && shape != nil {
		return wsiErrorMembers(code, shape, f)
	}
	if b.spec.Model == arcZonalModel && shape != nil {
		return arcZonalErrorMembers(shape, f)
	}
	if b.spec.Model == latticeModel && shape != nil {
		return latticeErrorMembers(shape, f)
	}
	if b.spec.Model == ebsModel && shape != nil {
		return ebsErrorMembers(code, f)
	}
	if b.spec.Model == rbinModel && shape != nil {
		return rbinErrorMembers(code, f)
	}
	if b.spec.Model == agcDataModel && shape != nil {
		return agcErrorMembers(shape, f)
	}
	if b.spec.Model == efsModel && shape != nil {
		return efsErrorMembers(shape, code, f)
	}
	if b.spec.Model == novaActModel && shape != nil {
		return novaActErrorMembers(shape, f)
	}
	if b.spec.Model == "location" && shape != nil {
		return locationErrorMembers(b.model, code, f)
	}
	if b.spec.Model == "mwaa" {
		return f.fields // Only an error of the Airflow REST API has them.
	}
	if b.spec.Model != "security-ir" && b.spec.Model != "outposts" && b.spec.Model != erModel && b.spec.Model != "dataexchange" && b.spec.Model != "transfer" && b.spec.Model != smsModel && b.spec.Model != amModel && b.spec.Model != pcModel && b.spec.Model != pcDataModel && b.spec.Model != evsModel && b.spec.Model != "notifications" && b.spec.Model != dlModel && b.spec.Model != "medialive" && b.spec.Model != ggModel && b.spec.Model != odbModel && b.spec.Model != "qbusiness" && b.spec.Model != sbModel && b.spec.Model != "iot" && b.spec.Model != "ecs" && b.spec.Model != "workspaces" && b.spec.Model != cwanModel && b.spec.Model != rsdModel && b.spec.Model != "connect" && b.spec.Model != ngModel && b.spec.Model != sgwModel && b.spec.Model != "securitylake" && b.spec.Model != devopsGuruModel && b.spec.Model != fwModel && b.spec.Model != "eks" && b.spec.Model != "iotsitewise" && b.spec.Model != directoryDataModel && b.spec.Model != sageMakerRuntimeModel && b.spec.Model != continuumModel && b.spec.Model != wickrModel && b.spec.Model != "repostspace" || shape == nil {
		return nil
	}
	out := map[string]any{}
	for name, value := range f.fields {
		if _, ok := shape.Members[name]; ok {
			out[name] = value
		}
	}
	if b.spec.Model == "medialive" {
		// Nested modeled members (ValidationErrors) leave with their wire names.
		enc := &encoder{model: b.model, protocol: b.model.Metadata.Protocol}
		if projected, ok := enc.project(code, out, 0); ok {
			out, _ = projected.(map[string]any)
		}
		return out
	}
	if b.spec.Model == evsModel || b.spec.Model == odbModel || b.spec.Model == "repostspace" {
		// The model requires reason on ValidationException. A refusal from the
		// shared input decoder carries none and is a field validation failure.
		if _, ok := shape.Members["reason"]; ok && out["reason"] == nil {
			out["reason"] = "other"
			if f.kind == "validation" && f.code == "" {
				out["reason"] = "fieldValidationFailed"
			}
		}
		return out
	}
	if b.spec.Model == "qbusiness" {
		// Amazon Q Business marks reason required on ValidationException.
		if _, ok := shape.Members["reason"]; ok && out["reason"] == nil {
			out["reason"] = "FIELD_VALIDATION_FAILED"
		}
		return out
	}
	if b.spec.Model == dlModel {
		return dlErrorMembers(code, f, shape, out)
	}
	if b.spec.Model != "security-ir" {
		return out
	}
	if _, ok := shape.Members["reason"]; ok && out["reason"] == nil {
		out["reason"] = "OTHER"
		if f.kind == "validation" && f.code == "" {
			out["reason"] = "FIELD_VALIDATION_FAILED"
		}
	}
	return out
}

// securityIRWrite changes one open case. It authorizes the case, applies
// change to a copy of its document and commits with the row's generation, so
// a refused or concurrent call leaves the stored case as it was.
func (q *request) securityIRWrite(change func(id string, document map[string]any) error) (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	id := r.ID
	if r.Document["caseStatus"] == securityIRClosed {
		return nil, securityIRConflict("A closed case is read-only and cannot be reopened.", id)
	}
	if err := change(id, r.Document); err != nil {
		return nil, err
	}
	r.Document["lastUpdatedDate"] = q.now().Format(time.RFC3339Nano)
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, r) }); err != nil {
		var f *fault
		if errors.As(err, &f) && f.kind == "conflict" && f.fields == nil {
			f.code, f.fields = "ConflictException", map[string]any{"resourceId": id, "resourceType": "case"}
		}
		return nil, err
	}
	return q.output(r, nil), nil
}

// securityIRCaseWrite implements UpdateCase, UpdateCaseStatus and CloseCase.
func (q *request) securityIRCaseWrite() (map[string]any, error) {
	return q.securityIRWrite(func(id string, doc map[string]any) error {
		switch q.op.Name {
		case "CloseCase":
			doc["caseStatus"], doc["closedDate"] = securityIRClosed, q.now().Format(time.RFC3339Nano)
		case "UpdateCaseStatus":
			from, _ := doc["caseStatus"].(string)
			to, _ := q.input["caseStatus"].(string)
			if !slices.Contains(securityIRTransitions[from], to) {
				return securityIRConflict("A self-managed case cannot change from "+from+" to "+to+".", id)
			}
			doc["caseStatus"] = to
		default:
			return q.securityIRUpdateFields(doc)
		}
		return nil
	})
}

// securityIRUpdateFields applies the UpdateCase members to the document.
func (q *request) securityIRUpdateFields(doc map[string]any) error {
	for _, key := range []string{"title", "description", "engagementType", "reportedIncidentStartDate", "actualIncidentStartDate"} {
		if value, ok := q.input[key]; ok {
			doc[key] = stored(value)
		}
	}
	for _, l := range securityIRLists {
		items := append([]any{}, securityIRItems(doc[l.member])...)
		for _, gone := range securityIRItems(q.input[l.del]) {
			at := slices.IndexFunc(items, func(item any) bool { return l.identity(item) == l.identity(gone) })
			if at < 0 {
				return securityIRRefusal("ValidationException", "The "+l.member+" element to delete is not on the case.")
			}
			if l.member == "watchers" || l.member == "threatActorIpAddresses" {
				if err := securityIRSameDetails(items[at], gone); err != nil {
					return err
				}
			}
			items = slices.Delete(items, at, at+1)
		}
		for _, added := range securityIRItems(q.input[l.add]) {
			if slices.ContainsFunc(items, func(item any) bool { return l.identity(item) == l.identity(added) }) {
				return securityIRRefusal("ValidationException", "The "+l.member+" element to add is already on the case.")
			}
			items = append(items, stored(added))
		}
		if len(items) > l.max {
			return securityIRRefusal("ValidationException", "A case holds at most "+strconv.Itoa(l.max)+" "+l.member+".")
		}
		_, adding := q.input[l.add]
		_, deleting := q.input[l.del]
		if adding || deleting {
			doc[l.member] = items
		}
	}
	return nil
}

// securityIRSameDetails refuses a delete entry whose optional details differ
// from the stored element, because the delete would otherwise ignore them.
func securityIRSameDetails(have, want any) error {
	h, _ := have.(map[string]any)
	for key, value := range want.(map[string]any) {
		// The email identifies a watcher and is compared without case already.
		if key == "email" {
			continue
		}
		if h[key] != value {
			return securityIRRefusal("ValidationException", "The element to delete differs from the stored one in "+key+".")
		}
	}
	return nil
}
