package aws

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

const reportsRole = "arn:aws:iam::000000000000:role/team/reports"

func TestARoleIsAskedAboutTheRequest(t *testing.T) {
	f := newFakeEmulator(t)
	emulator := provisioningRoutes(t, f).emulator
	f.policies["arn:aws:iam::000000000000:policy/limits"] = askingFor("*", "aws:RequestedRegion")
	stated := map[string]string{}
	role := fakeRole{arn: reportsRole, id: "AROAREPORTS00001", boundary: "arn:aws:iam::000000000000:policy/limits", tags: map[string]string{"Team": "a", "stage": ""},
		keys: []string{"aws:SecureTransport", "AWS:PrincipalTag/team", "aws:PrincipalTag/unset", "aws:username", "aws:CurrentTime", "kms:ViaService", "aws:userid"},
		allowed: func(action, resource string, request map[string]string) bool {
			stated = request
			return action == "s3:GetObject" && resource != "arn:aws:s3:::b/secret"
		}}
	f.roles["reports"] = role
	principal := rolePrincipal{arn: reportsRole, id: "AROAREPORTS00001", session: "nightly"}
	if refused, err := emulator.refusal(t.Context(), "eu-west-1", principal, "s3:GetObject", "arn:aws:s3:::b/a", "arn:aws:s3:::b/b"); err != nil || refused != "" {
		t.Fatal(refused, err)
	}
	for key, want := range map[string]string{
		"aws:requestedregion": "string eu-west-1", "aws:principalarn": "string " + reportsRole, "aws:principalaccount": "string 000000000000", "aws:resourceaccount": "string 000000000000",
		"s3:resourceaccount": "string 000000000000", "aws:principaltype": "string AssumedRole", "aws:userid": "string AROAREPORTS00001:nightly", "aws:securetransport": "boolean true",
		"aws:viaawsservice": "boolean false", "aws:principalisawsservice": "boolean false", "aws:principaltag/team": "string a", "aws:principaltag/stage": "string ",
	} {
		if stated[key] != want {
			t.Errorf("%s: %q", key, stated[key])
		}
	}
	if !strings.HasPrefix(stated["aws:currenttime"], "date 20") || !strings.HasPrefix(stated["aws:epochtime"], "numeric 1") || len(stated) != 14 {
		t.Errorf("stated %v", stated)
	}
	if refused, err := emulator.refusal(t.Context(), "eu-west-1", principal, "s3:GetObject", "arn:aws:s3:::b/a", "arn:aws:s3:::b/secret"); err != nil || refused != "arn:aws:s3:::b/secret" {
		t.Error("a second resource:", refused, err)
	}
	if refused, err := emulator.refusal(t.Context(), "eu-west-1", principal, "s3:PutObject", "arn:aws:s3:::b/a"); err != nil || refused != "arn:aws:s3:::b/a" {
		t.Error("another action:", refused, err)
	}

	if _, err := emulator.refusal(t.Context(), "eu-west-1", principal, "books:List", "*"); err != nil || stated["s3:resourceaccount"] != "" || stated["aws:resourceaccount"] == "" {
		t.Errorf("a request to another service stated a key of S3: %v %v", stated, err)
	}
	if refused, err := emulator.refusal(t.Context(), "eu-west-1", rolePrincipal{arn: "arn:aws:iam::000000000000:role/none"}, "s3:GetObject"); err != nil || refused != "" {
		t.Errorf("no request was refused: %q %v", refused, err)
	}

	for name, test := range map[string]struct {
		change    func(*fakeRole)
		principal rolePrincipal
		status    string // the operation that fails
		reason    string
	}{
		"an unknown key":             {func(r *fakeRole) { r.keys = append(r.keys, "aws:SourceIp") }, principal, "", "depend on aws:SourceIp"},
		"a key of the service":       {func(r *fakeRole) { r.keys = append(r.keys, "S3:prefix") }, principal, "", "depend on S3:prefix"},
		"the source of a session":    {func(r *fakeRole) { r.keys = append(r.keys, "lambda:SourceFunctionArn") }, principal, "", "depend on lambda:SourceFunctionArn"},
		"an identity provider":       {func(r *fakeRole) { r.keys = append(r.keys, "id.example.com:sub") }, principal, "", "depend on id.example.com:sub"},
		"a federated session":        {func(r *fakeRole) { r.keys = append(r.keys, "saml:aud") }, principal, "", "depend on saml:aud"},
		"an unnamed session":         {nil, rolePrincipal{arn: reportsRole}, "", "depend on aws:userid"},
		"a key of the boundary":      {func(r *fakeRole) { r.boundary = "arn:aws:iam::000000000000:policy/odd" }, principal, "", "depend on aws:SourceVpc"},
		"an unknown boundary":        {func(r *fakeRole) { r.boundary = "arn:aws:iam::000000000000:policy/none" }, principal, "", "cannot read the condition keys"},
		"a key of a managed policy":  {func(r *fakeRole) { r.attached = []string{"arn:aws:iam::000000000000:policy/odd"} }, principal, "", "depend on aws:SourceVpc"},
		"an unknown managed policy":  {func(r *fakeRole) { r.attached = []string{"arn:aws:iam::000000000000:policy/none"} }, principal, "", "cannot read the condition keys"},
		"a document of another kind": {func(r *fakeRole) { r.inline = `{"Statement":["s3:*"]}` }, principal, "", "cannot read a policy statement"},
		"a document that is no JSON": {func(r *fakeRole) { r.inline = "Allow" }, principal, "", "cannot read a policy document"},
		"an unreadable boundary":     {nil, principal, "GetPolicyVersion", "cannot read the condition keys"},
		"no keys":                    {nil, principal, "GetContextKeysForCustomPolicy", "cannot read the condition keys"},
		"no list of policies":        {nil, principal, "ListRolePolicies", "cannot read the condition keys"},
		"no list of attachments":     {nil, principal, "ListAttachedRolePolicies", "cannot read the condition keys"},
		"no inline policy":           {nil, principal, "GetRolePolicy", "cannot read the condition keys"},
		"no role":                    {nil, principal, "GetRole", "cannot read the role"},
		"no simulation":              {nil, principal, "SimulatePrincipalPolicy", "cannot check the permissions"},
		"a new role with this name":  {func(r *fakeRole) { r.id = "AROAREPORTS00002" }, principal, "", "is not the role of this session"},
		"a role in another path":     {func(r *fakeRole) { r.arn = "arn:aws:iam::000000000000:role/reports" }, principal, "", "is not the role of this session"},
		"a role without an ID":       {func(r *fakeRole) { r.id = "" }, rolePrincipal{arn: reportsRole, session: "nightly"}, "", "is not the role of this session"},
		"a user":                     {nil, rolePrincipal{arn: "arn:aws:iam::000000000000:user/reports"}, "", "is not a role"},
	} {
		changed := role
		if test.change != nil {
			test.change(&changed)
		}
		f.mu.Lock()
		f.policies["arn:aws:iam::000000000000:policy/odd"] = askingFor("s3:Get*", "aws:RequestedRegion", "aws:SourceVpc")
		f.roles["reports"] = changed
		clear(f.status)
		if test.status != "" {
			f.status[test.status] = http.StatusServiceUnavailable
		}
		f.mu.Unlock()
		if refused, err := emulator.refusal(t.Context(), "eu-west-1", test.principal, "s3:GetObject", "arn:aws:s3:::b/a"); err == nil || refused != "" || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("%s: %q, %v", name, refused, err)
		}
	}
}

// Only a statement that can apply to the action may ask for a key that nobody
// can state.
func TestOtherActionsConditionsDoNotMatter(t *testing.T) {
	f := newFakeEmulator(t)
	emulator := provisioningRoutes(t, f).emulator
	const limits, extra = "arn:aws:iam::000000000000:policy/limits", "arn:aws:iam::000000000000:policy/extra"
	statement := func(rest string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"books:List","Resource":"*"},{"Resource":"*","Condition":{"Null":{"aws:ResourceTag/shelf":"false"}},` + rest + `}]}`
	}
	for rest, applies := range map[string]bool{
		`"Effect":"Allow","Action":"films:Update"`:                   false,
		`"Effect":"Deny","Action":["films:*","books:Lis","ks:List"]`: false,
		`"Effect":"Allow","Action":"books.List"`:                     false,
		`"Effect":"Allow","Action":"*books:List?"`:                   false,
		`"Effect":"Deny","NotAction":["films:*","BOOKS:l?st"]`:       false,
		`"Effect":"Allow","Action":"books:List"`:                     true,
		`"Effect":"Deny","Action":["films:Update","BOOKS:l*"]`:       true,
		`"Effect":"Deny","Action":"*"`:                               true,
		`"Effect":"Deny","Action":"book?:List"`:                      true,
		`"Effect":"Deny","NotAction":"films:*"`:                      true,
		`"Effect":"Deny"`:                                            true,
	} {
		for place, role := range map[string]fakeRole{
			"inline":   {inline: statement(rest)},
			"managed":  {attached: []string{extra}},
			"boundary": {boundary: limits},
		} {
			role.arn, role.id = reportsRole, "AROAREPORTS00001"
			role.allowed = func(action, _ string, _ map[string]string) bool { return action == "books:List" }
			f.mu.Lock()
			f.roles["reports"], f.policies[limits], f.policies[extra] = role, statement(rest), statement(rest)
			f.mu.Unlock()
			refused, err := emulator.refusal(t.Context(), "us-east-1", rolePrincipal{arn: reportsRole}, "books:List", "*")
			if applies != (err != nil && strings.Contains(err.Error(), "depend on aws:ResourceTag/shelf")) || !applies && err != nil || refused != "" {
				t.Errorf("%s policy with %s: %q %v", place, rest, refused, err)
			}
		}
	}
}

// The emulator finds the keys of a statement. It receives each one whole.
func TestConditionsReachTheEmulatorAsTheyAre(t *testing.T) {
	f := newFakeEmulator(t)
	emulator := provisioningRoutes(t, f).emulator
	const extra, limits = "arn:aws:iam::000000000000:policy/extra", "arn:aws:iam::000000000000:policy/limits"
	statement := func(action, place string) string {
		return `{"Sid":"` + place + `","Effect":"Deny","Action":"` + action + `","Resource":["arn:aws:books:::${aws:PrincipalTag/team}/*","*"],"Condition":{
			"ForAnyValue:StringEquals":{"aws:TagKeys":["a","b"]},"ForAllValues:StringNotLike":{"books:Shelves":"s*"},"StringEqualsIfExists":{"aws:PrincipalOrgID":"o-1"},
			"Null":{"aws:TokenIssueTime":true},"ArnLike":{"aws:PrincipalArn":"arn:aws:iam::*:role/${aws:username}"},"NumericLessThan":{"books:Count":1.50}}}`
	}
	document := func(place string) string {
		return `{"Version":"2008-10-17","Id":"i","Statement":[` + statement("films:Update", place) + "," + statement("books:List", place) + `]}`
	}
	f.roles["reports"] = fakeRole{arn: reportsRole, id: "AROAREPORTS00001", inline: document("inline"), attached: []string{extra}, boundary: limits}
	f.policies[extra], f.policies[limits] = document("attached"), document("boundary")
	var asked []string
	f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
		if operation != "GetContextKeysForCustomPolicy" {
			return false
		}
		for i := 1; form.Has(fmt.Sprintf("PolicyInputList.member.%d", i)); i++ {
			asked = append(asked, form.Get(fmt.Sprintf("PolicyInputList.member.%d", i)))
		}
		_, _ = io.WriteString(w, "<GetContextKeysForCustomPolicyResponse><GetContextKeysForCustomPolicyResult><ContextKeyNames><member>aws:TagKeys</member></ContextKeyNames></GetContextKeysForCustomPolicyResult></GetContextKeysForCustomPolicyResponse>")
		return true
	}
	if _, err := emulator.refusal(t.Context(), "us-east-1", rolePrincipal{arn: reportsRole}, "books:List", "*"); err == nil || !strings.Contains(err.Error(), "depend on aws:TagKeys") || len(asked) != 3 {
		t.Fatalf("%v, asked %v", err, asked)
	}
	for i, place := range []string{"inline", "attached", "boundary"} {
		var got, want any
		if err := errors.Join(json.Unmarshal([]byte(asked[i]), &got), json.Unmarshal([]byte(`{"Version":"2008-10-17","Statement":[`+statement("books:List", place)+`]}`), &want)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: asked about %s", place, asked[i])
		}
	}
}

func TestARoleWithoutAPolicyForTheAction(t *testing.T) {
	f := newFakeEmulator(t)
	emulator := provisioningRoutes(t, f).emulator
	f.roles["reports"] = fakeRole{arn: reportsRole, id: "AROAREPORTS00001", inline: askingFor("films:Update", "aws:SourceVpc"),
		allowed: func(string, string, map[string]string) bool { return false }}
	principal := rolePrincipal{arn: reportsRole}
	if refused, err := emulator.refusal(t.Context(), "us-east-1", principal, "books:List", "*"); err != nil || refused != "*" {
		t.Fatal(refused, err)
	}
	for _, operation := range []string{"ListRolePolicies", "ListAttachedRolePolicies"} {
		f.more = func(w http.ResponseWriter, _ *http.Request, asked string, _ url.Values, _ []byte) bool {
			if asked == operation {
				_, _ = w.Write([]byte("<" + operation + "Response><" + operation + "Result><IsTruncated>true</IsTruncated></" + operation + "Result></" + operation + "Response>"))
			}
			return asked == operation
		}
		if _, err := emulator.refusal(t.Context(), "us-east-1", principal, "books:List", "*"); err == nil || !strings.Contains(err.Error(), "more than 1000 policies") {
			t.Errorf("%s left policies out: %v", operation, err)
		}
	}
}

// An answer to another operation, or a shorter one, must not look like a role
// without conditions.
func TestAnAnswerBelongsToItsOperation(t *testing.T) {
	f := newFakeEmulator(t)
	emulator := provisioningRoutes(t, f).emulator
	f.roles["reports"] = fakeRole{arn: reportsRole, id: "AROAREPORTS00001", allowed: func(string, string, map[string]string) bool { return true }}
	principal := rolePrincipal{arn: reportsRole}
	for operation, body := range map[string]string{
		"GetContextKeysForCustomPolicy": "<ErrorResponse/>",
		"ListRolePolicies":              "<ErrorResponse/>",
		"ListAttachedRolePolicies":      "<ErrorResponse/>",
		"GetRole":                       "not XML",
		"SimulatePrincipalPolicy":       "<ErrorResponse/>",
	} {
		f.more = func(w http.ResponseWriter, _ *http.Request, asked string, _ url.Values, _ []byte) bool {
			if asked == operation {
				_, _ = w.Write([]byte(body))
			}
			return asked == operation
		}
		if _, err := emulator.refusal(t.Context(), "us-east-1", principal, "s3:GetObject", "arn:aws:s3:::b/a"); err == nil || !strings.Contains(err.Error(), "did not answer "+operation) {
			t.Errorf("%s: %v", operation, err)
		}
	}
	f.more = func(w http.ResponseWriter, _ *http.Request, asked string, _ url.Values, _ []byte) bool {
		if asked == "SimulatePrincipalPolicy" {
			_, _ = w.Write([]byte("<SimulatePrincipalPolicyResponse><SimulatePrincipalPolicyResult><EvaluationResults><member><EvalActionName>s3:ListBucket</EvalActionName><ResourceSpecificResults><member><EvalResourceName>arn:aws:s3:::b/a</EvalResourceName><EvalResourceDecision>allowed</EvalResourceDecision></member></ResourceSpecificResults></member></EvaluationResults></SimulatePrincipalPolicyResult></SimulatePrincipalPolicyResponse>"))
		}
		return asked == "SimulatePrincipalPolicy"
	}
	if refused, err := emulator.refusal(t.Context(), "us-east-1", principal, "s3:GetObject", "arn:aws:s3:::b/a"); err != nil || refused == "" {
		t.Error("the answer for another action:", refused, err)
	}
}

// An empty list of policies or keys counts only if the answer is complete.
func TestAnEmptyListNeedsItsResult(t *testing.T) {
	const extra = "arn:aws:iam::000000000000:policy/extra"
	f := newFakeEmulator(t)
	emulator := provisioningRoutes(t, f).emulator
	f.roles["reports"] = fakeRole{arn: reportsRole, id: "AROAREPORTS00001", keys: []string{"aws:PrincipalArn"}, attached: []string{extra}, allowed: func(string, string, map[string]string) bool { return true }}
	f.policies[extra] = askingFor("*", "aws:PrincipalArn")
	for operation, empty := range map[string]string{
		"ListRolePolicies":              "<PolicyNames></PolicyNames><IsTruncated>false</IsTruncated>",
		"ListAttachedRolePolicies":      "<AttachedPolicies></AttachedPolicies><IsTruncated>false</IsTruncated>",
		"GetContextKeysForCustomPolicy": "<ContextKeyNames></ContextKeyNames>",
		"GetRolePolicy":                 "",
		"GetPolicy":                     "",
		"GetPolicyVersion":              "",
	} {
		result := func(name, inner string) string {
			return "<" + operation + "Response><" + name + ">" + inner + "</" + name + "></" + operation + "Response>"
		}
		for body, complete := range map[string]bool{
			"<" + operation + "Response/>":            false,
			result("ResponseMetadata", ""):            false,
			result("Other"+operation+"Result", empty): false,
			result(operation+"Result", empty):         empty != "",
		} {
			f.more = func(w http.ResponseWriter, _ *http.Request, asked string, _ url.Values, _ []byte) bool {
				if asked == operation {
					_, _ = io.WriteString(w, body)
				}
				return asked == operation
			}
			if refused, err := emulator.refusal(t.Context(), "us-east-1", rolePrincipal{arn: reportsRole}, "books:List", "*"); (err == nil) != complete || refused != "" {
				t.Errorf("%s: %q %v", body, refused, err)
			}
		}
	}
}

// These are the keys that the AWS Emulator finds in each form of a condition. It
// finds them only in what it receives.
func TestEveryFormOfAConditionNamesItsKey(t *testing.T) {
	const extra, limits = "arn:aws:iam::000000000000:policy/extra", "arn:aws:iam::000000000000:policy/limits"
	f := newFakeEmulator(t)
	emulator := provisioningRoutes(t, f).emulator
	for rest, key := range map[string]string{
		`"Resource":"*","Condition":{"ForAllValues:StringNotLike":{"books:Shelves":"s*"}}`:                        "books:Shelves",
		`"Resource":"*","Condition":{"StringEqualsIfExists":{"aws:PrincipalOrgID":"o-1"}}`:                        "aws:PrincipalOrgID",
		`"Resource":"arn:aws:books:::${aws:SourceVpc}/*"`:                                                         "aws:SourceVpc",
		`"NotResource":"arn:aws:books:::${aws:SourceVpc, 'none'}/*"`:                                              "aws:SourceVpc, 'none'",
		`"Resource":"*","Condition":{"ArnLike":{"aws:PrincipalArn":"arn:aws:iam::*:role/${aws:SourceIdentity}"}}`: "aws:SourceIdentity",
		`"Resource":"*","Condition":{"StringNotEquals":{"aws:PrincipalTag/team":"${aws:username, 'none'}"}}`:      "",
	} {
		for action, applies := range map[string]bool{"books:List": key != "", "films:Update": false} {
			document := `{"Version":"2012-10-17","Statement":{"Effect":"Deny","Action":"` + action + `",` + rest + `}}`
			for place, role := range map[string]fakeRole{"inline": {inline: document}, "attached": {attached: []string{extra}}, "boundary": {boundary: limits}} {
				role.arn, role.id = reportsRole, "AROAREPORTS00001"
				simulated := 0
				role.allowed = func(string, string, map[string]string) bool { simulated++; return true }
				f.roles["reports"], f.policies[extra], f.policies[limits] = role, document, document
				f.more = func(w http.ResponseWriter, _ *http.Request, operation string, form url.Values, _ []byte) bool {
					if operation != "GetContextKeysForCustomPolicy" || !strings.Contains(form.Get("PolicyInputList.member.1")+form.Get("PolicyInputList.member.2"), action) {
						return false
					}
					var want any
					if err := json.Unmarshal([]byte(document), &want); err != nil {
						t.Error(err)
					}
					object(want)["Statement"] = []any{object(want)["Statement"]}
					received := 0
					for i := 1; form.Has(fmt.Sprintf("PolicyInputList.member.%d", i)); i++ {
						var got any
						if err := json.Unmarshal([]byte(form.Get(fmt.Sprintf("PolicyInputList.member.%d", i))), &got); err != nil {
							t.Error(err)
						}
						if reflect.DeepEqual(got, want) {
							received++
						}
					}
					if received != 1 {
						t.Errorf("%s policy: %s was sent as %s and %s", place, document, form.Get("PolicyInputList.member.1"), form.Get("PolicyInputList.member.2"))
					}
					found := "<member>" + xmlText(cmp.Or(key, "aws:username, 'none'")) + "</member><member>aws:PrincipalArn</member>"
					_, _ = io.WriteString(w, "<GetContextKeysForCustomPolicyResponse><GetContextKeysForCustomPolicyResult><ContextKeyNames>"+found+"</ContextKeyNames></GetContextKeysForCustomPolicyResult></GetContextKeysForCustomPolicyResponse>")
					return true
				}
				refused, err := emulator.refusal(t.Context(), "us-east-1", rolePrincipal{arn: reportsRole}, "books:List", "*")
				if applies != (err != nil && strings.Contains(err.Error(), "depend on "+key)) || !applies && err != nil || refused != "" || (simulated == 0) != applies {
					t.Errorf("%s policy for %s with %s: %q %v, simulated %d times", place, action, rest, refused, err, simulated)
				}
			}
		}
	}
}
