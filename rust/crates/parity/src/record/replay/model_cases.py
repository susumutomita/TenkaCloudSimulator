"""Additional local e2e for tenka-parity. Only the SDK's bundled service-2
models supply wire names, protocol versions, required members and bounds."""
from copy import deepcopy
from http.client import HTTPConnection
from importlib.metadata import distributions, version
import json
import os
from pathlib import Path
import sys
import tempfile
from urllib.parse import urlencode
import xml.etree.ElementTree as ET

from botocore.auth import S3SigV4Auth, SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials
from botocore.loaders import Loader
from botocore.model import ServiceModel
from botocore.serialize import create_serializer

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team

BUCKET = "parity-model-fixture"
UNKNOWN = "ParityUnknownMember"
# Valid seeds. Mutate the serialized request so the SDK still validates the
# seed but can't discard an unknown member or coerce an invalid value.
SEEDS = {
    "ssm": ("GetParameter", "/parity/example"),
    "iam": ("GetInstanceProfile", "ExampleProfile"),
    "dynamodb": ("DescribeTable", "ExampleTable"),
    "acm": ("DescribeCertificate",
            "arn:aws:acm:us-east-1:000000000000:certificate/00000000-0000-0000-0000-000000000001"),
}


def serialized(model, operation, params):
    return create_serializer(model.protocol).serialize_to_request(params, operation)


def scalar_cases(model, service):
    name, seed = SEEDS[service]
    op = model.operation_model(name)
    shape = op.input_shape
    field, = shape.required_members
    member = shape.members[field]
    if member.type_name != "string" or UNKNOWN in shape.members:
        raise ValueError("expected a required string and a distinct unknown field")
    request = serialized(model, op, {field: seed})
    query = model.protocol == "query"
    valid = request["body"] if query else json.loads(request["body"])
    wire = member.serialization.get("name", field)
    if valid[wire] != seed:
        raise ValueError("unexpected serialized seed")
    missing = valid.copy()
    del missing[wire]
    for kind, body in [
        ("missing", missing),
        ("over_limit", {**valid, wire: "x" * (member.metadata["max"] + 1)}),
        ("unknown", {**valid, UNKNOWN: "extra"}),
        ("denied", valid),
    ]:
        yield kind, name, {**request, "body": body if query else json.dumps(body).encode()}
    if query:
        # Query strings have no type tag. Use a modeled integer instead.
        listing = model.operation_model("ListInstanceProfiles")
        limit = listing.input_shape.members["MaxItems"]
        if limit.type_name != "integer":
            raise ValueError("expected a modeled integer")
        request = serialized(model, listing, {"MaxItems": 1})
        request["body"][limit.serialization.get("name", "MaxItems")] = "not-an-integer"
        yield "wrong_type", listing.name, request
    else:
        yield "wrong_type", name, {**request, "body": json.dumps({**valid, wire: 1}).encode()}


def s3_cases(model):
    op = model.operation_model("PutPublicAccessBlock")
    shape = op.input_shape
    field = shape.serialization["payload"]
    config = shape.members[field]
    flag = "BlockPublicAcls"
    if (field not in shape.required_members or config.members[flag].type_name != "boolean"
            or UNKNOWN in config.members):
        raise ValueError("unexpected configuration model")
    request = serialized(model, op, {"Bucket": BUCKET, field: {flag: True}})
    yield "missing", op.name, {**request, "body": b""}
    uri = config.serialization["xmlNamespace"]["uri"]
    ET.register_namespace("", uri)
    root = ET.fromstring(request["body"])
    wrong = deepcopy(root)
    wire = config.members[flag].serialization.get("name", flag)
    wrong.find(f"{{{uri}}}{wire}").text = "not-a-boolean"
    yield "wrong_type", op.name, {**request, "body": ET.tostring(wrong)}
    ET.SubElement(root, f"{{{uri}}}{UNKNOWN}").text = "extra"
    yield "unknown", op.name, {**request, "body": ET.tostring(root)}
    yield "denied", op.name, request
    # No string length limit on this payload. Exercise a bounded query.
    listing = model.operation_model("ListBuckets")
    limit = listing.input_shape.members["MaxBuckets"]
    if limit.type_name != "integer":
        raise ValueError("expected a modeled integer")
    request = serialized(model, listing, {"MaxBuckets": 1})
    request["query_string"][limit.serialization["name"]] = limit.metadata["max"] + 1
    yield "over_limit", listing.name, request


def target_path(request):
    target = request["url_path"]
    if request["query_string"]:
        target += "?" + urlencode(request["query_string"])
    return target


def send(team, service, request, token):
    target = target_path(request)
    data = request["body"]
    if isinstance(data, dict):
        data = urlencode(data).encode()
    req = AWSRequest(method=request["method"], url=team.endpoint + target, data=data,
                     headers={**request["headers"], "X-Simulator-Token": token})
    signer = S3SigV4Auth if service == "s3" else SigV4Auth
    signer(Credentials("TCSIMPARITY", "dummy-local-only"), service, "us-east-1").add_auth(req)
    conn = HTTPConnection("127.0.0.1", team.port, timeout=10)
    try:
        conn.request(req.method, target, body=data, headers=dict(req.headers))
        response = conn.getresponse()
        response.read()
        return response.status
    finally:
        conn.close()


def main(out, services):
    # The shared Team helper uses urllib for the local control API.
    os.environ["no_proxy"] = os.environ["NO_PROXY"] = "127.0.0.1"
    loader = Loader(extra_search_paths=[Loader.BUILTIN_DATA_PATH], include_default_search_paths=False)
    models = {s: ServiceModel(loader.load_service_model(s, "service-2"), s) for s in services}
    cases = {}
    for service, model in models.items():
        for kind, name, request in (s3_cases(model) if service == "s3" else scalar_cases(model, service)):
            cases[service, kind] = (name, request)
    labels = []
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        for phase in (("missing", "over_limit"), ("wrong_type", "unknown", "denied")):
            team.start()
            try:
                if "missing" in phase and "s3" in models:
                    s3 = models["s3"]
                    create = serialized(s3, s3.operation_model("CreateBucket"), {"Bucket": BUCKET})
                    if send(team, "s3", create, team.token) != 200:
                        raise RuntimeError("could not prepare model bucket")
                if "denied" in phase:
                    team.control("PUT", "/_simulator/v1/iam/principals/parity-reader/policy",
                                 {"Version": "2012-10-17", "Statement": [
                                     {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
                    participant = team.control("POST", "/_simulator/v1/access",
                                               {"Principal": "parity-reader"})["AccessToken"]
                for service in services:
                    for kind in phase:
                        name, request = cases[service, kind]
                        token = participant if kind == "denied" else team.token
                        send(team, service, request, token)
                        labels.append([f"{service}:{name}", kind])
            finally:
                team.stop()
    Path(out).write_text(json.dumps(labels))


def lists(out, inventory):
    """Use the bundled model for read-only lists with no required arguments."""
    os.environ["no_proxy"] = os.environ["NO_PROXY"] = "127.0.0.1"
    loader = Loader(extra_search_paths=[Loader.BUILTIN_DATA_PATH], include_default_search_paths=False)
    versions = json.loads(Path("tools/awsmodels/versions.json").read_text())
    if version("botocore") != versions["pinned"]:
        raise ValueError("expected scripts/requirements-test.txt botocore version")
    loaders = {versions["pinned"]: loader}
    routes = []
    selected = {}
    setup = {}
    for service in sorted({op.split(":")[0] for op in inventory}):
        required = versions["newer"].get(service, versions["pinned"])
        if required not in loaders:
            # Only use the service definitions. Keep the existing Python SDK
            # and its dependencies isolated from the second distribution.
            root = os.environ.get("TENKA_NEWER_MODELS")
            if not root or not any(d.name == "botocore" and d.version == required
                                   for d in distributions(path=[root])):
                raise ValueError(f"{service} requires TENKA_NEWER_MODELS with botocore {required}")
            data = Path(root) / "botocore" / "data"
            loaders[required] = Loader(extra_search_paths=[str(data)], include_default_search_paths=False)
        model = ServiceModel(loaders[required].load_service_model(service, "service-2"), service)
        if model.protocol not in ("json", "rest-json"):
            continue
        for name in model.operation_names:
            key = f"{service}:{name}"
            if key not in inventory:
                continue
            op = model.operation_model(name)
            if op.input_shape and op.input_shape.required_members:
                continue
            # The simulator supports only the APPLICATION profile type
            # (internal/aws/catalog/services_ml.go, applicationProfiles).
            params = {"typeEquals": "APPLICATION"} if key == "bedrock:ListInferenceProfiles" else {}
            request = serialized(model, op, params)
            if request["method"] not in ("GET", "POST"):
                continue
            if key == "athena:ListQueryExecutions":
                # The default workgroup must exist before listing its history.
                create = serialized(model, model.operation_model("CreateWorkGroup"), {"Name": "primary"})
                setup[model.signing_name] = create
                routes.append([service, model.signing_name, "CreateWorkGroup", create["method"], target_path(create),
                               create["headers"]["X-Amz-Target"]])
            # Connect Health uses its modeled AccessDeniedException status
            # even for ListDomains, which has no per-operation error list.
            refusal = (model.shape_for("AccessDeniedException").metadata["error"]["httpStatusCode"]
                       if service == "connecthealth" else 403)
            selected[key] = (model.signing_name, request, refusal)
            routes.append([service, model.signing_name, name, request["method"], target_path(request),
                           request["headers"].get("X-Amz-Target", "")])
    if not selected:
        raise ValueError("no registered argument-free list fixtures for this unit")
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        for denied in (False, True):
            team.start()
            try:
                token = team.token
                if denied:
                    team.control("PUT", "/_simulator/v1/iam/principals/parity-reader/policy",
                                 {"Version": "2012-10-17", "Statement": [
                                     {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
                    token = team.control("POST", "/_simulator/v1/access",
                                         {"Principal": "parity-reader"})["AccessToken"]
                else:
                    for service, request in setup.items():
                        if send(team, service, request, token) != 200:
                            raise RuntimeError(f"could not prepare {service} list fixture")
                for key, (signing_name, request, refusal) in selected.items():
                    status = send(team, signing_name, request, token)
                    if status != (refusal if denied else 200):
                        raise RuntimeError(f"{key} returned {status}, denied={denied}")
            finally:
                team.stop()
    Path(out).write_text(json.dumps(routes))


if __name__ == "__main__":
    if sys.argv[2] == "--lists":
        lists(sys.argv[1], json.loads(sys.argv[3]))
    else:
        main(sys.argv[1], sys.argv[2:])
