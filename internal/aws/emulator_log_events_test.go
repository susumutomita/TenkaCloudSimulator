package aws

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const askLogEvents = `logs@us-east-1 1.1 Logs_20140328.GetLogEvents {"limit":1000,"logGroupName":"/builds/desk","logStreamName":"first run","startFromHead":false}`

func TestTheOperatorReadsTheLastEventsOfALogStream(t *testing.T) {
	const path = EmulatorResourcesPath + "log-events?region=us-east-1"
	const stream = path + "&group=/builds/desk&stream=first+run"
	full := `{"events":[` + strings.Repeat(`{"timestamp":1700000000000,"message":"line"},`, 999) + `{"timestamp":1700000000000,"message":"line"}]}`
	native := delegatedToEmulator(&localEmulator{})
	native.external["logs"] = false
	for name, tc := range map[string]struct {
		path, answer string // Without an answer, nobody may ask the emulator.
		status       int
		text         string
		items        []any
		truncated    bool
	}{
		"events": {stream, `{"events":[{"timestamp":1700000000123,"message":"Entering phase BUILD\n"},{"timestamp":1700000001000,"message":""}],"nextForwardToken":"f/1"}`, 200, "", []any{
			map[string]any{"time": "2023-11-14T22:13:20.123Z", "message": "Entering phase BUILD\n"}, map[string]any{"time": "2023-11-14T22:13:21Z", "message": ""}}, false},
		"no event":       {stream, `{"events":[]}`, 200, "", []any{}, false},
		"more events":    {stream, full, 200, "", nil, true},
		"no stream yet":  {stream, `400|{"__type":"ResourceNotFoundException","message":"secret detail"}`, 404, "no such log stream", nil, false},
		"refused":        {stream, `400|{"__type":"AccessDeniedException","message":"secret detail"}`, 502, "refused GetLogEvents: AccessDeniedException.", nil, false},
		"another answer": {stream, `{"message":"secret detail"}`, 502, "", nil, false},
		"no group":       {path + "&stream=first", "", 400, "one log group", nil, false},
		"no stream":      {path + "&group=/builds/desk&stream=", "", 400, "one log stream", nil, false},
		"two streams":    {stream + "&stream=second", "", 400, "one log stream", nil, false},
		"no Region":      {strings.Replace(stream, "us-east-1", "nowhere", 1), "", 400, "Region", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			pages := map[string]string{askLogEvents: tc.answer}
			if tc.answer == "" {
				pages = nil
			}
			status, answer := askResources(delegatedToEmulator(resourceEmulator(t, pages)), http.MethodGet, tc.path)
			text, _ := answer["error"].(string)
			if status != tc.status || !strings.Contains(text, tc.text) || strings.Contains(text, "secret") || status != 200 && (text == "" || answer["Items"] != nil) {
				t.Fatalf("%d %v", status, answer)
			}
			if status == 200 && (answer["Service"] != "log-events" || answer["Region"] != "us-east-1" || answer["Truncated"] != tc.truncated || tc.items != nil && !reflect.DeepEqual(answer["Items"], tc.items)) {
				t.Errorf("%v", answer)
			}
		})
	}
	if status, answer := askResources(native, http.MethodGet, stream); status != http.StatusConflict {
		t.Errorf("Tenka's log: %d %v", status, answer)
	}
	if status, answer := askResources(delegatedToEmulator(&localEmulator{}), http.MethodPost, stream); status != http.StatusMethodNotAllowed {
		t.Errorf("a write: %d %v", status, answer)
	}
}
