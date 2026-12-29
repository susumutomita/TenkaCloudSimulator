"""Regional WAF management on two local states. No traffic is sent to the stage."""
from contextlib import closing
from pathlib import Path
import sys
import tempfile
from uuid import UUID

from botocore.config import Config

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused


POLICY = "/_simulator/v1/iam/principals/parity-waf/policy"
NAME = "practice"
SCOPE = "REGIONAL"
URI = ("arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/"
       "arn:aws:lambda:us-east-1:000000000000:function:practice/invocations")


def stage(api, label):
    rest = api.create_rest_api(name=NAME, tags={"team": label}, endpointConfiguration={"types": ["REGIONAL"]})
    method = dict(restApiId=rest["id"], resourceId=rest["rootResourceId"], httpMethod="ANY")
    api.put_method(**method, authorizationType="NONE")
    api.put_integration(**method, type="AWS_PROXY", integrationHttpMethod="POST", uri=URI)
    deployment = api.create_deployment(restApiId=rest["id"], description=label)
    api.create_stage(restApiId=rest["id"], stageName=NAME, deploymentId=deployment["id"],
                     variables={"team": label})
    return rest["id"]


def settings(label, updated):
    def visibility(metric):
        return dict(SampledRequestsEnabled=False, CloudWatchMetricsEnabled=False, MetricName=metric)

    rules = []
    if updated:
        rate = dict(Limit=100, EvaluationWindowSec=300, AggregateKeyType="IP")
        rules.append(dict(Name="requests", Priority=0, Action={"Count": {}},
                          Statement={"RateBasedStatement": rate}, VisibilityConfig=visibility("requests")))
    return dict(Description=label + (" updated" if updated else " initial"), DefaultAction={"Allow": {}},
                VisibilityConfig=visibility(NAME), Rules=rules)


def create(call, operator, label, tags, resource):
    summary = call("create_web_acl", Name=NAME, Scope=SCOPE, Tags=tags, **settings(label, False))["Summary"]
    key = dict(Name=NAME, Scope=SCOPE, Id=summary["Id"])
    arn = f"arn:aws:wafv2:us-east-1:000000000000:regional/webacl/{NAME}/{key['Id']}"
    token = summary["LockToken"]
    assert summary == dict(Name=NAME, Id=key["Id"], ARN=arn, Description=label + " initial", LockToken=token)
    initial = call("get_web_acl", **key)
    assert initial["LockToken"] == token
    assert initial["WebACL"] == dict(Name=NAME, Id=key["Id"], ARN=arn, Capacity=0, **settings(label, False))
    result = call("update_web_acl", **key, LockToken=token, **settings(label, True))
    fresh = result["NextLockToken"]
    assert len({key["Id"], token, fresh}) == 3
    for value in (key["Id"], token, fresh):
        assert UUID(value).version == 4 and str(UUID(value)) == value
    # A stale revision cannot restore the empty rule list or rotate the new token.
    refused("WAFOptimisticLockException", lambda: operator.update_web_acl(
        **key, LockToken=token, **settings(label, False)), 400)
    call("associate_web_acl", WebACLArn=arn, ResourceArn=resource)
    return key, arn, fresh


def read(call, label, tags, resource, key, arn, lock):
    summary, = call("list_web_acls", Scope=SCOPE)["WebACLs"]
    assert summary == dict(Name=NAME, Id=key["Id"], ARN=arn, Description=label + " updated", LockToken=lock)
    current = call("get_web_acl", **key)
    expected = dict(Name=NAME, Id=key["Id"], ARN=arn, Capacity=2, **settings(label, True))
    assert current["LockToken"] == lock and current["WebACL"] == expected
    assert call("get_web_acl_for_resource", ResourceArn=resource)["WebACL"] == expected
    resources = call("list_resources_for_web_acl", WebACLArn=arn, ResourceType="API_GATEWAY")
    assert resources["ResourceArns"] == [resource]
    details = call("list_tags_for_resource", ResourceARN=arn)["TagInfoForResource"]
    assert details == dict(ResourceARN=arn, TagList=tags)
    managed = call("get_rate_based_statement_managed_keys", Scope=SCOPE, WebACLName=NAME,
                   WebACLId=key["Id"], RuleName="requests")
    for version in ("IPV4", "IPV6"):
        assert managed["ManagedKeys" + version] == dict(IPAddressVersion=version, Addresses=[])


def run(team, label, saved=None):
    team.start()
    try:
        if saved is None:
            team.control("PUT", POLICY, {"Version": "2012-10-17", "Statement": [
                {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
        token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-waf"})["AccessToken"]
        cfg = Config(proxies={})
        with closing(team.client("apigateway", config=cfg)) as api, \
                closing(team.client("wafv2", config=cfg)) as operator, \
                closing(team.client("wafv2", token, config=cfg)) as denied:
            def call(method, **kwargs):
                refused("AccessDeniedException", lambda: getattr(denied, method)(**kwargs), 403)
                return getattr(operator, method)(**kwargs)

            tags = [dict(Key="team", Value=label)]
            identifier = stage(api, label) if saved is None else saved[0]
            resource = f"arn:aws:apigateway:us-east-1::/restapis/{identifier}/stages/{NAME}"
            key, arn, lock = create(call, operator, label, tags, resource) if saved is None else saved[1:]
            read(call, label, tags, resource, key, arn, lock)
            if saved is None:
                return identifier, key, arn, lock
            call("disassociate_web_acl", ResourceArn=resource)
            assert "WebACL" not in call("get_web_acl_for_resource", ResourceArn=resource)
            assert call("list_resources_for_web_acl", WebACLArn=arn, ResourceType="API_GATEWAY")["ResourceArns"] == []
            call("delete_web_acl", **key, LockToken=lock)
            assert call("list_web_acls", Scope=SCOPE)["WebACLs"] == []
            api.delete_stage(restApiId=identifier, stageName=NAME)
            api.delete_rest_api(restApiId=identifier)
            assert not api.get_rest_apis()["items"]
        team.control("DELETE", POLICY)
    finally:
        team.stop()


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    teams = [(Team(a), "alpha"), (Team(b), "beta")]
    saved = [run(team, label) for team, label in teams]
    assert saved[0][0] != saved[1][0] and saved[0][1]["Id"] != saved[1][1]["Id"]
    for (team, label), kept in zip(teams, saved, strict=True):
        run(team, label, kept)
