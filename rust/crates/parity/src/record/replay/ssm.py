"""S2-03 standalone SSM. No VM, interactive streams or command execution."""
from contextlib import closing
import json
from pathlib import Path
import sys
import tempfile
from botocore.config import Config

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused

POLICY = "/_simulator/v1/iam/principals/parity-denied/policy"
labels = []


def client(team, token=None):
    sdk = team.client("ssm", token, config=Config(proxies={}))
    pending = []

    def called(model, **kwargs):
        assert not pending
        pending.append(model.name)

    def sent(request, **kwargs):
        assert len(pending) == 1
        assert request.method == "POST" and request.url == team.endpoint + "/"
        assert request.headers["X-Amz-Target"] == ("AmazonSSM." + pending[0]).encode()
        pending.append("sent")

    def received(model, http_response, **kwargs):
        assert pending == [model.name, "sent"]
        labels.append(("ssm:" + model.name, http_response.status_code))
        pending.clear()

    sdk.meta.events.register("before-call.ssm", called)
    sdk.meta.events.register("before-send.ssm", sent)
    sdk.meta.events.register("after-call.ssm", received)
    return closing(sdk)


def content(label):
    # Definition only. This fixture never sends a command to a managed node.
    return json.dumps(dict(schemaVersion="2.2", mainSteps=[dict(
        name="example", action="aws:runShellScript", inputs=dict(runCommand=["# " + label]))]))


def prepare(team, label):
    team.control("PUT", POLICY, {"Version": "2012-10-17", "Statement": [
        {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
    token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-denied"})["AccessToken"]
    doc = "Parity-" + label
    root = "/parity/" + label
    first, second = root + "/a", root + "/b"
    create = dict(Name=doc, Content=content(label), DocumentType="Command", DocumentFormat="JSON")
    update = dict(Name=doc, DocumentVersion="1", Content=content(label + "-updated"))
    put = dict(Name=first, Type="String", Value=label, Description="standalone")
    with client(team) as sdk:
        assert sdk.put_parameter(**put)["Version"] == 1
        assert sdk.put_parameter(Name=second, Type="StringList", Value="a,b")["Version"] == 1
        assert sdk.create_document(**create)["DocumentDescription"]["DocumentVersion"] == "1"
        assert sdk.update_document(**update)["DocumentDescription"]["LatestVersion"] == "2"
    instance = "i-00000000000000000"
    session = dict(SessionId="parity-session")
    with client(team, token) as denied:
        for method, args in [
            ("put_parameter", dict(put, Overwrite=True, Value="denied")),
            ("get_parameter", dict(Name=first)), ("get_parameters", dict(Names=[first, second])),
            ("get_parameters_by_path", dict(Path=root)), ("describe_parameters", {}),
            ("delete_parameter", dict(Name=first)), ("delete_parameters", dict(Names=[first, second])),
            ("create_document", dict(create, Name=doc + "-denied")), ("get_document", dict(Name=doc)),
            ("describe_document", dict(Name=doc)), ("list_documents", {}),
            ("list_document_versions", dict(Name=doc)), ("delete_document", dict(Name=doc)),
            ("update_document", dict(update, DocumentVersion="2", Content=content("denied"))),
            ("start_session", dict(Target=instance)), ("resume_session", session),
            ("terminate_session", session), ("list_commands", {}),
            ("send_command", dict(DocumentName=doc, InstanceIds=[instance])),
            ("get_command_invocation", dict(InstanceId=instance, CommandId="00000000-0000-0000-0000-000000000000")),
            ("list_inventory_entries", dict(InstanceId=instance, TypeName="Custom:Parity")),
            ("put_inventory", dict(InstanceId=instance, Items=[dict(
                TypeName="Custom:Parity", SchemaVersion="1.0", CaptureTime="2026-01-01T00:00:00Z",
                Content=[dict(Label=label)])])),
        ]:
            refused("AccessDeniedException", lambda: getattr(denied, method)(**args), 403)
    read(team, label)


def read(team, label):
    doc = "Parity-" + label
    root = "/parity/" + label
    first, second = root + "/a", root + "/b"
    with client(team) as sdk:
        one = sdk.get_parameter(Name=first)["Parameter"]
        assert one["Value"] == label
        both = sdk.get_parameters(Names=[first, second])["Parameters"]
        assert both[0] == one and both[1]["Value"] == "a,b"
        assert sdk.get_parameters_by_path(Path=root)["Parameters"] == both
        assert [p["Name"] for p in sdk.describe_parameters()["Parameters"]] == [first, second]
        assert [d["Name"] for d in sdk.list_documents()["DocumentIdentifiers"]] == [doc]
        assert sdk.get_document(Name=doc)["Content"] == content(label)
        assert sdk.get_document(Name=doc, DocumentVersion="$LATEST")["Content"] == content(label + "-updated")
        assert sdk.describe_document(Name=doc)["Document"]["LatestVersion"] == "2"
        versions = sdk.list_document_versions(Name=doc)["DocumentVersions"]
        assert [(v["DocumentVersion"], v["IsDefaultVersion"]) for v in versions] == [("1", True), ("2", False)]


def cleanup(team, label):
    read(team, label)
    root = "/parity/" + label
    with client(team) as sdk:
        sdk.delete_parameter(Name=root + "/a")
        assert sdk.delete_parameters(Names=[root + "/b"])["DeletedParameters"] == [root + "/b"]
        sdk.delete_document(Name="Parity-" + label)
        assert not sdk.list_documents()["DocumentIdentifiers"]
        assert not sdk.describe_parameters()["Parameters"]
    team.control("DELETE", POLICY)


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    teams = [(Team(a), "blue"), (Team(b), "green")]
    for stage in (prepare, cleanup):
        for team, label in teams:
            team.start()
            try:
                stage(team, label)
            finally:
                team.stop()
Path(sys.argv[1]).write_text(json.dumps(labels))
