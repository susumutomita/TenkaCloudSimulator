# AWS Resource Explorer search

Resource Explorer in this simulator searches the resources that exist in your team's simulator at the moment of the request. There is no indexer, no background replication and no invented resource. [AWS Resource Explorer guide](https://docs.aws.amazon.com/resource-explorer/latest/userguide/welcome.html)

## How the list is produced

`Search` and `ListResources` read the table of stored catalog resources inside one read transaction, keep the rows that the called Region's index covers and apply the view filter and the query. A resource appears when its row exists and disappears when it is deleted, with no delay. The result order is creation order, not relevance. `LastReportedAt` is the time of the request. `Search` reaches at most 1,000 results, as the official `QueryString` documentation says, and `Count.Complete` is false beyond that; `ListResources` has no cap and pages through every match. A page holds 100 results unless `MaxResults` says otherwise; the default page size is a simulator choice, since AWS says only "a value appropriate to the operation".

The inventory is every stored resource of a catalog service bound in this process whose ARN template names a fixed service and resource type. The resource type is the ARN service and the first ARN resource segment after any leading slash, for example `ssm-incidents:response-plan` or `signer:signing-profiles`, and `ListSupportedResourceTypes` returns exactly those types, not AWS's own list. Account and Region settings (the singleton kinds, such as account configuration, account preferences or data lake settings) are not resources and are never listed, and a child kind whose first ARN segment equals its parent's (such as Amazon Keyspaces tables and types) is left out because its type would be ambiguous. Whether each derived type name matches AWS's own supported-types list is unverified. Rows of Resource Explorer itself (`resource-explorer-2:index`, `resource-explorer-2:view`) are included. Resources of services that keep their own stores (S3, DynamoDB, IAM, EC2, Lambda, CloudFormation stacks and others) are not indexed, so a search never reports them.

## Indexes, Regions and views

- A Region answers only when it has an index. Without one, `Search` fails with `ResourceNotFoundException` (the error AWS uses for this case is unverified).
- A `LOCAL` index covers its own Region. An `AGGREGATOR` index covers every Region that has an index. Global resources (ARN without a Region) are reported as Region `global` and come with any index; whether AWS places them the same way is unverified. Only one aggregator can exist; the 24 hour wait after demotion is not enforced. `GetIndex` derives `ReplicatingFrom` and `ReplicatingTo` from the stored indexes.
- A view's filter is combined with the query using AND. Views are stored per Region and cannot be used from another Region. The only included property is `tags`.
- `Search` and `ListResources` both need `resource-explorer-2:Search` on the view, as the [authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsresourceexplorer.html) lists. Authorization happens before the view is read, so a denied caller cannot tell whether a view exists.
- Without `ViewArn` the Region's default view is used. A Region with no default view, a deleted default view or a denied principal all answer `UnauthorizedException` (401). `AssociateDefaultView`, `GetDefaultView`, `DisassociateDefaultView`, `GetIndex` and `ListSupportedResourceTypes` need no resource ARN. `GetDefaultView` and `DisassociateDefaultView` fail with `ResourceNotFoundException` when there is no default view (unverified), and `DeleteView` clears the association.
- A `NextToken` is bound to the operation, Region, view generation and query text. Changing the view invalidates its tokens.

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

`GetManagedView`, `ListManagedViews`, service views and indexes, organization setup, member index listings and streaming access return `UnknownOperationException` with HTTP 501. `CreateView` refuses `Scope` and any included property other than `tags`.

## Try it

In the console, open **Service catalog → AWS Resource Explorer** and use the Resource search panel. With boto3, call `search(QueryString='service:codeconnections tag:env=prod', ViewArn=...)`. `test/e2e/resource_explorer_search.py` does this against the built binary across two Regions and a restart; it is run by hand and no CI step runs it (the catalog fixture `resource-explorer-2.json` is run by the fixture runner).
