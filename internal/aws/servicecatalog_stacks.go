package aws

import (
	"context"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// ServiceCatalogStacks connects AWS Service Catalog provisioned products to
// the local CloudFormation engine. A stack is compiled and created exactly as
// CreateStack does, with the provisioning caller's policy snapshot: the
// caller needs cloudformation:CreateStack (DeleteStack) on the stack and the
// resource permissions of every resource, as a Service Catalog end user
// without a launch constraint does. Templates that declare
// AWS::EC2::Instance or a custom resource are refused, because such a stack
// completes after the request returns and the provisioned product could not
// report it.
func ServiceCatalogStacks(stacks *StackStore) *catalog.ServiceCatalogStacks {
	return &catalog.ServiceCatalogStacks{
		Validate: func(body string) error {
			if _, err := validateStackTemplate(body); err != nil {
				return err
			}
			return scRefuseDeferred(body)
		},
		Create: func(ctx context.Context, region, name, body string, parameters, tags map[string]string, decide func(string, string) string) (string, error) {
			// A version stored with DisableTemplateValidation reaches here unchecked.
			if err := scRefuseDeferred(body); err != nil {
				return "", err
			}
			authorizeAction := scAuthorizer(decide)
			authorize := func(resource string) error { return authorizeAction("cloudformation:CreateStack", resource) }
			record, err := compileStackWithResolvers(region, name, body, parameters, "CAPABILITY_NAMED_IAM",
				func(stackID string, keys map[string]string) (map[string]string, error) {
					if e := authorize(stackID); e != nil {
						return nil, e
					}
					return stacks.resolveSSMParameters(ctx, region, keys, authorizeAction)
				}, func(id, family string) (int, error) {
					if err := authorize(id); err != nil {
						return 0, err
					}
					return catalog.NextECSTaskRevision(stacks.db, region, stackECSAccount, family)
				})
			if err != nil {
				return "", scStackFailure(err)
			}
			record.Tags = tags
			if err = authorize(record.ID); err == nil {
				err = stacks.createCheckedContext(ctx, record, authorizeAction)
			}
			if err != nil {
				return "", scStackFailure(err)
			}
			return record.ID, nil
		},
		Delete: func(ctx context.Context, region, stackID string, decide func(string, string) string) error {
			var exists bool
			if err := stacks.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_cfn_stacks WHERE region=? AND (name=? OR id=?))", region, stackID, stackID).Scan(&exists); err != nil || !exists {
				return err
			}
			authorizeAction := scAuthorizer(decide)
			err := stacks.deleteCheckedContext(ctx, region, stackID, func(record StackRecord) error {
				if e := authorizeAction("cloudformation:DeleteStack", record.ID); e != nil {
					return e
				}
				return stackResourcePermissions(record, true, authorizeAction)
			})
			return scStackFailure(err)
		},
	}
}

// scRefuseDeferred refuses a template that declares AWS::EC2::Instance or a
// custom resource: such a stack completes after the request, so a provisioned
// product could not report its outcome. A template that does not parse is left to the
// compiler, which reports its own error.
func scRefuseDeferred(body string) error {
	template, err := parseStackTemplate(body)
	if err != nil {
		return nil
	}
	for _, resource := range object(template["Resources"]) {
		if kind := stringValue(object(resource)["Type"]); kind == "AWS::EC2::Instance" || stackCustomKind(kind) {
			return &catalog.StackFailure{Code: "ValidationError", Message: "Service Catalog provisioning does not support " + kind + " resources in the simulator."}
		}
	}
	return nil
}

func scAuthorizer(decide func(string, string) string) func(string, string) error {
	return func(action, resource string) error {
		if decide(action, resource) != "allowed" {
			return ssmFailure{"AccessDenied", "Identity policy does not allow " + action + " on " + resource + "."}
		}
		return nil
	}
}

// scStackFailure keeps the code and message of a CloudFormation refusal; any
// other error stays an internal failure.
func scStackFailure(err error) error {
	var refused ssmFailure
	if errors.As(err, &refused) {
		return &catalog.StackFailure{Code: refused.code, Message: refused.message}
	}
	return err
}
