# AWS Interconnect

The simulator serves 11 of the 16 operations of the `interconnect` API: the environments that a team can choose, the attach points, and the connections that it requests, describes, tags and deletes.

**No circuit exists and no partner is contacted.** AWS [describes](https://docs.aws.amazon.com/interconnect/latest/api/API_Connection.html) `requested` as the initial state, in which a connection stays until it is accepted on the partner's portal. The simulator has no partner, so every connection stays `requested`. It never carries traffic, and the Direct Connect gateway does not change.

Sources read on 2026-12-25: the botocore 1.45.8 model `interconnect/2022-07-26`, the [API reference](https://docs.aws.amazon.com/interconnect/latest/api/Welcome.html), the user guide pages on [multicloud](https://docs.aws.amazon.com/interconnect/latest/userguide/getting-started-multicloud.html) and [last mile](https://docs.aws.amazon.com/interconnect/latest/userguide/getting-started-lastmile.html) connections and [quotas](https://docs.aws.amazon.com/interconnect/latest/userguide/quotas_for_aws_interconnect.html), and the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_interconnect.html).

## Synthetic environments

An environment is a partner and a location that a connection can lead to. AWS publishes the pairs of partners and Regions, but not the identifiers of its environments or the bandwidths that each one has, so the simulator has none of its own. The operator supplies synthetic ones at start-up:

```
tenkacloud-simulator --interconnect-environments-file environments.json
```

```json
{
  "environments": [
    {
      "region": "us-east-1",
      "environmentId": "synthetic-cloud-1",
      "provider": {"cloudServiceProvider": "Example Cloud"},
      "location": "example-east",
      "state": "available",
      "type": "Multicloud",
      "bandwidths": {"available": ["500Mbps", "1Gbps"], "supported": ["500Mbps", "1Gbps", "10Gbps"]},
      "activationPageUrl": "https://partner.example/activate",
      "remoteIdentifierType": "account"
    }
  ]
}
```

- The file is one JSON object of at most 1 MiB in a regular file. Each record has the official shape [Environment](https://docs.aws.amazon.com/interconnect/latest/api/API_Environment.html) and, in `region`, the Region in which it exists. `activationPageUrl` and `remoteIdentifierType` are optional.
- `provider` has one member: `cloudServiceProvider` for a multicloud connection or `lastMileProvider` for a last mile connection. `type` must be `Multicloud` for the first, the value in an [example of AWS](https://docs.aws.amazon.com/interconnect/latest/userguide/logging-using-cloudtrail.html), and another text for the second, for which AWS shows no value. Every available bandwidth must also be a supported one. `activationPageUrl` must be an HTTPS URL; the simulator only returns it and never opens it.
- The file is read once. An invalid file, an identifier that is listed twice or a Region that the simulator does not serve stops the start. Participants cannot change these records through any API. Without the flag the list is empty and no connection can be created.

## A connection from request to deletion

```python
import boto3  # 1.45.8, see test/e2e/requirements-newer-models.txt

at = {'region_name': 'us-east-1', 'endpoint_url': 'http://127.0.0.1:4566'}
gateway = boto3.client('directconnect', **at).create_direct_connect_gateway(directConnectGatewayName='hub')['directConnectGateway']
interconnect = boto3.client('interconnect', **at)
environment = interconnect.list_environments()['environments'][0]
connection = interconnect.create_connection(
    environmentId=environment['environmentId'], bandwidth='1Gbps', description='to example cloud',
    attachPoint={'directConnectGateway': gateway['directConnectGatewayId']})['connection']
interconnect.get_connection(identifier=connection['id'])['connection']['state']  # requested
interconnect.delete_connection(identifier=connection['id'])['connection']['state']  # deleting
```

Use the endpoint and the credentials that the simulator shows. The API has two protocols. boto3 uses AWS JSON 1.0, which the simulator reads. An SDK that sends Smithy RPC v2 CBOR gets `UnknownOperationException` with HTTP 501, written in CBOR.

## Operations and permissions

`<connection>` is `arn:aws:interconnect:<region>:<account>:connection/<id>`. The IAM action has the name of the operation.

| Operation | Resource | Behaviour |
| --- | --- | --- |
| `ListEnvironments` | `*` | The operator's environments of the Region, by `provider` and `location`. |
| `GetEnvironment` | `arn:aws:interconnect:<region>:<account>:environment/<id>` | One environment. |
| `ListAttachPoints` | `*` | The [Direct Connect gateways](aws-direct-connect.md) of the account, for an environment that exists. |
| `CreateConnection` | `<connection>`, and `interconnect:TagResource` on it for a request with tags | Stores a `requested` connection. |
| `GetConnection` | `<connection>` | One connection, with its activation key. |
| `ListConnections` | `*` | The connections of the Region, by `state`, `environmentId`, `provider` and `attachPoint`. |
| `UpdateConnection` | `<connection>` | Changes the description. |
| `DeleteConnection` | `<connection>` | Answers `deleting`; the connection is gone at once. |
| `TagResource`, `UntagResource` | `<connection>` | Tags of a connection. |
| `ListTagsForResource` | `*` | Tags of a connection. |
| `AcceptConnectionProposal`, `DescribeConnectionProposal` | | HTTP 501: they need a key from the portal of a partner. |
| `StartPartnerAvailabilitySearch`, `GetPartnerAvailabilitySearch`, `ListPartnerAvailabilitySearches` | | HTTP 501: they send a street address to partners. |

- The ID of a connection does not exist before the request, so allow `CreateConnection` on `connection/*`.
- IAM of the simulator refuses to store a policy with a condition on `interconnect:RemoteAccount`, `aws:RequestTag` or `aws:TagKeys`. It stores one with a condition on `aws:ResourceTag`, but does not compare the tags: a policy document with this condition in any statement allows no operation of this service. The example in the [user guide](https://docs.aws.amazon.com/interconnect/latest/userguide/security-iam-id-based-policy-examples.html) that compares a tag with `${aws:username}` is refused too, because of the variable. See [conditions](iam-policy-conditions.md).
- The service authorization reference names no `directconnect` action, so none is asked for. Who may call `ListAttachPoints` sees the IDs and names of all gateways of the account.

## Rules of CreateConnection

| Request | Answer |
| --- | --- |
| An environment that the Region does not have | `ResourceNotFoundException` (404) |
| An `unavailable` environment, or a bandwidth that is not in `bandwidths.available` | `InterconnectClientException` (400) |
| A Direct Connect gateway that the account does not have, or `attachPoint.arn` | `ResourceNotFoundException` (404) |
| A fifth `requested` connection in the Region, or a third one for a provider | `ServiceQuotaExceededException` (402) |
| The `clientToken` of an earlier request with other parameters | `ConflictException` (409) |

The quota of 10 connections per account is never reached, because all connections here are `requested`.

## Choices of the simulator

AWS does not document these, so they can differ from AWS:

- The names of the errors in the table above, except the quota and the form of the request. The API reference describes each error in general and does not say which one an environment, a bandwidth or an attach point gets.
- `activationKey` and `sharedId` are random UUIDs made here. No partner portal accepts the key.
- A connection without a description has its ID as the description. The model requires a description in every answer, and it is optional in the request.
- `billingTier` is left out.
- `remoteAccount` is checked for its form, then discarded: no operation returns it, and no partner verifies it. It is not required, even if the environment has a `remoteIdentifierType`.
- `attachPoint.arn` is never found. Its official pattern allows only the ARN of an AWS Interconnect connection, and the API reference names the Direct Connect gateway as the only attach point.
- `UpdateConnection` with a bandwidth gets `InterconnectClientException`: AWS requires the partner to agree to it.
- The `clientToken` of `DeleteConnection` is not kept: a repeated deletion gets `ResourceNotFoundException`.
- A Direct Connect gateway can be deleted while a connection names it. The connection keeps the gateway ID.

## Console

In **AWS service catalog**, select **AWS Interconnect**. The generic page lists the connections and the environments, and it creates, edits, tags and deletes connections. `attachPoint` takes `{"directConnectGateway": "<ID>"}`. The page of **AWS Direct Connect** lists the gateways by name and shows the ID of the one that is opened. No page calls `ListAttachPoints`, which returns the same gateways; use an SDK or the API reference page for it.

## Checks

`test/e2e/catalog_fixtures/interconnect.json` runs every served operation with boto3 1.45.8 through `test/e2e/aws_catalog_fixtures.py`: the refusals, a restart, a second team without the file, and the cleanup. `internal/aws/catalog/interconnect_test.go` checks the file, the quotas, the IAM resources and the answer in CBOR.
