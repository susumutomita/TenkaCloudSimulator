# AWS Continuum for software supply chain (preview)

[AWS Continuum for software supply chain](https://docs.aws.amazon.com/continuum/latest/userguide/software-supply-chain.html) is a preview release of AWS and can change. The simulator serves it only: deny policies, policy exceptions, and decisions about package versions. Operations, members and errors come from the botocore 1.45.8 model `continuum`. The generated [service table](aws-catalog-services.md) lists every served operation.

A decision is computed from three things: the malicious-package baseline and the team's policy, the team's policy exceptions, and a file that the operator supplies. The simulator includes no malware, vulnerability or [KEV](https://www.cisa.gov/known-exploited-vulnerabilities-catalog) data, makes up none, and calls nothing outside. **An `ALLOW` is not a statement that a package is safe.** The response header `X-Simulator-Package-Records` of CreatePackageDecision and GetPackageDecision says how many records of the operator's file covered the package when it was evaluated; `0` means that nothing was known about it. A repeated client token returns the number of the first request.

## The operator's package file

```
tenkacloud-simulator --continuum-package-file packages.json
```

```json
{
  "vulnerabilities": [
    {
      "id": "LOCAL-MAL-0001",
      "malicious": true,
      "description": "A synthetic malicious package for the exercise.",
      "affected": [{"ecosystem": "npm", "name": "exercise-evil"}]
    },
    {
      "id": "LOCAL-2026-0001",
      "severity": "HIGH",
      "kev": true,
      "affected": [{"ecosystem": "pypi", "name": "exercise-demo", "versionRange": ">=1.0,<2.0"}]
    }
  ]
}
```

- `id` and `affected` are required. An entry of `affected` is an official [PackageIdentity](https://docs.aws.amazon.com/continuum/latest/APIReference/API_PackageIdentity.html): `version` or `versionRange` narrows it, and without them every version is affected.
- `malicious` is what the baseline reads, `kev` what the signal `KEV` reads, and `severity` (`LOW`, `MEDIUM`, `HIGH`, `CRITICAL` or `UNTRIAGED`) what `INSPECTOR_SEVERITY` reads. A record without `severity` gives the package no rating.
- `description`, `analysisState`, `cwes` and `advisoryUrls` are returned by [GetVulnerability](https://docs.aws.amazon.com/continuum/latest/APIReference/API_GetVulnerability.html) as they are. An `UNTRIAGED` record is returned with the severity `UNKNOWN`, the closest value that the response has.
- The file is one JSON object of at most 1 MiB and 1,024 records in a regular file. It is read once. An invalid file, a repeated `id`, or a member that the format does not have stops the start. Participants cannot supply or change it through any API.

## Operations

| Operation | IAM action and resource | Behavior |
| --- | --- | --- |
| CreateSupplyChainPolicy, GetSupplyChainPolicy, UpdateSupplyChainPolicy, DeleteSupplyChainPolicy | The action of the same name on `supply-chain-policy/{id}` | One customer policy in a Region. An update keeps the name and every existing rule ID. Deleting the policy deletes its exceptions. |
| CreateSupplyChainPolicyException, GetSupplyChainPolicyException, UpdateSupplyChainPolicyException, DeleteSupplyChainPolicyException | The action of the same name on `supply-chain-policy-exception/{id}` | An exception names a policy, its rules, a package, a justification and an expiry. Its `status` is computed at each read. An update keeps the name and the policy; an expired exception cannot be updated. |
| ListSupplyChainPolicies, ListSupplyChainPolicyExceptions | The action of the same name on `supply-chain-policy/*` or `supply-chain-policy-exception/*` | The list of policies includes the managed one. |
| GetSupplyChainManagedPolicy | The action of the same name on `supply-chain-managed-policy/{id}` | The baseline `malicious`, with the rule `malicious-package`. |
| CreatePackageDecision, GetPackageDecision, ListPackageDecisions, ListDecisionEvidence, GetVulnerability | The action of the same name on `*` | Evaluates one package URL and keeps the result; lists are newest first. |
| TagResource, UntagResource, ListTagsForResource | The action of the same name on the policy or exception | Up to 50 tags. |

Actions and resources follow the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/reference_policies_actions-resources-contextkeys.html). A create with `tags` also needs `continuum:TagResource`, as that reference says; the [user guide](https://docs.aws.amazon.com/continuum/latest/userguide/sc-tagging.html) says that it does not. Deleting an ID that does not exist succeeds, as AWS documents. Condition keys are not evaluated.

The hosts of the five decision operations start with `data-`. A client that uses the simulator's endpoint must not add it:

```python
boto3.client('continuum', endpoint_url=endpoint, config=Config(inject_host_prefix=False))
```

## How a decision is made

1. Every rule of the [baseline and of the policy](https://docs.aws.amazon.com/continuum/latest/userguide/sc-policies.html) is evaluated. A rule matches when all of its conditions hold.
2. An [active exception](https://docs.aws.amazon.com/continuum/latest/userguide/sc-policy-exceptions.html) takes out the rules that it names, for the package that it names. It lifts no other rule: an exception on the team's policy does not lift the baseline.
3. The strongest mode among the remaining matches [decides](https://docs.aws.amazon.com/continuum/latest/userguide/sc-decisions.html).

| Remaining matches | `evaluatedAction` | `enforcementAction` | `enforcementMode` | `reason` |
| --- | --- | --- | --- | --- |
| None | `ALLOW` | `ALLOW` | `NONE` | `NO_DENY_MATCH` |
| Only `AUDIT` rules | `DENY` | `ALLOW` | `AUDIT` | `POLICY_RULE_MATCHED` |
| An `ENFORCE` rule | `DENY` | `DENY` | `ENFORCE` | `POLICY_RULE_MATCHED` |
| The baseline | `DENY` | `DENY` | `ENFORCE` | `MALICIOUS_PACKAGE` |

The evidence lists each match, also one that an exception suppressed, and that exception. A decision does not change when policies, exceptions or the file change later: ask for a new one with a new client token.

| Signal | Operators | Matches |
| --- | --- | --- |
| `PACKAGE_IDENTITY` | `MATCHES` | The package URL names the package, and its version is in `version` or `versionRange`. |
| `KEV` | `PRESENT` | A record that covers the package has `kev`. |
| `INSPECTOR_SEVERITY` | `EQUALS`, `NOT_EQUALS`, `AT_LEAST`, `IN` | The highest rating of the records that cover the package. Without a rating nothing matches, `NOT_EQUALS` included. `UNTRIAGED` counts only when no record has a rating, and is valid with `EQUALS` and `IN`. |

`MALICIOUS` is reserved for the baseline. Any other pair of a signal and an operator, or a value of the wrong kind, is refused with `ValidationException`, whose `fieldList` names the member.

Package URLs of the types `cargo`, `gem`, `golang`, `maven`, `npm`, `nuget` and `pypi` with a version are evaluated; qualifiers and subpaths are ignored. Any other is refused, and so is a name or a version that does not have the form of its ecosystem, such as `pkg:npm/lodash@1`: no rule could match it. For `gem` and `maven` only the characters of a version are checked. `canonicalPurl` is the package URL as it was sent, as AWS documents. Names are compared exactly, except that `pypi` names are normalized ([PEP 503](https://peps.python.org/pep-0503/)), `nuget` and `golang` names have no case, and a `maven` name is `group:artifact`. `version` names one version, however it is spelled: for `pypi`, `1.0` is `1.0.0`, and a version without a local version also names its local versions, as in PEP 440: `2.0.0` matches `2.0.0+cpu`, in `version` and in `versionRange`. For `gem` and `maven` it is compared as text. `versionRange` is a comma-separated list of `=`, `>`, `>=`, `<` and `<=` comparisons that must all hold. Only the order of versions counts: `<4.0` matches `4.0rc1`. They are ordered by [PEP 440](https://peps.python.org/pep-0440/) for `pypi` and by [Semantic Versioning](https://semver.org/#spec-item-11) for `cargo`, `golang`, `npm` and `nuget`. For `gem` and `maven` a range is refused, because the simulator does not order their versions.

## In the console

The service catalog lists, creates, edits and deletes the customer policy and the exceptions. Decisions, their evidence, the managed policy and vulnerabilities have no screen: read them through the API.

## Limits

- [Documented](https://docs.aws.amazon.com/continuum/latest/userguide/quotas.html): one policy in a Region, 5 rules, 20 conditions in a rule, 10 active exceptions for a rule, an expiry at most 365 days after creation. Decisions and expired exceptions are kept for 45 days. A client token is recognized for one hour, unless its decision was removed earlier by the bound below.
- The simulator's own: 1,000 exceptions in a Region with the expired ones, where a new one takes the place of the one that expired first, and the newest 10,000 decisions of a Region within 32 MiB. Older decisions are removed. Request rates are not limited.
- A rule that has an active exception [cannot be changed](https://docs.aws.amazon.com/continuum/latest/userguide/sc-policies.html). The simulator's own choices, where AWS documents nothing: the error is then `ConflictException`; `NOT_EQUALS` matches an `UNTRIAGED` package; and the name, the description and `managedBy` of the managed policy.
- The preview is available in `us-east-1`, `us-west-2` and `eu-central-1`. The simulator serves the first two and refuses its other Regions with `ValidationException`.
- [Event history](aws-cloudtrail.md) records the decision operations like all others. AWS CloudTrail logs them as data events, which its event history does not show.

## Not implemented

- Every other operation of AWS Continuum: environments, code scans, findings, issues and patches, penetration tests, integrations, collectors, private connections and target domains. They answer HTTP 501 `UnknownOperationException`. Scans, findings, fixes and tests need AI models, repositories or running targets that the simulator does not have. The operations that only store settings, such as `CreateTargetDomain`, `CreatePentest` and `PutResourcePolicy`, are not implemented either.
- The `cscf` command, package-manager hooks and registries: nothing downloads or blocks a package. A caller must follow `enforcementAction` itself.
