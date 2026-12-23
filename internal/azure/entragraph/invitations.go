package entragraph

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// UserInviteAll is the Graph application role, not the delegated permission.
// https://learn.microsoft.com/graph/permissions-reference#userinviteall
const UserInviteAll = "09850681-111b-4a89-9bed-3f2cae46d706"

func (d *Directory) inviteScope(a *application) map[string]any {
	return map[string]any{"id": a.inviteGrant, "appRoleId": UserInviteAll, "resourceId": d.GraphID, "principalId": a.principal}
}

// Graph refuses these two invitations. Clients read the object ID and the
// reason from the text. The API reference does not document either error, so
// HTTP 400 and the code BadRequest are this directory's choice. The texts
// follow reports by users of Graph:
// https://github.com/microsoftgraph/msgraph-beta-sdk-dotnet/issues/798
// https://learn.microsoft.com/en-us/answers/questions/863599/post-accesspackageassignmentrequests-fails-using-t
// https://learn.microsoft.com/en-us/answers/questions/6049769/this-user-cannot-be-invited-because-the-domain-of
const (
	existingUserMessage   = "The invited user already exists in the directory as object ID: %s. They can use that account to sign in to shared apps and resources."
	verifiedDomainMessage = "This user cannot be invited because the domain of the user's email address is a verified domain of this directory."
	// This one is the directory's own.
	noGuestMessage = "This directory cannot create guest users or send invitation mail. No invitation was created."
)

// The characters that Graph does not permit in an invited address. The name also
// has no period or hyphen at its ends. Characters outside ASCII are not
// restricted further.
// https://learn.microsoft.com/graph/api/resources/invitation
const barred = `@\s~!#$%^&*()+=\[\]{}\\/|;:"<>?,`

// The 255 octets of RFC 1035, section 3.1, include the length of the first label
// and the root.
const longestName = 253

var invitedAddress = regexp.MustCompile("^[^-." + barred + "](?:[^" + barred + "]*[^-." + barred + "])?@([^@]+)$")

// invitation checks the body of POST /invitations and returns the invited
// address and its domain. This directory creates no invitation, so the other
// members have no effect.
// https://learn.microsoft.com/graph/api/invitation-post
func invitation(body []byte) (address, domain string, err error) {
	values, ok := members(body)
	if !ok {
		return "", "", refusal("A JSON object is required.")
	}
	for name, value := range values {
		valid := true
		switch name {
		case "invitedUserEmailAddress", "inviteRedirectUrl":
		case "invitedUserDisplayName":
			valid = field(value) != ""
		case "invitedUserType":
			valid = slices.Contains([]string{"Guest", "Member"}, field(value))
		case "sendInvitationMessage":
			valid = string(value) == "true" || string(value) == "false"
		case "resetRedemption":
			// A reset needs a guest user, and the directory has none.
			valid = string(value) == "false"
		case "invitedUserMessageInfo":
			valid = messageInfo(value)
		default:
			return "", "", unsupportedMember(name)
		}
		if !valid {
			return "", "", invalidMember(name)
		}
	}
	address = field(values["invitedUserEmailAddress"])
	parts := invitedAddress.FindStringSubmatch(address)
	if parts == nil || len(parts[1]) > longestName || !dnsName.MatchString(parts[1]) || !strings.Contains(parts[1], ".") {
		return "", "", invalidMember("invitedUserEmailAddress")
	}
	if !webURL(field(values["inviteRedirectUrl"])) {
		return "", "", invalidMember("inviteRedirectUrl")
	}
	return address, parts[1], nil
}

// The text of a message can have line breaks. The body limit bounds it.
// Copies to other recipients are refused, because no mail is sent.
func messageInfo(raw json.RawMessage) bool {
	values, ok := members(raw)
	for name, value := range values {
		var text *string
		if name != "customizedMessageBody" && name != "messageLanguage" || json.Unmarshal(value, &text) != nil {
			return false
		}
	}
	return ok
}

// invite answers POST /invitations. An invitation would create a guest, which
// this directory cannot do. Every request is refused and changes nothing. An
// existing user is named, as Graph does.
func (d *Directory) invite(w http.ResponseWriter, r *http.Request, media string, body []byte, g grant) {
	if !g.invite {
		refuse(w, 403)
		return
	}
	if r.URL.RawQuery != "" || media != "application/json" {
		refuse(w, 400)
		return
	}
	address, domain, err := invitation(body)
	if err != nil {
		refuseWith(w, 400, badRequest, err.Error())
		return
	}
	user, ok := d.member()
	if !ok {
		refuse(w, 503)
		return
	}
	mail, principal := user["mail"].(string), user["userPrincipalName"].(string)
	_, verified, _ := strings.Cut(mail, "@")
	switch {
	case strings.EqualFold(address, mail) || strings.EqualFold(address, principal):
		refuseWith(w, 400, "BadRequest", fmt.Sprintf(existingUserMessage, d.user))
	case strings.EqualFold(domain, verified):
		refuseWith(w, 400, "BadRequest", verifiedDomainMessage)
	default:
		refuseWith(w, 400, badRequest, noGuestMessage)
	}
}
