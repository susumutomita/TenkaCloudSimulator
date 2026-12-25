package webpubsub

import (
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"Only the configured local owner may call or connect, with the access token or the browser session of the simulator. Access keys, connection strings, client access tokens (access_token) and Microsoft Entra tokens are refused, because the simulator does not verify them. :generateToken is not implemented (HTTP 501).",
	"Every client therefore has the user ID of the owner, no groups and no permissions when it connects. Grant permissions through the REST API.",
	"A client uses the subprotocol json.webpubsub.azure.v1 or none. The reliable, protobuf and MQTT subprotocols, Socket.IO, SignalR and streams are refused.",
	"Nothing is sent outside, so event handlers and event listeners do not exist. A custom event gets an ack with the error NoEventHandler, and a simple client that sends a message in the mode sendEvent is disconnected.",
	"Connections, groups and permissions are in memory and end with the WebSocket connection. A restart ends all of them, and so does the deletion or the stop of the resource within a few seconds. publicNetworkAccess Disabled refuses every request with 403, and networkACLs refuse the request types that they deny to the public network; addresses are not evaluated.",
	"100 connections, 1,000 groups with members, and 100 permissions of a connection. A message has at most 1 MB.",
	"A connection with more than 1 MiB of messages that wait, each with 64 bytes more than its data, is closed (SlowClient), and so is one that answers no ping for a minute (PingTimeout). The last 1,000 ackIds of a connection are remembered.",
}

// route is an operation of the REST API with its implementation.
type route struct {
	dataplane.Operation
	run func(*call) (int, any, error)
}

const (
	hubPath        = "/{resource}/api/hubs/{hub}"
	groupPath      = hubPath + "/groups/{group}"
	userPath       = hubPath + "/users/{userId}"
	connectionPath = hubPath + "/connections/{connectionId}"
	permissionPath = hubPath + "/permissions/{permission}/connections/{connectionId}"
)

func operation(id, method, path string, run func(*call) (int, any, error), query ...string) route {
	return route{dataplane.Operation{ID: id, Method: method, Path: path, Query: append([]string{"api-version"}, query...)}, run}
}

func with(r route, body any) route {
	r.Body = body
	return r
}

var (
	greeting = map[string]any{"hello": "world"}
	filtered = map[string]any{"groups": []any{"orders"}, "filter": "userId ne null"}
)

var routes = []route{
	operation("GetServiceStatus", http.MethodHead, "/{resource}/api/health", health),
	with(operation("AddConnectionsToGroups", http.MethodPost, hubPath+"/:addToGroups", addFiltered), filtered),
	with(operation("RemoveConnectionsFromGroups", http.MethodPost, hubPath+"/:removeFromGroups", removeFiltered), filtered),
	operation("CloseAllConnections", http.MethodPost, hubPath+"/:closeConnections", closeConnections, "excluded", "reason"),
	operation("GenerateClientToken", http.MethodPost, hubPath+"/:generateToken", generateToken, "userId", "role", "minutesToExpire", "group", "clientType"),
	with(operation("SendToAll", http.MethodPost, hubPath+"/:send", send, "excluded", "filter", "messageTtlSeconds"), greeting),
	operation("ConnectionExists", http.MethodHead, connectionPath, exists),
	operation("CloseConnection", http.MethodDelete, connectionPath, closeConnections, "reason"),
	with(operation("SendToConnection", http.MethodPost, connectionPath+"/:send", send, "messageTtlSeconds"), greeting),
	operation("RemoveConnectionFromAllGroups", http.MethodDelete, connectionPath+"/groups", removeFromGroup),
	operation("GroupExists", http.MethodHead, groupPath, exists),
	operation("CloseGroupConnections", http.MethodPost, groupPath+"/:closeConnections", closeConnections, "excluded", "reason"),
	with(operation("SendToGroup", http.MethodPost, groupPath+"/:send", send, "excluded", "filter", "messageTtlSeconds"), greeting),
	operation("ListConnectionsInGroup", http.MethodGet, groupPath+"/connections", list, "maxpagesize", "top", "continuationToken"),
	operation("AddConnectionToGroup", http.MethodPut, groupPath+"/connections/{connectionId}", addToGroup),
	operation("RemoveConnectionFromGroup", http.MethodDelete, groupPath+"/connections/{connectionId}", removeFromGroup),
	operation("GrantPermission", http.MethodPut, permissionPath, permission, "targetName"),
	operation("RevokePermission", http.MethodDelete, permissionPath, permission, "targetName"),
	operation("CheckPermission", http.MethodHead, permissionPath, permission, "targetName"),
	operation("UserExists", http.MethodHead, userPath, exists),
	operation("CloseUserConnections", http.MethodPost, userPath+"/:closeConnections", closeConnections, "excluded", "reason"),
	with(operation("SendToUser", http.MethodPost, userPath+"/:send", send, "filter", "messageTtlSeconds"), greeting),
	operation("RemoveUserFromAllGroups", http.MethodDelete, userPath+"/groups", removeFromGroup),
	operation("AddUserToGroup", http.MethodPut, userPath+"/groups/{group}", addToGroup),
	operation("RemoveUserFromGroup", http.MethodDelete, userPath+"/groups/{group}", removeFromGroup),
}

// Operations is the number of described operations.
func Operations() int { return len(routes) }

// Reference describes the API for the reference page.
func Reference(base string) map[string]any {
	operations := make([]dataplane.Operation, len(routes))
	for i, r := range routes {
		operations[i] = r.Operation
	}
	return dataplane.Reference("Web PubSub", version, base, "The REST API of Azure Web PubSub. WebSocket clients connect to /{resource}/client/hubs/{hub}. "+strings.Join(Bounds, " "), operations)
}
