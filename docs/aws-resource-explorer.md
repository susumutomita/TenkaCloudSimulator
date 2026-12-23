# AWS Resource Explorer search

Resource Explorer in this simulator searches the resources that exist in your team's simulator at the moment of the request. There is no indexer, no background replication and no invented resource. [AWS Resource Explorer guide](https://docs.aws.amazon.com/resource-explorer/latest/userguide/welcome.html)

## How the list is produced

`Search` and `ListResources` read the table of stored catalog resources and the tables of the simulator's native services inside one read transaction, keep the rows that the called Region's index covers and apply the view filter and the query. A resource appears when its row exists and disappears when it is deleted, with no delay. The result order is the catalog rows in creation order, then the native resources in ARN order; it is not relevance. `LastReportedAt` is the time of the request. `Search` reaches at most 1,000 results, as the official `QueryString` documentation says, and `Count.Complete` is false beyond that; `ListResources` has no cap and pages through every match. A page holds 100 results unless `MaxResults` says otherwise; the default page size is a simulator choice, since AWS says only "a value appropriate to the operation".

A stored resource is indexed when its ARN shape (the ARN service and resource part, each placeholder as `*`) is a resource ARN format of its service in the [AWS service authorization reference](https://servicereference.us-east-1.amazonaws.com/). `internal/aws/catalog/resource_arn_formats.txt` is a copy of the formats of every AWS service, so a resource the simulator starts to store is searched without a list to extend; `tools/resource-explorer-types/generate.py` refreshes the copy when AWS publishes new formats. The resource type is the ARN service and the first ARN resource segment after any leading slash, for example `ssm-incidents:response-plan` or `signer:signing-profiles`, and `ListSupportedResourceTypes` returns exactly those types, not AWS's own Resource Explorer list (whether each derived name matches it is unverified). Settings and objects without an official resource ARN (account settings, alternate contacts, Lake Formation LF-tags and others), singleton kinds, kinds whose ARN carries the account after the type (such as Inspector filters) and child kinds whose first ARN segment equals their parent's (such as Amazon Keyspaces tables) are never listed. Resources that the simulator does not keep in the shared table are neither found nor offered as a type: Bedrock foundation models and Ground Station satellites and stations (AWS owns them), and the Lightsail disks and static IPs, Savings Plans, Launch Wizard deployments, Data Pipeline pipelines, Well-Architected custom lenses, Polly lexicons and other resources that live in a service's own table. The specification of such a kind says so (`Unsearched` or `Supplied` in `internal/aws/catalog/spec.go`). A resource whose deletion has finished is not found even while its service still keeps the record (App Runner services, Elastic Beanstalk environments, Amazon EKS clusters and node groups, Amazon MQ brokers, Aurora DSQL clusters; `Gone` in the same file). Rows of Resource Explorer itself (`resource-explorer-2:index`, `resource-explorer-2:view`) are included.

## Resources of native services

Services that keep their own stores in the simulator are read by `LocalResourceExplorerInventory` in `internal/aws/resource_explorer_inventory.go`, in the same read transaction as the catalog rows. Each resource is reported with the type spelled on the official page [Resource types you can search for with Resource Explorer](https://docs.aws.amazon.com/resource-explorer/latest/userguide/supported-resource-types.html), and `ListSupportedResourceTypes` lists these types too.

| Store | Resource type | Region reported | Tags reported |
| --- | --- | --- | --- |
| S3 buckets | `s3:bucket` | the bucket's Region | yes |
| DynamoDB tables | `dynamodb:table` | the table's Region | no tag store |
| IAM roles, customer managed policies, instance profiles | `iam:role`, `iam:policy`, `iam:instance-profile` | `global` | no tag store (AWS also does not search IAM tags) |
| EC2 VPCs, subnets, security groups, internet gateways, route tables, network ACLs | `ec2:vpc`, `ec2:subnet`, `ec2:security-group`, `ec2:internet-gateway`, `ec2:route-table`, `ec2:network-acl` | the resource's Region | yes |
| EBS volumes and snapshots | `ec2:volume`, `ec2:snapshot` | the resource's Region | yes |
| Lambda functions | `lambda:function` | the function's Region | yes |
| SQS queues, SNS topics, KMS keys, Secrets Manager secrets | `sqs:queue`, `sns:topic`, `kms:key`, `secretsmanager:secret` | the resource's Region | no tag store |
| CloudWatch Logs log groups, CloudWatch alarms | `logs:log-group`, `cloudwatch:alarm` | the resource's Region | no tag store |
| Systems Manager parameters and documents | `ssm:parameter`, `ssm:document` | the resource's Region | no tag store |
| Application and Network Load Balancers, target groups | `elasticloadbalancing:loadbalancer/app`, `elasticloadbalancing:loadbalancer/net`, `elasticloadbalancing:targetgroup` | the resource's Region | no tag store |
| Route 53 hosted zones, CloudFront distributions | `route53:hostedzone`, `cloudfront:distribution` | `global` (their ARNs carry no Region) | no tag store |
| API Gateway REST APIs, CloudFormation stacks | `apigateway:restapis`, `cloudformation:stack` | the resource's Region | yes |
| Cognito user pools | `cognito-idp:userpool` | the pool's Region | no tag store |
| WAF web ACLs (regional) | `wafv2:webacl` | the ACL's Region | yes |

"No tag store" means the simulator's implementation of that service keeps no tags, so the resource has no `tags` property and `tag:none` matches it. Not indexed: EC2 instances (they exist only while a guest runtime holds them), child objects such as API Gateway stages, log streams, Cognito groups and IAM inline policies, the built-in AWS managed IAM policy (it does not belong to the account), SimpleDB domains and CodeStar Notifications rules. Whether AWS reports S3 buckets in their own Region and Route 53 and CloudFront under `global` is not stated on the supported-types page and is unverified.

A resource the native inventory reports with an undeclared type or an ARN that does not parse fails the request with HTTP 500 instead of being answered or silently dropped; a corrupt stored tag document fails the same way. An ARN reported twice is listed once.

## Indexes, Regions and views

- A Region answers only when it has an index. Without one, `Search` fails with `ResourceNotFoundException` (the error AWS uses for this case is unverified).
- A `LOCAL` index covers its own Region. An `AGGREGATOR` index covers every Region that has an index. Global resources (ARN without a Region) are reported as Region `global` and come with any index; whether AWS places them the same way is unverified. Only one aggregator can exist; the 24 hour wait after demotion is not enforced. `GetIndex` derives `ReplicatingFrom` and `ReplicatingTo` from the stored indexes.
- A view's filter is combined with the query using AND. Views are stored per Region and cannot be used from another Region. The only included property is `tags`.
- `Search` and `ListResources` both need `resource-explorer-2:Search` on the view, as the [authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsresourceexplorer.html) lists. Authorization happens before the view is read, so a denied caller cannot tell whether a view exists.
- Without `ViewArn` the Region's default view is used. A Region with no default view, a deleted default view or a denied principal all answer `UnauthorizedException` (401). `AssociateDefaultView`, `GetDefaultView`, `DisassociateDefaultView`, `GetIndex` and `ListSupportedResourceTypes` need no resource ARN. `GetDefaultView` and `DisassociateDefaultView` fail with `ResourceNotFoundException` when there is no default view (unverified), and `DeleteView` clears the association.
- A `NextToken` is bound to the operation, Region, view generation and query text. Changing the view invalidates its tokens. A token continues after a catalog row's sequence number or, once the catalog rows are exhausted, after a native resource's ARN, so a resource removed between pages does not shift the next page.

## Query syntax subset

The official syntax is in the [search query reference](https://docs.aws.amazon.com/resource-explorer/latest/userguide/using-search-query-syntax.html). The simulator implements this subset:

| Form | Meaning |
| --- | --- |
| `filter:value` | One of `accountid`, `id` (an ARN), `region` (`global` for global resources), `resourcetype` (`service:type`), `service`, `tag` (`key=value`, `all` or `none`), `tag.key`, `tag.value` |
| `filter:a,b` | OR of the values of one term |
| `-filter:value` | NOT |
| `value*` | Prefix match; the `*` must be last |
| `"quoted value"` | A value that contains spaces or commas |
| `\` before space, `*`, `"`, `-`, `:`, `=`, `\`, `,` | Literal character |

Terms are separated by whitespace and combined with AND; an empty query matches everything the view allows. Matching ignores case. `tag`, `tag.key` and `tag.value` need a view whose `IncludedProperties` name `tags`; such a view also reports each resource's tags in `Properties`. A resource with no tags reports no `tags` property; whether AWS reports an empty `Properties` list instead is unverified.

Everything else is refused with `ValidationException` and a message that lists the subset: free-form keywords and quoted phrases (their relevance matching is unspecified), `application:`, `resourcetype.supports:`, unknown filters, a `*` that is not last, an unclosed quote, an empty value, and more than 50 terms or 50 values (these two limits are simulator choices; AWS limits only the `QueryString` to 1,280 characters). A query outside the subset never returns an empty or partial result. View filters are checked with the same parser when a view is created or updated.

## Not implemented

These operations of the pinned model return `UnknownOperationException` with HTTP 501:

- `GetManagedView`, `ListManagedViews`, `GetServiceView`, `ListServiceViews` and `ListStreamingAccessForServices`: AWS-managed views, service views and streaming access are created by other AWS services, and no service in the simulator creates any.
- `GetServiceIndex` and `ListServiceIndexes`: the API reference describes them as returning "the Resource Explorer index in the current Region" and does not say whether that is the account's own index (served by `GetIndex` and `ListIndexes`) or one owned by an AWS service.
- `GetAccountLevelServiceConfiguration` and `ListIndexesForMembers`: they need an AWS Organizations management account and member accounts; a team's simulator is one standalone account.
- `CreateResourceExplorerSetup`, `GetResourceExplorerSetup` and `DeleteResourceExplorerSetup`: they run asynchronous multi-Region setup tasks whose `SKIPPED` and `FAILED` outcomes the reference does not define. `CreateView` refuses `Scope` and any included property other than `tags`.

## Try it

In the console, open **Service catalog → AWS Resource Explorer** and use the Resource search panel. With boto3, call `search(QueryString='service:codeconnections tag:env=prod', ViewArn=...)`. `test/e2e/resource_explorer_search.py` does this against the built binary across two Regions and a restart, and also creates an S3 bucket, a DynamoDB table, an SQS queue and an IAM role through boto3 and finds them with `Search`; it is run by hand and no CI step runs it (the catalog fixture `resource-explorer-2.json` is run by the fixture runner).

`test/e2e/resource_explorer_teams.py` runs two teams as separate processes with separate databases and tokens: each team's search reports only its own S3 bucket (the same bucket name in both), DynamoDB table or SQS queue; a token of the other team answers 401; a participant identity gets its allowed view, `AccessDeniedException` (403) for a view with an explicit deny or no allow, and `UnauthorizedException` (401) for the default view; a `CreateView` whose connection closes before the announced body ends stores nothing and its retry stores one view; both teams restart with the same inventory; the API reference's Send button reads back `GetDefaultView` and `ListResources` (its X-Simulator-Service header is required so that the unsigned request is routed here); and the console search panel shows the same rows at 1440x960 and 390x844. It is run by hand with boto3, Playwright and a Chromium binary (`CHROMIUM_EXECUTABLE`, `CHROMIUM_NO_SANDBOX=1` as root); no CI step runs it.
