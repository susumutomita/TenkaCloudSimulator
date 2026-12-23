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
	return message.ID, deliveryRefusal(err)
}

// deliveryRefusal turns the answer a native queue or topic gives its user into
// a delivery failure; storage errors stay as they are.
func deliveryRefusal(err error) error {
	var queue sqsFailure
	var topic ssmFailure
	switch {
	case errors.As(err, &queue):
		return &catalog.EventDeliveryFailure{Reason: queue.code + ": " + queue.message}
	case errors.As(err, &topic):
		return &catalog.EventDeliveryFailure{Reason: topic.code + ": " + topic.message}
	}
	return err
}
