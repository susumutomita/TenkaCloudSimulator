package aws

import (
	"context"
	"database/sql"
	"errors"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalEventQueueSend delivers one EventBridge event into a Standard SQS queue
// of the local account inside the caller's transaction, through the same
// admission, expiry and quota rules as SendMessage. A queue that is missing or
// full is reported as a delivery failure; storage errors abort the request.
func LocalEventQueueSend(_ context.Context, tx *sql.Tx, region, queue, body string) (string, error) {
	message, err := sqsSendTx(tx, region, queue, body, nil, -1)
	var failure sqsFailure
	if errors.As(err, &failure) {
		return "", &catalog.EventDeliveryFailure{Reason: failure.code + ": " + failure.message}
	}
	return message.ID, err
}
