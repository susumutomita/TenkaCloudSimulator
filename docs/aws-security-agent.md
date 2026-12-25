# AWS Security Agent

The simulator serves the configuration that an assessment of AWS Security Agent starts from: applications, agent spaces, memberships, packs of security requirements and artifacts. It has no agent. Nothing is tested, reviewed or modeled, and no requirement is evaluated. There is no assessment state and no finding, and the operations about them are not served.

Issue: #191 (a part of it). Model: `securityagent` (rest-json) of botocore 1.45.8, because the pinned botocore 1.41.6 does not have it (see [Model-driven AWS catalog](aws-catalog.md)). Code: `internal/aws/catalog/security_agent.go`, with `agent_records.go`, which AWS DevOps Agent uses too. A caller needs a boto3 or AWS CLI version that knows the service. AWS Security Incident Response (`security-ir`) and AWS Security Hub are other services.

## Operations

31 of the 97 operations of the model are served:

| Operations | What the simulator does |
| --- | --- |
| CreateApplication, GetApplication, ListApplications, UpdateApplication, DeleteApplication | Keep applications with a role and an IAM Identity Center instance. DeleteApplication deletes the memberships of the application. |
| CreateAgentSpace, BatchGetAgentSpaces, ListAgentSpaces, UpdateAgentSpace, DeleteAgentSpace | Keep agent spaces. DeleteAgentSpace deletes the artifacts and the memberships of the space. |
| CreateMembership, ListMemberships, DeleteMembership | Keep which users and groups belong to a space. **A membership gives nobody access**: there is no web application. |
| CreateSecurityRequirementPack, GetSecurityRequirementPack, ListSecurityRequirementPacks, UpdateSecurityRequirementPack, DeleteSecurityRequirementPack | Keep customer managed packs. DeleteSecurityRequirementPack deletes the requirements of the pack. |
| BatchCreateSecurityRequirements, BatchGetSecurityRequirements, BatchUpdateSecurityRequirements, BatchDeleteSecurityRequirements, ListSecurityRequirements | Keep the requirements of a pack. |
| AddArtifact, GetArtifact, ListArtifacts, BatchGetArtifactMetadata, DeleteArtifact | Keep files of an agent space. |
| TagResource, UntagResource, ListTagsForResource | Tags of applications, agent spaces and packs. |

Every other operation answers `UnknownOperationException` with HTTP 501: penetration tests, code reviews and threat models with their jobs, tasks, threats and findings; target domains and their verification; integrations and private connections; ImportSecurityRequirements, which needs an agent to read the documents; and exports.

These inputs answer `ValidationException`:

- `kmsKeyId` and `defaultKmsKeyId`: no customer key encrypts anything.
- `targetDomainIds` with an entry: no target domain exists here.

`awsResources` and `codeReviewSettings` are recorded and have no effect. The simulator checks the form of the ARNs in `awsResources`, and of the IDs that a VPC, a subnet and a security group can have instead, but not that the resources exist.

## Artifacts

An artifact is kept in the SQLite state as it was sent. The simulator does not open it, run it or write it to the disk under its name. Before it is stored, AddArtifact checks:

1. The size: 1 to 2,097,152 bytes, and at most 524,288 bytes for `TXT` and `MD`. AWS documents no limit for AddArtifact. These are the limits of the user guide for the documents of a [design review](https://docs.aws.amazon.com/securityagent/latest/userguide/perform-design-review.html).
2. The text: `TXT`, `MD`, `JSON` and `YAML` must be UTF-8.
3. The name: at most 255 bytes, no `/` or `\`, no control character, not `.` or `..`.

GetArtifact returns `contents` as text for these four types, and in base64 for `PNG`, `JPEG`, `PDF`, `DOCX` and `DOC`. This is a choice of the simulator: AWS documents `contents` only as a string.

All artifacts together take at most 64 MiB.

## Rules and where they come from

- **Quotas** ([Service Quotas](https://docs.aws.amazon.com/securityagent/latest/userguide/quotas.html)): in a Region 100 agent spaces, 20 packs, and 150 requirements in enabled packs; 30 requirements in a pack. An agent space has at most 100 groups, and an application has at most 100 in all of its spaces ([Grant users access](https://docs.aws.amazon.com/securityagent/latest/userguide/grant-user-access.html)).
- **Requirements** ([Manage security requirements](https://docs.aws.amazon.com/securityagent/latest/userguide/security-requirements.html)): a name of at most 80 characters, which never changes; a description of at most 500; an evaluation and a remediation of at most 10,000. The simulator uses 10,000 for `domain` too, which the page does not name.
- **Packs**: a pack is `ENABLED` if the create does not say otherwise ([CreateSecurityRequirementPack](https://docs.aws.amazon.com/securityagent/latest/APIReference/API_CreateSecurityRequirementPack.html)), and is enabled or disabled as a unit ([UpdateSecurityRequirementPack](https://docs.aws.amazon.com/securityagent/latest/APIReference/API_UpdateSecurityRequirementPack.html)).
- **Identity Center** ([Set up AWS Security Agent](https://docs.aws.amazon.com/securityagent/latest/userguide/setup-security-agent.html)): `idcInstanceArn` must name an instance of the simulator's IAM Identity Center in the same Region.
- **Deletions** ([DeleteAgentSpace](https://docs.aws.amazon.com/securityagent/latest/APIReference/API_DeleteAgentSpace.html), [DeleteApplication](https://docs.aws.amazon.com/securityagent/latest/APIReference/API_DeleteApplication.html), [DeleteSecurityRequirementPack](https://docs.aws.amazon.com/securityagent/latest/APIReference/API_DeleteSecurityRequirementPack.html)): what belongs to the resource goes with it.

Choices of the simulator, because AWS does not document them:

- The packs that AWS manages are not here. A list with the filter `AWS_MANAGED` is empty.
- In a batch, an entry that is not valid, takes more than 64 KiB as JSON, exists already or does not exist is reported in `errors` with the code `ValidationException`, `ConflictException` or `ResourceNotFoundException`. The other entries are applied. A quota refuses the whole request. A batch has at most 30 entries.
- `ServiceQuotaExceededException` is the answer to a quota where the operation has it. UpdateSecurityRequirementPack and AddArtifact do not have it and answer `ValidationException`.
- The model lists no errors for the operations on applications, agent spaces, memberships and tags. They answer with the exceptions of the other operations.
- The name of a pack is unique in its Region. The names of agent spaces are not.
- Every application has the name `AWS Security Agent`. Its `domain` ends in `.securityagent.simulator.invalid` and leads nowhere. No Identity Center application is made, so `idcApplicationArn` is absent.
- A membership ID has at most 128 characters, and is in a space once: the same ID for another application or another type answers `ConflictException`. It is not looked up in an identity store, so a membership has no `metadata`. A group takes no `config`.
- A Region holds 20 applications. A space holds 100 artifacts and 1000 memberships.
- `roleArn` must have the form of a role ARN and needs `iam:PassRole`. The simulator does not check that the role exists.
- An application keeps its `idcInstanceArn` if the Identity Center instance is deleted later.
- The service answers in every Region that the simulator serves. The simulator does not check in which Regions AWS offers it.
- `agentSpaceId` and `packId` are meant to be IDs. The operations that the shared catalog engine answers (for example UpdateAgentSpace and ListArtifacts) also find the resource by its ARN, and the others (for example AddArtifact and BatchCreateSecurityRequirements) answer `ResourceNotFoundException`. IAM is asked first in both cases.

## Authorization

Operations on artifacts and memberships are authorized on the agent space, and operations on requirements on the pack, as the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/securityagent/securityagent.json) says, before the simulator tells whether anything exists. BatchGetAgentSpaces needs the permission for every space that it names. The creates and lists of applications, agent spaces and packs are authorized on `*`. A create with tags also needs `securityagent:TagResource`. `roleArn` and every entry of `awsResources.iamRoles` need `iam:PassRole`. IAM condition keys are not evaluated.

## Checks

- `internal/aws/catalog/security_agent_test.go`: batches with failures, the quotas of requirements, unsafe artifacts, deletions, references and denied callers.
- `test/e2e/security_agent_spaces.py`: the same with boto3 against the binary, with denied callers, a second team, a restart, and the deleted rows in the state file. The service-scripts job of a manual CI run starts it with the newer SDK of `test/e2e/requirements-newer-models.txt`.
