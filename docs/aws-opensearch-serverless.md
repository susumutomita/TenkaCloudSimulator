# Amazon OpenSearch Serverless

The simulator keeps collections of type `SEARCH`, their encryption, network and data access policies, and the documents of the collections in the team's SQLite database. The pinned SDK model is botocore 1.41.6 `opensearchserverless` (JSON 1.0, signing name `aoss`). Documents are written and searched with the OpenSearch REST API at the collection endpoint, in the same document store as the domains of [Amazon OpenSearch Service](aws-opensearch.md). No OpenSearch Compute Unit, shard, replica or dashboard exists.

## Operations

| Operation | Local behaviour |
| --- | --- |
| [CreateSecurityPolicy](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_CreateSecurityPolicy.html), [GetSecurityPolicy](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_GetSecurityPolicy.html), [ListSecurityPolicies](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_ListSecurityPolicies.html), [UpdateSecurityPolicy](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_UpdateSecurityPolicy.html), [DeleteSecurityPolicy](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_DeleteSecurityPolicy.html) | Encryption and network policies. A name is unique within its type. An update needs the current `policyVersion`, else `ConflictException`. |
| [CreateAccessPolicy](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_CreateAccessPolicy.html), [GetAccessPolicy](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_GetAccessPolicy.html), [ListAccessPolicies](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_ListAccessPolicies.html), [UpdateAccessPolicy](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_UpdateAccessPolicy.html), [DeleteAccessPolicy](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_DeleteAccessPolicy.html) | Data access policies. After a deletion the callers lose the access that the policy granted. In both lists `resource` keeps the policies with a rule for one of the resources; it takes the forms a rule takes, such as `index/books/*`, which only a rule for all these indexes matches. |
| [CreateCollection](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_CreateCollection.html) | Needs an encryption policy with a rule for the name, else `ValidationException`. The collection is `ACTIVE` at once, because its endpoint then answers. |
| [BatchGetCollection](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_BatchGetCollection.html), [ListCollections](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_ListCollections.html) | BatchGetCollection takes `ids` or `names`, returns `collectionEndpoint` and lists what it did not find in `collectionErrorDetails`. No `dashboardEndpoint` is returned. |
| [UpdateCollection](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_UpdateCollection.html) | Changes the description. The model gives this operation no `ResourceNotFoundException`, so an unknown ID answers `ValidationException`. |
| [DeleteCollection](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_DeleteCollection.html) | Deletes the collection with its indexes and documents. |
| [TagResource](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/opensearch-service/latest/ServerlessAPIReference/API_ListTagsForResource.html) | Tags of a collection. |

Every other official operation answers HTTP 501 `UnknownOperationException`: VPC endpoints, security configurations (SAML), lifecycle policies, account settings, GetPoliciesStats and the index operations of the control plane. CreateCollection answers the same for the types `VECTORSEARCH` and `TIMESERIES`, and for a missing type, because the API reference states no default.

## Open a collection

```sh
aws opensearchserverless create-security-policy --name books --type encryption \
  --policy '{"Rules":[{"ResourceType":"collection","Resource":["collection/books"]}],"AWSOwnedKey":true}'
aws opensearchserverless create-security-policy --name books --type network \
  --policy '[{"Rules":[{"ResourceType":"collection","Resource":["collection/books"]}],"AllowFromPublic":true}]'
aws opensearchserverless create-access-policy --name books --type data \
  --policy '[{"Rules":[{"ResourceType":"index","Resource":["index/books/*"],"Permission":["aoss:*"]}],"Principal":["arn:aws:iam::000000000000:user/simulator-admin"]}]'
aws opensearchserverless create-collection --name books --type SEARCH
aws opensearchserverless batch-get-collection --names books
```

The administrator of the simulator is the principal `simulator-admin`. A policy names it, or an exercise identity `NAME`, as `arn:aws:iam::ACCOUNT:user/NAME` or `arn:aws:iam::ACCOUNT:role/NAME`; the simulator does not tell the two forms apart.

## Policies

A document that could not be evaluated is refused with `ValidationException` before it is stored.

- A policy has exactly the members of the guide pages [Encryption](https://docs.aws.amazon.com/opensearch-service/latest/developerguide/serverless-encryption.html), [Network access](https://docs.aws.amazon.com/opensearch-service/latest/developerguide/serverless-network.html) and [Data access control](https://docs.aws.amazon.com/opensearch-service/latest/developerguide/serverless-data-access.html), and at most 10,240 bytes, the AWS [quota](https://docs.aws.amazon.com/general/latest/gr/opensearch-service.html).
- A resource is `collection/NAME` or `index/COLLECTION/INDEX`. A name is complete or a prefix followed by `*`; a `*` anywhere else is refused.
- Encryption: `AWSOwnedKey` must be true. `KmsARN` is refused, because no document is encrypted with a key of the local AWS KMS. A name or prefix that another encryption policy holds already answers `ConflictException`. A later change or deletion does not affect existing collections.
- Network: `AllowFromPublic` must be true. False needs a VPC endpoint or an AWS service as the source, and the simulator has neither. "Public" is the local listener, which stays on numeric loopback. AWS asks to detach a network policy from all collections before its deletion; here DeleteSecurityPolicy answers `ConflictException` while a rule matches a collection. The AWS pages do not name the error.
- Data access: principals are IAM roles and users of the account without a path. SAML identities and rules for `model` resources are refused. Permissions for `collection` resources are stored; no served operation needs one.

## The collection endpoint

`collectionEndpoint` is `http://127.0.0.1:PORT/_aoss/REGION/COLLECTION_ID`. The address is the loopback socket that accepted the request. A collection created again under the same name gets a new ID and starts empty, and the old endpoint answers HTTP 404. Sign requests for the service `aoss` with the dummy `TCSIM` credentials. Like the domain endpoint for `es`, it also takes an unsigned request that has the header `X-Simulator-Service: aoss` and a valid local access token, the form the local console uses.

A request is checked in this order; the two hints are those of the [troubleshooting page](https://docs.aws.amazon.com/opensearch-service/latest/developerguide/serverless-troubleshooting.html):

1. A request signed for another service, such as `es`, answers 403. The header `x-amz-content-sha256`, which AWS requires, is not checked.
2. IAM allows `aoss:APIAccessAll` on `arn:aws:aoss:REGION:ACCOUNT:collection/ID`, else 403. This comes before the network policy, so that a caller without the permission does not learn which collections exist.
3. A network policy opens the collection, else 401 with `X-Aoss-Response-Hint: X01:network-policy-deny`.
4. A data access policy grants the caller the permission below on the index, else 403 with `X01:gw-helper-deny`.

| Request | Permission |
| --- | --- |
| `PUT /{index}` | `aoss:CreateIndex` |
| `GET` and `HEAD /{index}`, `GET /{index}/_mapping` | `aoss:DescribeIndex` |
| `PUT` and `POST /{index}/_mapping` | `aoss:UpdateIndex` |
| `DELETE /{index}` | `aoss:DeleteIndex` |
| `PUT` and `DELETE /{index}/_doc/{id}` | `aoss:WriteDocument` |
| `GET /{index}/_doc/{id}`, `GET` and `POST /{index}/_search` | `aoss:ReadDocument` |

`_mappings` is the same as `_mapping`. The permissions are those of the page [Supported operations](https://docs.aws.amazon.com/opensearch-service/latest/developerguide/serverless-genref.html). Every other operation of that page, such as `_bulk`, `_count` and `POST /{index}/_doc`, and every path it does not list answer HTTP 501.

Mappings, documents, queries and their limits are those of the [domains](aws-opensearch.md#the-domain-endpoint): text and keyword fields only, no dynamic mapping, no relevance score. Therefore:

- An index created without a mapping holds no document until `PUT /{index}/_mapping` adds fields. A write does not create an index.
- `GET /{index}` returns the mappings only. Index settings are refused.
- A write is searchable at once. AWS refreshes a search collection about every 10 seconds ([overview](https://docs.aws.amazon.com/opensearch-service/latest/developerguide/serverless-overview.html)).

## Authorization of the control plane

Each operation checks the `aoss` action of its name before it reads anything. UpdateCollection, DeleteCollection and the tag operations check it on the collection ARN, all others on `*`, as in the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_opensearchserverless.html). CreateCollection with tags also checks `aoss:TagResource` on the ARN of the new collection. The condition keys `aoss:collection`, `aoss:index` and `aoss:CollectionId` are not evaluated.

Not checked: `iam:CreateServiceLinkedRole`, which AWS requires for the [first collection](https://docs.aws.amazon.com/opensearch-service/latest/developerguide/serverless-service-linked-roles.html), because the simulator creates no service-linked role, and the `osm` actions that the reference lists beside `aoss` for the tag operations. `aoss:AddCollectionToCollectionGroup` does not apply: the pinned model has no collection groups.

## Limits

- 20 collections and 50 policies of each kind per Region, and 16 indexes per collection. These are the simulator's own; AWS allows more.
- `standbyReplicas` `ENABLED` is refused, because no replica exists. `DISABLED` is stored, and an omitted value stays absent.
- A create or update repeated with its `clientToken` gets the stored resource. A repeated deletion answers `ResourceNotFoundException`.

## Console and tests

Open **AWS service catalog** and select **Amazon OpenSearch Serverless**. The generic page manages collections and policies; it does not write documents.

`test/e2e/catalog_fixtures/opensearchserverless.json` runs with the catalog fixtures. `test/e2e/opensearch_documents.py` also drives a collection endpoint; it is run by hand and is not a CI step.
