# AWS RTB Fabric

The simulator serves requester gateways, responder gateways and the links between them, and one local path on which a bid request crosses an active link to a responder that really answers. Nothing leaves the process: no VPC, network interface, DNS name or TLS endpoint is created or contacted.

Names, members, errors and states come from the botocore 1.41.6 model that the catalog embeds (`rtbfabric`, API version 2023-05-15), the API reference, the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/rtbfabric/rtbfabric.json) and the [user guide](https://docs.aws.amazon.com/rtb-fabric/latest/userguide/what-is-rtb-fabric.html).

| Operation | IAM action, resource | Local behaviour |
| --- | --- | --- |
| Create, Get, List, Update and Delete RequesterGateway(s) and ResponderGateway(s) | the action of the same name, the gateway | Configuration, ACTIVE at once. Get counts the links of the gateway when it is read. A gateway that still has links cannot be deleted (`ValidationException`; the pinned botocore model has no conflict error for these operations, while the current AWS reference lists `ConflictException`). |
| [CreateLink](https://docs.aws.amazon.com/rtb-fabric/latest/api/API_CreateLink.html) | `rtbfabric:CreateLink`, `*` | A requester gateway requests a link to a responder gateway: `REQUESTED` on both sides. |
| [AcceptLink](https://docs.aws.amazon.com/rtb-fabric/latest/api/API_AcceptLink.html) | `rtbfabric:AcceptLink`, the link | Only for the responder gateway and a `REQUESTED` link: `ACTIVE` on both sides at once. |
| [RejectLink](https://docs.aws.amazon.com/rtb-fabric/latest/api/API_RejectLink.html) | `rtbfabric:RejectLink`, the link | As AcceptLink: `REJECTED` on both sides. |
| [GetLink](https://docs.aws.amazon.com/rtb-fabric/latest/api/API_GetLink.html), [ListLinks](https://docs.aws.amazon.com/rtb-fabric/latest/api/API_ListLinks.html) | `rtbfabric:GetLink`, the link; `rtbfabric:ListLinks`, `*` | The link as the named gateway sees it. |
| [UpdateLink](https://docs.aws.amazon.com/rtb-fabric/latest/api/API_UpdateLink.html) | `rtbfabric:UpdateLink`, the link | Replaces the log settings of the named side. |
| [DeleteLink](https://docs.aws.amazon.com/rtb-fabric/latest/api/API_DeleteLink.html) | `rtbfabric:DeleteLink`, the link | From either side; the link is removed from both gateways at once. |
| TagResource, UntagResource, ListTagsForResource | the action of the same name, the gateway or link | Each side of a link has its own ARN and tags. |

UpdateLinkModuleFlow and the inbound and outbound external link operations answer HTTP 501 `UnknownOperationException`.

## Links

- One link ID names the link under both gateways (`gateway/{gateway ID}/link/{link ID}`). `direction` is `REQUEST` for the requester gateway and `RESPONSE` for the responder gateway. Attributes (`customerProvidedId`), tags and log settings belong to one side and are not shown to the other. Status changes are written to both sides in one transaction.
- Both gateways are of the same account and Region.
- "Links that are not accepted within 7 days of requesting will time out, and will need to be re-initiated." The simulator then reports `FAILED`; AWS does not document the status.
- A gateway creates at most 2 links, the documented default [quota](https://docs.aws.amazon.com/rtb-fabric/latest/userguide/rtb-fabric-quotas.html) (`ServiceQuotaExceededException`, HTTP 402). Rejected and timed out links count until they are deleted.
- Log settings are stored; no log is delivered. `attributes.responderErrorMasking` is refused with `ValidationException`, because responses are passed through unchanged.

## A bid request

```
curl -i -X POST -H "X-Simulator-Token: $TOKEN" -H "X-Simulator-Service: rtbfabric" -d '{"id":"1"}' \
  http://127.0.0.1:$PORT/_rtbfabric/us-east-1/<requester gateway ID>/link/<link ID>/openrtb
```

This stands for the URL `https://{gateway ID}.{account}.gateway.rtbfabric.{Region}.amazonaws.com/link/{link ID}`, which exists only inside the VPC of the requester gateway. What follows the link ID, and the query, go to the responder. For another Region than `us-east-1`, also send it as `X-Simulator-Region`; a Region that differs from the path answers 404. The local access token is required; no IAM action is evaluated, because the authorization reference has none for bid requests.

**Which responder is called.** The API lets a responder gateway name a domain name and port, an Auto Scaling group or EKS endpoints. It has no Lambda target. The simulator can call one of these: a `domainName` that is the DNS name of a local [Application Load Balancer](elb.md) (`<name>-<number>.<Region>.elb.simulator.invalid`) of the same Region, with `protocol` HTTP and the `port` of one of its listeners. The load balancer answers with its fixed response or with its registered Lambda function. The link must have been created with `httpResponderAllowed: true`, which defaults to false here.

**Latency limit.** "RTB Fabric waits up to 1.5 seconds for a responder to answer a forwarded request." The simulator stops the responder's Lambda function 1,500 ms after it received the event and answers 408; a request body that takes longer than 1,500 ms to arrive also gets 408. The start of the Python interpreter, which the simulator repeats for every call and which can take most of a second, is its own overhead and is not counted, nor is the wait for one of the two local function slots: a whole request can therefore take longer than the limit. `X-Simulator-RTB-Latency-Limit-Ms` states the limit. The limit is not adjustable: the pinned API version has no `timeoutInMillis`.

| Answer | `x-amz-response-source` | When |
| --- | --- | --- |
| The responder's status and body | `Responder` | The load balancer answered, its own 502 and 503 included. The body is sent as a download with `ETag`, `Content-Language` and `X-App-*` headers only, as for a load balancer. |
| 408 `Timeout waiting for response from responder.` | `RTBFabric` | The latency limit passed. |
| 503 `Service temporarily unavailable` | `RTBFabric` | The link is not `ACTIVE`, or the responder cannot be reached: another domain name, no listener on the port, HTTPS, a managed endpoint, or HTTP that the link does not allow. |
| 404, 405, 413 | `RTBFabric` | No such link of a requester gateway, a method other than POST, or a body over 256 KiB (simulator limit). |

Errors have the documented body `{"error":"true","reason":"..."}`; `X-Simulator-RTB-Reason` says what the simulator found. Every answer for a known link has `x-amz-rtb-link-id`, and so has the request the responder receives.

## Not done

- Routing configuration beyond the responder gateway's domain name, port and protocol: link routing rules, link flows, `timeoutInMillis` and external links are either newer than the pinned API version or answer 501. Modules (rate limiter, OpenRTB filter, error masking) do not run.
- VPCs, subnets, security groups, trust stores, Auto Scaling groups and EKS endpoints are stored without a check and filter nothing. No metrics, logs or transactions-per-second limits exist.
- Not verified against AWS: the errors for a link requested or answered by the wrong gateway, for deleting a gateway with links, for a bid request over a link that is not active, and whether an HTTP responder without `httpResponderAllowed` is refused when the link is created instead.
