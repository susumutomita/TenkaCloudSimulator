"""Two local REST management lifecycles. The proxy URI is metadata only."""
from contextlib import closing
from pathlib import Path
import sys
import tempfile

from botocore.config import Config

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused


POLICY = "/_simulator/v1/iam/principals/parity-rest/policy"
STAGE = "practice"
URI = ("arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/"
       "arn:aws:lambda:us-east-1:000000000000:function:practice/invocations")


def create(call, label):
    api = call("create_rest_api", name="practice", tags={"team": label},
               endpointConfiguration={"types": ["REGIONAL"]})
    base = dict(restApiId=api["id"])
    root = api["rootResourceId"]
    assert [r["id"] for r in call("get_resources", **base)["items"]] == [root]
    child = call("create_resource", **base, parentId=root, pathPart="{proxy+}")
    method = dict(**base, resourceId=child["id"], httpMethod="ANY")
    call("put_method", **method, authorizationType="NONE",
         requestParameters={"method.request.path.proxy": True})
    call("put_integration", **method, type="AWS_PROXY", integrationHttpMethod="POST", uri=URI)
    deploy = call("create_deployment", **base, description=label)
    call("create_stage", **base, stageName=STAGE, deploymentId=deploy["id"], variables={"team": label})
    return api["id"], root, child["id"], deploy["id"]


def reopen(call, label, saved):
    api, root, child, deploy = saved
    base = dict(restApiId=api)
    assert [r["id"] for r in call("get_rest_apis")["items"]] == [api]
    rest = call("get_rest_api", **base)
    assert rest["rootResourceId"] == root and rest["tags"] == {"team": label}
    resource = call("get_resource", **base, resourceId=child)
    assert resource["parentId"] == root and resource["path"] == "/{proxy+}"
    method = call("get_method", **base, resourceId=child, httpMethod="ANY")
    assert method["methodIntegration"]["uri"] == URI
    assert method["requestParameters"] == {"method.request.path.proxy": True}
    assert call("get_deployment", **base, deploymentId=deploy)["description"] == label
    stage = call("get_stage", **base, stageName=STAGE)
    assert stage["deploymentId"] == deploy and stage["variables"] == {"team": label}
    call("delete_resource", **base, resourceId=child)
    assert [r["id"] for r in call("get_resources", **base)["items"]] == [root]
    call("delete_stage", **base, stageName=STAGE)
    call("delete_rest_api", **base)
    assert not call("get_rest_apis")["items"]


def run(team, label, saved=None):
    team.start()
    try:
        if saved is None:
            team.control("PUT", POLICY, {"Version": "2012-10-17", "Statement": [
                {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
        token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-rest"})["AccessToken"]
        cfg = Config(proxies={})
        with closing(team.client("apigateway", config=cfg)) as operator, \
                closing(team.client("apigateway", token, config=cfg)) as denied:
            def call(method, **kwargs):
                refused("AccessDeniedException", lambda: getattr(denied, method)(**kwargs), 403)
                return getattr(operator, method)(**kwargs)
            if saved is None:
                return create(call, label)
            reopen(call, label, saved)
        team.control("DELETE", POLICY)
    finally:
        team.stop()


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    teams = [(Team(a), "alpha"), (Team(b), "beta")]
    initial = [run(team, label) for team, label in teams]
    for (team, label), kept in zip(teams, initial):
        run(team, label, kept)
