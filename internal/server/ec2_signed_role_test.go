package server

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A role session changes the security group of a stack when its policy allows that
// for the tags of the group.
func TestSignedRoleChangesTheTaggedGroupOfAStack(t *testing.T) {
	h, closeStore, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeStore() })
	a, err := NewAccess(h, strings.Repeat("o", 64), false)
	if err != nil {
		t.Fatal(err)
	}
	role, err := a.sdk.Issue(aws.STSSessionRequest{Principal: "participant", RoleARN: "arn:aws:iam::000000000000:role/participant", RoleID: "AROA-participant", SessionName: "player", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil }, Snapshot: func(context.Context) (core.Policy, error) {
			return core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:Describe*","Resource":"*"},
				{"Effect":"Allow","Action":["ec2:RevokeSecurityGroupIngress","ec2:AuthorizeSecurityGroupIngress"],"Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/team":"blue"}}},
				{"Effect":"Allow","Action":"ec2:RevokeSecurityGroupIngress","Resource":"*","Condition":{"StringEquals":{"ec2:ResourceTag/team":"green"}}}]}`))
		}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(key, secret, token, service, version string, status int, pairs ...string) string {
		t.Helper()
		form := url.Values{"Version": {version}}
		for i := 0; i < len(pairs); i += 2 {
			form.Set(pairs[i], pairs[i+1])
		}
		r := httptest.NewRequest("POST", "http://127.0.0.1:4566/", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, signSDKRequest(r, form.Encode(), key, secret, token, service))
		if w.Code != status {
			t.Fatalf("%v: %d %s", pairs, w.Code, w.Body)
		}
		return w.Body.String()
	}
	operator := func(service, version string, pairs ...string) string {
		t.Helper()
		return call("TCSIMOPERATOR", strings.Repeat("o", 64), "", service, version, 200, pairs...)
	}
	player := func(status int, pairs ...string) string {
		t.Helper()
		return call(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, "ec2", "2016-11-15", status, pairs...)
	}
	for _, team := range []string{"blue", "green", "red"} {
		operator("cloudformation", "2010-05-15", "Action", "CreateStack", "StackName", team, "TemplateBody", `{"Resources":{"Vpc":{"Type":"AWS::EC2::VPC","Properties":{"CidrBlock":"10.99.0.0/16"}},
			"Sg":{"Type":"AWS::EC2::SecurityGroup","Properties":{"VpcId":{"Ref":"Vpc"},"GroupDescription":"`+team+`","Tags":[{"Key":"team","Value":"`+team+`"}],"SecurityGroupIngress":[{"IpProtocol":"tcp","FromPort":22,"ToPort":22,"CidrIp":"0.0.0.0/0"}]}}}}`)
	}
	groups := func() map[string][]string { // group ID and open ports by description
		var answer struct {
			Groups []struct {
				ID          string `xml:"groupId"`
				Description string `xml:"groupDescription"`
				Ports       []int  `xml:"ipPermissions>item>fromPort"`
			} `xml:"securityGroupInfo>item"`
		}
		if err := xml.Unmarshal([]byte(player(200, "Action", "DescribeSecurityGroups")), &answer); err != nil {
			t.Fatal(err)
		}
		all := map[string][]string{}
		for _, group := range answer.Groups {
			all[group.Description] = []string{group.ID, fmt.Sprint(group.Ports)}
		}
		return all
	}
	before := groups()
	ssh := func(action, team string) []string {
		return []string{"Action", action, "GroupId", before[team][0], "IpPermissions.1.IpProtocol", "tcp", "IpPermissions.1.FromPort", "22", "IpPermissions.1.ToPort", "22", "IpPermissions.1.IpRanges.1.CidrIp", "0.0.0.0/0"}
	}
	if answer := player(403, ssh("RevokeSecurityGroupIngress", "red")...); !strings.Contains(answer, "UnauthorizedOperation") {
		t.Fatal("the group of another team", answer)
	}
	if answer := player(403, "Action", "DeleteSecurityGroup", "GroupId", before["blue"][0]); !strings.Contains(answer, "UnauthorizedOperation") {
		t.Fatal("outside the policy", answer)
	}
	player(200, ssh("RevokeSecurityGroupIngress", "blue")...)
	player(200, ssh("RevokeSecurityGroupIngress", "green")...)
	if after := groups(); before["blue"][1] != "[22]" || after["blue"][1] != "[]" || before["green"][1] != "[22]" || after["green"][1] != "[]" || after["red"][1] != "[22]" {
		t.Fatal(before, after)
	}
}
