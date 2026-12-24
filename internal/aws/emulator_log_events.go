package aws

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// logEventsList is the name, after EmulatorResourcesPath, of the last events of
// one log stream. The query names the group and the stream.
const logEventsList = "log-events"

const logEventLimit = 1000

// serveLogEvents answers with the last events of a stream, the oldest one first.
func (r *ServiceRoutes) serveLogEvents(ctx context.Context, w http.ResponseWriter, region string, query url.Values) {
	group, stream := query.Get("group"), query.Get("stream")
	if len(query["group"]) != 1 || len(query["stream"]) != 1 || group == "" || stream == "" {
		resourceError(w, http.StatusBadRequest, "Name one log group and one log stream.")
		return
	}
	var answer struct {
		Events []struct {
			Timestamp int64
			Message   string
		}
	}
	err := r.emulator.readResources(ctx, region, resourceCall{service: "logs", operation: "GetLogEvents", input: map[string]any{
		"logGroupName": group, "logStreamName": stream, "limit": logEventLimit, "startFromHead": false}}, &answer)
	if err == nil && answer.Events == nil {
		err = errNoResourceList
	}
	if err != nil {
		detailError(w, err, "ResourceNotFoundException", "The AWS Emulator has no such log stream.")
		return
	}
	items := make([]resourceItem, len(answer.Events))
	for i, event := range answer.Events {
		items[i] = resourceItem{"time": epochTime(float64(event.Timestamp) / 1000), "message": event.Message}
	}
	resourceAnswer(w, http.StatusOK, map[string]any{"Service": logEventsList, "Region": region, "Items": items, "Truncated": len(items) >= logEventLimit})
}

// detailError reports why one resource cannot be read. The code absent means
// that the AWS Emulator does not have it.
func detailError(w http.ResponseWriter, err error, absent, message string) {
	var refused resourceRefusal
	if errors.As(err, &refused) && refused.code == absent {
		resourceError(w, http.StatusNotFound, message)
		return
	}
	resourceError(w, http.StatusBadGateway, resourceFailure(err))
}
