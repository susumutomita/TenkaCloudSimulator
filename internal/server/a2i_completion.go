package server

import (
	"context"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const a2iCompletionPath = "/_simulator/v1/a2i/human-loops"

type a2iCompletionRequest struct {
	Region        string              `json:"region"`
	HumanLoopName string              `json:"humanLoopName"`
	Answers       []catalog.A2IAnswer `json:"answers"`
}

// a2iCompletion is the team operator's synthetic reviewer for Amazon
// Augmented AI human loops. No worker portal exists, so a loop is completed
// only by an explicit operator request.
func a2iCompletion(engine *catalog.Engine) http.Handler {
	return operatorControl(4<<20, `{"region", "humanLoopName", "answers": [{"workerId", "answerContent"}]}`,
		func(ctx context.Context, in a2iCompletionRequest) (catalog.A2ICompletion, error) {
			return engine.A2ICompleteHumanLoop(ctx, in.Region, in.HumanLoopName, in.Answers)
		})
}
