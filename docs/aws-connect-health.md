# Amazon Connect Health

The simulator serves 12 operations of the API `connecthealth`, which AWS signs as `health-agent`: domains, subscriptions and the tags of domains. A domain is the container of the service, and a subscription is the licence of one user for ambient documentation.

**They are settings only.** No agent answers a call, no session listens, and no model writes notes or codes. A subscription enables nothing, and nothing is billed. Never use the simulator for clinical decisions, and send it synthetic text only.

Sources read on 2026-12-25: the botocore 1.45.8 model `connecthealth/2025-01-29`, the [API reference](https://docs.aws.amazon.com/connecthealth/latest/APIReference/Welcome.html), the user guide pages on [subscriptions](https://docs.aws.amazon.com/connecthealth/latest/userguide/al-subscription-management.html), [CloudTrail logs](https://docs.aws.amazon.com/connecthealth/latest/userguide/logging-using-cloudtrail.html) and [quotas](https://docs.aws.amazon.com/connecthealth/latest/userguide/connecthealth-quotas.html), the [endpoints](https://docs.aws.amazon.com/general/latest/gr/connecthealth.html), and the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_connecthealth.html).

## A domain and a subscription

```python
import boto3  # 1.45.8, see test/e2e/requirements-newer-models.txt

health = boto3.client('connecthealth', region_name='us-east-1', endpoint_url='http://127.0.0.1:4566')
domain = health.create_domain(name='ward')['domainId']
subscription = health.create_subscription(domainId=domain)['subscriptionId']
health.deactivate_subscription(domainId=domain, subscriptionId=subscription)
health.activate_subscription(domainId=domain, subscriptionId=subscription)
health.delete_domain(domainId=domain)
```

Use the endpoint and the credentials that the simulator shows. The service answers in us-east-1 and us-west-2, the Regions that both AWS and the simulator serve. Another Region gets `ValidationException`.

## Operations and permissions

`<domain>` is `arn:aws:health-agent:<region>:<account>:domain/<id>` and `<subscription>` is `<domain>/subscription/<id>`. The IAM actions have the prefix `health-agent`. An operation with two resources must be allowed on both.

| Operation | Resources of the IAM action of the same name |
| --- | --- |
| `CreateDomain`, `ListDomains` | `*`. `CreateDomain` with tags also needs `health-agent:TagResource`. |
| `GetDomain`, `DeleteDomain`, `ListSubscriptions`, `TagResource`, `UntagResource`, `ListTagsForResource` | `<domain>` |
| `CreateSubscription`, `GetSubscription`, `ActivateSubscription`, `DeactivateSubscription` | `<domain>` and `<subscription>` |

A denied request answers `AccessDeniedException` with HTTP 401, as the model says. The condition keys of the service are not evaluated: a statement that allows with a condition allows nothing, and a policy with a condition that the simulator does not know, such as `aws:RequestTag/…`, is refused when it is stored. Leave out the `Condition` for an exercise.

## Refused operations

These need a clinical model, a voice stream or the data of patients. They return `UnknownOperationException` with HTTP 501, for every caller:

- `StartMedicalCodingJob`, `GetMedicalCodingJob`
- `StartPatientInsightsJob`, `GetPatientInsightsJob`
- `StartMedicalScribeListeningSession`, `GetMedicalScribeListeningSession`
- `CreateDataset`, `GetDataset`, `ListDatasets`, `DeleteDataset`
- `SubmitFeedback`

The simulator does not decode their request body, so no note, patient detail or access token of a FHIR server is stored or logged. To check a signature, it can read the body into memory and compute its digest.

Some of them have the official host prefix `runtime.` or `streaming.`, which cannot address the loopback endpoint. To see the 501 with boto3, turn the prefix off with `Config(inject_host_prefix=False)`. The served operations have no prefix.

`CreateDomain` with `webAppSetupConfiguration` answers `ValidationException`. It would create a web application in IAM Identity Center, which does not exist here. The create form of the console shows this member too: leave it empty. No answer has a `webAppUrl` or a `webAppConfiguration`.

## Behaviour

- A subscription starts `ACTIVE`. `DeactivateSubscription` makes it `INACTIVE` and `ActivateSubscription` makes it `ACTIVE` again. The API has no operation that deletes a subscription. The console has no button for the two operations: use an SDK or the API reference.
- `DeleteDomain` deletes the domain and its subscriptions.
- An account has at most 10 domains, in all Regions together. One more answers `ServiceQuotaExceededException` with HTTP 402.
- `kmsKeyArn` must name an enabled key of the local AWS KMS in the same account and Region. The domain then reports `CUSTOMER_MANAGED_KEY`, otherwise `AWS_OWNED_KEY`. **The records are not encrypted with that key.**

## Choices of the simulator

AWS does not document these, so they can differ from AWS:

- A new domain is `ACTIVE` at once.
- `activatedAt` of a new subscription equals `createdAt`.
- `ActivateSubscription` for an active subscription, and `DeactivateSubscription` for an inactive one, succeed and change nothing. If two such requests for one subscription run at the same time, one of them can answer `ValidationException`; send it again.
- `DeleteDomain` answers `DELETING` and the records are gone at once. `ListDomains` with the status `DELETING` or `DELETED` is empty.
- A key that cannot be used, a tag key that starts with `aws:`, and more than 50 tags answer `ValidationException`.
- A domain has at most 1,000 subscriptions. Request rates are not limited.

## Checks

`test/e2e/catalog_fixtures/connecthealth.json` runs every served operation with boto3 1.45.8 through `test/e2e/aws_catalog_fixtures.py`: the refusals, a restart, a second team and the cleanup. `test/e2e/connect_health_text.py` sends synthetic clinical text to the refused operations and then searches the files and the error output of the simulator for it. The service-scripts job of a manual CI run starts both with the newer SDK. `internal/aws/catalog/connect_health_test.go` checks the states, the quota and both IAM resources.
