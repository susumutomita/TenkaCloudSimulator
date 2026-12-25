package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// operatorControls are the controls, by path, with which the team operator
// supplies what AWS takes from people, devices or hardware. None is an AWS
// API. The server admits exactly these paths, so a control exists only when it
// is listed here, and operatorControl keeps everyone but the operator out.
func operatorControls(engine *catalog.Engine) map[string]http.Handler {
	return map[string]http.Handler{
		a2iCompletionPath:                   a2iCompletion(engine),
		"/_simulator/v1/thinclient/devices": operatorControl(4<<10, `{"activationCode", "serialNumber", "model"}`, engine.ThinClientRegister),
		"/_simulator/v1/thinclient/resets":  operatorControl(4<<10, `{"deviceId"}`, engine.ThinClientCompleteReset),
		// Decoded samples of a vehicle, which AWS receives from its Edge Agent over MQTT.
		"/_simulator/v1/iotfleetwise/telemetry":  operatorControl(1<<20, `{"region", "vehicleName", "samples": [{"signal", "timeMs", "value"}]}`, engine.FleetWiseIngest),
		"/_simulator/v1/shield/attacks":          operatorControl(1<<20, `{"attacks": [AttackDetail, ...]}`, engine.ShieldSetAttacks),
		"/_simulator/v1/discovery/agents":        operatorControl(4<<10, `{"hostName", "ipAddress", "macAddress", "version", "health"}`, engine.ReportDiscoveryAgent),
		"/_simulator/v1/iot/device-metrics":      operatorControl(16<<10, `{"region", "thingName", "metrics": {"aws:num-messages-sent": {"count": 1}}}`, engine.IoTReportDeviceMetrics),
		"/_simulator/v1/iot/rule-actions":        operatorControl(4<<10, `{"region"}`, engine.IoTRuleActions),
		"/_simulator/v1/greengrass/core-devices": operatorControl(1<<20, `{"region", "coreDevice": {"coreDeviceThingName", "coreVersion", "platform", "architecture", "runtime", "status"}, "installedComponents": [{"componentName", "componentVersion", "lifecycleState", "isRoot"}]}`, engine.ReportGreengrassCoreDevice),
		"/_simulator/v1/scheduler/invocations":   operatorControl(4<<10, `{"region"}`, engine.ScheduleAttempts),
		// What a game server process tells AWS through the server SDK over a WebSocket.
		"/_simulator/v1/gamelift/server-reports": operatorControl(4<<10, `{"region", "fleetId", "computeName", "processId", "action"} and "port" for ProcessReady or "playerSessionId" for AcceptPlayerSession and RemovePlayerSession`, engine.GameLiftServerReport),
		socialInboundPath:                        operatorControl(64<<10, `{"region", "phoneNumberId", "from", "text"} and optionally "profileName"`, engine.SocialReceive),
		// The disk blocks of a source server, which AWS receives from its Replication Agent.
		"/_simulator/v1/source-servers/disks": operatorControl(12<<20, `{"service", "region", "disks": [{"deviceName", "bytes", "blocks": [{"index", "data": base64}]}]} and "sourceServerID" for an existing server, "sourceProperties" in its first report or "full": true for whole disks`, engine.ReportSourceDisks),
		// What Verified Access learns from trust providers about one request. Nothing is stored.
		"/_simulator/v1/verified-access/evaluations": operatorControl(64<<10, `{"region", "verifiedAccessEndpointId", "context": {"http_request": {...}, "<policy reference name>": {...}}}`, engine.EvaluateVerifiedAccess),
		// What a face, label or person model would find in a generated file; the simulator has no such model.
		"/_simulator/v1/rekognition/media": operatorControl(1<<20, `{"synthetic": true, "media": [{"sha256", "faces": [{"vector": [8 numbers], "detail": FaceDetail}], "labels": [Label]} or {"sha256", "video": {"metadata": VideoMetadata, "persons": [{"timestampMs", "index", "vector", "detail"}]}}]}`, engine.RekognitionDeclareMedia),
		// The made-up evidence an investigation exercise starts with. It only adds, and every event says that it is synthetic.
		"/_simulator/v1/cloudtrail/events": operatorControl(64<<10, `{"synthetic": true, "region", "events": [{"eventTime", "eventSource", "eventName", "principalArn", "sourceIPAddress"} and optionally "readOnly", "accessKeyId", "requestParameters", "responseElements", "resources": [{"ResourceType", "ResourceName"}]]}`, engine.SupplyCloudTrailEvents),
		// The places of a map data provider, for every place index of Amazon Location Service.
		"/_simulator/v1/location/places": operatorControl(1<<20, `{"places": [{"place": Place}]} and optionally "languages": {"<BCP 47 tag>": {"Label": "..."}} beside each place`, engine.LocationSetPlaces),
		// An association made before AWS closed them to customers on November 7, 2025.
		"/_simulator/v1/codeguru-reviewer/associations": operatorControl(4<<10, `{"region", "repositoryName"}`, engine.SupplyCodeGuruAssociation),
	}
}

// operatorControl serves one control to the team operator acting as the
// administrator, and to nobody else. It takes one strict JSON object of at
// most limit bytes; example names its members.
func operatorControl[In, Out any](limit int64, example string, serve func(context.Context, In) (Out, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if actor, trusted := provider.ActorFromContext(r.Context()); !trusted || !hostsTheSimulator(actor) || consoleScopeFromRequest(r) != nil {
			http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "Use POST.", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.RawQuery != "" {
			http.Error(w, "This control takes no query.", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		if err != nil || int64(len(body)) > limit {
			http.Error(w, fmt.Sprintf("The request body must be at most %d bytes.", limit), http.StatusBadRequest)
			return
		}
		var input In
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil {
			http.Error(w, "Send "+example+".", http.StatusBadRequest)
			return
		}
		if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
			http.Error(w, "Send exactly one JSON object.", http.StatusBadRequest)
			return
		}
		output, err := serve(r.Context(), input)
		var refused *catalog.ControlError
		if errors.As(err, &refused) {
			http.Error(w, refused.Message, refused.Status)
			return
		}
		if err != nil {
			http.Error(w, "The control could not be completed.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(output)
	})
}
