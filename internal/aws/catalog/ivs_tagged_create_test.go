package catalog

import (
	"maps"
	"strings"
	"testing"
)

// The service authorization reference lists TagResource beside the create
// action of these seven operations; only a create that carries tags needs it.
func TestIVSTaggedCreatesNeedTagResource(t *testing.T) {
	bucket := map[string]any{"s3": map[string]any{"bucketName": "ivs-tagged"}}
	for _, c := range []struct {
		service, operation, list string
		input                    map[string]any
	}{
		{"ivs", "CreatePlaybackRestrictionPolicy", "ListPlaybackRestrictionPolicies", map[string]any{}},
		{"ivs", "CreateRecordingConfiguration", "ListRecordingConfigurations", map[string]any{"destinationConfiguration": bucket}},
		{"ivs-realtime", "CreateEncoderConfiguration", "ListEncoderConfigurations", map[string]any{}},
		{"ivs-realtime", "CreateStorageConfiguration", "ListStorageConfigurations", bucket},
		{"ivs-realtime", "CreateStage", "ListStages", map[string]any{}},
		{"ivschat", "CreateRoom", "ListRooms", map[string]any{}},
		{"ivschat", "CreateLoggingConfiguration", "ListLoggingConfigurations", map[string]any{"destinationConfiguration": bucket}},
	} {
		t.Run(c.operation, func(t *testing.T) {
			h := newHarness(t, ivs, ivsRealtime, ivsChat)
			prefix := strings.TrimSuffix(c.service, "-realtime") + ":"
			send := func(operation string, input map[string]any) reply {
				h.policy.calls = nil
				return h.rest(c.service, "POST", "/"+operation, input)
			}
			// The new ARN is in the one list or object of the answer that has it.
			newARN := func(body map[string]any) string {
				if arn := str(body["arn"]); arn != "" {
					return arn
				}
				for _, value := range body {
					if object, ok := value.(map[string]any); ok && str(object["arn"]) != "" {
						return str(object["arn"])
					}
				}
				t.Fatalf("no ARN in %v", body)
				return ""
			}
			listed := func() int {
				for _, value := range send(c.list, map[string]any{}).body {
					if rows, ok := value.([]any); ok {
						return len(rows)
					}
				}
				return 0
			}
			tagged := maps.Clone(c.input)
			tagged["tags"] = map[string]any{"team": "a"}

			h.policy.deny = map[string]bool{prefix + "TagResource": true}
			expect(t, send(c.operation, tagged), 403, "AccessDeniedException")
			if got := listed(); got != 0 {
				t.Fatalf("a refused create left %d rows", got)
			}
			arn := newARN(send(c.operation, c.input).body)
			if got := strings.Join(h.policy.calls, "|"); got != "simulator-admin "+prefix+c.operation+" "+arn {
				t.Fatalf("authorization calls without tags: %s", got)
			}

			h.policy.deny = nil
			arn = newARN(send(c.operation, tagged).body)
			if got := strings.Join(h.policy.calls, "|"); got != "simulator-admin "+prefix+c.operation+" "+arn+"|simulator-admin "+prefix+"TagResource "+arn {
				t.Fatalf("authorization calls with tags: %s", got)
			}
			if got := listed(); got != 2 {
				t.Fatalf("listed %d rows", got)
			}
		})
	}
}
