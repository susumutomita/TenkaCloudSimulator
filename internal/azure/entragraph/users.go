package entragraph

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
)

// UserReadAll is the Graph application role, not the delegated permission.
const UserReadAll = "df021288-bdef-4463-88db-98f22de89214"

func (d *Directory) userScope(a *application) map[string]any {
	return map[string]any{"id": a.userGrant, "appRoleId": UserReadAll, "resourceId": d.GraphID, "principalId": a.principal}
}

const (
	userName     = "Synthetic user"
	userDefaults = "id,displayName,mail,userPrincipalName"
)

// The primary proxy address of a user is the one of mail.
// https://learn.microsoft.com/graph/api/resources/user#mail-and-proxyaddresses-properties
func (d *Directory) member() (map[string]any, bool) {
	address, err := entraclaims.SyntheticEmail(d.TenantID, d.user)
	return map[string]any{"id": d.user, "displayName": userName, "mail": address, "userPrincipalName": address, "otherMails": []string{}, "proxyAddresses": []string{"SMTP:" + address}, "userType": "Member", "accountEnabled": true}, err == nil
}

// pick projects one object. An unknown or repeated field is refused.
func pick(object map[string]any, q url.Values, fields string) (map[string]any, bool) {
	if q.Has("$select") {
		fields = q.Get("$select")
	}
	projection := map[string]any{}
	for _, key := range strings.Split(fields, ",") {
		if object[key] == nil || projection[key] != nil {
			return nil, false
		}
		projection[key] = object[key]
	}
	return projection, true
}

// The directory owns one synthetic member. Reading the member does not
// enroll it in a service principal or authorize SAML sign-in.
func (d *Directory) listUsers(w http.ResponseWriter, r *http.Request) {
	user, ok := d.member()
	if !ok {
		refuse(w, 503)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		refuse(w, 400)
		return
	}
	for k, v := range q {
		if (k != "$count" && k != "$select" && k != "$filter" && k != "$top") || len(v) != 1 || v[0] == "" || !utf8.ValidString(v[0]) || strings.IndexFunc(v[0], unicode.IsControl) >= 0 {
			refuse(w, 400)
			return
		}
	}
	level := r.Header.Values("ConsistencyLevel")
	count := q.Get("$count")
	if (len(level) > 0 && (len(level) != 1 || level[0] != "eventual")) || (count != "" && (count != "true" || len(level) != 1)) {
		refuse(w, 400)
		return
	}
	projection, ok := pick(user, q, userDefaults)
	if !ok || q.Has("$top") && !pageSize.MatchString(q.Get("$top")) {
		refuse(w, 400)
		return
	}
	match := true
	if raw := q.Get("$filter"); raw != "" {
		f := userFilter{rest: raw, user: user}
		var valid bool
		match, valid = f.expression(0)
		if !valid || f.rest != "" {
			refuse(w, 400)
			return
		}
	}
	rows := make([]map[string]any, 0, 1)
	if match {
		rows = append(rows, projection)
	}
	out := map[string]any{"value": rows}
	if count == "true" {
		out["@odata.count"] = len(rows)
	}
	respond(w, 200, out)
}

// Bounded subset of OData: equality, collection any, parentheses, and/or.
// Parse all operands, including branches whose value cannot change the result.
type userFilter struct {
	rest string
	user map[string]any
}

func (f *userFilter) take(prefix string) bool {
	if !strings.HasPrefix(f.rest, prefix) {
		return false
	}
	f.rest = f.rest[len(prefix):]
	return true
}
func (f *userFilter) expression(depth int) (bool, bool) {
	if depth > 8 {
		return false, false
	}
	result := false
	for {
		term, ok := f.atom(depth)
		if !ok {
			return false, false
		}
		for f.take(" and ") {
			next, ok := f.atom(depth)
			if !ok {
				return false, false
			}
			term = term && next
		}
		result = result || term
		if !f.take(" or ") {
			return result, true
		}
	}
}

// The directory has one user, so every permitted page has room for all.
var pageSize = regexp.MustCompile(`^0*[1-9][0-9]{0,2}$`)

var userEquality = regexp.MustCompile(`^([A-Za-z]+) eq ('(?:[^']|'')*'|true|false)`)
var userAny = regexp.MustCompile(`^(otherMails|proxyAddresses)/any\(([A-Za-z][A-Za-z0-9]*):([A-Za-z][A-Za-z0-9]*) eq '((?:[^']|'')*)'\)`)

func (f *userFilter) atom(depth int) (bool, bool) {
	if f.take("(") {
		value, ok := f.expression(depth + 1)
		return value, ok && f.take(")")
	}
	if anyMatch := userAny.FindStringSubmatch(f.rest); anyMatch != nil {
		if anyMatch[2] != anyMatch[3] {
			return false, false
		}
		f.take(anyMatch[0])
		for _, address := range f.user[anyMatch[1]].([]string) {
			if strings.EqualFold(address, strings.ReplaceAll(anyMatch[4], "''", "'")) {
				return true, true
			}
		}
		return false, true
	}
	m := userEquality.FindStringSubmatch(f.rest)
	if m == nil {
		return false, false
	}
	f.take(m[0])
	quoted := m[2][0] == '\''
	switch value := f.user[m[1]].(type) {
	case string:
		if !quoted {
			return false, false
		}
		return strings.EqualFold(value, strings.ReplaceAll(m[2][1:len(m[2])-1], "''", "'")), true
	case bool:
		return value == (m[2] == "true"), !quoted
	default:
		return false, false
	}
}
