package mediacdn

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// The formats of https://docs.cloud.google.com/media-cdn/docs/generate-signatures.

// signature is a signature that a request carries.
type signature struct {
	fields    map[string]string // the signed fields by name
	signed    []string          // the values that may be signed, one of which must be
	value     []byte
	malformed bool
}

const tokenSegment = "/edge-cache-token="

// withoutToken returns a path without its signed path component, and what
// comes before the component and in it. The component ends at the next slash.
func withoutToken(path string) (rest, before, token string) {
	before, after, found := strings.Cut(path, tokenSegment)
	if !found {
		return path, "", ""
	}
	token, rest, _ = strings.Cut(after, "/")
	return before + "/" + rest, before + "/", token
}

// fields reads the signed fields, in the documented order, and the signature
// that ends them. It also returns the text that is signed.
func fields(text, separator string) (*signature, string) {
	s := &signature{fields: map[string]string{}, malformed: true}
	signed, last, found := strings.Cut(text, separator+"Signature=")
	names := []string{}
	for part := range strings.SplitSeq(signed, separator) {
		name, value, _ := strings.Cut(part, "=")
		if _, repeated := s.fields[name]; repeated || value == "" {
			return s, ""
		}
		s.fields[name] = value
		names = append(names, name)
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == "HeaderName" || name == "HeaderValue" || name == "IPRanges" })
	if len(names) > 0 && names[0] == "URLPrefix" {
		names = names[1:]
	}
	if text, err := url.PathUnescape(last); err == nil {
		last = text
	}
	value, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(last, "="))
	_, named := s.fields["HeaderName"]
	_, valued := s.fields["HeaderValue"]
	required := strings.HasPrefix(strings.TrimPrefix(signed, "URLPrefix="+s.fields["URLPrefix"]+separator), "Expires="+s.fields["Expires"]+separator+"KeyName=")
	s.malformed = !found || err != nil || len(value) != ed25519.SignatureSize || !slices.Equal(names, []string{"Expires", "KeyName"}) || !required || valued && !named
	s.value = value
	return s, signed
}

// readSignature finds the signature of a request and removes it from its URL.
// raw is the path as it was sent, token the path component that was found in it.
func readSignature(a *asked, raw, before, token string) *signature {
	origins := []string{"https://" + a.host, "http://" + a.host}
	at := slices.IndexFunc(parameters(a.query), func(p parameter) bool { return p.name == "URLPrefix" || p.name == "Expires" })
	switch {
	case token != "":
		s, signed := fields(token, "&")
		if s.fields["URLPrefix"] != "" {
			s.malformed = true
		}
		for _, origin := range origins {
			s.signed = append(s.signed, origin+strings.TrimSuffix(before, "/")+tokenSegment+signed)
		}
		// The component gives access to what is below it, also after dot segments.
		s.malformed = s.malformed || !strings.HasPrefix(a.path, normalize(before))
		return s
	case at >= 0:
		list := strings.Split(a.query, "&")
		list = slices.DeleteFunc(list, func(text string) bool { return text == "" })
		s, signed := fields(strings.Join(list[at:], "&"), "&")
		if _, prefix := s.fields["URLPrefix"]; prefix {
			s.signed = []string{signed}
		} else {
			for _, origin := range origins {
				all, _, _ := strings.Cut(a.query, "&Signature=")
				s.signed = append(s.signed, origin+raw+"?"+all)
			}
		}
		a.query = strings.Join(list[:at], "&")
		return s.within(a)
	}
	for _, line := range a.header.Values("Cookie") {
		for text := range strings.SplitSeq(line, ";") {
			if value, found := strings.CutPrefix(strings.TrimSpace(text), "Edge-Cache-Cookie="); found {
				s, signed := fields(strings.Trim(value, `"`), ":")
				s.signed = []string{signed}
				if s.fields["URLPrefix"] == "" {
					s.malformed = true
				}
				return s.within(a)
			}
		}
	}
	return nil
}

// within checks that the URL begins with the signed prefix, if there is one.
// Only the host and the path of the prefix count, and no port.
func (s *signature) within(a *asked) *signature {
	encoded, given := s.fields["URLPrefix"]
	if !given || s.malformed {
		return s
	}
	prefix, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
	scheme, rest, found := strings.Cut(string(prefix), "://")
	host, path, _ := strings.Cut(rest, "/")
	if at := strings.LastIndexByte(host, ':'); at >= 0 {
		host = host[:at]
	}
	address := a.path
	if a.query != "" {
		address += "?" + a.query
	}
	s.malformed = err != nil || !found || scheme != "https" && scheme != "http" || strings.ToLower(host) != a.host || !strings.HasPrefix(address, "/"+path)
	return s
}

// refuses returns why a signature does not give access, or "".
func (s *signature) refuses(a *asked, p *cdnPolicy, keyset string, keys []publicKey, now int64, client netip.Addr) string {
	if s == nil {
		return "The route requires a signed request and this one has no signature."
	}
	if s.malformed {
		return "The signature is malformed or does not cover this URL."
	}
	if s.fields["KeyName"] != keyset {
		return "KeyName is not the name of the keyset of the route."
	}
	expires, err := strconv.ParseInt(s.fields["Expires"], 10, 64)
	if err != nil || now > expires {
		return "The signature has expired."
	}
	if most, limited := seconds(p.SignedRequestMaximumExpirationTTL); limited && expires-now > most {
		return "The signature expires later than signedRequestMaximumExpirationTtl allows."
	}
	if !slices.ContainsFunc(keys, func(key publicKey) bool {
		return slices.ContainsFunc(s.signed, func(text string) bool {
			public := key.bytes()
			return public != nil && ed25519.Verify(public, []byte(text), s.value)
		})
	}) {
		return "No public key of the keyset verifies the signature."
	}
	if name, given := s.fields["HeaderName"]; given {
		value, present := a.headerValue(name)
		signed, bound := s.fields["HeaderValue"]
		if text, err := url.PathUnescape(signed); err == nil {
			signed = text
		}
		if !present || name != strings.ToLower(name) || bound && value != signed {
			return "The request does not have the signed header."
		}
	}
	if encoded, given := s.fields["IPRanges"]; given {
		text, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
		ranges := strings.Split(string(text), ",")
		if err != nil || len(ranges) > 5 || !slices.ContainsFunc(ranges, func(text string) bool {
			network, err := netip.ParsePrefix(text)
			return err == nil && network.Contains(client)
		}) {
			return "The address of the client is not in the signed IPRanges."
		}
	}
	return ""
}
