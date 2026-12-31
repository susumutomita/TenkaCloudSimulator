package aws

import (
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const testZone, localZone = "Z0123456789TIDE", "ZLOCAL7"

// zoneFront is an account with one stated hosted zone, whose emulator repeats the
// path and the body of a request.
func zoneFront(t *testing.T) (front func(*http.Request) (int, http.Header, string), routes *ServiceRoutes, operator string, created *atomic.Int32) {
	created = &atomic.Int32{}
	server, routes, operator, seen := relayFront(t, []string{"route53", "cloudformation"}, func(w http.ResponseWriter, r *http.Request) {
		zone := "<HostedZone><Id>/hostedzone/" + localZone + "</Id><Name>tide.example.</Name><CallerReference>tenka-hosted-zone-" + testZone + "</CallerReference></HostedZone>"
		switch {
		case r.URL.Path == "/2013-04-01/hostedzonesbyname" && created.Load() == 0:
			_, _ = w.Write([]byte("<ListHostedZonesByNameResponse><HostedZones/></ListHostedZonesByNameResponse>"))
		case r.URL.Path == "/2013-04-01/hostedzonesbyname":
			_, _ = w.Write([]byte("<ListHostedZonesByNameResponse><HostedZones>" + zone + "</HostedZones></ListHostedZonesByNameResponse>"))
		case r.URL.Path == "/2013-04-01/hostedzone":
			created.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("<CreateHostedZoneResponse>" + zone + "</CreateHostedZoneResponse>"))
		default:
			_, _ = w.Write([]byte("<Answer>" + r.URL.Path + "</Answer>"))
		}
	})
	routes.provisioner = &stackProvisioner{types: provision.Types, emulator: routes.emulator, local: map[string]string{}}
	if err := routes.UseHostedZones([]string{testZone + "=tide.example"}); err != nil {
		t.Fatal(err)
	}
	return func(r *http.Request) (int, http.Header, string) {
		status, header, answer := deliver(t, server, r)
		calls := seen()
		return status, header, calls[len(calls)-1].uri + " " + calls[len(calls)-1].body + " " + answer
	}, routes, operator, created
}

func TestRequestsNameAStatedHostedZone(t *testing.T) {
	front, routes, operator, created := zoneFront(t)
	role := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
	grantRole(t, routes, role, time.Now().Add(time.Hour))
	const records = "/2013-04-01/hostedzone/"
	for name, test := range map[string]struct {
		as          signer
		zone, shown string
	}{
		"the operator":            {signer{key: "TCSIMOPERATOR", secret: operator}, testZone, testZone},
		"a role":                  {role, testZone, testZone},
		"the ID of the emulator":  {role, localZone, localZone},
		"another zone of anybody": {role, "ZOTHER", "ZOTHER"},
	} {
		path := records + test.zone + "/rrset"
		headers := map[string]string{"Content-Type": "application/xml"}
		if test.as.token != "" {
			headers["X-Amz-Security-Token"] = test.as.token
		}
		status, header, got := front(signedAs(test.as.key, test.as.secret, "route53", "POST", path, path, "", headers, []byte("<Alias>"+test.zone+"</Alias>")))
		sent := strings.Replace(test.zone, testZone, localZone, 1)
		if want := records + sent + "/rrset <Alias>" + sent + "</Alias> <Answer>" + records + test.shown + "/rrset</Answer>"; status != 200 || got != want {
			t.Errorf("%s: %d %v\n%s\n%s", name, status, header, got, want)
		}
	}
	forged := signedAs(role.key, "another-secret", "route53", "GET", records+testZone, records+testZone, "", map[string]string{"X-Amz-Security-Token": role.token}, nil)
	if status, _, _ := front(forged); status != http.StatusForbidden {
		t.Error("a forged signature reached the zone", status)
	}
	// Another process finds the zone of this one.
	routes.provisioner.zones = nil
	if err := routes.UseHostedZones([]string{testZone + "=tide.example."}); err != nil {
		t.Fatal(err)
	}
	if local, _, err := routes.provisioner.zones.ready(t.Context()); err != nil || local[testZone] != localZone || created.Load() != 1 {
		t.Error(local, created.Load(), err)
	}
}

func TestATemplateNamesAStatedHostedZone(t *testing.T) {
	_, routes, _, created := zoneFront(t)
	const plain = `{"Resources":{"Topic":{"Type":"AWS::SNS::Topic"}}}`
	if rendered, err := routes.provisioner.render(t.Context(), "us-east-1", "tide", []byte(plain), stackInput{}); err != nil || rendered != nil || created.Load() != 0 {
		t.Error("a template without the zone changed", string(rendered), err)
	}
	source := []byte("Resources:\n  Tide: # the zone " + testZone + "\n    Type: AWS::Route53::RecordSet\n    Properties: {HostedZoneId: " + testZone + ", Name: tide.example, Type: A, Comment: X" + testZone + "}\n")
	rendered, err := routes.provisioner.render(t.Context(), "us-east-1", "tide", source, stackInput{})
	if err != nil || !strings.Contains(string(rendered), `"HostedZoneId":"`+localZone+`"`) || !strings.Contains(string(rendered), `"Comment":"X`+testZone+`"`) {
		t.Fatal(string(rendered), err)
	}
	if original, ok := provision.Original(rendered, routes.emulator.secret); !ok || string(original) != string(source) {
		t.Error("the caller gets another template back", string(original))
	}
	form := url.Values{"Parameters.member.1.ParameterKey": {testZone}, "Parameters.member.1.ParameterValue": {testZone}}
	body, err := routes.provisioner.zones.localizeParameters(t.Context(), form, nil)
	if err != nil || string(body) != "Parameters.member.1.ParameterKey="+testZone+"&Parameters.member.1.ParameterValue="+localZone {
		t.Error(string(body), err)
	}
	for _, zones := range [][]string{{"tide.example"}, {"Z1=tide"}, {"z1=tide.example"}, {"Z1=tide.example", "Z1=ebb.example"}} {
		if routes.UseHostedZones(zones) == nil {
			t.Error("accepted", zones)
		}
	}
	routes.external["route53"] = false
	if routes.UseHostedZones([]string{"Z1=tide.example"}) == nil {
		t.Error("accepted a zone without Route 53 in the emulator")
	}
}
