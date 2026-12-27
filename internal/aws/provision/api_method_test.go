package provision

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const gatewayMethodTemplate = `Resources:
  Api: {Type: AWS::ApiGateway::RestApi}
  Part:
    Type: AWS::ApiGateway::Resource
    Properties: {RestApiId: !Ref Api, ParentId: !GetAtt Api.RootResourceId, PathPart: books}
  Read:
    Type: AWS::ApiGateway::Method
    DependsOn: Part
    Properties:
      RestApiId: !Ref Api
      ResourceId: !Ref Part
      HttpMethod: GET
      AuthorizationType: NONE
      ApiKeyRequired: false
      MethodResponses:
        - StatusCode: '200'
          ResponseModels: {application/json: Empty}
          ResponseParameters: {method.response.header.X-Example: true}
        - StatusCode: '400'
      Integration:
        Type: MOCK
        RequestTemplates: {application/json: '{"statusCode":200}'}
        IntegrationResponses:
          - StatusCode: '200'
            ResponseParameters: {method.response.header.X-Example: "'local'"}
            ResponseTemplates: {application/json: '[]'}
          - StatusCode: '400'
            SelectionPattern: '4..'
`

func TestGatewayMethodTemplateAndCallback(t *testing.T) {
	template := parse(t, gatewayMethodTemplate)
	if ids, err := template.Custom([]string{PathType}); err != nil || len(ids) != 0 {
		t.Fatalf("method was not delegated: %v, %v", ids, err)
	}
	ids, err := template.Custom(Types)
	if err != nil || !slices.Equal(ids, []string{"Read"}) {
		t.Fatalf("custom resources: %v, %v", ids, err)
	}
	rendered, err := template.Render(Types, nil, ids, "topic", "Library", "key")
	if err != nil {
		t.Fatal(err)
	}
	if source, ok := Original(rendered, "key"); !ok || string(source) != gatewayMethodTemplate {
		t.Fatal("GetTemplate lost the original")
	}
	read := fields(at(decoded(t, rendered), "Resources", "Read"))
	props := fields(read["Properties"])
	if read["Type"] != MethodType || read["DependsOn"] != "Part" || at(props, "RestApiId", "Ref") != "Api" || at(props, "ResourceId", "Ref") != "Part" || props["ServiceToken"] != "topic" {
		t.Fatalf("lost the dependency on the path or the API: %v", read)
	}
	// The emulator resolves the references and can deliver booleans as text.
	props["RestApiId"], props["ResourceId"], props["ApiKeyRequired"] = "api1", "part2", "false"
	headers := fields(at(props["MethodResponses"].([]any)[0], "ResponseParameters"))
	headers["method.response.header.X-Example"] = "true"
	data, err := json.Marshal(props)
	if err != nil || !Sealed(data, RequestSeal("key", "Library", MethodType, "Read")) || Sealed(data, RequestSeal("key", "Other", MethodType, "Read")) {
		t.Fatalf("wrong stack binding: %v", err)
	}
	got, err := ParseMethod(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.RestApiId != "api1" || got.ResourceId != "part2" || got.HttpMethod != "GET" || got.ApiKeyRequired ||
		len(got.MethodResponses) != 2 || !got.MethodResponses[0].ResponseParameters["method.response.header.X-Example"] ||
		got.Integration.PassthroughBehavior != "WHEN_NO_MATCH" || len(got.Integration.IntegrationResponses) != 2 ||
		got.Integration.IntegrationResponses[1].SelectionPattern != "4.." {
		t.Fatalf("callback: %+v", got)
	}
	for _, bad := range [][]byte{
		bytes.Replace(data, []byte(`"part2"`), []byte(`"a/b"`), 1),
		bytes.Replace(data, []byte(`"false"`), []byte(`"perhaps"`), 1),
		bytes.Replace(data, []byte(`"api1"`), []byte(`"api1","RestApiId":"api2"`), 1),
		bytes.Replace(data, []byte(`"MOCK"`), []byte(`"HTTP"`), 1),
	} {
		if _, err := ParseMethod(bad); err == nil {
			t.Error("invalid resolved method accepted")
		}
	}
}

func TestGatewayMethodSize(t *testing.T) {
	template := parse(t, gatewayMethodTemplate)
	props := fields(at(template.resources, "Read", "Properties"))
	templates := fields(at(props, "Integration", "RequestTemplates"))
	templates["application/json"] = ""
	empty, err := json.Marshal(props)
	if err != nil {
		t.Fatal(err)
	}
	value := strings.Repeat("a", methodSize-len(empty))
	templates["application/json"] = value + "a"
	if _, err := template.Custom(Types); err == nil {
		t.Fatal("accepted over 64 KiB of submitted properties")
	}
	templates["application/json"] = value
	ids, err := template.Custom(Types)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := template.Render(Types, nil, ids, "topic", "Library", "key")
	if err != nil {
		t.Fatal(err)
	}
	callback := fields(at(decoded(t, rendered), "Resources", "Read", "Properties"))
	callback["RestApiId"], callback["ResourceId"] = "api1", "part2"
	data, err := json.Marshal(callback)
	if err != nil || len(data) <= methodSize {
		t.Fatalf("expected additional callback fields: %d bytes, %v", len(data), err)
	}
	got, err := ParseMethod(data)
	if err != nil || got.Integration.RequestTemplates["application/json"] != value {
		t.Fatalf("lost the 64 KiB method during delivery: %v", err)
	}
	if _, err := ParseMethod(append(data, bytes.Repeat([]byte(" "), methodCallbackSize+1-len(data))...)); err == nil {
		t.Fatal("accepted oversized callback")
	}
}

func TestGatewayMethodRefusesUnsupportedTemplates(t *testing.T) {
	for from, to := range map[string]string{
		"ResourceId: !Ref Part":                "ResourceId: external",
		"RestApiId: !Ref Api, ParentId":        "RestApiId: !Ref Other, ParentId",
		"Type: AWS::ApiGateway::RestApi":       "Type: AWS::SNS::Topic",
		"GET":                                  "POST/extra",
		"NONE":                                 "AWS_IAM",
		"ApiKeyRequired: false":                "ApiKeyRequired: 'false'",
		"Type: MOCK":                           "Type: MOCK\n        Credentials: role",
		"HttpMethod: GET":                      "HttpMethod: GET\n      TenkaSeal: user",
		"AuthorizationType: NONE":              "AuthorizationType: NONE\n      ServiceToken: user",
		"RequestTemplates: {application/json:": "RequestTemplates: {Ref:",
		"application/json: Empty":              "application/json: !Ref Unknown",
		"StatusCode: '200'":                    "StatusCode: '400'",
		"StatusCode: '400'":                    "StatusCode: '409'",
		"SelectionPattern: '4..'":              "ContentHandling: CONVERT_TO_BINARY",
		"X-Example: true":                      "X-Example: null",
	} {
		source := strings.Replace(gatewayMethodTemplate, from, to, 1)
		template := parse(t, source)
		if _, err := template.Custom(Types); err == nil {
			t.Errorf("accepted %s in %s", to, from)
		}
		if ids, err := template.Custom([]string{PathType}); err != nil || len(ids) != 0 {
			t.Errorf("read an undelegated method: %v, %v", ids, err)
		}
	}
	_, rest, _ := strings.Cut(gatewayMethodTemplate, "  Read:")
	duplicate := parse(t, gatewayMethodTemplate+"  Second:"+rest)
	if _, err := duplicate.Custom(Types); err == nil {
		t.Error("two methods own the same verb and path")
	}
}
