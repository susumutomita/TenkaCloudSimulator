package provision

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	methodType = "AWS::ApiGateway::Method"
	// MethodType is the sealed custom resource for a delegated REST API method.
	MethodType = "Custom::TenkaApiGatewayMethod"

	// MethodResponseLimit bounds the writes and rollback for each response list.
	MethodResponseLimit = 16
	methodSize          = 64 << 10
	methodMapLimit      = 64
	// The callback includes the topic ARN, seal, resolved IDs and possibly
	// quoted booleans. Keep its wire limit separate from the template limit.
	methodCallbackSize = 2 * methodSize
)

// Method is the supported part of AWS::ApiGateway::Method. Its JSON names
// follow the API Gateway REST calls that apply the method and its responses.
type Method struct {
	RestApiId         string            `json:"restApiId"`
	ResourceId        string            `json:"resourceId"`
	HttpMethod        string            `json:"httpMethod"`
	AuthorizationType string            `json:"authorizationType"`
	ApiKeyRequired    bool              `json:"apiKeyRequired"`
	MethodResponses   []MethodResponse  `json:"methodResponses,omitempty"`
	Integration       MethodIntegration `json:"integration"`
}

type MethodResponse struct {
	StatusCode         string            `json:"statusCode"`
	ResponseModels     map[string]string `json:"responseModels,omitempty"`
	ResponseParameters map[string]bool   `json:"responseParameters,omitempty"`
}

type MethodIntegration struct {
	Type                 string                `json:"type"`
	PassthroughBehavior  string                `json:"passthroughBehavior"`
	RequestTemplates     map[string]string     `json:"requestTemplates,omitempty"`
	IntegrationResponses []IntegrationResponse `json:"integrationResponses,omitempty"`
}

type IntegrationResponse struct {
	StatusCode         string            `json:"statusCode"`
	SelectionPattern   string            `json:"selectionPattern,omitempty"`
	ContentHandling    string            `json:"contentHandling,omitempty"`
	ResponseParameters map[string]string `json:"responseParameters,omitempty"`
	ResponseTemplates  map[string]string `json:"responseTemplates,omitempty"`
}

var (
	methodID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	methodStatus = regexp.MustCompile(`^[1-5][0-9]{2}$`)
	methodVerbs  = []string{"GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS", "ANY"}
)

// IsMethodStatus recognizes a literal HTTP status in the template or the REST response.
func IsMethodStatus(code string) bool { return methodStatus.MatchString(code) }

// method leaves both references intact for CloudFormation. In particular a
// replacement of the path must change the physical ID in the next callback.
func (t *Template) method(properties map[string]any) (Method, error) {
	ref := func(value any) string {
		m := fields(value)
		if len(m) != 1 {
			return ""
		}
		name, _ := m["Ref"].(string)
		return name
	}
	api, path := ref(properties["RestApiId"]), ref(properties["ResourceId"])
	resource := fields(t.resources[path])
	if api == "" || path == "" || fields(t.resources[api])["Type"] != restAPIType || resource["Type"] != pathType ||
		ref(fields(resource["Properties"])["RestApiId"]) != api {
		return Method{}, errors.New("RestApiId and ResourceId must refer to an API and one of its resources in this stack")
	}
	data, err := json.Marshal(properties)
	if err != nil || len(data) > methodSize {
		return Method{}, errors.New("the method exceeds 64 KiB")
	}
	return readMethod(properties, api, path, false)
}

// ParseMethod checks the resolved properties of an already authenticated
// callback. Only the template step may introduce ServiceToken and TenkaSeal.
func ParseMethod(data []byte) (Method, error) {
	if len(data) > methodCallbackSize || !json.Valid(data) {
		return Method{}, errors.New("invalid or oversized API method properties")
	}
	p, err := decode(data)
	if err != nil {
		return Method{}, err
	}
	for _, name := range []string{"ServiceToken", sealProperty} {
		if v, ok := p[name]; ok {
			if _, text := v.(string); !text {
				return Method{}, errors.New("invalid custom resource marker")
			}
			delete(p, name)
		}
	}
	api, _ := p["RestApiId"].(string)
	path, _ := p["ResourceId"].(string)
	if !methodID.MatchString(api) || !methodID.MatchString(path) {
		return Method{}, errors.New("invalid resolved RestApiId or ResourceId")
	}
	return readMethod(p, api, path, true)
}

// A custom resource would otherwise silently ignore misspellings and
// properties that require a different integration or authorization scheme.
func methodFields(p map[string]any, keys ...string) error {
	for name, value := range p {
		if value == nil || !slices.Contains(keys, name) {
			return fmt.Errorf("invalid or unsupported API method property %s", name)
		}
	}
	return nil
}

func methodBool(value any, resolved bool) (bool, bool) {
	// The emulator can pass a boolean through a custom resource as text.
	if resolved && (value == "false" || value == "true") {
		return value == "true", true
	}
	b, ok := value.(bool)
	return b, ok
}

func methodString(value any) (string, bool) {
	s, ok := value.(string)
	return s, ok
}

func methodMap[T any](value any, parse func(any) (T, bool)) (map[string]T, error) {
	if value == nil {
		return nil, nil
	}
	m := fields(value)
	if m == nil || len(m) > methodMapLimit {
		return nil, errors.New("an API method map needs at most 64 entries")
	}
	out := make(map[string]T, len(m))
	for name, raw := range m {
		if name == "" || name == "Ref" || strings.HasPrefix(name, "Fn::") {
			return nil, errors.New("API method mappings need literal keys")
		}
		entry, ok := parse(raw)
		if !ok {
			return nil, errors.New("invalid value in API method mappings")
		}
		out[name] = entry
	}
	return out, nil
}

func methodResponses(value any, visit func(string, map[string]any) error) error {
	if value == nil {
		return nil
	}
	items, ok := value.([]any)
	if !ok || len(items) > MethodResponseLimit {
		return errors.New("an API response list needs at most 16 entries")
	}
	seen := map[string]bool{}
	for _, item := range items {
		p := fields(item)
		code, _ := p["StatusCode"].(string)
		if !IsMethodStatus(code) || seen[code] {
			return errors.New("each response needs a unique StatusCode string from 100 to 599")
		}
		seen[code] = true
		if err := visit(code, p); err != nil {
			return err
		}
	}
	return nil
}

func readMethod(p map[string]any, api, path string, resolved bool) (Method, error) {
	if err := methodFields(p, "RestApiId", "ResourceId", "HttpMethod", "AuthorizationType", "ApiKeyRequired", "MethodResponses", "Integration"); err != nil {
		return Method{}, err
	}
	verb, _ := p["HttpMethod"].(string)
	if !slices.Contains(methodVerbs, verb) || p["AuthorizationType"] != "NONE" {
		return Method{}, errors.New("the method needs a literal HttpMethod and AuthorizationType NONE")
	}
	method := Method{RestApiId: api, ResourceId: path, HttpMethod: verb, AuthorizationType: "NONE"}
	if value := p["ApiKeyRequired"]; value != nil {
		b, ok := methodBool(value, resolved)
		if !ok {
			return Method{}, errors.New("ApiKeyRequired must be a boolean")
		}
		method.ApiKeyRequired = b
	}
	in := fields(p["Integration"])
	if err := methodFields(in, "Type", "PassthroughBehavior", "RequestTemplates", "IntegrationResponses"); err != nil {
		return Method{}, err
	}
	if in["Type"] != "MOCK" {
		return Method{}, errors.New("the method needs an integration of type MOCK")
	}
	var err error
	if method.Integration, err = requestMapping(in); err != nil {
		return Method{}, err
	}
	method.MethodResponses, method.Integration.IntegrationResponses, err = readResponses(p[ownResponses], in[integrationResponses], resolved)
	if err != nil {
		return Method{}, err
	}
	return method, nil
}

func requestMapping(in map[string]any) (MethodIntegration, error) {
	kind, _ := in["Type"].(string)
	mapping := MethodIntegration{Type: kind, PassthroughBehavior: "WHEN_NO_MATCH"}
	if value := in["PassthroughBehavior"]; value != nil {
		behavior, _ := value.(string)
		if !slices.Contains([]string{"WHEN_NO_MATCH", "WHEN_NO_TEMPLATES", "NEVER"}, behavior) {
			return MethodIntegration{}, errors.New("invalid integration PassthroughBehavior")
		}
		mapping.PassthroughBehavior = behavior
	}
	var err error
	if mapping.RequestTemplates, err = methodMap(in["RequestTemplates"], methodString); err != nil {
		return MethodIntegration{}, err
	}
	return mapping, nil
}

// readResponses reads both lists of the responses of a method. more are properties of a
// response of the integration that only this caller supports.
func readResponses(ofMethod, ofIntegration any, resolved bool, more ...string) (methods []MethodResponse, integrations []IntegrationResponse, err error) {
	declared := map[string]bool{}
	err = methodResponses(ofMethod, func(code string, item map[string]any) error {
		if err := methodFields(item, "StatusCode", "ResponseModels", "ResponseParameters"); err != nil {
			return err
		}
		models, err := methodMap(item["ResponseModels"], methodString)
		if err != nil {
			return err
		}
		params, err := methodMap(item["ResponseParameters"], func(v any) (bool, bool) {
			return methodBool(v, resolved)
		})
		if err != nil {
			return err
		}
		methods = append(methods, MethodResponse{code, models, params})
		declared[code] = true
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	err = methodResponses(ofIntegration, func(code string, item map[string]any) error {
		if err := methodFields(item, append(more, "StatusCode", "SelectionPattern", "ResponseParameters", "ResponseTemplates")...); err != nil {
			return err
		}
		if !declared[code] {
			return errors.New("each integration response needs a matching method response")
		}
		pattern, ok := item["SelectionPattern"].(string)
		if !ok && item["SelectionPattern"] != nil {
			return errors.New("SelectionPattern must be a string")
		}
		handling, ok := item["ContentHandling"].(string)
		if !ok && item["ContentHandling"] != nil {
			return errors.New("ContentHandling must be a string")
		}
		params, err := methodMap(item["ResponseParameters"], methodString)
		if err != nil {
			return err
		}
		templates, err := methodMap(item["ResponseTemplates"], methodString)
		if err != nil {
			return err
		}
		response := IntegrationResponse{code, pattern, handling, params, templates}
		integrations = append(integrations, response)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return methods, integrations, nil
}
