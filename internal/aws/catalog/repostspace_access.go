package catalog

import (
	"cmp"
	"database/sql"
	"errors"
	"slices"
	"unicode"
	"unicode/utf8"
)

// re:Post Private access records. Administrators, space roles and channel
// roles are stored inside the space and channel rows, so deleting a space
// deletes them, a restart keeps them, and the rows are written with the same
// compare-and-set update as every other change to the record.

const (
	rePostAccessorMax      = 128  // simulator bound: the model gives no length for an accessor ID
	rePostAccessorsPerCall = 1000 // official AccessorIdList maximum
	rePostAccessorsPerMap  = 1000 // simulator bound on distinct accessors holding a role in one space or channel
	rePostAdminsPerSpace   = 100  // simulator bound
)

var (
	rePostRoles        = []string{"ADMINISTRATOR", "EXPERT", "MODERATOR", "SUPPORTREQUESTOR"}
	rePostChannelRoles = []string{"ASKER", "EXPERT", "MODERATOR", "SUPPORTREQUESTOR"}
)

// rePostAccessorID bounds one user or group identifier. The identifiers are
// IAM Identity Center IDs that no local identity store resolves, so only the
// text is checked.
func rePostAccessorID(label string, value any) (string, error) {
	text, _ := value.(string)
	if text == "." || text == ".." {
		// A browser removes these segments from the path of DeregisterAdmin.
		return "", invalid("%s must not be a dot segment of a path.", label)
	}
	if text == "" || utf8.RuneCountInString(text) > rePostAccessorMax {
		return "", invalid("%s must be 1 to %d characters.", label, rePostAccessorMax)
	}
	for _, r := range text {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", invalid("%s must not contain white space or control characters.", label)
		}
	}
	return text, nil
}

func rePostAccessorList(input map[string]any) ([]string, error) {
	values, _ := input["accessorIds"].([]any)
	out := make([]string, 0, len(values))
	for _, value := range values {
		id, err := rePostAccessorID("accessorIds", value)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// rePostCheckAdmin validates the administrator identifier before authorization.
func rePostCheckAdmin(input map[string]any) error {
	_, err := rePostAccessorID("adminId", input["adminId"])
	return err
}

// rePostCheckAccessors validates the identifier list before authorization.
func rePostCheckAccessors(input map[string]any) error {
	_, err := rePostAccessorList(input)
	return err
}

// rePostStrings reads a stored list of strings.
func rePostStrings(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

func rePostStore(doc map[string]any, key string, values map[string][]string) {
	if len(values) == 0 {
		delete(doc, key)
		return
	}
	stored := make(map[string]any, len(values))
	for id, roles := range values {
		list := make([]any, len(roles))
		for i, role := range roles {
			list[i] = role
		}
		stored[id] = list
	}
	doc[key] = stored
}

func rePostLoad(doc map[string]any, key string) map[string][]string {
	stored, _ := doc[key].(map[string]any)
	out := make(map[string][]string, len(stored))
	for id, roles := range stored {
		out[id] = rePostStrings(roles)
	}
	return out
}

// rePostApply grants or revokes one role for every accessor and returns the
// accessors the call reports as updated. Granting a role already held and
// revoking a role not held both succeed, so a repeated call reports the same.
func rePostApply(held map[string][]string, ids []string, role string, grant bool, order []string) (bool, error) {
	changed := false
	for _, id := range ids {
		roles, present := held[id]
		has := slices.Contains(roles, role)
		switch {
		case grant && !has:
			if !present && len(held) >= rePostAccessorsPerMap {
				return false, &fault{kind: "limit", message: "At most 1000 accessors can hold a role in one space or channel."}
			}
			roles = append(slices.Clone(roles), role)
			slices.SortFunc(roles, func(a, b string) int { return slices.Index(order, a) - slices.Index(order, b) })
			held[id] = roles
			changed = true
		case !grant && has:
			roles = slices.DeleteFunc(slices.Clone(roles), func(r string) bool { return r == role })
			if len(roles) == 0 {
				delete(held, id)
			} else {
				held[id] = roles
			}
			changed = true
		}
	}
	return changed, nil
}

// rePostWrite stores a changed record in one compare-and-set transaction.
func (q *request) rePostWrite(r row, changed bool) error {
	if !changed {
		return nil
	}
	return q.commit(func(tx *sql.Tx) error { return updateRow(tx, r) })
}

// rePostAdministrator registers or removes one administrator of a space. The
// simulator has no identity store, so it cannot tell a user from a group:
// every administrator is reported in userAdmins.
func rePostAdministrator(q *request) (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	id, _ := q.input["adminId"].(string)
	admins := rePostStrings(r.Document["userAdmins"])
	present := slices.Contains(admins, id)
	changed := false
	if q.op.Name == "RegisterAdmin" && !present {
		if len(admins) >= rePostAdminsPerSpace {
			return nil, &fault{kind: "limit", message: "At most 100 administrators can be registered in one space."}
		}
		admins = append(admins, id)
		changed = true
	} else if q.op.Name == "DeregisterAdmin" && present {
		admins = slices.DeleteFunc(admins, func(a string) bool { return a == id })
		changed = true
	}
	if len(admins) == 0 {
		delete(r.Document, "userAdmins")
	} else {
		list := make([]any, len(admins))
		for i, a := range admins {
			list[i] = a
		}
		r.Document["userAdmins"] = list
	}
	return map[string]any{}, q.rePostWrite(r, changed)
}

// rePostBatchRole grants or revokes a space role (BatchAddRole,
// BatchRemoveRole) or a channel role for a list of accessors.
func rePostBatchRole(q *request) (map[string]any, error) {
	ids, _ := rePostAccessorList(q.input) // already validated by rePostCheckAccessors
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	key, member, order := "roles", "role", rePostRoles
	if r.Kind == "channel" {
		key, member, order = "channelRoles", "channelRole", rePostChannelRoles
	}
	role, _ := q.input[member].(string)
	grant := q.op.Name == "BatchAddRole" || q.op.Name == "BatchAddChannelRoleToAccessors"
	held := rePostLoad(r.Document, key)
	changed, err := rePostApply(held, ids, role, grant, order)
	if err != nil {
		return nil, err
	}
	rePostStore(r.Document, key, held)
	if err := q.rePostWrite(r, changed); err != nil {
		return nil, err
	}
	reported := make([]any, len(ids))
	for i, id := range ids {
		reported[i] = id
	}
	name := "removedAccessorIds"
	if grant {
		name = "addedAccessorIds"
	}
	return map[string]any{name: reported, "errors": []any{}}, nil
}

// rePostErrorFields adds the resource that ResourceNotFoundException,
// ConflictException and ServiceQuotaExceededException require. A name that is
// taken stands for the resource that a create did not make. The simulator
// knows no quota codes, so quotaCode is left out.
func (q *request) rePostErrorFields(err error) error {
	var f *fault
	if !errors.As(err, &f) || f.fields != nil {
		return err
	}
	id := cmp.Or(q.identifier(), dataText(q.input["channelName"]), dataText(q.input["name"]))
	described := *f
	described.fields = map[string]any{"resourceId": id, "resourceType": cmp.Or(q.op.Resource, "space"), "serviceCode": "repostspace"}
	return &described
}
