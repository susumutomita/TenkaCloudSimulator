package aws

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	stackRepository        = "AWS::ECR::Repository"
	stackRepositoryAccount = "000000000000"
)

func stackRepositoryAttribute(kind, field string) bool {
	return kind == stackRepository && (field == "Arn" || field == "RepositoryUri")
}

// readStackRepository translates the properties to a CreateRepository request.
// https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-ecr-repository.html
func readStackRepository(region, stackName, stackID, logical string, p map[string]any) (declared *catalog.StackRepository, empty bool, err error) {
	input := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(p)) {
		switch name {
		case "RepositoryName":
			input["repositoryName"] = p[name]
		case "ImageTagMutability":
			input["imageTagMutability"] = p[name]
		case "Tags":
			input["tags"] = p[name]
		case "EmptyOnDelete":
			if empty, err = networkBool(p, name, false); err != nil {
				return nil, false, err
			}
		case "ImageScanningConfiguration":
			scanning := object(p[name])
			scan, err := networkBool(scanning, "ScanOnPush", false)
			if _, given := scanning["ScanOnPush"]; err != nil || !given || len(scanning) != 1 {
				return nil, false, fmt.Errorf("ImageScanningConfiguration supports only ScanOnPush")
			}
			input["imageScanningConfiguration"] = map[string]any{"scanOnPush": scan}
		default:
			return nil, false, fmt.Errorf("unsupported repository property %s", name)
		}
	}
	if _, named := p["RepositoryName"]; !named {
		sum := sha256.Sum256([]byte(stackID + "\x00" + logical))
		input["repositoryName"] = stackRDSName(stackName, logical, hex.EncodeToString(sum[:6]))
	}
	declared, err = catalog.PrepareStackRepository(region, stackRepositoryAccount, input)
	return declared, empty, err
}

func compileStackRepository(region, stackName, stackID, logical string, p map[string]any, attrs map[string]string) (string, error) {
	declared, _, err := readStackRepository(region, stackName, stackID, logical, p)
	if err != nil {
		return "", err
	}
	attrs[logical+".Arn"], attrs[logical+".RepositoryUri"] = declared.ARN(), declared.URI()
	return declared.Name(), nil
}

func createStackRepository(ctx context.Context, tx *sql.Tx, record StackRecord, r *StackResource) error {
	declared, _, err := readStackRepository(record.Region, record.Name, record.ID, r.LogicalID, r.Properties)
	if err != nil {
		return ssmFailure{"ValidationError", err.Error()}
	}
	if declared.Name() != r.PhysicalID {
		return ssmFailure{"ValidationError", "The name of " + r.LogicalID + " differs from the planned one."}
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO aws_cfn_ownership(namespace,kind,physical_id,stack_id) VALUES(?,?,?,?)",
		stackResourceNamespace(record.Region, r.Type), r.Type, r.PhysicalID, record.ID); err != nil {
		return stackConflict(err, r.PhysicalID+" already belongs to a stack.")
	}
	if err = declared.Create(tx); err != nil {
		return ssmFailure{"ValidationError", r.LogicalID + ": " + err.Error()}
	}
	r.StateParts = map[string]string{"sequence": declared.Sequence()}
	return nil
}

func stackRepositoryDeletion(record StackRecord, r StackResource) (catalog.StackRepositoryDeletion, error) {
	empty, err := networkBool(r.Properties, "EmptyOnDelete", false)
	return catalog.StackRepositoryDeletion{
		Region: record.Region, Name: r.PhysicalID, Account: stackRepositoryAccount,
		Sequence: r.StateParts["sequence"], EmptyOnDelete: empty,
	}, err
}

func stackRepositoryDeleteError(r StackResource, err error) error {
	if catalog.RepositoryNotEmpty(err) {
		return ssmFailure{"ValidationError", r.LogicalID + ": " + err.Error() + ". Delete them, or declare EmptyOnDelete."}
	}
	return err
}

func checkStackRepositories(db *sql.DB, record StackRecord) error {
	for _, r := range record.Resources {
		if r.Type == stackRepository {
			deletion, err := stackRepositoryDeletion(record, r)
			if err != nil {
				return err
			}
			if err = deletion.Check(db); err != nil {
				return stackRepositoryDeleteError(r, err)
			}
		}
	}
	return nil
}

func deleteStackRepository(tx *sql.Tx, record StackRecord, r StackResource) error {
	deletion, err := stackRepositoryDeletion(record, r)
	if err != nil {
		return err
	}
	return stackRepositoryDeleteError(r, deletion.Delete(tx))
}

func stackRepositoryPermissions(record StackRecord, r StackResource, deleting bool, authorize func(string, string) error) error {
	declared, _, err := readStackRepository(record.Region, record.Name, record.ID, r.LogicalID, r.Properties)
	if err != nil {
		return ssmFailure{"ValidationError", strings.TrimSpace(err.Error())}
	}
	if deleting {
		return authorize("ecr:DeleteRepository", declared.ARN())
	}
	return declared.Authorize(authorize)
}
