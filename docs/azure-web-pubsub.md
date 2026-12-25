# Azure Web PubSub

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). WebSocket clients connect to a hub on the port of the simulator, and a server sends to them through the REST API. The simulator opens no other port and sends nothing outside.

## Connect

1. Create the resource through [Azure Resource Manager](azure-catalog.md) (`Microsoft.SignalRService/webPubSub`, 2024-03-01). A hub needs no creation. The simulator has no `<name>.webpubsub.azure.com` name, and the resource returns no host name.
2. Call the [REST API](https://learn.microsoft.com/en-us/rest/api/webpubsub/) (2024-12-01) at `http://127.0.0.1:<port>/_simulator/providers/azure-webpubsub/<resource>`.
3. Connect clients to `ws://127.0.0.1:<port>/_simulator/providers/azure-webpubsub/<resource>/client/hubs/<hub>`.
4. Send the header `X-Simulator-Token` in every request and in every WebSocket handshake. A page of the simulator's own origin can use its browser session instead.

**No key and no client access token works.** The simulator issues and verifies neither access keys, connection strings, client access tokens (`access_token`) nor Microsoft Entra tokens, so it refuses them with `401` instead of ignoring them, and `:generateToken` answers `501`. Only the configured Azure owner (`--cloud-storage-owner`) may call or connect. Any other identity gets `403` before the simulator looks for the resource.

Two things follow from that:

- Every client has the owner as its user ID. In Azure, the client access token names the user.
- Every client starts without permissions and without groups. In Azure, the token can carry roles and groups. Here the server grants them through the REST API after the client has connected.

When the access token or the browser session of a client ends, the simulator closes the connection before the next message.

```python
from azure.core.pipeline.policies import HeadersPolicy
from azure.messaging.webpubsubservice import WebPubSubServiceClient

class NoCredential:  # an AzureKeyCredential would sign a token, which is refused
    def get_token(self, *scopes, **kwargs):
        raise NotImplementedError

server = WebPubSubServiceClient('http://127.0.0.1:4566/_simulator/providers/azure-webpubsub/chat-1', 'room', NoCredential(),
                                authentication_policy=HeadersPolicy({'X-Simulator-Token': token}))
server.grant_permission('joinLeaveGroup', connection_id, target_name='orders')
server.send_to_group('orders', {'total': 3})
```

## Clients

| Client | What it does |
| --- | --- |
| Subprotocol [`json.webpubsub.azure.v1`](https://learn.microsoft.com/en-us/azure/azure-web-pubsub/reference-json-webpubsub-subprotocol) | `joinGroup`, `leaveGroup`, `sendToGroup` with `noEcho`, `event` and `ping`, with `ackId`. It gets `connected`, `message`, `ack`, `pong` and `disconnected` |
| No subprotocol | It gets the data of each message alone. With `?webpubsub_mode=sendToGroup&group=<group>`, what it sends goes to that group |

- `joinGroup` and `leaveGroup` need the permission `joinLeaveGroup`, and `sendToGroup` needs the permission of the same name, for the group or for every group. Without it the `ack` has the error `Forbidden`.
- A second request with the `ackId` of a successful one is not executed and gets the error `Duplicate`. A request that failed can be sent again with the same `ackId`. The last 1,000 are remembered.
- There are **no event handlers**. The `ack` of an `event` has the error `NoEventHandler`, and a client without a subprotocol that sends a message in the default mode is disconnected.
- A message that does not follow the subprotocol ends the connection with the code 1008.

## REST API

All operations of 2024-12-01 exist except `:generateToken`: send to all, to a group, a user or a connection; check, list and close connections; add to and remove from groups; grant, revoke and check permissions; and the health check.

- The body is `application/json`, `text/plain` or `application/octet-stream`.
- `filter` takes the documented [OData subset](https://learn.microsoft.com/en-us/azure/azure-web-pubsub/reference-odata-filter) over `userId`, `connectionId` and `groups`, up to 8 KiB, 1,000 parts and a depth of 50. `gt`, `ge`, `lt` and `le` compare numbers only.
- `messageTtlSeconds` drops a message that waits longer for a slow client.
- `PUT /users/{userId}/groups/{group}` changes the connections that the user has at that moment, not later ones.
- Revoking a permission without `targetName` ends it for every group.
- `ListConnectionsInGroup` returns up to 200 connections in a page, with `nextLink`.
- Errors have the form `{"code": "…", "message": "…"}` and the header `x-ms-error-code`. The texts are the simulator's own.

## State

Connections, groups and permissions are in memory and end with the WebSocket connection. A restart of the simulator ends all of them; the resource itself is kept with `--state`. Deleting the resource, stopping it with `resourceStopped` `"true"`, or closing it to clients with its network settings closes its connections within a few seconds. A stopped resource answers `503`.

## Limits

| Item | Limit |
| --- | --- |
| One message or request body | 1 MB (Azure) |
| Name of a group | 1,024 characters (Azure) |
| Connections of all resources | 100 |
| Groups that have members | 1,000 |
| Permissions of a connection | 100 |
| Messages that wait for one client | 1 MiB, or one larger message; each counts 64 bytes more than its data. After that the client is disconnected (`SlowClient`) |
| Silence of a client | 60 seconds, with a ping every 20 seconds (`PingTimeout`) |

Rows without "(Azure)" are the simulator's own. They hold for every SKU.

## What is different or refused

- The subprotocols `json.reliable.webpubsub.azure.v1`, the protobuf ones and MQTT, and the kind `SocketIO`. A client that offers only these gets `400`, and `/clients/…` answers `501`. Streams (`stream`, `streamData`) are answered with `streamClosed`.
- Event handlers, event listeners, hub settings (`WebPubSubHubs_*`), access keys, custom domains, certificates, replicas, private endpoints and shared private links answer `501` in Azure Resource Manager.
- Client certificates, live traces, resource logs and `regionEndpointEnabled` are refused.
- A resource with `publicNetworkAccess` `Disabled` answers `403` to every request and every handshake. The simulator has no private endpoint, so nothing reaches it. Otherwise `networkACLs` decides as [documented](https://learn.microsoft.com/en-us/azure/azure-web-pubsub/howto-secure-network-access-control): `publicNetwork` allows or denies `ClientConnection` and `RESTAPI`, and `defaultAction` counts for a type that it does not name. The simulator does not evaluate `ipRules`, because they name public addresses. Clients that are already connected are disconnected within a few seconds, which is the simulator's own choice.
- `disableLocalAuth` and `disableAadAuth` change nothing, because access keys and tokens get `401` everywhere.
- Without a `sku` the resource gets `Free_F1`.
- The documentation does not name the errors `NoEventHandler` and `TooManyGroups`, the WebSocket close codes, the `404` for a connection or user that does not exist, the `503` of a stopped resource and the default SKU. They are the simulator's own choice.

## Test

`test/e2e/azure_web_pubsub.py` calls the REST API with the official client and connects real WebSocket clients, with a restart, a stop, a deletion and a second team.
