package aws

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"
)

const stackLogGroup = "AWS::Logs::LogGroup"

// compileStackLogGroup returns the name of a log group of a stack.
func compileStackLogGroup(stack, stackID, logical string, properties map[string]any) (string, error) {
	for key := range properties {
		switch key {
		case "LogGroupName", "RetentionInDays", "LogGroupClass":
		default:
			return "", fmt.Errorf("unsupported log group property %s", key)
		}
	}
	if class, given := properties["LogGroupClass"]; given && class != "STANDARD" {
		return "", errors.New("only the log group class STANDARD is supported")
	}
	if _, err := stackLogRetention(properties); err != nil {
		return "", err
	}
	if raw, given := properties["LogGroupName"]; given {
		name, ok := raw.(string)
		if !ok || !logsGroupName.MatchString(name) {
			return "", errors.New("invalid LogGroupName")
		}
		return name, nil
	}
	sum := sha256.Sum256([]byte(stackID + "\x00" + logical))
	return stack + "-" + logical + "-" + hex.EncodeToString(sum[:6]), nil
}

func stackLogRetention(properties map[string]any) (*int, error) {
	raw, given := properties["RetentionInDays"]
	if !given {
		return nil, nil
	}
	text, _ := stackScalarText(raw)
	days, err := strconv.Atoi(text)
	if err != nil {
		return nil, errors.New("RetentionInDays must be a whole number")
	}
	return &days, logsRetention(days)
}

// createStackLogGroup writes the group and its retention for a stack that has
// already claimed its name.
func createStackLogGroup(ctx context.Context, tx *sql.Tx, region string, r StackResource) error {
	days, err := stackLogRetention(r.Properties)
	if err != nil {
		return err
	}
	logs := &CloudWatchLogsStore{now: time.Now}
	if err = logs.CreateGroupTx(ctx, tx, region, r.PhysicalID); err == nil && days != nil {
		err = logs.setRetentionTx(ctx, tx, region, r.PhysicalID, days)
	}
	var refused logsFailure
	if errors.As(err, &refused) {
		if refused.code == "ResourceAlreadyExistsException" {
			return ssmFailure{"AlreadyExistsException", "The log group already exists; stack adoption is unsupported."}
		}
		return ssmFailure{refused.code, refused.message}
	}
	return err
}
