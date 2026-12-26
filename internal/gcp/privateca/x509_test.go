package privateca

import (
	"encoding/json"
	"reflect"
	"testing"
)

// A certificate has all that its config asks for, and its description says the
// same again.
func TestConfigOfACertificateIsDescribed(t *testing.T) {
	s := start(t, "", begin)
	s.authority("root", selfSigned, object{"tier": "ENTERPRISE"}, object{})
	s.call(200, "POST", "caPools/root/certificateAuthorities/root:enable", nil)
	_, public := newKey(t)
	id := func(numbers ...int) object { return object{"objectIdPath": numbers} }
	attribute := func(kind, value string) object { return object{"type": kind, "value": value} }
	config := func() object {
		return object{"publicKey": public,
			"subjectConfig": object{
				"subject": object{"rdnSequence": []object{{"attributes": []object{attribute("ORGANIZATION", "Test")}},
					{"attributes": []object{attribute("COMMON_NAME", "a"), {"objectId": id(1, 2, 3, 4), "value": "own"}}}}},
				"subjectAltName": object{"dnsNames": []string{"*.example.com"}, "emailAddresses": []string{"a@example.com"},
					"ipAddresses": []string{"192.0.2.1", "2001:db8::1"}, "uris": []string{"https://example.com/a"}},
			},
			"x509Config": object{
				"caOptions": object{"isCa": true, "maxIssuerPathLength": 0},
				"keyUsage": object{"baseKeyUsage": object{"digitalSignature": true, "certSign": true},
					"extendedKeyUsage": object{"serverAuth": true}, "unknownExtendedKeyUsages": []object{id(1, 2, 3, 5)}},
				"policyIds": []object{id(1, 2, 3, 6)}, "aiaOcspServers": []string{"http://ocsp.example.com"},
				"nameConstraints": object{"critical": true, "permittedDnsNames": []string{"example.com"}, "excludedDnsNames": []string{"b.example.com"},
					"permittedIpRanges": []string{"192.0.2.0/24"}, "excludedIpRanges": []string{"198.51.100.0/24"},
					"permittedEmailAddresses": []string{"example.com"}, "excludedEmailAddresses": []string{"b.example.com"},
					"permittedUris": []string{"example.com"}, "excludedUris": []string{"b.example.com"}},
				"additionalExtensions": []object{{"objectId": id(1, 2, 3, 7), "value": []byte{5, 0}}},
			}}
	}
	made := s.call(200, "POST", "caPools/root/certificates?certificateId=all", object{"lifetime": "3600s", "config": config()})
	description := made["certificateDescription"].(object)
	same := func(member string, got, want any) {
		t.Helper()
		raw, _ := json.Marshal(want)
		var plain any
		_ = json.Unmarshal(raw, &plain)
		if !reflect.DeepEqual(got, plain) {
			t.Errorf("%s is %v, want %v", member, got, plain)
		}
	}
	given := config()
	names := description["subjectDescription"].(object)
	same("subject", names["subject"], given["subjectConfig"].(object)["subject"])
	same("subjectAltName", names["subjectAltName"], given["subjectConfig"].(object)["subjectAltName"])
	same("x509Description", description["x509Description"], given["x509Config"])

	for text, change := range map[string]func(subject, x509 object){
		"rdnSequence or": func(n, _ object) { n["subject"].(object)["commonName"] = "b" },
		"either a type or": func(n, _ object) {
			n["subject"] = object{"rdnSequence": []object{{"attributes": []object{{"value": "a"}}}}}
		},
		"has attributes":       func(n, _ object) { n["subject"] = object{"rdnSequence": []object{{}}} },
		"numbers of an object": func(_, x object) { x["policyIds"] = []object{id(3, 1)} },
		"The type of an attribute": func(n, _ object) {
			n["subject"] = object{"rdnSequence": []object{{"attributes": []object{attribute("COLOR", "red")}}}}
		},
		"dnsNames must hold":          func(n, _ object) { n["subjectAltName"] = object{"dnsNames": []string{"a b"}} },
		"emailAddresses must hold":    func(n, _ object) { n["subjectAltName"] = object{"emailAddresses": []string{"a"}} },
		"ipAddresses must hold":       func(n, _ object) { n["subjectAltName"] = object{"ipAddresses": []string{"a"}} },
		"uris must hold":              func(n, _ object) { n["subjectAltName"] = object{"uris": []string{"/a"}} },
		"maxIssuerPathLength must be": func(_, x object) { x["caOptions"] = object{"isCa": false, "maxIssuerPathLength": 1} },
		"CIDR notation":               func(_, x object) { x["nameConstraints"] = object{"permittedIpRanges": []string{"192.0.2.1"}} },
		"must be in CIDR":             func(_, x object) { x["nameConstraints"] = object{"excludedIpRanges": []string{"a"}} },
		"not a URL with a host":       func(_, x object) { x["aiaOcspServers"] = []string{"a"} },
		"at most 10 URLs":             func(_, x object) { x["aiaOcspServers"] = make([]string, 11) },
		"another member describes": func(_, x object) {
			x["additionalExtensions"] = []object{{"objectId": id(2, 5, 29, 15), "value": []byte{5, 0}}}
		},
		"the 2 to 32 numbers": func(_, x object) { x["additionalExtensions"] = []object{{"objectId": id(1), "value": []byte{5, 0}}} },
		"identifier":          func(_, x object) { x["keyUsage"] = object{"unknownExtendedKeyUsages": []object{id(1, 40)}} },
	} {
		wrong := config()
		change(wrong["subjectConfig"].(object), wrong["x509Config"].(object))
		s.refused("INVALID_ARGUMENT", text, "POST", "caPools/root/certificates?certificateId=wrong", object{"lifetime": "3600s", "config": wrong})
	}
}
