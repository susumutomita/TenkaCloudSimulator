package entragraph

import (
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// settings are the sign-on members of an application and its service
// principal. The JSON form is the stored one.
type settings struct {
	Identifiers  []string `json:"identifierUris,omitempty"`
	GroupClaims  string   `json:"groupMembershipClaims,omitempty"`
	TokenVersion int      `json:"requestedAccessTokenVersion,omitempty"`
	RedirectURIs []string `json:"redirectUris,omitempty"`
	HomePage     string   `json:"homePageUrl,omitempty"`
	LoginURL     string   `json:"loginUrl,omitempty"`
}

const (
	maxURI  = 256 // characters in one URI
	maxURIs = 256 // redirect URIs of one application
)

// A refusal is a Graph error for a request that the caller can correct.
type refusal string

func (r refusal) Error() string { return string(r) }

func unsupportedMember(name string) error {
	if len(name) > 64 || strings.IndexFunc(name, func(r rune) bool { return r > unicode.MaxASCII || !unicode.IsLetter(r) && r != '.' }) >= 0 {
		return refusal("The request has a property that this directory does not support.")
	}
	return refusal("Property '" + name + "' is not supported by this directory.")
}

func invalidMember(name string) error {
	return refusal("Invalid value specified for property '" + name + "' of resource.")
}

// patchApplication applies PATCH /applications/{id} to a copy. A member that
// is absent keeps its value, also inside api and web.
// https://learn.microsoft.com/graph/api/application-update
func (a *application) patchApplication(body []byte) error {
	values, ok := members(body)
	if !ok || len(values) == 0 {
		return refusal("A JSON object with at least one property is required.")
	}
	for name, value := range values {
		switch name {
		case "displayName":
			if a.Name = field(value); a.Name == "" {
				return invalidMember(name)
			}
		case "identifierUris":
			if a.Identifiers, ok = uris(value, identifierURI); !ok {
				return invalidMember(name)
			}
		case "groupMembershipClaims":
			if a.GroupClaims, ok = optional(value, groupClaims); !ok {
				return invalidMember(name)
			}
		case "api":
			api, ok := members(value)
			if !ok {
				return invalidMember(name)
			}
			for key, value := range api {
				if key != "requestedAccessTokenVersion" {
					return unsupportedMember("api." + key)
				}
				switch string(value) {
				case "null":
					a.TokenVersion = 0
				case "1":
					a.TokenVersion = 1
				case "2":
					a.TokenVersion = 2
				default:
					return invalidMember("api." + key)
				}
			}
		case "web":
			web, ok := members(value)
			if !ok {
				return invalidMember(name)
			}
			for key, value := range web {
				switch key {
				case "redirectUris":
					a.RedirectURIs, ok = uris(value, redirectURI)
				case "homePageUrl":
					a.HomePage, ok = optional(value, webURL)
				default:
					return unsupportedMember("web." + key)
				}
				if !ok {
					return invalidMember("web." + key)
				}
			}
		default:
			return unsupportedMember(name)
		}
	}
	return nil
}

// patchReplies applies the sign-on addresses of PATCH /servicePrincipals/{id}.
// The reply URLs belong to the application object. The service principal
// repeats them and cannot hold different ones.
func (a *application) patchReplies(name string, value json.RawMessage) error {
	if name == "loginUrl" {
		address, ok := optional(value, webURL)
		if !ok {
			return invalidMember(name)
		}
		a.LoginURL = address
		return nil
	}
	replies, ok := uris(value, redirectURI)
	if !ok {
		return invalidMember(name)
	}
	if !slices.Equal(slices.Sorted(slices.Values(replies)), slices.Sorted(slices.Values(a.RedirectURIs))) {
		return refusal("One or more properties on the service principal does not match the application object.")
	}
	return nil
}

func (s *settings) applicationFields(fields map[string]any) {
	fields["identifierUris"] = append([]string{}, s.Identifiers...)
	fields["groupMembershipClaims"] = textOrNull(s.GroupClaims)
	var version any
	if s.TokenVersion != 0 {
		version = s.TokenVersion
	}
	fields["api"] = map[string]any{"requestedAccessTokenVersion": version}
	fields["web"] = map[string]any{"homePageUrl": textOrNull(s.HomePage), "redirectUris": append([]string{}, s.RedirectURIs...)}
}

func (s *settings) principalFields(fields map[string]any, client string) {
	fields["replyUrls"] = append([]string{}, s.RedirectURIs...)
	fields["loginUrl"] = textOrNull(s.LoginURL)
	fields["servicePrincipalNames"] = append([]string{client}, s.Identifiers...)
}

func textOrNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// load accepts exactly what a request can store: the values pass the checks of
// a request, and saving them again gives the same text.
func (s *settings) load(text string) error {
	if json.Unmarshal([]byte(text), s) == nil && s.valid() {
		if again, err := json.Marshal(s); err == nil && string(again) == text {
			return nil
		}
	}
	return errors.New("invalid stored application settings")
}

func (s *settings) valid() bool {
	return s.TokenVersion >= 0 && s.TokenVersion <= 2 && distinct(s.Identifiers, identifierURI) && distinct(s.RedirectURIs, redirectURI) &&
		(s.GroupClaims == "" || groupClaims(s.GroupClaims)) && (s.HomePage == "" || webURL(s.HomePage)) && (s.LoginURL == "" || webURL(s.LoginURL))
}

// optional reads a string that null clears.
func optional(raw json.RawMessage, valid func(string) bool) (string, bool) {
	if string(raw) == "null" {
		return "", true
	}
	value := field(raw)
	return value, value != "" && valid(value)
}

func uris(raw json.RawMessage, valid func(string) bool) ([]string, bool) {
	var list []*string
	if string(raw) == "null" || json.Unmarshal(raw, &list) != nil {
		return nil, false
	}
	result := make([]string, 0, len(list))
	for _, item := range list {
		if item == nil {
			return nil, false
		}
		result = append(result, *item)
	}
	return result, distinct(result, valid)
}

func distinct(list []string, valid func(string) bool) bool {
	for i, item := range list {
		if !valid(item) || slices.Contains(list[:i], item) {
			return false
		}
	}
	return len(list) <= maxURIs
}

func groupClaims(value string) bool {
	return slices.Contains([]string{"None", "SecurityGroup", "DirectoryRole", "ApplicationGroup", "All"}, value)
}

// An identifier is compared as text and never resolved.
func identifierURI(value string) bool {
	u, ok := absoluteURI(value)
	if ok && (u.Scheme == "https" || u.Scheme == "http") {
		return webURL(value)
	}
	return ok && u.Host+u.Opaque+u.Path != ""
}

func webURL(value string) bool {
	u, ok := absoluteURI(value)
	if !ok || u.Scheme != "https" && u.Scheme != "http" || !webHost(u.Hostname()) {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return !strings.HasSuffix(u.Host, ":") && (u.Port() == "" || err == nil && port > 0)
}

// A DNS name in ASCII. The last label starts with a letter, so that a wrong
// IPv4 address is not a name.
var dnsName = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)*[A-Za-z](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func webHost(host string) bool {
	_, err := netip.ParseAddr(host)
	return err == nil || dnsName.MatchString(host)
}

// Redirect URIs are exact. Plain HTTP is for this computer only, and a
// wildcard would never match a request. Entra supports neither an IPv6 address
// nor an international domain name, whose ASCII form has a label with xn--.
// https://learn.microsoft.com/entra/identity-platform/reply-url
func redirectURI(value string) bool {
	u, ok := absoluteURI(value)
	if !ok || !webURL(value) || strings.ContainsAny(value, "[*#!$'(),;") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return !strings.Contains("."+host, ".xn--") && (u.Scheme == "https" || host == "localhost" || host == "127.0.0.1")
}

// uriForm is the grammar of RFC 3986, part by part, with the international
// characters of RFC 3987. url.Parse takes more and would only escape the rest.
// The authority is a host with an optional port. It has no user and no escape.
var uriForm = func() *regexp.Regexp {
	// One character of a host, of a path segment, and of a query or fragment.
	const host = `(?:[A-Za-z0-9._~!$&'()*+,;=-]|[^\x00-\x7F])`
	const segment, query = `(?:` + host + `|%[0-9A-Fa-f]{2}|[:@])`, `(?:` + host + `|%[0-9A-Fa-f]{2}|[:@/?])`
	const authority = `//(?:\[[0-9A-Fa-f:.]+\]|` + host + `*)(?::[0-9]*)?(?:/` + segment + `*)*`
	const path = `/?(?:` + segment + `+(?:/` + segment + `*)*)?`
	return regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:(?:` + authority + `|` + path + `)(?:\?` + query + `*)?(?:#` + query + `*)?$`)
}()

// international has the characters outside ASCII that RFC 3987 permits in a
// path. Of these, this directory refuses spaces and text direction marks.
func international(r rune) bool {
	const last = 0xFFFD // of the 65,536 characters in a plane
	return !unicode.IsSpace(r) && !unicode.Is(unicode.Bidi_Control, r) &&
		(r >= 0xA0 && r <= 0xD7FF || r >= 0xF900 && r <= 0xFDCF || r >= 0xFDF0 && r <= 0xFFEF ||
			r >= 0x10000 && r < 0xE0000 && r&0xFFFF <= last || r >= 0xE1000 && r <= 0xEFFFD)
}

func absoluteURI(value string) (*url.URL, bool) {
	if utf8.RuneCountInString(value) > maxURI || !uriForm.MatchString(value) ||
		strings.ContainsFunc(value, func(r rune) bool { return r > unicode.MaxASCII && !international(r) }) {
		return nil, false
	}
	u, err := url.Parse(value) // It checks an IPv6 address too.
	return u, err == nil
}
