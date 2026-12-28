package aws

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// hostedZones are the hosted zones of Amazon Route 53 that the account of the
// operator already has. Route 53 chooses the ID of a new zone, so a template that
// names an existing one fits no zone that somebody creates in the AWS Emulator.
// Tenka creates each zone there and puts one ID in the place of the other: the
// emulator's in templates and in requests for Route 53, the stated one in the
// answers of Route 53.
type hostedZones struct {
	emulator *localEmulator
	names    map[string]string // the stated ID to the domain name

	creating gate
	local    map[string]string // the stated ID to the emulator's
	stated   map[string]string // the other way
}

var (
	statedZone = regexp.MustCompile(`^(Z[A-Z0-9]{1,31})=((?:[a-z0-9_-]{1,63}\.)+[a-z0-9-]{2,63})\.?$`)
	zoneWord   = regexp.MustCompile(`\bZ[A-Z0-9]{1,31}\b`)
)

// UseHostedZones takes <hosted zone ID>=<domain name> assignments. Call it after
// ConfigureProvisioning.
func (routes *ServiceRoutes) UseHostedZones(zones []string) error {
	if len(zones) == 0 {
		return nil
	}
	if routes == nil || routes.provisioner == nil || !routes.delegated("route53") {
		return errors.New("--hosted-zone requires Amazon Route 53 and CloudFormation in the AWS Emulator, and a policy that lets tenka provision a type")
	}
	names := map[string]string{}
	for _, zone := range zones {
		parts := statedZone.FindStringSubmatch(zone)
		if parts == nil || names[parts[1]] != "" {
			return errors.New("expected distinct --hosted-zone <hosted zone ID>=<domain name> assignments")
		}
		names[parts[1]] = parts[2] + "."
	}
	routes.provisioner.zones = &hostedZones{emulator: routes.emulator, names: names}
	return nil
}

// ready returns both directions after every zone exists. A later process finds
// the zones of an earlier one by their caller reference.
func (z *hostedZones) ready(ctx context.Context) (local, stated map[string]string, err error) {
	release, err := z.creating.write(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	if z.local != nil {
		return z.local, z.stated, nil
	}
	local, stated = map[string]string{}, map[string]string{}
	for id, name := range z.names {
		if local[id], err = z.zone(ctx, id, name); err != nil {
			return nil, nil, fmt.Errorf("tenka cannot create the hosted zone %s in the AWS Emulator: %w", id, err)
		}
		stated[local[id]] = id
	}
	z.local, z.stated = local, stated
	return local, stated, nil
}

func (z *hostedZones) zone(ctx context.Context, id, name string) (string, error) {
	type zone struct{ Id, Name, CallerReference string }
	const root = "/2013-04-01/hostedzone"
	reference := "tenka-hosted-zone-" + id
	call := func(method, path string, query url.Values, body []byte, wanted int, answer any) error {
		response, err := z.emulator.signedWith(ctx, signer{z.emulator.key, z.emulator.secret, ""}, "us-east-1", "route53", method, path, query, http.Header{"Content-Type": {"application/xml"}}, body)
		data, status, err := readEmulatorObject(response, err, routeObjectLimit)
		if err == nil && (status != wanted || xml.Unmarshal(data, answer) != nil) {
			err = errors.New("HTTP " + strconv.Itoa(status) + " " + errorCode(http.Header{}, data))
		}
		return err
	}
	var present struct {
		Zones []zone `xml:"HostedZones>HostedZone"`
	}
	if err := call(http.MethodGet, root+"sbyname", url.Values{"dnsname": {name}}, nil, http.StatusOK, &present); err != nil {
		return "", err
	}
	for _, found := range present.Zones {
		if found.Name == name && found.CallerReference == reference {
			return strings.TrimPrefix(found.Id, "/hostedzone/"), nil
		}
	}
	body, err := xml.Marshal(struct {
		XMLName               xml.Name `xml:"https://route53.amazonaws.com/doc/2013-04-01/ CreateHostedZoneRequest"`
		Name, CallerReference string
	}{Name: name, CallerReference: reference})
	if err != nil {
		return "", err
	}
	var created struct{ HostedZone zone }
	if err := call(http.MethodPost, root, nil, body, http.StatusCreated, &created); err != nil {
		return "", err
	}
	local := strings.TrimPrefix(created.HostedZone.Id, "/hostedzone/")
	if zoneWord.FindString(local) != local || local == "" {
		return "", errors.New("the answer has no ID")
	}
	return local, nil
}

// exchange replaces each word that is a key of ids.
func exchange(text []byte, ids map[string]string) []byte {
	return zoneWord.ReplaceAllFunc(text, func(word []byte) []byte {
		if other, ok := ids[string(word)]; ok {
			return []byte(other)
		}
		return word
	})
}

// mentions reports whether a word of text is a key of ids.
func mentions[V any](text []byte, ids map[string]V) bool {
	for _, word := range zoneWord.FindAll(text, -1) {
		if _, ok := ids[string(word)]; ok {
			return true
		}
	}
	return false
}

// localize returns a text of a stack with the emulator's IDs. It is the text
// itself if that names none of the zones.
func (z *hostedZones) localize(ctx context.Context, text []byte) ([]byte, error) {
	if z == nil || !mentions(text, z.names) {
		return text, nil
	}
	local, _, err := z.ready(ctx)
	if err != nil {
		return nil, err
	}
	return exchange(text, local), nil
}

// localizeParameters does the same for the values of the parameters of a stack.
func (z *hostedZones) localizeParameters(ctx context.Context, form url.Values, body []byte) ([]byte, error) {
	if z == nil {
		return body, nil
	}
	for name, values := range maps.Clone(form) {
		if !strings.HasPrefix(name, "Parameters.member.") || !strings.HasSuffix(name, ".ParameterValue") {
			continue
		}
		value, err := z.localize(ctx, []byte(values[0]))
		if err != nil {
			return nil, err
		}
		if string(value) != values[0] {
			form.Set(name, string(value))
			body = []byte(form.Encode())
		}
	}
	return body, nil
}

// zonesFor returns the zones that a request for this service can name, or nil.
func (routes *ServiceRoutes) zonesFor(service string) *hostedZones {
	if service != "route53" || routes.provisioner == nil {
		return nil
	}
	return routes.provisioner.zones
}

// enter returns a request for Route 53 with the emulator's IDs, its body and a
// writer that states the caller's IDs in the answer. A caller that has the
// emulator's ID, for example from an output of a stack, gets that one back. The
// caller of enter has verified the request, and calls leave after the answer.
func (z *hostedZones) enter(ctx context.Context, w http.ResponseWriter, r *http.Request, body []byte) (http.ResponseWriter, *http.Request, []byte, func(), error) {
	local, stated, err := z.ready(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	target := *r.URL
	question := append([]byte(target.Path+"?"+target.RawQuery+"\n"), body...)
	target.Path, target.RawPath, target.RawQuery = string(exchange([]byte(target.Path), local)), string(exchange([]byte(target.RawPath), local)), string(exchange([]byte(target.RawQuery), local))
	body = exchange(body, local)
	r = r.Clone(ctx)
	r.URL, r.Body, r.ContentLength = &target, io.NopCloser(bytes.NewReader(body)), int64(len(body))
	if r.Header.Get("Content-Length") != "" {
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	if r.Header.Get("X-Amz-Content-Sha256") != "" {
		r.Header.Set("X-Amz-Content-Sha256", payloadHash(body))
	}
	if mentions(question, stated) {
		return w, r, body, func() {}, nil
	}
	held := &heldResponse{ResponseWriter: w}
	return held, r, body, func() {
		answer := exchange(held.body.Bytes(), stated)
		held.body.Reset()
		held.body.Write(answer)
		held.Header().Del("Content-Length")
		if location := held.Header().Get("Location"); location != "" {
			held.Header().Set("Location", string(exchange([]byte(location), stated)))
		}
		held.send()
	}, nil
}

// signAgain gives a changed request the signature of its caller. The host, the
// time and the list of signed headers stay.
func signAgain(r *http.Request, sig sdkSignature, as signer, body []byte) (sdkSignature, error) {
	path, query, ok := canonicalTarget(sig.service, r.URL)
	if !ok {
		return sig, errors.New("invalid query")
	}
	mac := signatureMAC(sig, as.secret, r.Header.Get("X-Amz-Date"), r.Method, path, query, signedHeaderBlock(r, strings.Split(sig.headers, ";")), payloadHash(body))
	sig.signature = hex.EncodeToString(mac)
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", sig.key, sig.scope, sig.headers, sig.signature))
	return sig, nil
}
