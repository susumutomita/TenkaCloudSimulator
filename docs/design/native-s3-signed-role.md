# Native signed S3 for local role sessions

The simulator accepts header-signed SigV4 requests on its path-style S3 endpoint for three operations. The caller is a role session from the local `AssumeRole`, or the operator's `TCSIMOPERATOR` key.

| Operation | Request | IAM decision |
| --- | --- | --- |
| [GetPublicAccessBlock](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetPublicAccessBlock.html) | `GET /<bucket>?publicAccessBlock` | `s3:GetBucketPublicAccessBlock` on the bucket |
| [PutPublicAccessBlock](https://docs.aws.amazon.com/AmazonS3/latest/API/API_PutPublicAccessBlock.html) | `PUT /<bucket>?publicAccessBlock`, body up to 4 KiB | `s3:PutBucketPublicAccessBlock` on the bucket |
| [GetObject](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObject.html) | `GET /<bucket>/<key>` of the current version | `s3:GetObject` on the object |

A path that ends with `/` after the bucket name, as the AWS SDK for JavaScript v3 sends it (`/<bucket>/?publicAccessBlock`), names the bucket too, and the decision is the same.

Two independent checks remain. The signature identifies the role session. The native S3 handler then evaluates the exact operation and the bucket or object against the policy of that role, read together with its role generation. The role needs an explicit allow: a new role reaches nothing. The native S3 store has no bucket policies, so the policy of the role is the only one. A request never becomes the operator and never falls back to the identity store of the access tokens. The change is made in the same store that the console, the SDK with an access token and CloudFormation use, and [CloudTrail](../aws-cloudtrail.md#native-calls) records it.

Every other S3 operation stays with the access tokens, also when the policy of the role allows it: writing, copying, listing and deleting objects, `HeadObject`, a `versionId`, `DeletePublicAccessBlock` and the other bucket settings. `aws s3 cp` asks for `HeadObject` first and is therefore refused; `aws s3api get-object` works. Presigned URLs are refused like a request without a token.

## What the signature has to cover

- `host`, `x-amz-date`, every other `x-amz-` header of the request, and the session token of a role session. Only `x-amz-content-sha256` may be left out of the signed headers, because the hash is part of the signature itself.
- The body. The simulator hashes what it received. `UNSIGNED-PAYLOAD` and chunked payloads are refused. So are a body of a `GET` request and a body of more than 8 KiB, before the signature is compared: the answer is `SignatureDoesNotMatch` although the signature can be right. A body of `PutPublicAccessBlock` between 4 and 8 KiB is refused by the operation itself.
- The path in the one encoding that [SigV4 signs for S3](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html): every byte except `/`, letters, digits and `-._~` is escaped once, in upper case. The path is not normalized. A path with `//` or with a `.` or `..` part is refused, so what was signed and what is authorized are always the same object.
- The time, within 5 minutes of the clock of the simulator.

An `X-Simulator-` header, a repeated query parameter and an unknown query parameter are refused.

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
| A role session, when S3 is [left to the AWS Emulator](../aws-service-routing.md), which does not know the roles of the simulator | 501 `NotImplemented` |
| A signature together with an access token or the cookie of the console | 400 `InvalidRequest` |
| The simulator cannot read the role or its policy | 500 `InternalError` |

AWS answers an expired or malformed session token with a code of its own (`ExpiredToken`, `InvalidToken`); the simulator does not tell these cases apart. The Region of the signature may differ from the Region of the bucket, which AWS refuses.

## With a service route

[Service routing](../aws-service-routing.md) changes who serves the operator's signed S3 requests, and never gives a role session more:

- `--aws-route s3=tenka`: a role session has the three operations above. The operator has more operations of the native store. Paths follow the same encoding, and what is not served is a 501 `NotImplemented`.
- `--aws-route s3=aws-emulator`, or `--aws-emulator-dir` with its default policy: the operator's requests go to the AWS Emulator. A role session cannot use S3 at all, because its requests are never delegated.

## Use it

The AWS CLI and boto3 work with their default settings and the credentials that `AssumeRole` returned:

```sh
aws s3api get-public-access-block --bucket records
aws s3api put-public-access-block --bucket records --public-access-block-configuration \
  BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
aws s3api get-object --bucket records --key reports/latest.txt latest.txt
```

`test/e2e/s3_signed_role.py` drives this with boto3 against the built simulator: two roles, another bucket, refused operations, another team, a deleted role and a restart.
