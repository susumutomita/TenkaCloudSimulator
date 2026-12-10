# Amazon Verified Permissions

Policy stores belong to a Region of one team's process, SQLite database and token authority. Each store can hold one schema and static Cedar policies, and answers `IsAuthorized` and `BatchIsAuthorized` by evaluating those policies with a small Cedar evaluator written for the simulator. It adds no module dependency and never calls AWS. Cedar here is a bounded subset: a policy or schema outside it is refused with `ValidationException` when it is created or updated and is never stored. [Cedar language reference](https://docs.cedarpolicy.com/) · [IsAuthorized](https://docs.aws.amazon.com/verifiedpermissions/latest/apireference/API_IsAuthorized.html)

| Operations | Behavior |
| --- | --- |
| CreatePolicyStore, GetPolicyStore, ListPolicyStores, UpdatePolicyStore, DeletePolicyStore, TagResource, UntagResource, ListTagsForResource | Unchanged catalog resources. `validationSettings.mode` is `OFF` or `STRICT`. Deleting a store deletes its schema, policies and client tokens. |
| PutSchema, GetSchema | Replaces or reads the store's schema. `createdDate` survives a replacement. A store without a schema answers `GetSchema` with `ResourceNotFoundException`. Policies already stored are not revalidated. |
| CreatePolicy, UpdatePolicy, GetPolicy, ListPolicies, DeletePolicy, BatchGetPolicy | Static policies only. One statement holds exactly one policy. `UpdatePolicy` may change the action and the conditions; changing the effect, principal or resource is refused. An omitted description clears it (unverified against AWS). `DeletePolicy` succeeds for a missing policy and answers `ResourceNotFoundException` for a missing store. `ListPolicies` returns 10 policies by default, at most 50, in creation order, and filters by principal, resource and policy type; no template-linked policy can exist. `BatchGetPolicy` reports each missing policy or store in `errors`. |
| IsAuthorized, BatchIsAuthorized | Evaluate a request against every stored policy. A batch holds 1 to 30 requests and must share either the principal or the resource; it is authorized as `verifiedpermissions:IsAuthorized`. `BatchGetPolicy` is authorized as `verifiedpermissions:GetPolicy`. |

Policy templates, template-linked policies (`CreatePolicy` refuses `templateLinked`), identity sources, `IsAuthorizedWithToken` and `BatchIsAuthorizedWithToken` return `UnknownOperationException` with HTTP 501.

## The Cedar subset

A policy is `permit` or `forbid`, a scope, then any number of `when { }` and `unless { }` clauses, ended by `;`. `//` comments are allowed.

| Part | Accepted |
| --- | --- |
| Principal and resource scope | none, `== T::"id"`, `in T::"id"`, `is T`, `is T in T2::"id"` |
| Action scope | none, `== Action::"id"`, `in Action::"id"`, `in [Action::"a", ...]`. The entity type is `Action` or ends in `::Action`. |
| Literals | `true`, `false`, 64-bit integers, strings (escapes `\n \r \t \\ \0 \" \' \u{...}`), sets `[...]`, records `{k: v}`, entities `T::"id"` |
| Variables | `principal`, `action`, `resource`, `context` |
| Operators | `== != < <= > >= && \|\| !`, unary `-`, `+ - *` on integers, `in`, `is`, `has`, `like` (with `*`), attribute access `.a` and `["a"]`, `if then else` |
| Methods | `contains`, `containsAll`, `containsAny` on sets |

Refused: annotations, template slots (`?principal`), extension types and functions (`ip`, `decimal`, `datetime`, `duration`), `getTag` and `hasTag`, `isEmpty` and every other method, `has` with attribute paths, chained relational operators, and expressions nested more than 32 levels.

Semantics follow Cedar. A satisfied `forbid` denies; otherwise a satisfied `permit` allows; otherwise the decision is `DENY` by default with no determining policy. Determining policies are the satisfied policies of the winning effect, in creation order. Conditions run in order and stop at the first false one. An evaluation error (a missing attribute, a type mismatch, integer overflow, a missing entity) leaves that policy unsatisfied and is reported in `errors`; it never determines the decision. The `errorDescription` wording is the simulator's own and not guaranteed to match Cedar's. Values of different types compare unequal. `in` follows the parents supplied in `entities` transitively, and actions follow `memberOf` of the stored schema.

## Requests

`principal`, `action` and `resource` are required: the behavior of an unspecified one is unverified, so it is refused. `entities.entityList` carries attributes and parents; actions cannot be supplied as entities. `context.contextMap` takes boolean, long, string, set, record and entity-identifier values. `cedarJson` entities and context, entity tags and the `ipaddr`, `decimal`, `datetime` and `duration` values are refused. Entities are not required to exist: an attribute read on a missing entity is an evaluation error and `has` is false.

## Schemas

`PutSchema` accepts Cedar JSON of the form `{"Namespace": {"entityTypes": {"T": {"memberOfTypes": ["G"]}}, "actions": {"a": {"memberOf": [{"id": "g"}]}}}}`. Attribute `shape`, `tags`, `enum`, `commonTypes`, `appliesTo` and annotations are refused. Type names inside a namespace resolve to that namespace unless written with `::`. Action groups must be declared and acyclic. `GetSchema` returns the schema re-serialized with sorted keys, and lists the non-empty namespaces.

With `STRICT`, a store without a schema rejects every policy, as documented. With a schema, a policy is accepted only if every entity type, action and `is` type it names is declared. Attribute and operator type checking and `InvalidActionApplication` checks are not performed. When a schema is stored, `IsAuthorized` also requires every supplied entity to have a declared type and every parent to be of a type listed in its `memberOfTypes`; whether AWS rejects such requests is unverified.

## Limits

These are local limits, not Amazon Verified Permissions quotas: 200 policies per store, 100000 bytes of schema, 1000 entities per request, 100 parents and 100 attributes per entity, and 16 MiB of policies and schemas per team. A statement is at most 10000 characters and a description at most 150 characters, from the official model. Exceeding the policy count, schema size or team storage limit returns `ServiceQuotaExceededException`; exceeding the entity, parent or attribute limit returns `ValidationException`.

`clientToken` on `CreatePolicy` is remembered for eight hours: the same token with the same request returns the original policy, a different request returns `ConflictException`, and deleting the policy forgets the token. The simulator returns HTTP 400 for the modeled exceptions of this JSON 1.0 service, except `AccessDeniedException`, which returns 403. IAM actions are `verifiedpermissions:<Operation>` on `arn:aws:verifiedpermissions::000000000000:policy-store/<id>`; authorization precedes any disclosure, and a refused or denied call changes nothing.

Open **AWS service catalog**, select **Amazon Verified Permissions**, open a policy store, and use **Check authorization** to send the same `IsAuthorized` request an SDK sends. The finite model `formal/VerifiedPermissionsDecision.tla` checks the decision algorithm; it is not a proof of the evaluator.

The SDK scenario `test/e2e/verifiedpermissions_authorization.py` is run by hand and is not a CI step; CI runs the catalog fixture `test/e2e/catalog_fixtures/verifiedpermissions.json` through `aws_catalog_fixtures.py`.
