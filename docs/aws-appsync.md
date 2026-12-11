# AWS AppSync

AWS AppSync in the simulator is a local record of GraphQL APIs, their schemas, data sources and resolvers, plus the Event API metadata it already had. It serves no GraphQL endpoint: no query, mutation or subscription is accepted, and no mapping template, resolver code or data source runs. A resolver path (API, schema field, data source, resolver) can be created, configured, read and deleted. It cannot be queried, so issue #148 is only partly closed.

The service uses the AWS AppSync REST JSON protocol (pinned botocore 1.41.6, API version 2017-07-25) with the IAM prefix `appsync`. Each team keeps its own process, SQLite database and token authority, and Regions are isolated.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| GraphQL APIs | [CreateGraphqlApi](https://docs.aws.amazon.com/appsync/latest/APIReference/API_CreateGraphqlApi.html), GetGraphqlApi, ListGraphqlApis, UpdateGraphqlApi, DeleteGraphqlApi | Stored metadata. `uris` and `dns` are never returned. An API is identified by `apiId` only. DeleteGraphqlApi removes the API with its schema, resolvers and data sources. |
| Schema | [StartSchemaCreation](https://docs.aws.amazon.com/appsync/latest/APIReference/API_StartSchemaCreation.html), [GetSchemaCreationStatus](https://docs.aws.amazon.com/appsync/latest/APIReference/API_GetSchemaCreationStatus.html), [GetIntrospectionSchema](https://docs.aws.amazon.com/appsync/latest/APIReference/API_GetIntrospectionSchema.html) | The definition is parsed and checked when it is uploaded. See "Schema". |
| Data sources | CreateDataSource, GetDataSource, ListDataSources, [UpdateDataSource](https://docs.aws.amazon.com/appsync/latest/APIReference/API_UpdateDataSource.html), [DeleteDataSource](https://docs.aws.amazon.com/appsync/latest/APIReference/API_DeleteDataSource.html) | Stored metadata; the target (Lambda function, table, endpoint, role) is not contacted or checked. See "Data sources". |
| Resolvers | [CreateResolver](https://docs.aws.amazon.com/appsync/latest/APIReference/API_CreateResolver.html), [GetResolver](https://docs.aws.amazon.com/appsync/latest/APIReference/API_GetResolver.html), [ListResolvers](https://docs.aws.amazon.com/appsync/latest/APIReference/API_ListResolvers.html), [UpdateResolver](https://docs.aws.amazon.com/appsync/latest/APIReference/API_UpdateResolver.html), [DeleteResolver](https://docs.aws.amazon.com/appsync/latest/APIReference/API_DeleteResolver.html) | UNIT resolvers on fields of the accepted schema. Templates and code are stored and returned, never evaluated. See "Resolvers". |
| Event APIs | CreateApi, GetApi, ListApis, UpdateApi, DeleteApi, CreateChannelNamespace, GetChannelNamespace, ListChannelNamespaces, UpdateChannelNamespace, DeleteChannelNamespace | Stored metadata only, unchanged by this work. |
| Tags | TagResource, UntagResource, ListTagsForResource | The generic tag operations of the catalog by resource ARN, unchanged by this work. |

Every other operation of the pinned model answers HTTP 501 `UnknownOperationException`: the type operations (CreateType, GetType, ListTypes, UpdateType, DeleteType, ListTypesByAssociation), functions (CreateFunction, GetFunction, ListFunctions, UpdateFunction, DeleteFunction, ListResolversByFunction), API keys, API caches, custom domain names, environment variables, merged API associations, data source introspection, and EvaluateCode and EvaluateMappingTemplate. The GraphQL endpoint itself (`https://<id>.appsync-api.<region>.amazonaws.com/graphql`) is not part of the pinned control-plane model and has no route in the simulator.

## Why no query runs

Running a GraphQL operation needs three things the simulator does not have for AppSync: a GraphQL executor bound to a data-plane endpoint, an engine for the Apache Velocity mapping templates or for the `APPSYNC_JS` runtime, and a bridge from the catalog to a data source. A resolver on a `NONE` data source still needs a mapping template or code to produce its result, so there is no resolver path that could be answered from stored data alone. Inventing a result would be a fake success, so EvaluateCode, EvaluateMappingTemplate and the endpoint stay refused. What is still missing for issue #148 to close is exactly this: one resolver path that answers a GraphQL query, for example a direct Lambda resolver (no template) through a bridge to the native Lambda functions.

## Decisions taken from the official sources

The operations, members, required members, enums, length and range limits and error lists come from the pinned botocore model. Sources that were read on 2026-12-11:

- IAM: the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/appsync/appsync.json) lists one action of the same name for every operation here and no resource type for StartSchemaCreation, GetSchemaCreationStatus, GetIntrospectionSchema, CreateResolver, GetResolver, ListResolvers, UpdateResolver, DeleteResolver, CreateDataSource, GetDataSource, ListDataSources, UpdateDataSource and DeleteDataSource. Its `AuthorizedActions` also list dependent actions: `iam:PassRole` (with `iam:PassedToService` `appsync.amazonaws.com`) for CreateGraphqlApi, UpdateGraphqlApi, CreateDataSource and UpdateDataSource; `appsync:TagResource` for CreateGraphqlApi; and `lambda:PassNetworkConnector` for CreateDataSource and UpdateDataSource. The schema, resolver, read and delete operations list none. The schema and resolver operations authorize their action on resource `*`, before any read. The data source operations keep the catalog's generic authorization on the data source ARN, which a `*` policy also satisfies.
- Dependent actions in the simulator: `iam:PassRole` is checked on every role ARN the request passes (`logConfig.cloudWatchLogsRoleArn` and `mergedApiExecutionRoleArn` for CreateGraphqlApi and UpdateGraphqlApi, `serviceRoleArn` for CreateDataSource and UpdateDataSource), before anything is read or written; a request that passes no role asks for none. The simulator gives the policy evaluator no `iam:PassedToService` value. `appsync:TagResource` is checked on the new API's ARN when CreateGraphqlApi carries tags. `lambda:PassNetworkConnector` is not checked (a limit): no member of the pinned model names a network connector, and the Lambda service authorization reference lists the action, with no resource type, only for Lambda's own CreateMicrovmImage, CreateWebFunction, CreateWebFunctionRevision, RunMicrovm and UpdateMicrovmImage operations, which the simulator does not have.
- Errors: each operation page lists `BadRequestException` (400), `NotFoundException` (404), `UnauthorizedException` (401), `ConcurrentModificationException` (409) and `InternalFailureException` (500) as modeled; GetIntrospectionSchema also lists `GraphQLSchemaException` (400). The "Common Error Types" page lists `AccessDeniedException` with HTTP 403, which is what an IAM denial returns here. The simulator never returns UnauthorizedException, ConcurrentModificationException or GraphQLSchemaException.
- Quotas, from the "AWS AppSync endpoints and quotas" page: 50 GraphQL APIs per Region (enforced; one more answers `LimitExceededException`, HTTP 429), schema document size 1 MB (the simulator's 256 KiB request body bound is reached first, which holds a definition of about 190 KB), 25 caching keys (enforced), request and response mapping template size 64 KB (the model's 65536 characters are enforced), resolver code size 32 KB (the model's 32768 characters are enforced). The page names no quota for resolvers or data sources per API.
- Schema rules, from the AWS AppSync Developer Guide page "Scalar types in GraphQL": AppSync does not support user-defined scalars, defines the scalars AWSDate, AWSTime, AWSDateTime, AWSTimestamp, AWSEmail, AWSJSON, AWSPhone, AWSURL and AWSIPAddress, and `AWS` cannot be used as a prefix for custom object types.
- Resolver rules, from the CreateResolver page: `kind` is UNIT by default; VTL request mapping templates are optional with a Lambda data source and request and response templates are required for all other data sources; when `code` is used `runtime` is required, the runtime is `APPSYNC_JS` and its only version is `1.0.0`, and a runtime needs code; `cachingConfig.ttl` is 1 to 3600 seconds and caching keys are entries of `$context.arguments`, `$context.source` and `$context.identity`.

Not verified against an official source, and therefore labelled as simulator rules: when AWS returns NotFoundException for CreateResolver, what AWS does with a schema that drops a field that has a resolver, whether AWS refuses to delete a data source that a resolver uses, what GetIntrospectionSchema returns for an API without a schema, the exact SDL text AWS returns (the simulator returns the uploaded bytes), the default of `includeDirectives`, and the resolver ARN format (`<api arn>/types/<type>/resolvers/<field>`), which the service authorization reference does not list as a resource type. No end-of-support notice for these operations was found on the pages read; the deprecated `elasticsearchConfig` member is still accepted as the model has it.

## Schema

StartSchemaCreation parses the definition before it answers and returns the final status, `SUCCESS` or `FAILED`; it never returns `PROCESSING`. GetSchemaCreationStatus returns the status of the last attempt with `details` (the first refused line and the reason for a failure), or `NOT_APPLICABLE` before the first attempt. A `FAILED` attempt keeps the last accepted definition and all resolvers.

The simulator checks the type-system grammar of the GraphQL specification (schema, type, interface, union, enum, input and directive definitions with descriptions, arguments, default values and directives) and these rules:

- no `scalar` definitions, and no object type whose name starts with `AWS`;
- the five default GraphQL scalars and the nine AWS scalars are the only scalars;
- type, field, argument, enum value, union member and directive definition names are unique, and declared names do not start with two underscores;
- every named type is defined; arguments and input fields use scalars, enums or input types, and output fields never use input types;
- implemented interfaces are interfaces and union members are object types;
- object, interface and input types have at least one field;
- a query root operation type exists (type `Query`, or the one a `schema` definition names), and root types are distinct object types.

A definition that removes an object type field that has a resolver is `FAILED`. Type system extensions (`extend`) are refused. Directive names and arguments, interface conformance and the types of default values are not checked, so a document AWS refuses for another reason can be accepted here. Bounds: the 256 KiB request body, 100000 tokens, and 32 levels of nested list types or values.

GetIntrospectionSchema returns the accepted definition byte for byte with `format=SDL`. `format=JSON` and `includeDirectives=false` answer `ValidationException` (HTTP 400): the simulator builds neither the introspection JSON nor a copy without directives. An API without an accepted definition answers `NotFoundException`. Schemas of `MERGED` APIs are refused with `BadRequestException` because merged API associations are not implemented.

## Data sources

Text members of every writing operation (CreateGraphqlApi, UpdateGraphqlApi, the data source, resolver, Event API and channel namespace writes, and TagResource) are refused with `BadRequestException` when any of them contains U+0000, nested members and list elements included; the message names the member. Tag keys follow the model's whole TagKey pattern `^(?!aws:)[ a-zA-Z+-=._:/]+$` on CreateGraphqlApi, CreateApi, CreateChannelNamespace and TagResource (`BadRequestException` otherwise); the engine cannot compile the lookahead, so the simulator applies the character class and the `aws:` rule itself. UntagResource still removes a key an earlier release stored.

UpdateDataSource replaces the data source: `type` is required and every optional member the request leaves out is removed, so the configuration of the previous type does not stay behind. Each type needs exactly its own configuration member. The update is refused with `BadRequestException` when a resolver that uses the data source has no VTL templates and the new type is not `AWS_LAMBDA`. DeleteDataSource is refused with `BadRequestException` while a resolver names the data source. Data sources stored by the previous release load and can be updated and deleted. The data source and channel namespace operations resolve their API through the shared catalog lookup, which also accepts the API name in `apiId`.

## Resolvers

CreateResolver and UpdateResolver store a UNIT resolver for a field of an object type of the accepted schema. They answer:

- `BadRequestException` for `kind` PIPELINE or `pipelineConfig` (functions are not implemented), a missing `dataSourceName`, `code` without `runtime` or the reverse, a runtime version other than `1.0.0`, a VTL resolver without both templates on a data source that is not `AWS_LAMBDA`, `cachingConfig.ttl` outside 1 to 3600, more than 25 caching keys or a key outside the three documented maps, U+0000 in a template, in code or in any other text member, a second resolver on the same field ("Only one resolver is allowed per field."), and the 201st resolver of an API (a simulator bound);
- `NotFoundException` for an unknown API, an API without an accepted schema, a type that is not an object type of the schema, a field the type does not define, an unknown data source, and an UpdateResolver or DeleteResolver of a field without a resolver.

`syncConfig`, `maxBatchSize` and `metricsConfig` are stored and returned as sent; they have no effect because nothing runs. UpdateResolver replaces the resolver, so members it leaves out are removed. ListResolvers returns the resolvers of one type in creation order, `maxResults` 0 to 25 (default 25; 0, which the model allows, also gives the default page, a simulator rule) with a `nextToken` that is bound to the operation, Region, API and type; a type without resolvers gives an empty list.

A refused call changes nothing, an IAM denial is answered before the API is looked up (so it does not tell whether the API exists), and all checks that decide a write are read inside the write transaction. Stored rows that cannot be read answer HTTP 500 and are left as they are.

## Console, reference and tests

In **Service catalog -> AWS AppSync**, the detail page of a GraphQL API shows the last schema creation status, the accepted definition, and the resolvers of a type (ListResolvers, following every `nextToken`) with a Delete button. The schema section and the resolver section keep their own error state. The panel does not upload schemas or create resolvers; use the SDK or the API reference page for those. English and Japanese are available.

`test/e2e/appsync_resolver.py` drives the workflow with the pinned boto3 against the built binary, including two restarts. No CI step runs it; run it by hand with `python3 -B test/e2e/appsync_resolver.py`. `test/e2e/catalog_fixtures/appsync.json` covers the same operations through `aws_catalog_fixtures.py`.

The finite model `formal/AppSyncResolverPath.tla` checks the relations between API, schema, data source and resolver with two APIs. It is bounded model checking of an abstraction, not a proof of the implementation, and it has no GraphQL execution.
