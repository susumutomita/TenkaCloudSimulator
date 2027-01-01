"""S2-07 native SDK requests and traffic to the simulator's local function URL."""
from contextlib import ExitStack
from http.client import HTTPConnection
import io
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import zipfile

os.environ["NO_PROXY"] = os.environ["no_proxy"] = "127.0.0.1,localhost"
from botocore.config import Config

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused

FUNCTION = dict(FunctionName="parity-handler")
ROLE = "parity-lambda-role"
TRUST = json.dumps({"Version": "2012-10-17", "Statement": [
    {"Effect": "Allow", "Principal": {"Service": "lambda.amazonaws.com"}, "Action": "sts:AssumeRole"}]})
POLICY = "/_simulator/v1/iam/principals/parity-reader/policy"
PERMISSIONS = [
    dict(StatementId="url", Action="lambda:InvokeFunctionUrl", FunctionUrlAuthType="NONE"),
    dict(StatementId="invoke", Action="lambda:InvokeFunction", InvokedViaFunctionUrl=True),
]
LABELS = []


def package(label):
    data = io.BytesIO()
    with zipfile.ZipFile(data, "w") as bundle:
        bundle.writestr(zipfile.ZipInfo("entry.py"), f"""def handler(event, context):
    if event.get("version") == "2.0":
        return {{"statusCode": 200, "body": "{label} " + event["rawPath"]}}
    return {{"label": "{label}", "value": event["sample"] + 1}}
""")
    return data.getvalue()


def sdk(team, stack, token=None):
    client = team.client("lambda", token, config=Config(proxies={}, read_timeout=120))
    stack.callback(client.close)
    pending = []

    def before(model, **kwargs):
        assert not pending
        pending.append(model.name)

    def sent(request, **kwargs):
        assert len(pending) == 1 and request.url.startswith(team.endpoint + "/")
        pending.append("sent")

    def after(model, http_response, **kwargs):
        assert pending == [model.name, "sent"]
        LABELS.append(("lambda:" + model.name, http_response.status_code))
        pending.clear()
    client.meta.events.register("before-call.lambda", before)
    client.meta.events.register("before-send.lambda", sent)
    client.meta.events.register("after-call.lambda", after)
    return client


def visit(team, url, status, label):
    # Extract just the generated identifier. Never follow the advertised URL.
    match = re.fullmatch(r"https://([a-f0-9]{32})[.]lambda-url[.]us-east-1[.]on[.]aws/", url)
    assert match
    conn = HTTPConnection("127.0.0.1", team.port, timeout=120)
    try:
        conn.request("GET", "/_lambda-url/us-east-1/" + match[1] + "/ready",
                     headers={"X-Simulator-Token": team.token, "Connection": "close"})
        reply = conn.getresponse()
        body = reply.read()
        assert reply.status == status, (reply.status, body)
        if status == 200:
            assert body.decode() == label + " /ready", body
        else:
            assert "Forbidden" in json.loads(body)["Message"]
        LABELS.append(("simulator:FunctionUrl", status))
    finally:
        conn.close()


def invoke(client, label):
    result = client.invoke(**FUNCTION, Payload=b'{"sample":4}')
    assert "FunctionError" not in result
    assert json.load(result["Payload"]) == {"label": label, "value": 5}


def setup(team, iam, client, stack, label):
    role = iam.create_role(RoleName=ROLE, AssumeRolePolicyDocument=TRUST)["Role"]["Arn"]
    team.control("PUT", POLICY, {"Version": "2012-10-17", "Statement": [
        {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
    token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-reader"})["AccessToken"]
    denied = sdk(team, stack, token)
    create = dict(**FUNCTION, Role=role, Runtime="python3.12", Handler="entry.handler",
                  Code=dict(ZipFile=package("initial")), Timeout=10, Description=label)
    before = client.create_function(**create)
    update = dict(**FUNCTION, RevisionId=before["RevisionId"], ZipFile=package(label))
    for method, args in [
        ("create_function", create), ("update_function_code", update),
        ("get_function", FUNCTION), ("list_functions", {}),
        ("get_function_configuration", FUNCTION), ("delete_function", FUNCTION),
        ("create_function_url_config", dict(**FUNCTION, AuthType="NONE")),
        ("get_function_url_config", FUNCTION), ("delete_function_url_config", FUNCTION),
        ("add_permission", dict(**FUNCTION, Principal="*", **PERMISSIONS[0])),
        ("get_policy", FUNCTION), ("remove_permission", dict(**FUNCTION, StatementId="url")),
        ("invoke", dict(**FUNCTION, Payload=b'{"sample":4}')),
    ]:
        refused("AccessDeniedException", lambda: getattr(denied, method)(**args), 403)
    invoke(client, "initial")
    config = client.update_function_code(**update)
    assert before["RevisionId"] != config["RevisionId"] and before["CodeSha256"] != config["CodeSha256"]
    url = client.create_function_url_config(**FUNCTION, AuthType="NONE")["FunctionUrl"]
    visit(team, url, 403, label)
    for grant in PERMISSIONS:
        statement = client.add_permission(**FUNCTION, Principal="*", **grant)["Statement"]
        assert json.loads(statement)["Sid"] == grant["StatementId"]
    return config["RevisionId"], url, client.get_policy(**FUNCTION)["RevisionId"]


def read(team, client, label, saved):
    revision, url, policy = saved
    config = client.get_function_configuration(**FUNCTION)
    del config["ResponseMetadata"]
    assert config["RevisionId"] == revision and config["Description"] == label
    assert client.get_function(**FUNCTION)["Configuration"] == config
    assert client.list_functions()["Functions"] == [config]
    assert client.get_function_url_config(**FUNCTION)["FunctionUrl"] == url
    permissions = client.get_policy(**FUNCTION)
    assert permissions["RevisionId"] == policy
    assert {s["Sid"] for s in json.loads(permissions["Policy"])["Statement"]} == {"url", "invoke"}
    invoke(client, label)
    visit(team, url, 200, label)


def run(team, label, saved=None):
    team.start()
    try:
        with ExitStack() as stack:
            iam = team.client("iam", config=Config(proxies={}, read_timeout=120))
            stack.callback(iam.close)
            client = sdk(team, stack)
            if saved is None:
                created = setup(team, iam, client, stack, label)
                read(team, client, label, created)
                return created
            read(team, client, label, saved)
            client.remove_permission(**FUNCTION, StatementId="invoke", RevisionId=saved[2])
            visit(team, saved[1], 403, label)
            client.remove_permission(**FUNCTION, StatementId="url")
            client.delete_function_url_config(**FUNCTION)
            client.delete_function(**FUNCTION)
            assert not client.list_functions()["Functions"]
            iam.delete_role(RoleName=ROLE)
            team.control("DELETE", POLICY)
    finally:
        team.stop()


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    teams = [(Team(a), "blue"), (Team(b), "green")]
    states = [run(team, label) for team, label in teams]
    for (team, label), state in zip(teams, states):
        run(team, label, state)
Path(sys.argv[1]).write_text(json.dumps(LABELS))
