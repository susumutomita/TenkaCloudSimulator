"""S2-01 IAM state and local STS Query calls across a simulator restart."""
from contextlib import closing, contextmanager
import json
import os
from pathlib import Path
import re
import sys
import tempfile

import boto3
import botocore
from botocore.config import Config
from botocore.exceptions import ClientError

sys.path.insert(0, str(Path("test/e2e").resolve()))
from iam_managed import ALLOW, DENY, INLINE, TRUST, client
from sqs import Team


@contextmanager
def running(team, labels):
    def observe(model, http_response, **_):
        labels.append([model.service_model.service_name + ":" + model.name, http_response.status_code])

    def local(request, **_):
        assert request.url == team.endpoint + "/" and request.method == "POST"

    try:
        team.start()
        with closing(client("iam", team.endpoint, team.token)) as iam, closing(boto3.client(
                "sts", endpoint_url=team.endpoint, region_name="us-east-1",
                aws_access_key_id="TCSIMOPERATOR", aws_secret_access_key=team.token,
                config=Config(proxies={}, retries={"max_attempts": 0}, connect_timeout=2,
                              read_timeout=5))) as sts:
            sts.meta.events.register("before-send.sts", local)
            sts.meta.events.register("after-call.sts", observe)
            iam.meta.events.register("after-call.iam", observe)
            yield iam, sts
    finally:
        team.stop()


def refused(code, operation, **args):
    try:
        operation(**args)
    except ClientError as exc:
        assert exc.response["Error"]["Code"] == code, (
            operation.__name__, exc.response["Error"]["Code"])
    else:
        raise AssertionError(f"Expected refusal from {operation.__name__}")


def run(team, labels):
    user, role, name = "ParityUser", "ParityRole", "ParityPolicy"
    missing = "Absent"
    trust = {"Version": "2012-10-17", "Statement": [{
        "Effect": "Allow", "Principal": {"AWS": "arn:aws:iam::999999999999:root"},
        "Action": "sts:AssumeRole", "Condition": {"StringEquals": {"sts:ExternalId": "local-parity"}}
    }]}
    with running(team, labels) as (iam, sts):
        assert sts.get_caller_identity()["Account"] == "999999999999"

        def extra(params, **_):
            params["body"]["Extra"] = "unsupported"

        sts.meta.events.register("before-call.sts.GetCallerIdentity", extra)
        refused("ValidationError", sts.get_caller_identity)
        uid = iam.create_user(UserName=user)["User"]["UserId"]
        refused("EntityAlreadyExists", iam.create_user, UserName=user)
        refused("NotImplemented", iam.list_users, PathPrefix="/other/")
        refused("NoSuchEntity", iam.create_access_key, UserName=missing)
        refused("NoSuchEntity", iam.list_access_keys, UserName=missing)
        metadata = iam.create_access_key(UserName=user)["AccessKey"]
        key = metadata["AccessKeyId"]
        assert re.fullmatch(r"SIMK[A-F0-9]{16}", key)
        assert re.fullmatch(r"[a-f0-9]{40}", metadata["SecretAccessKey"])
        del metadata
        refused("NoSuchEntity", iam.update_access_key, UserName=missing, AccessKeyId=key, Status="Inactive")
        iam.update_access_key(UserName=user, AccessKeyId=key, Status="Inactive")

        create = dict(RoleName=role, AssumeRolePolicyDocument=json.dumps(TRUST))
        role_info = iam.create_role(**create)["Role"]
        refused("EntityAlreadyExists", iam.create_role, **create)
        refused("NoSuchEntity", iam.get_role, RoleName=missing)
        refused("ValidationError", iam.list_roles, Marker="invalid")
        refused("NoSuchEntity", iam.list_instance_profiles_for_role, RoleName=missing)
        refused("NoSuchEntity", iam.remove_role_from_instance_profile, RoleName=role,
                InstanceProfileName=missing)
        refused("NoSuchEntity", iam.update_assume_role_policy, RoleName=missing,
                PolicyDocument=json.dumps(trust))
        iam.update_assume_role_policy(RoleName=role, PolicyDocument=json.dumps(trust))
        refused("NoSuchEntity", iam.list_role_policies, RoleName=missing)
        refused("NoSuchEntity", iam.get_role_policy, RoleName=role, PolicyName=name)
        refused("NoSuchEntity", iam.delete_role_policy, RoleName=role, PolicyName=name)
        refused("NoSuchEntity", iam.put_role_policy, RoleName=missing, PolicyName=name,
                PolicyDocument=json.dumps(INLINE))
        iam.put_role_policy(RoleName=role, PolicyName=name, PolicyDocument=json.dumps(INLINE))

        policy = dict(PolicyName=name, PolicyDocument=json.dumps(ALLOW))
        arn = iam.create_policy(**policy)["Policy"]["Arn"]
        refused("EntityAlreadyExists", iam.create_policy, **policy)
        refused("NotImplemented", iam.list_policies)
        absent = arn.removesuffix(name) + missing
        refused("NoSuchEntity", iam.get_policy, PolicyArn=absent)
        refused("NoSuchEntity", iam.list_policy_versions, PolicyArn=absent)
        refused("NoSuchEntity", iam.get_policy_version, PolicyArn=arn, VersionId="v2")
        refused("NoSuchEntity", iam.set_default_policy_version, PolicyArn=arn, VersionId="v2")
        refused("NoSuchEntity", iam.create_policy_version, PolicyArn=absent, PolicyDocument=json.dumps(DENY))
        iam.create_policy_version(PolicyArn=arn, PolicyDocument=json.dumps(DENY))
        iam.set_default_policy_version(PolicyArn=arn, VersionId="v2")
        refused("DeleteConflict", iam.delete_policy_version, PolicyArn=arn, VersionId="v2")
        refused("NoSuchEntity", iam.list_attached_role_policies, RoleName=missing)
        refused("NoSuchEntity", iam.attach_role_policy, RoleName=missing, PolicyArn=arn)
        refused("NoSuchEntity", iam.detach_role_policy, RoleName=missing, PolicyArn=arn)
        iam.attach_role_policy(RoleName=role, PolicyArn=arn)
        refused("DeleteConflict", iam.delete_policy, PolicyArn=arn)

    with running(team, labels) as (iam, sts):
        assert [v["UserId"] for v in iam.list_users()["Users"]] == [uid]
        keys = iam.list_access_keys(UserName=user)["AccessKeyMetadata"]
        assert [(k["AccessKeyId"], k["Status"]) for k in keys] == [(key, "Inactive")]
        assert iam.get_role(RoleName=role)["Role"]["AssumeRolePolicyDocument"] == trust
        assert iam.list_role_policies(RoleName=role)["PolicyNames"] == [name]
        assert iam.get_role_policy(RoleName=role, PolicyName=name)["PolicyDocument"] == INLINE
        assert iam.list_attached_role_policies(RoleName=role)["AttachedPolicies"][0]["PolicyArn"] == arn
        assert iam.list_policies(Scope="Local")["Policies"][0]["Arn"] == arn
        assert iam.get_policy(PolicyArn=arn)["Policy"]["DefaultVersionId"] == "v2"
        assert len(iam.list_policy_versions(PolicyArn=arn)["Versions"]) == 2
        assert iam.get_policy_version(PolicyArn=arn, VersionId="v2")["PolicyVersion"]["Document"] == DENY
        session = dict(RoleArn=role_info["Arn"], RoleSessionName="ParitySession", DurationSeconds=900)
        refused("AccessDenied", sts.assume_role, **session, ExternalId="other")
        response = sts.assume_role(**session, ExternalId="local-parity")
        assert response["AssumedRoleUser"]["AssumedRoleId"] == role_info["RoleId"] + ":ParitySession"
        assert re.fullmatch(r"TCSIMASIA[a-f0-9]{32}", response["Credentials"]["AccessKeyId"])
        for field in ("SecretAccessKey", "SessionToken"):
            assert re.fullmatch(r"[a-f0-9]{64}", response["Credentials"][field])
        del response
        iam.detach_role_policy(RoleName=role, PolicyArn=arn)
        iam.delete_policy_version(PolicyArn=arn, VersionId="v1")
        iam.delete_policy(PolicyArn=arn)
        iam.delete_role_policy(RoleName=role, PolicyName=name)
        iam.delete_role(RoleName=role)


if __name__ == "__main__":
    if not __debug__ or (boto3.__version__, botocore.__version__) != ("1.42.0", "1.41.6"):
        raise RuntimeError("Use the pinned E2E SDK without -O")
    os.environ.update(AWS_CONFIG_FILE=os.devnull, AWS_SHARED_CREDENTIALS_FILE=os.devnull,
                      AWS_EC2_METADATA_DISABLED="true", NO_PROXY="127.0.0.1", no_proxy="127.0.0.1")
    with tempfile.TemporaryDirectory() as folder:
        labels = []
        run(Team(folder), labels)
        Path(sys.argv[1]).write_text(json.dumps(labels))
