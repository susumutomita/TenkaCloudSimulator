package aws

import (
	"errors"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// Any error but a refusal would undo the other actions of the message.
func TestIoTPutItemRefusesWhatPutItemRefuses(t *testing.T) {
	deep := map[string]any{"NULL": true}
	for range 40 {
		deep = map[string]any{"L": []any{deep}}
	}
	for _, value := range []any{deep, map[string]any{"N": "1e400"}} {
		var refused *catalog.EventDeliveryFailure
		if err := iotPutItem(t.Context(), nil, "us-east-1", "table", map[string]any{"id": value}); !errors.As(err, &refused) {
			t.Errorf("%.60v: %v", value, err)
		}
	}
}

func TestIoTRulesKnowTheServicesOfAnotherBackend(t *testing.T) {
	elsewhere := LocalIoTRules(&ServiceRoutes{external: map[string]bool{"sqs": true, "sns": false}}, nil, nil).Elsewhere
	if !elsewhere("sqs") || elsewhere("sns") || elsewhere("") || LocalIoTRules(nil, nil, nil).Elsewhere("sqs") {
		t.Error("the actions do not follow the routes")
	}
}
