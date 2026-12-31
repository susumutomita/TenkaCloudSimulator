package aws

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"go.yaml.in/yaml/v3"
)

// The declaration checks are shared by ValidateTemplate and CreateStack.
// Value resolution, native resource compilation and caller permissions for
// provisioning require a particular stack, its parameters and its account.
func parseStackTemplate(body string) (map[string]any, error) {
	if len(body) == 0 || len(body) > 51200 {
		return nil, fmt.Errorf("Use a TemplateBody of 1–51200 bytes.")
	}
	decoder := yaml.NewDecoder(strings.NewReader(body))
	var node, extra yaml.Node
	if decoder.Decode(&node) != nil || len(node.Content) == 0 || decoder.Decode(&extra) != io.EOF {
		return nil, fmt.Errorf("Invalid YAML/JSON template.")
	}
	value, err := taggedYAML(&node)
	if err != nil {
		return nil, err
	}
	template := object(value)
	for _, key := range slices.Sorted(maps.Keys(template)) {
		switch key {
		case "AWSTemplateFormatVersion", "Description", "Metadata", "Parameters", "Rules", "Conditions", "Resources", "Outputs":
		default:
			return nil, fmt.Errorf("Unsupported template section: %s", key)
		}
	}
	if description, has := template["Description"]; has {
		if text, ok := description.(string); !ok || len(text) > 1024 {
			return nil, fmt.Errorf("Description must be a string of at most 1024 bytes.")
		}
	}
	for _, section := range []string{"Metadata", "Parameters", "Rules", "Conditions", "Outputs"} {
		if value, has := template[section]; has && object(value) == nil {
			return nil, fmt.Errorf("%s must be an object.", section)
		}
	}
	if len(object(template["Outputs"])) > stackOutputLimit {
		return nil, fmt.Errorf("Outputs can declare at most 200 outputs.")
	}
	resources := object(template["Resources"])
	if len(resources) == 0 || len(resources) > 100 {
		return nil, fmt.Errorf("Require 1–100 supported resources.")
	}
	for _, logicalID := range slices.Sorted(maps.Keys(resources)) {
		if !stackConditionalName.MatchString(logicalID) {
			return nil, fmt.Errorf("Invalid resource logical ID.")
		}
		r := object(resources[logicalID])
		kind := stringValue(r["Type"])
		if !supportedStackResourceType(kind) {
			return nil, fmt.Errorf("Unsupported resource type: %s", kind)
		}
		for key := range r {
			if (kind == stackTaskDefinition || stackCustomKind(kind)) && (key == "DeletionPolicy" || key == "UpdateReplacePolicy") {
				if r[key] != "Retain" && r[key] != "Delete" {
					return nil, fmt.Errorf("Task definitions and custom resources support only Retain or Delete for %s", key)
				}
				continue
			}
			if stackRDSKind(kind) && (key == "DeletionPolicy" || key == "UpdateReplacePolicy") {
				if r[key] != "Delete" {
					return nil, fmt.Errorf("%s of %s supports only Delete: the simulator takes no snapshot of a database.", key, logicalID)
				}
				continue
			}
			if key == "Version" && stackCustomKind(kind) {
				if r[key] != "1.0" {
					return nil, fmt.Errorf("Custom resources support only Version 1.0.")
				}
				continue
			}
			if key != "Type" && key != "Properties" && key != "DependsOn" && key != "Condition" {
				return nil, fmt.Errorf("Unsupported resource attribute: %s", key)
			}
		}
		if _, chosen := r["DeletionPolicy"]; kind == stackDBInstance && !chosen {
			return nil, fmt.Errorf("%s needs DeletionPolicy: Delete. Without it AWS takes a snapshot of the database, which the simulator cannot.", logicalID)
		}
		if properties, has := r["Properties"]; has && object(properties) == nil {
			return nil, fmt.Errorf("Resource Properties must be an object.")
		}
	}
	return template, nil
}

// LocalStackTemplate returns the declaration checks that ValidateTemplate and
// CreateStack share, for a service that hands templates over, or nil when the
// operator routed CloudFormation to another backend.
func LocalStackTemplate(routes *ServiceRoutes) func(body string) error {
	if routes != nil && routes.external["cloudformation"] {
		return nil
	}
	return func(body string) error {
		_, err := validateStackTemplate(body)
		return err
	}
}

// stackTemplateSource returns the template of a request: its TemplateBody, or
// the application version behind a TemplateURL that the local Serverless
// Application Repository issued. No other location is read.
func (s *StackStore) stackTemplateSource(ctx context.Context, form url.Values) (string, error) {
	if !form.Has("TemplateURL") {
		return form.Get("TemplateBody"), nil
	}
	body, err := catalog.ServerlessRepoTemplate(ctx, s.db, form.Get("TemplateURL"), time.Now())
	if errors.Is(err, sql.ErrNoRows) {
		return "", ssmFailure{"ValidationError", "TemplateURL must be the TemplateUrl of an unexpired template of the local Serverless Application Repository. Send any other template as an inline TemplateBody."}
	}
	return body, err
}

func supportedStackResourceType(kind string) bool {
	switch kind {
	case stackWebACL, stackWebACLAssociation, stackTaskDefinition, stackVpcOrigin, "AWS::SSM::Parameter", "AWS::IAM::Role", "AWS::IAM::InstanceProfile", stackManagedPolicy, stackLogGroup, stackRepository, "AWS::S3::Bucket", "AWS::Lambda::Function", "AWS::EC2::Instance":
		return true
	default:
		return stackAPIKind(kind) || stackELBKind(kind) || stackRDSKind(kind) || stackNetworkKind(kind) || stackCustomKind(kind)
	}
}

func validateStackTemplate(body string) (string, error) {
	template, err := parseStackTemplate(body)
	if err != nil {
		return "", err
	}
	definitions := object(template["Parameters"])
	if _, err := checkStackParameters(definitions, nil, false); err != nil {
		return "", err
	}
	if err := checkStackRules(object(template["Rules"]), definitions, nil, false); err != nil {
		return "", err
	}
	var out strings.Builder
	if description, ok := template["Description"].(string); ok {
		out.WriteString("<Description>" + xmlText(description) + "</Description>")
	}
	out.WriteString("<Parameters>")
	for _, name := range slices.Sorted(maps.Keys(definitions)) {
		def := object(definitions[name])
		noEcho := def["NoEcho"] == true
		out.WriteString("<member><ParameterKey>" + xmlText(name) + "</ParameterKey><NoEcho>" + strconv.FormatBool(noEcho) + "</NoEcho>")
		if desc, ok := def["Description"].(string); ok {
			out.WriteString("<Description>" + xmlText(desc) + "</Description>")
		}
		if value, has := stackScalarText(def["Default"]); has && !noEcho {
			out.WriteString("<DefaultValue>" + xmlText(value) + "</DefaultValue>")
		}
		out.WriteString("</member>")
	}
	out.WriteString("</Parameters>")
	capability := "CAPABILITY_IAM"
	var iamResources []string
	resources := object(template["Resources"])
	for _, id := range slices.Sorted(maps.Keys(resources)) {
		entry := object(resources[id])
		var nameKey string
		switch entry["Type"] {
		case "AWS::IAM::Role":
			nameKey = "RoleName"
		case "AWS::IAM::InstanceProfile":
			nameKey = "InstanceProfileName"
		case stackManagedPolicy:
			nameKey = "ManagedPolicyName"
		default:
			continue
		}
		iamResources = append(iamResources, id)
		if _, named := object(entry["Properties"])[nameKey]; named {
			capability = "CAPABILITY_NAMED_IAM"
		}
	}
	if len(iamResources) > 0 {
		out.WriteString("<Capabilities><member>" + capability + "</member></Capabilities>")
		out.WriteString("<CapabilitiesReason>" + xmlText(strings.Join(iamResources, ", ")) + "</CapabilitiesReason>")
	}
	return out.String(), nil
}
