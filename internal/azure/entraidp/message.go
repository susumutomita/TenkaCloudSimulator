package entraidp

import (
	"bytes"
	"compress/flate"
	"encoding/base64"
	"encoding/xml"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/crewjam/saml"
)

const (
	maxTenantMessage = 12 << 10
	samlProtocol     = "urn:oasis:names:tc:SAML:2.0:protocol"
	samlAssertion    = "urn:oasis:names:tc:SAML:2.0:assertion"
	xmlSignature     = "http://www.w3.org/2000/09/xmldsig#"
	xmlSpace         = " \t\r\n"
)

// redirectMessage decodes the HTTP-Redirect binding. Like Entra without
// required verification certificates, it does not check a signature, and
// nothing after this point treats the request as signed.
// https://learn.microsoft.com/entra/identity/enterprise-apps/howto-enforce-signed-saml-authentication
func redirectMessage(raw string) (document []byte, request tenantRequest, ok bool) {
	q, err := url.ParseQuery(raw)
	if err != nil || len(q["SAMLRequest"]) != 1 || q.Has("SAMLResponse") || len(q["RelayState"]) > 1 ||
		q.Has("SAMLEncoding") && !slices.Equal(q["SAMLEncoding"], []string{"urn:oasis:names:tc:SAML:2.0:bindings:URL-Encoding:DEFLATE"}) {
		return nil, request, false
	}
	request.relay, request.hasRelay = q.Get("RelayState"), q.Has("RelayState")
	// An HTML form cannot carry these characters unchanged.
	if !utf8.ValidString(request.relay) || strings.ContainsFunc(request.relay, unicode.IsControl) {
		return nil, request, false
	}
	// The binding has no line breaks, which the decoder would skip.
	encoded := q.Get("SAMLRequest")
	packed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || strings.ContainsAny(encoded, "\r\n") {
		return nil, request, false
	}
	rest := bytes.NewReader(packed)
	document, err = io.ReadAll(io.LimitReader(flate.NewReader(rest), maxTenantMessage+1))
	return document, request, err == nil && len(document) <= maxTenantMessage && rest.Len() == 0
}

// element is one XML element. A namespace declaration is an attribute in the
// space "xmlns", so that it is never mistaken for a value.
type element struct {
	name       xml.Name
	attributes map[xml.Name]string
	children   []*element
	text       string
}

func (e *element) attribute(name string) (string, bool) {
	value, present := e.attributes[xml.Name{Local: name}]
	return value, present
}

// child finds a member by its local name. readMessage has checked the
// namespaces, and that only a SessionIndex can occur twice.
func (e *element) child(name string) *element {
	for _, child := range e.children {
		if child.name.Local == name {
			return child
		}
	}
	return nil
}

// readDocument reads one whole XML document. It is as strict as encoding/xml
// and adds what that package leaves to its caller.
func readDocument(document []byte) (*element, bool) {
	document = bytes.TrimPrefix(document, []byte("\ufeff")) // encoding/xml does not know the mark.
	decoder := xml.NewDecoder(bytes.NewReader(document))
	outside := &element{}
	open := []*element{outside}
	for {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		if err == io.EOF && len(outside.children) == 1 {
			return outside.children[0], true
		}
		if err != nil {
			return nil, false
		}
		parent := open[len(open)-1]
		switch token := token.(type) {
		case xml.Directive: // A document type.
			return nil, false
		case xml.ProcInst:
			if strings.EqualFold(token.Target, "xml") && start != 0 {
				return nil, false
			}
		case xml.CharData:
			// Neither a reference nor a CDATA section can be outside the root.
			if parent == outside && len(bytes.Trim(document[start:decoder.InputOffset()], xmlSpace)) > 0 {
				return nil, false
			}
			parent.text += string(token)
		case xml.EndElement:
			open = open[:len(open)-1]
		case xml.StartElement:
			e, ok := readElement(token)
			if !ok {
				return nil, false
			}
			parent.children, open = append(parent.children, e), append(open, e)
		}
	}
}

func readElement(token xml.StartElement) (*element, bool) {
	e := &element{name: token.Name, attributes: map[xml.Name]string{}}
	known := declared(token.Name)
	for _, a := range token.Attr {
		if _, repeated := e.attributes[a.Name]; repeated {
			return nil, false
		}
		e.attributes[a.Name] = a.Value
		known = known && (a.Name.Space == "xmlns" || declared(a.Name))
	}
	return e, known
}

// The decoder leaves a prefix without a declaration in the place of the
// namespace. Every namespace in use has a colon. A relative one is refused too.
func declared(name xml.Name) bool {
	return name.Space == "" || strings.Contains(name.Space, ":")
}

// requestMembers lists the permitted members of each message in the order of
// the SAML schema. Everything else is refused. Entra refuses a Subject. A
// RequestedAuthnContext and a Scoping would need a choice of methods and a
// proxy. The content of Signature, Extensions and Conditions is not looked at.
// https://learn.microsoft.com/entra/identity-platform/single-sign-on-saml-protocol
// https://learn.microsoft.com/entra/identity-platform/single-sign-out-saml-protocol
var requestMembers = map[xml.Name][]xml.Name{
	{Space: samlProtocol, Local: "AuthnRequest"}: {{Space: samlAssertion, Local: "Issuer"}, {Space: xmlSignature, Local: "Signature"},
		{Space: samlProtocol, Local: "Extensions"}, {Space: samlProtocol, Local: "NameIDPolicy"}, {Space: samlAssertion, Local: "Conditions"}},
	{Space: samlProtocol, Local: "LogoutRequest"}: {{Space: samlAssertion, Local: "Issuer"}, {Space: xmlSignature, Local: "Signature"},
		{Space: samlProtocol, Local: "Extensions"}, {Space: samlAssertion, Local: "NameID"}, {Space: samlProtocol, Local: "SessionIndex"}},
}

// An xs:ID has no colon. The time of a request is in UTC. As in Entra, it can
// be old.
var (
	messageID    = regexp.MustCompile(`^[_A-Za-z][A-Za-z0-9_.-]{0,127}$`)
	issueInstant = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z$`)
)

func readMessage(document []byte) (*element, bool) {
	root, ok := readDocument(document)
	if !ok || strings.Trim(root.text, xmlSpace) != "" {
		return nil, false
	}
	members := requestMembers[root.name]
	for _, member := range root.children {
		at := slices.Index(members, member.name)
		if at < 0 {
			return nil, false
		}
		if members = members[at:]; member.name.Local != "SessionIndex" {
			members = members[1:]
		}
		switch member.name.Local {
		case "Issuer", "NameID", "SessionIndex":
			ok = ok && member.text != "" && len(member.children) == 0
		case "NameIDPolicy":
			ok = ok && strings.Trim(member.text, xmlSpace) == "" && len(member.children) == 0
		}
	}
	version, _ := root.attribute("Version")
	id, _ := root.attribute("ID")
	issued, _ := root.attribute("IssueInstant")
	_, err := time.Parse(time.RFC3339, issued)
	return root, ok && root.child("Issuer") != nil && version == "2.0" && messageID.MatchString(id) &&
		issueInstant.MatchString(issued) && err == nil && !strings.HasPrefix(issued, "0000")
}

// flag reads an optional xs:boolean.
func (e *element) flag(name string) (value, ok bool) {
	text, present := e.attribute(name)
	switch strings.Trim(text, xmlSpace) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	}
	return false, !present
}

// nonempty reads an optional attribute that must have a value.
func (e *element) nonempty(name string, value *string) bool {
	text, present := e.attribute(name)
	*value = text
	return !present || text != ""
}

// readAuthnRequest follows the request rules of Entra's SAML protocol.
// Attributes that the protocol says are ignored are not looked at.
func readAuthnRequest(root *element, request *tenantRequest) bool {
	request.id, _ = root.attribute("ID")
	request.entityID = root.child("Issuer").text
	// A passive sign-in needs a session, which does not exist here.
	passive, ok := root.flag("IsPassive")
	_, force := root.flag("ForceAuthn")
	if !ok || passive || !force || !root.nonempty("AssertionConsumerServiceURL", &request.acs) {
		return false
	}
	if policy := root.child("NameIDPolicy"); policy != nil {
		_, create := policy.flag("AllowCreate")
		if !create || !policy.nonempty("Format", &request.nameFormat) || !policy.nonempty("SPNameQualifier", &request.qualifier) {
			return false
		}
	}
	switch saml.NameIDFormat(request.nameFormat) {
	case "", saml.PersistentNameIDFormat, saml.UnspecifiedNameIDFormat, saml.EmailAddressNameIDFormat, saml.TransientNameIDFormat:
		return true
	}
	return false
}
