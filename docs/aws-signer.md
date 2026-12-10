# AWS Signer

Part of issue #119. This is the subset of AWS Signer that can be done truthfully with local means: Notation signing profiles, `SignPayload` with a locally generated key, the signing jobs it creates, and revocation of jobs and profiles. Object signing with `StartSigningJob` needs an S3 source and destination and is not implemented. Every official operation that is not listed below returns `UnknownOperationException` with HTTP 501.

Sources: the botocore 1.41.6 model that the simulator pins (operations, members, ranges, enums and the one error list per operation), the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/signer/signer.json) (IAM actions and resource types). The AWS documentation pages of the individual operations were not read, so wherever the pinned model does not state a rule, this page says the rule is a local choice.

## Operations

| Operation | IAM action and resource | Local behaviour |
| --- | --- | --- |
| PutSigningProfile, GetSigningProfile, ListSigningProfiles, CancelSigningProfile, TagResource, UntagResource, ListTagsForResource | `signer:` the operation; profile ARN `arn:aws:signer:<region>:<account>:/signing-profiles/<name>` | Unchanged metadata operations for AWSLambda-SHA384-ECDSA and Notation-OCI-SHA384-ECDSA profiles. CancelSigningProfile now refuses a Revoked profile. |
| SignPayload | `signer:SignPayload`, profile ARN | Notation profiles only. Signs 1 to 4096 bytes whose `payloadFormat` is `application/vnd.cncf.notary.payload.v1+json`, creates a job and returns `jobId`, `jobOwner` and `signature`. |
| DescribeSigningJob | `signer:DescribeSigningJob`, job ARN `arn:aws:signer:<region>:<account>:/signing-jobs/<jobId>` | Returns the job, its profile overrides and parameters, and its revocation record. |
| ListSigningJobs | `signer:ListSigningJobs`, `*` | Filters `status`, `platformId`, `requestedBy`, `isRevoked`, `signatureExpiresBefore`, `signatureExpiresAfter` and `jobInvoker`; `maxResults` 1 to 25 and a bound `nextToken`. |
| RevokeSignature | `signer:RevokeSignature`, job ARN | Marks a job revoked once. |
| RevokeSigningProfile | `signer:RevokeSigningProfile`, profile ARN | Moves an Active profile to Revoked from an effective time. |
| GetRevocationStatus | `signer:GetRevocationStatus`, profile ARN and job ARN (both must be allowed) | Returns the revoked profile version and job among those supplied. |

Not implemented (501): StartSigningJob, GetSigningPlatform, ListSigningPlatforms, AddProfilePermission, ListProfilePermissions, RemoveProfilePermission. The platform display names and algorithm options are not in the pinned model, so they are not invented; profile and job reads therefore omit `platformDisplayName`.

## Signing and verification

The first `SignPayload` of a profile generates an ECDSA P-384 key pair with the Go standard library and a self-signed certificate valid for 30 years. The PKCS#8 key is stored unencrypted in the team's SQLite database next to the profile, is never returned, and goes away with the database. It is not in an HSM, nothing is FIPS validated, and the certificate says it is not trusted. Later signatures of the profile, also after a restart, use the same key. Profiles and Regions never share a key.

The `signature` is a JWS JSON serialization laid out like a Notary Project signature: `payload`, `protected` (alg `ES384`, `cty`, `crit`, `io.cncf.notary.signingScheme`, `signingTime`, `expiry`), a `header` with the certificate in `x5c` and a signing agent, and the raw 96-byte `r || s` signature. Verify it offline: base64url-decode `signature`, check ECDSA P-384 with SHA-384 over `protected + "." + payload` using the public key of the `x5c` certificate. The layout was written from the Notary Project signature specification and has not been checked against the notation client; the real AWS Signer envelope (certificate chain to an AWS root, timestamp countersignature) is not reproduced. The payload is signed as given and is not parsed as a Notary payload. The `metadata` output member is not returned because its keys are not in the model.

`test/e2e/signer_signature.py` signs, verifies with the `cryptography` package, revokes, restarts the binary and checks the stored key is reused. It is run by hand and is not a CI step; the catalog fixture `test/e2e/catalog_fixtures/signer.json` is run by `aws_catalog_fixtures.py`. With a custom `endpoint_url`, boto3 prepends `verification.` to the host of GetRevocationStatus; set `Config(inject_host_prefix=False)`.

## Jobs, expiry and limits

A job stores its profile, profile version, platform, requester, times and revocation; it stores neither payload nor signature. `jobOwner` and `jobInvoker` are the local account and `requestedBy` is the authenticated principal. The signature expiry is the signing time plus the profile's `signatureValidityPeriod` (135 months by default, calendar arithmetic) and is reported but not enforced. Jobs are visible for two years (the period the StartSigningJob documentation gives), evaluated against the engine clock on every read, with no background task; the next SignPayload of the Region deletes expired rows. A Region keeps at most 1000 jobs (a simulator limit); beyond it SignPayload returns `TooManyRequestsException`. ListSigningJobs lists in creation order with 25 jobs per page when `maxResults` is absent (a simulator choice).

## Revocation rules (local choices not verified against AWS)

- RevokeSignature: reason 1 to 500 characters; a second revocation of the same job is `ValidationException`; an unknown or expired job is `ResourceNotFoundException`.
- RevokeSigningProfile: needs the current `profileVersion` (another is `ResourceNotFoundException`) and an Active profile (Canceled or Revoked is `ValidationException`). The reason is stored as `statusReason`. A Canceled or Revoked profile cannot sign.
- GetRevocationStatus reports the profile version when the profile is Revoked and `signatureTimestamp` is after the effective time, and the job ARN when the job is revoked. Certificates are never revoked locally, so `certificateHashes` are accepted and never reported. An unknown profile or job is reported as not revoked because the operation models no not-found error. `platformId` must be one of the two supported platforms and the ARNs must belong to the local account and Region.
- The condition key `signer:ProfileVersion` listed for several actions is not supplied to policy evaluation.

## Console

Open **AWS service catalog**, select **AWS Signer**, open a Notation profile, and use **Sign payload**, the job table and **Revoke** or **Revoke profile**. The panel calls the same native API as boto3 and Scalar. English and Japanese are provided.
