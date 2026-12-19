# Native signed S3 for local role sessions

Simulator accepts header SigV4 requests on the existing, local path-style S3 endpoint for GetPublicAccessBlock, PutPublicAccessBlock and ordinary GetObject. Two independent checks remain: the signature identifies the local STS role session, then the existing native S3 handler evaluates the exact operation and bucket/object against that role's verified policy snapshot. A request does not become the operator or fall back to the legacy identity store.

The ordinary AWS CLI can use a local profile with path-style addressing, payload signing, and `request_checksum_calculation = when_required`. Use a supported explicit checksum such as SHA256 for PutPublicAccessBlock. Supply only simulator-issued, disposable local credentials and the fixed local endpoint. This is not a new AWS credential issuer.

Unsupported native signed S3 operations, presigned URLs, unsupported checksum algorithms and unsigned payloads stay unsupported. The operator-only routing to an external S3 emulator is unchanged. Native signed S3 role access does not add external role delegation. The small native surface uses plain URL paths and does not cover all possible S3 object-key spellings.

Primary contracts: [GetPublicAccessBlock](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetPublicAccessBlock.html), [PutPublicAccessBlock](https://docs.aws.amazon.com/AmazonS3/latest/API/API_PutPublicAccessBlock.html) and [AWS CLI profile settings](https://docs.aws.amazon.com/cli/latest/userguide/cli-configure-files.html).
