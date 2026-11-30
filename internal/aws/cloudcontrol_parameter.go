package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/jsonwire"
)

const cloudControlParameterType = "AWS::SSM::Parameter"

type cloudControlError struct {
	code    string
	message string
}

func (e cloudControlError) Error() string { return e.message }

type cloudControlParameterModel struct {
	Name        string
	Type        string
	Value       string
	Description *string
	DataType    *string
	Tier        *string
}

func cloudControlJSON(input string, dest any) error {
	raw := []byte(input)
	if len(raw) == 0 || len(raw) > 262144 || !jsonwire.ValidUnicodeEscapes(raw) || strictDocumentJSON(raw, dest) != nil {
		return cloudControlError{"InvalidRequestException", "Use an unambiguous JSON document with supported fields."}
	}
	return nil
}

func cloudControlIdentifier(input string) (string, error) {
	if validParameterName(input) {
		return input, nil
	}
	var key struct{ Name string }
	if cloudControlJSON(input, &key) != nil || !validParameterName(key.Name) {
		return "", cloudControlError{"InvalidRequestException", "Use the parameter name as the identifier."}
	}
	return key.Name, nil
}

func cloudControlDesiredParameter(document string) (cloudControlParameterModel, error) {
	var model cloudControlParameterModel
	if err := cloudControlJSON(document, &model); err != nil {
		return model, err
	}
	if !validParameterName(model.Name) || model.Type != "String" || !validControlParameterValue(model.Value) ||
		model.Description != nil && len(*model.Description) > 1024 || model.Tier != nil && *model.Tier != "Standard" ||
		model.DataType != nil && *model.DataType != "text" {
		return model, cloudControlError{"InvalidRequestException", "Specify an explicit parameter name, a Standard String value of 1–4096 bytes and text data type."}
	}
	return model, nil
}

func validControlParameterValue(s string) bool {
	return len(s) > 0 && len(s) <= 4096 && utf8.ValidString(s)
}

type cloudControlPatchOp struct {
	Op    string  `json:"op"`
	Path  string  `json:"path"`
	Value *string `json:"value"`
}

func cloudControlPatch(document string) ([]cloudControlPatchOp, error) {
	var patch []cloudControlPatchOp
	if err := cloudControlJSON(document, &patch); err != nil {
		return nil, err
	}
	if len(patch) == 0 || len(patch) > 32 {
		return nil, cloudControlError{"InvalidRequestException", "Supply between 1 and 32 patch operations."}
	}
	for _, op := range patch {
		if op.Path == "/Name" && op.Op != "test" {
			return nil, cloudControlError{"NotUpdatableException", "The primary identifier is fixed at creation."}
		}
		if op.Path != "/Value" || op.Value == nil || !validControlParameterValue(*op.Value) ||
			(op.Op != "test" && op.Op != "replace" && op.Op != "add") {
			return nil, cloudControlError{"InvalidRequestException", "Supported patch operations are test, replace and add at /Value."}
		}
	}
	return patch, nil
}

func (p Parameter) cloudControlProperties() string {
	// Description and Tier are write-only in the public type schema.
	out := struct {
		Name, Type, Value, Arn, DataType string
	}{p.Name, p.Type, p.Value, p.ARN, p.DataType}
	raw, _ := json.Marshal(out) // Every field is a string.
	return string(raw)
}

type controlParameterReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readControlParameter(ctx context.Context, reader controlParameterReader, region, name string) (Parameter, error) {
	p := Parameter{Name: name, DataType: "text", ARN: "arn:aws:ssm:" + region + ":000000000000:parameter/" + trimParameterSlash(name)}
	err := reader.QueryRowContext(ctx, "SELECT type,value,description,version,modified FROM aws_ssm_parameters WHERE region=? AND name=?", region, name).
		Scan(&p.Type, &p.Value, &p.Description, &p.Version, &p.LastModifiedDate)
	if errors.Is(err, sql.ErrNoRows) {
		return Parameter{}, cloudControlError{"ResourceNotFoundException", "The parameter does not exist."}
	}
	if err != nil {
		return Parameter{}, err
	}
	if p.Type != "String" {
		return Parameter{}, cloudControlError{"UnsupportedActionException", "Only Standard String parameters are registered in this handler."}
	}
	return p, nil
}

func applyControlParameter(ctx context.Context, tx *sql.Tx, region, operation, name, document string, now time.Time) error {
	// A stack owns its physical parameter until teardown. Do not rewrite or adopt that claim.
	var claimed bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=?)",
		stackResourceNamespace(region, cloudControlParameterType), cloudControlParameterType, name).Scan(&claimed)
	if err != nil {
		return err
	}
	if claimed {
		return cloudControlError{"ResourceConflictException", "The parameter belongs to a CloudFormation stack."}
	}
	switch operation {
	case "CREATE":
		model, err := cloudControlDesiredParameter(document)
		if err != nil {
			return err
		}
		if model.Name != name {
			return cloudControlError{"InvalidRequestException", "The desired primary identifier changed."}
		}
		_, err = putParameterTx(ctx, tx, region, name, model.Type, model.Value, model.Description, false, now)
		var ssm ssmFailure
		if errors.As(err, &ssm) {
			if ssm.code == "ParameterAlreadyExists" {
				return cloudControlError{"AlreadyExistsException", "The parameter already exists."}
			}
			if ssm.code == "ParameterLimitExceeded" {
				return cloudControlError{"ServiceLimitExceededException", "The SSM parameter limit was reached."}
			}
		}
		return err
	case "UPDATE":
		p, err := readControlParameter(ctx, tx, region, name)
		if err != nil {
			return err
		}
		patch, err := cloudControlPatch(document)
		if err != nil {
			return err
		}
		value := p.Value
		write := false
		for _, change := range patch {
			if change.Op == "test" {
				if value != *change.Value {
					return cloudControlError{"InvalidRequestException", "The patch test failed."}
				}
				continue
			}
			value, write = *change.Value, true
		}
		if write {
			_, err = putParameterTx(ctx, tx, region, name, p.Type, value, nil, true, now)
		}
		return err
	case "DELETE":
		if _, err := readControlParameter(ctx, tx, region, name); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM aws_ssm_parameters WHERE region=? AND name=?", region, name)
		return err
	default:
		return cloudControlError{"InvalidRequestException", "Unknown resource operation."}
	}
}
