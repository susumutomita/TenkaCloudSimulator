"""S2-15. Exercise all native CloudFormation Query APIs on two isolated teams."""
from contextlib import closing
import json
from pathlib import Path
import sys
import tempfile
from urllib.parse import parse_qs

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused

POLICY = "/_simulator/v1/iam/principals/parity-denied/policy"
TEMPLATE = {
    "Description": "Local stack & events",
    "Parameters": {"Label": {"Type": "String", "AllowedValues": ["blue", "green"]}},
    "Resources": {"Setting": {"Type": "AWS::SSM::Parameter", "Properties": {
        "Name": {"Fn::Sub": "/parity/setting-${Label}"}, "Type": "String",
        "Value": {"Fn::Sub": "setting-${Label}"}}}},
    "Outputs": {"SettingName": {"Value": {"Ref": "Setting"}},
                "SettingValue": {"Value": {"Fn::GetAtt": ["Setting", "Value"]}}},
}
BODY = json.dumps(TEMPLATE, separators=(",", ":"))
labels = []


def client(team, token=None):
    sdk = team.client("cloudformation", token)
    pending = []

    def called(model, **kwargs):
        assert not pending
        pending.append(model.name)

    def sent(request, **kwargs):
        assert len(pending) == 1
        assert request.method == "POST" and request.url == team.endpoint + "/"
        body = request.body.decode() if isinstance(request.body, bytes) else request.body
        form = parse_qs(body, strict_parsing=True)
        assert form["Action"] == pending and form["Version"] == ["2010-05-15"]
        assert b"/us-east-1/cloudformation/aws4_request" in request.headers["Authorization"]
        pending.append("sent")

    def received(model, http_response, **kwargs):
        assert pending == [model.name, "sent"]
        labels.append(("cloudformation:" + model.name, http_response.status_code))
        pending.clear()

    sdk.meta.events.register("before-call.cloudformation", called)
    sdk.meta.events.register("before-send.cloudformation", sent)
    sdk.meta.events.register("after-call.cloudformation", received)
    return closing(sdk)


def read(sdk, label, stack_id):
    stack = sdk.describe_stacks(StackName=stack_id)["Stacks"][0]
    assert stack["StackId"] == stack_id and stack["StackName"] == "parity-" + label
    assert stack["StackStatus"] == "CREATE_COMPLETE"
    assert stack["Tags"] == [dict(Key="team", Value=label)]
    assert {v["OutputKey"]: v["OutputValue"] for v in stack["Outputs"]} == {
        "SettingName": "/parity/setting-" + label, "SettingValue": "setting-" + label}
    template = sdk.get_template(StackName=stack_id, TemplateStage="Original")["TemplateBody"]
    assert (json.loads(template) if isinstance(template, str) else template) == TEMPLATE
    events = sdk.describe_stack_events(StackName=stack_id)["StackEvents"]
    assert len({e["EventId"] for e in events}) == 4
    assert all(e["StackId"] == stack_id for e in events)
    assert [(e["LogicalResourceId"], e["ResourceStatus"]) for e in events] == [
        ("parity-" + label, "CREATE_COMPLETE"), ("Setting", "CREATE_COMPLETE"),
        ("Setting", "CREATE_IN_PROGRESS"), ("parity-" + label, "CREATE_IN_PROGRESS")]
    return stack, events


def prepare(team, label):
    team.control("PUT", POLICY, {"Version": "2012-10-17", "Statement": [
        {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
    token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-denied"})["AccessToken"]
    create = dict(StackName="parity-" + label, TemplateBody=BODY,
                  Parameters=[dict(ParameterKey="Label", ParameterValue=label)],
                  Tags=[dict(Key="team", Value=label)])
    with client(team) as sdk, client(team, token) as denied:
        validated = sdk.validate_template(TemplateBody=BODY)
        assert validated["Description"] == TEMPLATE["Description"]
        assert validated["Parameters"][0]["ParameterKey"] == "Label"
        stack_id = sdk.create_stack(**create)["StackId"]
        assert stack_id.startswith("arn:aws:cloudformation:us-east-1:000000000000:stack/parity-" + label + "/")
        for method, args in [
            ("validate_template", dict(TemplateBody=BODY)),
            ("create_stack", dict(create, StackName="denied-" + label)),
            ("describe_stacks", dict(StackName=stack_id)),
            ("describe_stack_events", dict(StackName=stack_id)),
            ("get_template", dict(StackName=stack_id)),
            ("delete_stack", dict(StackName=stack_id)),
        ]:
            refused("AccessDenied", lambda: getattr(denied, method)(**args), 403)
        return stack_id, read(sdk, label, stack_id)


def cleanup(team, label, stack_id, before):
    with client(team) as sdk:
        assert read(sdk, label, stack_id) == before
        sdk.delete_stack(StackName=stack_id)
        assert not sdk.describe_stacks()["Stacks"]
        events = sdk.describe_stack_events(StackName=stack_id)["StackEvents"]
        assert len({e["EventId"] for e in events}) == 8
        assert events[4:] == before[1]
        assert [(e["LogicalResourceId"], e["ResourceStatus"]) for e in events[:4]] == [
            ("parity-" + label, "DELETE_COMPLETE"), ("Setting", "DELETE_COMPLETE"),
            ("Setting", "DELETE_IN_PROGRESS"), ("parity-" + label, "DELETE_IN_PROGRESS")]
    team.control("DELETE", POLICY)


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    saved = []
    for team, label in [(Team(a), "blue"), (Team(b), "green")]:
        team.start()
        try:
            saved.append((team, label, *prepare(team, label)))
        finally:
            team.stop()
    for team, label, stack_id, before in saved:
        team.start()
        try:
            cleanup(team, label, stack_id, before)
        finally:
            team.stop()
Path(sys.argv[1]).write_text(json.dumps(labels))
