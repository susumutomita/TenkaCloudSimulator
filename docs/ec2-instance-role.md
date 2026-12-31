# The role of a virtual machine, and the AWS API inside it

A virtual machine of the [Battle runtime](start.md) reads temporary credentials
for the role of its instance profile from its metadata, as on
[Amazon EC2](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instance-metadata-security-credentials.html),
and calls the AWS API of its own simulator with them. The guest still has no route
to the Internet, to AWS or to the host.

## Metadata

These paths need an IMDSv2 token, like every other one.

| Path below `/latest/meta-data/` | Answer |
| --- | --- |
| `iam/info` | The ARN and the ID of the instance profile |
| `iam/security-credentials/` | The name of the role |
| `iam/security-credentials/<role>` | `AccessKeyId`, `SecretAccessKey`, `Token` and `Expiration` |

- The answer is 404 without an instance profile, or with one that holds no role.
- `Code` is `AssumeRoleUnauthorizedAccess`, without credentials, if the trust policy
  of the role does not name `ec2.amazonaws.com`.
- Credentials last six hours. The same ones are returned until one hour is left. The
  caller is `arn:aws:sts::000000000000:assumed-role/<role>/<instance ID>`.
- The policy of the role is read for each request, so a change takes effect at once.
  Deleting or replacing the role ends its credentials. As on AWS, taking the role out
  of the profile does not.
- They are [role sessions of this simulator](sts-native.md): kept in memory only, and
  worth nothing in AWS, for another team or after a restart.

## The AWS API

The metadata address `169.254.169.254` also answers HTTP requests whose `Host` is a
name of AWS (`*.amazonaws.com`). It accepts only the signature of a role session:
no operator key, no access token and no page of the console. It answers a request
with such a signature also under its own address, so an AWS CLI with
`AWS_ENDPOINT_URL=http://169.254.169.254` needs no proxy. [CloudShell](cloudshell.md)
works that way. The services are those
that [role sessions can use](sts-native.md), decided by the policy of the role. For
S3 the bucket may be in the path or in the name of the host.

The AWS CLI and the SDKs connect to `https://<service>.<region>.amazonaws.com`, which
a guest cannot reach. In the image that `build_bundle.py --exercise` makes, their
`HTTPS_PROXY` is a proxy inside the guest. It ends their TLS with a certificate that
only this image trusts, and passes the request on with its signed host and headers.
So `aws s3 cp`, `aws ssm get-parameter` and `aws sts get-caller-identity` run in a
UserData, in a login shell and in a systemd service without a change. They do not in
an image without that proxy, or in a container, which does not use it. See
[the build of such an image](../test/battle/README.md#an-exercise-that-needs-the-internet-at-start).

## Not supported

- The signed instance identity document, and IMDSv1.
- More than about 20 MiB in a minute through this address, both directions together.
  What is above it waits for the next minute, so a large `aws s3 sync` can time out.
- `<bucket>.s3.<region>.amazonaws.com` on the loopback address of the simulator.
- Services that role sessions cannot call, such as `sqs`: the answer is an error.
