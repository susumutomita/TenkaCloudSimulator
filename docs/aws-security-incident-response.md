# AWS Security Incident Response

The local service has memberships and self-managed cases. A team's process, SQLite database and token authority hold them, one set per Region. The service uses the Security IR REST JSON protocol and the pinned botocore 1.41.6 model. Every operation that is not listed below returns HTTP 501 `UnknownOperationException`.

## Decisions

AWS Security Incident Response has two resolver types. In an AWS-supported case, AWS responders acknowledge the case, change its status, comment and close it. The simulator has no responders, so it refuses `resolverType` `AWS` with `ValidationException` and never produces a responder action, acknowledgement, pending action, closure code, comment or finding. A self-managed case follows a lifecycle that the customer drives, and the six operations below serve that lifecycle. [Changing the case status](https://docs.aws.amazon.com/security-ir/latest/userguide/changing-the-case-status.html) · [Closing a case](https://docs.aws.amazon.com/security-ir/latest/userguide/closing-a-case.html)

| Operation | Local behavior |
| --- | --- |
| CreateCase | Needs an Active membership in the signing Region (`SecurityIncidentResponseNotActiveException` otherwise). Stores a `Submitted` case with a random 10-digit `caseId`, the canonical case ARN, watchers, impacted accounts, services and Regions, and threat actor addresses. A `clientToken` replays the original result for 24 hours and a different request with that token is a `ConflictException`. Tags need `security-ir:TagResource` as well. [API](https://docs.aws.amazon.com/security-ir/latest/APIReference/API_CreateCase.html) |
| GetCase, ListCases | Return what is stored. `ListCases` returns at most 25 summaries per page with the Region's `total`, closed cases included. A page token is bound to the operation, Region and request. A foreign or damaged token is `ValidationException`. [GetCase](https://docs.aws.amazon.com/security-ir/latest/APIReference/API_GetCase.html) · [ListCases](https://docs.aws.amazon.com/security-ir/latest/APIReference/API_ListCases.html) |
| UpdateCase | Replaces title, description, engagement type and the two incident start dates. It adds and deletes watchers (by email), threat actor addresses (by address and user agent), impacted services, Regions and accounts. It refuses duplicates, a deletion of an absent element, the same element both added and deleted, more than the official list maximum, and `caseMetadata`. |
| UpdateCaseStatus | Applies the transitions that the API reference lists for self-managed cases exactly as its documentation in the pinned model states: Submitted to Detection and Analysis; Detection and Analysis, Containment, Eradication and Recovery, and Post-incident Activities among each other, except to themselves. Any other move, including back to Submitted, is a `ConflictException`. The input enum has no `Closed`, so closing a self-managed case (documented as "Any → Closed") is served only by `CloseCase`; `UpdateCaseStatus` cannot close. [API](https://docs.aws.amazon.com/security-ir/latest/APIReference/API_UpdateCaseStatus.html) |
| CloseCase | Sets `Closed` and `closedDate`. A closed case stays readable, is never deleted and rejects every later write with `ConflictException`. [API](https://docs.aws.amazon.com/security-ir/latest/APIReference/API_CloseCase.html) |

Watchers, addresses, accounts and services are recorded text. The simulator sends no email or notification and checks no account or service. Membership operations and the three tag operations are unchanged, except that `CreateMembership` and `CreateCase` with tags also require `security-ir:TagResource`, as the authorization reference lists. [IAM actions](https://docs.aws.amazon.com/service-authorization/latest/reference/list_security-ir.html)

## Limits and unverified rules

- A Region allows 100 active self-managed cases, the documented default for "Active self managed cases". The 101st active case returns `ServiceQuotaExceededException` (HTTP 402) with `serviceCode`, `resourceType` and `resourceId`; `quotaCode` is not reported because the simulator has no verified code. [Quotas](https://docs.aws.amazon.com/general/latest/gr/securityir.html)
- A Region stores at most 1000 cases, closed ones included. This is a simulator limit, not an AWS quota.
- Official shape limits apply: 30 watchers, 200 accounts, 200 addresses, 600 services and 50 Regions per case, 300-character titles and 8000-character descriptions.
- Not verified against the service, and chosen by the simulator: a non-existent or closed case's exact error code, the response to a repeated `CloseCase`, the page size when `maxResults` is omitted (25), list order (creation order), the error for a bad page token, and whether reads or writes need an Active membership after cancellation. Only `CreateCase` needs one; existing cases stay usable after `CancelMembership`.
- Watcher emails are compared without regard to case, for adding, deleting and duplicate checks; the other details of a deleted watcher (name, job title) must match the stored ones exactly.
- Only the active-case quota error carries `serviceCode`, `resourceType` and `resourceId`. The quota error from the 1000-case limit and from the one-membership limit carries only its message, although the model marks those members as required.
- Case ID prefixes, timestamps and ordering are local. The simulator keeps no history of edits.
- `ValidationException` carries `reason` (`FIELD_VALIDATION_FAILED` for shape errors and `OTHER` for semantic refusals) but no `fieldList`. `ConflictException` carries `resourceId` and `resourceType`, except when it reports a reused client token, where both are omitted.
- Comments, attachments and presigned URLs, case edit history, investigations, feedback, `UpdateResolverType` and `BatchGetMemberAccountDetails` are refused with 501. Attachments would need an upload target that the simulator cannot accept, and the others involve responders or organizations.

## Use

IAM evaluates `security-ir:<Operation>` on `arn:aws:security-ir:<region>:<account>:case/<caseId>`; `CreateCase` is evaluated on the new case ARN and `ListCases` on `*`. A caller denied an action cannot learn whether a case exists. A refused call changes nothing. Regions are isolated: a case belongs to the Region that created it. State is kept in SQLite across restarts, and nothing is evaluated on a timer.

Open **AWS service catalog**, select **AWS Security Incident Response**, choose the case resource and open a case. Its detail view offers the documented next statuses, watcher changes and **Close case** after confirmation. The same state is reachable with boto3 and the bundled Scalar reference. `test/e2e/securityir_console.py` drives these console actions in Chromium and reads the case back with boto3; `test/e2e/securityir_cases.py` covers the SDK workflow, a second team, IAM and restarts.
