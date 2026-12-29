# Native signed S3 for local role sessions

The simulator accepts header-signed SigV4 requests on its path-style S3 endpoint. The caller is a role session from the local `AssumeRole`, the role of a [virtual machine](../ec2-instance-role.md), or the operator's `TCSIMOPERATOR` key.

| Operations | IAM decision |
| --- | --- |
| `GetObject`, `HeadObject` | `s3:GetObject`, or `s3:GetObjectVersion` with a `versionId`, on the object |
| `PutObject`, and the multipart upload except its lists | `s3:PutObject` on the object; `s3:AbortMultipartUpload` to abort |
| `CopyObject` | `s3:PutObject` on the new object and, as for `GetObject`, the read action on the source |
| `DeleteObject` | `s3:DeleteObject`, or `s3:DeleteObjectVersion` with a `versionId`, on the object |
| `ListObjects`, `ListObjectsV2`, `HeadBucket` | `s3:ListBucket` on the bucket |
| `ListObjectVersions`, `GetBucketLocation` | `s3:ListBucketVersions`, `s3:GetBucketLocation` on the bucket |
| `GetPublicAccessBlock`, `PutPublicAccessBlock`, `DeletePublicAccessBlock` | `s3:GetBucketPublicAccessBlock`, `s3:PutBucketPublicAccessBlock` on the bucket |
| `GetBucketLifecycleConfiguration`, `PutBucketLifecycleConfiguration`, `DeleteBucketLifecycle` | `s3:GetLifecycleConfiguration`, `s3:PutLifecycleConfiguration` on the bucket |
| The versioning and the tags of a bucket | `s3:GetBucketVersioning`, `s3:PutBucketVersioning`, `s3:GetBucketTagging`, `s3:PutBucketTagging` on the bucket |
| `CreateBucket`, `DeleteBucket`, `ListBuckets` | `s3:CreateBucket`, `s3:DeleteBucket` on the bucket; `s3:ListAllMyBuckets` |

These are the operations that the operator has with `--aws-route s3=tenka`. `aws s3 cp`, `mv`, `ls` and `rm` need no others.

A path that ends with `/` after the bucket name, as the AWS SDK for JavaScript v3 sends it (`/<bucket>/?publicAccessBlock`), names the bucket too, and the decision is the same.

Two independent checks remain. The signature identifies the role session. The native S3 handler then evaluates the exact operation and the bucket or object against the policy of that role, read together with its role generation. The role needs an explicit allow: a new role reaches nothing. The native S3 store has no bucket policies, so the policy of the role is the only one. A request never becomes the operator and never falls back to the identity store of the access tokens. The change is made in the same store that the console, the SDK with an access token and CloudFormation use, and [CloudTrail](../aws-cloudtrail.md#native-calls) lists which of them it records.

Every other S3 operation stays with the access tokens, also when the policy of the role allows it: `DeleteObjects`, the lists of a multipart upload and the default storage class. Presigned URLs are refused like a request without a token.

## What the signature has to cover

- `host`, `x-amz-date`, every other `x-amz-` header of the request, and the session token of a role session. Only `x-amz-content-sha256` may be left out of the signed headers, because the hash is part of the signature itself.
- The body. The simulator hashes what it received, up to 16 MiB; an object holds 8 MiB. Signed chunks are refused, and so is a body of a request that has none, with `SignatureDoesNotMatch`. A signature may leave out the hash only over TLS and from a virtual machine, as the AWS clients do there. `aws s3 cp`, `mv` and `rm` send `UNSIGNED-PAYLOAD`. The SDKs send an upload in [chunks without signatures](https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-streaming-trailers.html) with a checksum after them (`STREAMING-UNSIGNED-PAYLOAD-TRAILER`), which the simulator verifies before it saves the object.
- The path in the one encoding that [SigV4 signs for S3](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html): every byte except `/`, letters, digits and `-._~` is escaped once, in upper case. The path is not normalized. A path with `//` or with a `.` or `..` part is refused, so what was signed and what is authorized are always the same object.
- The time, within 5 minutes of the clock of the simulator.

An `X-Simulator-` header, a repeated query parameter and an unknown query parameter are refused. The signature covers the host, so a bucket in the name of the host (`<bucket>.s3.<region>.amazonaws.com`) works only where such names lead to the simulator: inside a virtual machine. Dual-stack and FIPS names work there too, and access points are refused.

## Errors

The codes are from the S3 [error responses](https://docs.aws.amazon.com/AmazonS3/latest/developerguide/ErrorResponses.html).

| Reason | HTTP status and code |
| --- | --- |
| The policy of the role does not allow the operation on this bucket or object. Whether it exists is not told. | 403 `AccessDenied` |
| `GetObject` of a key without a current object. As in AWS, only a role whose policy allows `s3:ListBucket` on the bucket is told so. | 404 `NoSuchKey`, or 403 `AccessDenied` without `s3:ListBucket` |
| The signature does not match: wrong secret key, a changed path, header or body, an unsigned `x-amz-` header, a payload that is not hashed, a body that is not accepted | 403 `SignatureDoesNotMatch` |
| Unknown key, wrong or missing session token, expired session, deleted or replaced role, a session of another team or from before a restart. The answer is the same for all of them. | 403 `InvalidAccessKeyId` |
| Signed more than 5 minutes ago or ahead | 403 `RequestTimeTooSkewed` |
| A malformed SigV4 header, or a Region that the simulator does not serve | 400 `AuthorizationHeaderMalformed` |
| An operation, query, path or header outside the table above | 501 `NotImplemented` |
| The chunks of an upload, or the checksum after them, are cut or malformed | 400 `InvalidRequest` |
| A role session, when S3 is [left to the AWS Emulator](../aws-service-routing.md), which does not know the roles of the simulator | 501 `NotImplemented` |
| A signature together with an access token or the cookie of the console | 400 `InvalidRequest` |
| The simulator cannot read the role or its policy | 500 `InternalError` |

AWS answers an expired or malformed session token with a code of its own (`ExpiredToken`, `InvalidToken`); the simulator does not tell these cases apart. The Region of the signature may differ from the Region of the bucket, which AWS refuses.

## With a service route

[Service routing](../aws-service-routing.md) changes who serves the operator's signed S3 requests, and never gives a role session more:

- `--aws-route s3=tenka`: a role session and the operator have the operations above.
- `--aws-route s3=aws-emulator`, or `--aws-emulator-dir` with its default policy: the operator's requests go to the AWS Emulator. A role session cannot use S3 at all, because its requests are never delegated.

## Use it

The AWS CLI and boto3 work with their default settings and the credentials that `AssumeRole` returned:

```sh
aws s3api get-public-access-block --bucket records
aws s3api put-public-access-block --bucket records --public-access-block-configuration \
  BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
aws s3 cp s3://records/reports/latest.txt latest.txt
```

`test/e2e/s3_signed_role.py` drives this with boto3 against the built simulator: two roles, objects and lists, another bucket, a smaller policy, another team, a deleted role and a restart.
