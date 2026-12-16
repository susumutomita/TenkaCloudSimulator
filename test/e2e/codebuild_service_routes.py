"""Offline, opt-in AWS CLI test against a disposable local AWS Emulator.

Run from the repository root after make build. Supply the emulator's absolute
port directory. The simulator starts with ephemeral state and a test-only key.
"""

import argparse
import contextlib
import io
import json
import os
from pathlib import Path
import re
import runpy
import secrets
import subprocess
import sys
import tempfile
import time
from unittest.mock import patch
import zipfile


NODE_SPEC = """version: 0.2
phases:
  install:
    runtime-versions:
      nodejs: 24
  build:
    commands:
      - test -d "$CODEBUILD_SRC_DIR/empty"
      - cd "$CODEBUILD_SRC_DIR/dist"
      - test -s bundle.js || exit 3
      - export INPUT_PATH="$CODEBUILD_SRC_DIR/dist/file"
      - node bundle.js
"""
INSTALL_SPEC = NODE_SPEC.replace("  build:\n    commands:\n", """    commands:
      - export TEST_INSTALL_STATUS=installed
  build:
    commands:
      - test "$TEST_INSTALL_STATUS" = installed
""")

NODE_SCRIPT = """
const fs = require('node:fs'), os = require('node:os');
const e = process.env;
if (!process.versions.node.startsWith('24.') || process.getuid() !== 1000 ||
    fs.statSync(e.INPUT_PATH).size !== 10 * 1024 * 1024 ||
    Object.keys(os.networkInterfaces()).some(name => name !== 'lo') ||
    e.AWS_SECRET_ACCESS_KEY || e.AWS_ACCESS_KEY_ID || e.AWS_SESSION_TOKEN ||
    e.DOCKER_HOST || e.HOME !== '/job' || !e.CODEBUILD_BUILD_ARN ||
    e.LABEL !== "it's $HOME" || e.AWS_REGION !== 'us-east-1' ||
    e.AWS_DEFAULT_REGION !== 'us-east-1' || e.AWS_ACCOUNT_ID !== '012345678901') process.exit(31);
fs.writeFileSync('result', e.CODEBUILD_BUILD_ID);
process.exit(Number(e.EXIT_CODE));
"""


def check_worker_image():
    worker = runpy.run_path("tools/codebuild-node/launch.py")
    choose = worker["worker_image"]
    assert choose(["simulator"]) == worker["IMAGE"]
    image = "sha256:" + "a" * 64
    selector = "--codebuild-node-image="
    args = ["simulator", selector + image, "--codebuild-nested"]
    assert choose(args) == image and args == ["simulator", "--codebuild-nested"]
    for values in [["node:latest"], [image[:-1]], [image, image]]:
        try:
            choose(["simulator", *(selector + v for v in values)])
        except SystemExit:
            continue
        raise AssertionError("untrusted worker image selector")


def check_cleanup_failure():
    # Keep the simulator available even when both the job and cleanup time out.
    worker = runpy.run_path("tools/codebuild-node/launch.py")
    for cleanup in [subprocess.TimeoutExpired("rm", 3), OSError("unavailable")]:
        outcomes = [subprocess.TimeoutExpired("run", 10), cleanup, subprocess.CompletedProcess([], 0)]
        with patch("subprocess.run", side_effect=outcomes) as invoke:
            with contextlib.redirect_stderr(io.StringIO()) as warning:
                assert worker["execute"](["docker"], {}, b"archive") == worker["UNAVAILABLE"]
            assert "cleanup was not confirmed" in warning.getvalue()
            start, remove = invoke.call_args_list
            args = start.args[0]
            assert "--no-healthcheck" in args and "--read-only" in args
            assert args[args.index("--pull") + 1] == "never"
            assert args[args.index("--network") + 1] == "none"
            assert remove.args[0] == ["docker", "rm", "-f", args[args.index("--name") + 1]]
            assert worker["execute"](["docker"], {}, b"next") == 0


def check_stack(aws, cleanup, bucket, key, node_worker):
    # CloudFormation provisions the role and project in its own backend.
    name = "stack-" + secrets.token_hex(8)
    trust = {"Version": "2012-10-17", "Statement": [{
        "Effect": "Allow", "Principal": {"Service": "codebuild.amazonaws.com"}, "Action": "sts:AssumeRole",
    }]}
    resource = f"arn:aws:s3:::{bucket}/{key}"
    policy = {"Version": "2012-10-17", "Statement": [{
        "Effect": "Allow", "Action": "s3:GetObject", "Resource": resource,
    }]}
    template = {"Resources": {
        "Role": {"Type": "AWS::IAM::Role", "Properties": {
            "AssumeRolePolicyDocument": trust, "RoleName": name,
        }},
        "Read": {"Type": "AWS::IAM::ManagedPolicy", "Properties": {
            "Roles": [{"Ref": "Role"}], "PolicyDocument": policy,
        }},
        "Project": {"Type": "AWS::CodeBuild::Project", "Properties": {
            "Name": name, "ServiceRole": {"Fn::GetAtt": ["Role", "Arn"]},
            "Source": {"Type": "S3", "Location": f"{bucket}/{key}"},
            "Environment": {"Type": "LINUX_CONTAINER", "ComputeType": "BUILD_GENERAL1_SMALL",
                            "Image": "aws/codebuild/standard:7.0"},
            "Artifacts": {"Type": "NO_ARTIFACTS"},
            "LogsConfig": {"CloudWatchLogs": {"Status": "DISABLED"}},
        }},
    }}
    aws("cloudformation", "create-stack", stack_name=name, template_body=template,
        capabilities="CAPABILITY_NAMED_IAM")
    cleanup.callback(aws, "cloudformation", "delete-stack", stack_name=name)
    for _ in range(30):
        stack = aws("cloudformation", "describe-stacks", stack_name=name)["Stacks"][0]
        if stack["StackStatus"] != "CREATE_IN_PROGRESS":
            break
        time.sleep(0.5)
    assert stack["StackStatus"] == "CREATE_COMPLETE"
    assert aws("codebuild", "batch-get-projects", names=[name])["projects"][0]["name"] == name
    assert name in aws("codebuild", "list-projects")["projects"]
    assert not aws("codebuild", "list-builds-for-project", project_name=name).get("ids")

    def run_build(**overrides):
        start = aws("codebuild", "start-build", project_name=name, **overrides)["build"]
        result = aws("codebuild", "batch-get-builds", ids=[start["id"]])["builds"][0]
        assert result["id"] in aws("codebuild", "list-builds-for-project", project_name=name)["ids"]
        return result["buildStatus"], {p["phaseType"]: p.get("phaseStatus") for p in result["phases"]}

    options = {}
    if node_worker:
        options["buildspec_override"] = NODE_SPEC.replace("node bundle.js", "node --check bundle.js")
    status, phases = run_build(**options)
    assert status == phases["BUILD"] == "SUCCEEDED", phases
    if not node_worker:
        status, phases = run_build(buildspec_override=NODE_SPEC)
        assert phases["DOWNLOAD_SOURCE"] == "SUCCEEDED", phases
        assert status == phases["INSTALL"] == "FAILED" and "BUILD" not in phases, phases
        print("Standalone build and missing runtime rejection: passed")
    policy["Statement"][0]["Effect"] = "Deny"
    aws("iam", "put-role-policy", role_name=name, policy_name="deny", policy_document=policy)
    try:
        status, phases = run_build(**options)
        assert status == phases["DOWNLOAD_SOURCE"] == "FAILED" and "BUILD" not in phases, phases
    finally:
        aws("iam", "delete-role-policy", role_name=name, policy_name="deny")
    print("CloudFormation project, managed permission, execution, history and explicit denial: passed")


def run(emulator_dir: Path, node_worker: bool, read_bundle=None, delegated=False, node_image=None,
        report_only=False, *, logs_owner, sdk_profile=False):
    with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as cleanup:
        token = secrets.token_hex(32)
        token_path = Path(tmp, "local-operator")
        token_path.touch(mode=0o600)
        token_path.write_text(token)
        env = {"PATH": os.environ["PATH"], "HOME": tmp}
        launcher = []
        server_env = env.copy()
        if node_worker:
            check_worker_image()
            check_cleanup_failure()
            launcher = [sys.executable, "tools/codebuild-node/launch.py"]
            server_env["DOCKER_HOST"] = os.environ["DOCKER_HOST"]
        actions = []
        if report_only:
            actions = ["s3:PutObject"]
        elif read_bundle:
            actions = ["dynamodb:GetItem", "ssm:GetParameter"]
            if delegated:
                actions.extend(["dynamodb:PutItem", "s3:GetObject", "s3:PutObject",
                                "codebuild:StartBuild", "codebuild:BatchGetBuilds"])
        sdk = Path(tmp, "sdk")
        simulator = subprocess.Popen(
            [*launcher, "dist/tenkacloud-simulator", "--listen", "127.0.0.1:0",
             "--state", ":memory:", "--token-file", str(token_path),
             "--aws-emulator-dir", str(emulator_dir),
             *(["--aws-sdk-dir", str(sdk)] if sdk_profile else []),
             *([f"--codebuild-node-image={node_image}"] if node_image else []),
             *(["--codebuild-history-env", "EXIT_CODE"] if node_worker and not report_only else []),
             *[f"--codebuild-allow-action={action}" for action in actions],
             *(["--codebuild-nested"] if "codebuild:StartBuild" in actions else []),
             *(["--aws-route", "ssm=tenka", "--ssm-key-file", str(Path(tmp, "parameters.key"))]
               if "ssm:GetParameter" in actions else []),
             "--aws-route", "s3=aws-emulator" if report_only else "*=aws-emulator", "--aws-route", "codebuild=tenka",
             *(["--aws-route", "codebuild.projects=aws-emulator"] if delegated else []),
             "--aws-route", "iam=aws-emulator" if delegated else "iam=tenka",
             "--aws-route", f"logs={logs_owner}"],
            env=server_env, text=True, stdout=subprocess.PIPE,
        )
        cleanup.enter_context(simulator)
        cleanup.callback(simulator.terminate)
        for line in simulator.stdout:
            m = re.fullmatch(r"AWS simulation endpoint (https?://127\.0\.0\.1:\d+)", line.strip())
            if m:
                break
        else:
            raise RuntimeError("No local simulator listener")
        endpoint = m.group(1)
        env.update(AWS_EC2_METADATA_DISABLED="true", AWS_REGION="us-east-1",
                   AWS_MAX_ATTEMPTS="1", AWS_PAGER="")
        if sdk_profile:
            assert endpoint.startswith("https://") and (sdk / "endpoint").read_text().strip() == endpoint
            env.update(AWS_CONFIG_FILE=str(sdk / "config"), AWS_CA_BUNDLE=str(sdk / "ca.pem"),
                       AWS_SHARED_CREDENTIALS_FILE=str(sdk / "emulator_credentials"))
        else:
            assert endpoint.startswith("http://")
            env.update(AWS_ACCESS_KEY_ID="TCSIMOPERATOR", AWS_SECRET_ACCESS_KEY=token)

        def aws(service, operation, *, expected_error=None, **args):
            cmd = ["aws", "--endpoint-url", endpoint, "--output", "json", service, operation]
            for name, value in args.items():
                cmd += ["--" + name.replace("_", "-"), value if isinstance(value, str) else json.dumps(value)]
            result = subprocess.run(cmd, env=env, stdout=subprocess.PIPE, text=True,
                                    stderr=subprocess.PIPE if expected_error else None,
                                    check=not expected_error, timeout=30)
            if expected_error:
                assert result.returncode != 0 and expected_error in result.stderr
                return
            return json.loads(result.stdout or "{}")

        bucket = "route-test-" + secrets.token_hex(8)
        key = "input.zip"
        archive = Path(tmp, key)
        with zipfile.ZipFile(archive, "w", compression=zipfile.ZIP_STORED) as z:
            if node_worker:
                z.writestr("empty/", b"")
                z.writestr("dist/bundle.js", NODE_SCRIPT)
                if read_bundle:
                    z.write(read_bundle, "dist/read.cjs")
            # A valid 10 MiB nested source ZIP, including its
            # local file header, central directory and end record.
            payload = io.BytesIO()
            with zipfile.ZipFile(payload, "w", compression=zipfile.ZIP_STORED) as source:
                filename = "source.bin"
                source.writestr(zipfile.ZipInfo(filename), bytes((10 << 20) - 98 - 2 * len(filename)))
            assert payload.tell() == 10 << 20
            z.writestr("dist/file", payload.getvalue())
            z.writestr("buildspec.yml", "version: 0.2\nphases:\n  build:\n    commands:\n      - test -s dist/file\n")
        assert archive.stat().st_size > 10 << 20
        aws("s3api", "create-bucket", bucket=bucket)
        cleanup.callback(aws, "s3api", "delete-bucket", bucket=bucket)
        aws("s3api", "put-object", bucket=bucket, key=key, body=str(archive))
        cleanup.callback(aws, "s3api", "delete-object", bucket=bucket, key=key)

        if delegated:
            check_stack(aws, cleanup, bucket, key, node_worker)

        trust = {"Version": "2012-10-17", "Statement": [{
            "Effect": "Allow", "Action": "sts:AssumeRole",
            "Principal": {"Service": "codebuild.amazonaws.com"},
        }]}
        role = aws("iam", "create-role", role_name="read-input", assume_role_policy_document=trust)["Role"]
        if delegated:
            cleanup.callback(aws, "iam", "delete-role", role_name=role["RoleName"])
        policy = {"Version": "2012-10-17", "Statement": [{
            "Effect": "Allow", "Action": "s3:GetObject", "Resource": f"arn:aws:s3:::{bucket}/{key}",
        }]}
        aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
        role_policy = cleanup.enter_context(contextlib.ExitStack())
        role_policy.callback(aws, "iam", "delete-role-policy", role_name=role["RoleName"], policy_name="read")
        aws("codebuild", "create-project", name="zip-project", service_role=role["Arn"],
            artifacts={"type": "NO_ARTIFACTS"}, source={"type": "S3", "location": f"{bucket}/{key}"},
            environment={"type": "LINUX_CONTAINER", "computeType": "BUILD_GENERAL1_SMALL",
                         "image": "aws/codebuild/standard:7.0",
                         "environmentVariables": [{"name": "EXIT_CODE", "value": "31"},
                                                  {"name": "AWS_REGION", "value": "us-east-1"},
                                                  {"name": "AWS_ACCOUNT_ID", "value": "000000000000"}]},
            logs_config={"cloudWatchLogs": {"status": "DISABLED"}})

        if delegated:
            cleanup.callback(aws, "codebuild", "delete-project", name="zip-project")

        def build(**args):
            started = aws("codebuild", "start-build", project_name="zip-project", **args)["build"]
            result = aws("codebuild", "batch-get-builds", ids=[started["id"]])["builds"][0]
            assert result["buildComplete"]
            return {p["phaseType"]: p.get("phaseStatus") for p in result["phases"]}

        if report_only:
            # The worker has only PutObject, even though the project role
            # can read the source. No nested job, table, parameter or log.
            report = f"reports/{secrets.token_hex(6)}.csv"
            policy["Statement"].append({"Effect": "Allow", "Action": "s3:PutObject",
                                        "Resource": f"arn:aws:s3:::{bucket}/{report}"})
            aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
            cleanup.callback(aws, "s3api", "delete-object", bucket=bucket, key=report)
            spec = NODE_SPEC.replace("node bundle.js", "node read.cjs")
            phases = build(buildspec_override=spec, environment_variables_override=[
                {"name": "REPORT_BUCKET", "value": bucket}, {"name": "REPORT_KEY", "value": report}])
            assert phases["BUILD"] == "SUCCEEDED", phases
            csv = Path(tmp, "report.csv")
            subprocess.run(["aws", "--endpoint-url", endpoint, "s3api", "get-object", "--bucket", bucket,
                            "--key", report, str(csv)], env=env, check=True, stdout=subprocess.DEVNULL, timeout=10)
            assert csv.read_bytes() == b"name,count\nsample,42\n"
            print("Standalone CSV export with a write-only SDK action and no other worker services: passed")
            return

        success = build()
        assert success["DOWNLOAD_SOURCE"] == success["BUILD"] == "SUCCEEDED"
        failed = build(buildspec_override="version: 0.2\nphases:\n  build:\n    commands:\n      - exit 7\n")
        assert failed["DOWNLOAD_SOURCE"] == "SUCCEEDED" and failed["BUILD"] == "FAILED"
        if node_worker:
            def node_variables(code):
                return [{"name": "EXIT_CODE", "value": str(code)},
                        {"name": "AWS_ACCOUNT_ID", "value": "012345678901"},
                        {"name": "LABEL", "value": "it's $HOME", "type": "PLAINTEXT"}]

            for code in (0, 7):
                args = dict(project_name="zip-project", buildspec_override=NODE_SPEC,
                            environment_variables_override=node_variables(code),
                            idempotency_token=secrets.token_hex(16))
                started = aws("codebuild", "start-build", **args)["build"]
                assert aws("codebuild", "start-build", **args)["build"]["id"] == started["id"]
                result = aws("codebuild", "batch-get-builds", ids=[started["id"]])["builds"][0]
                fields = result["environment"]["environmentVariables"]
                assert [f["value"] for f in fields if f["name"] == "EXIT_CODE"] == [str(code)]
                assert not any(f["name"] == "LABEL" for f in fields)
                phases = {p["phaseType"]: p for p in result["phases"]}
                assert phases["DOWNLOAD_SOURCE"]["phaseStatus"] == "SUCCEEDED"
                status = "FAILED" if code else "SUCCEEDED"
                assert result["buildStatus"] == phases["BUILD"]["phaseStatus"] == status, phases["BUILD"]
                if code:
                    assert "exit status 7" in phases["BUILD"]["contexts"][0]["message"]
            timed = aws("codebuild", "start-build", project_name="zip-project",
                        buildspec_override=NODE_SPEC.replace("node bundle.js", "sleep 30"))["build"]
            history = aws("codebuild", "batch-get-builds", ids=[timed["id"]])["builds"][0]
            phase = next(p for p in history["phases"] if p["phaseType"] == "BUILD")
            assert history["buildStatus"] == phase["phaseStatus"] == "FAILED"
            assert phase["contexts"][0]["statusCode"] == "CLIENT_ERROR"
            print("Isolated Node 24, 10 MiB input, exits 0 and 7, replay and timeout: passed")
            # A project created from a stack can omit logsConfig and carry
            # the secure TLS default explicitly in its S3 source.
            log_project = "worker-logs"
            aws("codebuild", "create-project", name=log_project, service_role=role["Arn"],
                artifacts={"type": "NO_ARTIFACTS"},
                source={"type": "S3", "location": f"{bucket}/{key}", "insecureSsl": False},
                environment={"type": "LINUX_CONTAINER", "computeType": "BUILD_GENERAL1_SMALL",
                             "image": "aws/codebuild/standard:7.0"})
            if delegated:
                cleanup.callback(aws, "codebuild", "delete-project", name=log_project)
            request = dict(project_name=log_project, buildspec_override=NODE_SPEC,
                           environment_variables_override=node_variables(0))
            aws("codebuild", "start-build", expected_error="cannot deliver the default build log", **request)
            assert not aws("codebuild", "list-builds-for-project", project_name=log_project).get("ids")
            prefix = f"/aws/codebuild/{log_project}"
            group = f"arn:aws:logs:us-east-1:000000000000:log-group:{prefix}"
            policy["Statement"].append({
                "Effect": "Allow", "Resource": [group, group + ":*"],
                "Action": ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"],
            })
            aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
            for code, expected in [(0, "SUCCEEDED"), (7, "FAILED")]:
                request["idempotency_token"] = secrets.token_hex(16)
                request["environment_variables_override"] = node_variables(code)
                logged = aws("codebuild", "start-build", **request)["build"]
                assert logged["buildStatus"] == expected
                assert aws("codebuild", "start-build", **request)["build"]["id"] == logged["id"]
                logs = logged["logs"]
                assert logs["groupName"] == prefix and logs["streamName"] == logged["id"].split(":")[1]
                events = aws("logs", "get-log-events", log_group_name=prefix, log_stream_name=logs["streamName"])
                assert [e["message"] for e in events["events"]] == ["Build IN_PROGRESS", f"Build {expected}"]
            print(f"Lifecycle logs ({logs_owner}), denied IAM, exit status and replay: passed")
            for install_code in (0, 9):
                spec = INSTALL_SPEC
                if install_code:
                    spec = spec.replace("export TEST_INSTALL_STATUS=installed", "exit 9")
                actual = aws("codebuild", "start-build", project_name=log_project, buildspec_override=spec,
                             environment_variables_override=node_variables(0))["build"]
                by_phase = {p["phaseType"]: p for p in actual["phases"]}
                if install_code:
                    assert actual["buildStatus"] == "FAILED" and "BUILD" not in by_phase, by_phase
                    assert by_phase["INSTALL"]["phaseStatus"] == "FAILED"
                    assert "exit status 9" in by_phase["INSTALL"]["contexts"][0]["message"]
                else:
                    assert actual["buildStatus"] == "SUCCEEDED", by_phase
                    assert by_phase["INSTALL"]["phaseStatus"] == by_phase["BUILD"]["phaseStatus"] == "SUCCEEDED"
            print("Real install commands, shared shell and failure before BUILD: passed")
            if read_bundle:
                table = "sdk-read-" + secrets.token_hex(8)
                aws("dynamodb", "create-table", table_name=table, billing_mode="PAY_PER_REQUEST",
                    attribute_definitions=[{"AttributeName": "id", "AttributeType": "S"}],
                    key_schema=[{"AttributeName": "id", "KeyType": "HASH"}])
                cleanup.callback(aws, "dynamodb", "delete-table", table_name=table)
                subprocess.run(["aws", "--endpoint-url", endpoint, "dynamodb", "wait", "table-exists",
                                "--table-name", table], env=env, check=True, timeout=60)
                aws("dynamodb", "put-item", table_name=table, item={"id": {"S": "one"}, "body": {"S": "read-only"}})

                aws("ssm", "put-parameter", name=f"/worker/{table}", value="test-value", type="SecureString")

                def test_sdk(mode, value=table):
                    # Exercise both directions of phase isolation in the two runs.
                    parent_spec = INSTALL_SPEC if node_image and mode in ("parent", "cli-parent") else NODE_SPEC
                    result = aws("codebuild", "start-build", project_name=log_project,
                                 buildspec_override=parent_spec.replace("node bundle.js", "node read.cjs"),
                                 environment_variables_override=[
                                     {"name": "TEST_TABLE", "value": value},
                                     {"name": "EXPECT_READ", "value": mode},
                                 ])["build"]
                    assert result["buildStatus"] == "SUCCEEDED", result["phases"]

                test_sdk("no")
                policy["Statement"].append({"Effect": "Allow", "Action": "dynamodb:GetItem",
                                            "Resource": f"arn:aws:dynamodb:us-east-1:000000000000:table/{table}"})
                policy["Statement"].append({"Effect": "Allow", "Action": "ssm:GetParameter",
                                            "Resource": f"arn:aws:ssm:us-east-1:000000000000:parameter/worker/{table}"})
                aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
                test_sdk("yes")
                policy["Statement"].append({"Effect": "Allow", "Action": "dynamodb:PutItem",
                                            "Resource": f"arn:aws:dynamodb:us-east-1:000000000000:table/{table}"})
                aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
                test_sdk("put" if delegated else "put-denied")
                policy["Statement"].pop()
                aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
                test_sdk("put-denied")
                print("Conditional PutItem" if delegated else "Write disabled", "and revoked grant: passed")
                del policy["Statement"][-2:]
                aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
                test_sdk("no")
                print("Worker SDK GetItem, SSM SecureString, missing item, denied resources, writes and revocation: passed")
                if delegated:
                    child = "worker-child"
                    child_role = aws("iam", "create-role", role_name="artifact-writer", assume_role_policy_document=trust)["Role"]
                    cleanup.callback(aws, "iam", "delete-role", role_name=child_role["RoleName"])
                    resource = f"arn:aws:s3:::{bucket}/artifacts/result.json"
                    upload = f"arn:aws:s3:::{bucket}/artifacts/input.zip"
                    project_arn = "arn:aws:codebuild:us-east-1:000000000000:project/"
                    child_policy = {"Version": "2012-10-17", "Statement": [
                        policy["Statement"][0],
                        {"Effect": "Allow", "Action": "s3:PutObject", "Resource": resource},
                        {"Effect": "Allow", "Action": "s3:GetObject", "Resource": upload},
                        {"Effect": "Allow", "Action": "codebuild:StartBuild", "Resource": project_arn + log_project},
                    ]}
                    aws("iam", "put-role-policy", role_name=child_role["RoleName"], policy_name="write", policy_document=child_policy)
                    cleanup.callback(aws, "iam", "delete-role-policy", role_name=child_role["RoleName"], policy_name="write")
                    child_spec = NODE_SPEC if node_image else INSTALL_SPEC
                    aws("codebuild", "create-project", name=child, service_role=child_role["Arn"],
                        artifacts={"type": "NO_ARTIFACTS"}, source={"type": "S3", "location": f"{bucket}/{key}",
                            "buildspec": child_spec.replace("node bundle.js", "node read.cjs")},
                        environment={"type": "LINUX_CONTAINER", "computeType": "BUILD_GENERAL1_SMALL",
                                     "image": "aws/codebuild/standard:7.0"},
                        logs_config={"cloudWatchLogs": {"status": "DISABLED"}})
                    cleanup.callback(aws, "codebuild", "delete-project", name=child)
                    cleanup.callback(aws, "s3api", "delete-object", bucket=bucket, key="artifacts/result.json")
                    cleanup.callback(aws, "s3api", "delete-object", bucket=bucket, key="artifacts/input.zip")
                    policy["Statement"].extend([
                        {"Effect": "Allow", "Action": ["codebuild:StartBuild", "codebuild:BatchGetBuilds"],
                         "Resource": project_arn + child},
                        {"Effect": "Allow", "Action": "s3:GetObject", "Resource": resource},
                        {"Effect": "Allow", "Action": "s3:PutObject", "Resource": upload},
                    ])
                    aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
                    test_sdk("parent", bucket)
                    if node_image:
                        # A failed CLI transfer must not reuse the earlier SDK artifacts.
                        for artifact_key in ("artifacts/result.json", "artifacts/input.zip"):
                            aws("s3api", "delete-object", bucket=bucket, key=artifact_key)
                        test_sdk("cli-parent", bucket)
                        print("Offline Git clone, CLI upload and download, unzip and repack: passed")
                    result = Path(tmp, "result.json")
                    subprocess.run(["aws", "--endpoint-url", endpoint, "s3api", "get-object", "--bucket", bucket,
                                    "--key", "artifacts/result.json", str(result)], env=env, check=True,
                                    stdout=subprocess.DEVNULL, timeout=10)
                    assert json.loads(result.read_text()) == {"result": "built", "number": 124 if node_image else 123}
                    del policy["Statement"][-3:]
                    aws("iam", "put-role-policy", role_name=role["RoleName"], policy_name="read", policy_document=policy)
                    test_sdk("revoked", bucket)
                    ids = aws("codebuild", "list-builds-for-project", project_name=child)["ids"]
                    assert len(ids) == (2 if node_image else 1)
                    builds = aws("codebuild", "batch-get-builds", ids=ids)["builds"]
                    assert len(builds) == len(ids) and all(b["buildStatus"] == "SUCCEEDED" for b in builds)
                    print("Nested StartBuild, BatchGetBuilds, 10 MiB S3 transfer, separate roles and revocation: passed")
        role_policy.close()
        denied = build(buildspec_override=NODE_SPEC) if node_worker else build()
        assert denied["DOWNLOAD_SOURCE"] == "FAILED" and "BUILD" not in denied
        assert len(aws("codebuild", "list-builds-for-project", project_name="zip-project")["ids"]) == (6 if node_worker else 3)
    print("One endpoint, S3 in AWS Emulator, CodeBuild execution in Tenka: passed")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("emulator_dir", type=Path)
    parser.add_argument("--node-worker", action="store_true")
    parser.add_argument("--node-image", help="local sha256 ID of a Node 24 worker with Git, curl, zip, unzip and AWS CLI v2")
    parser.add_argument("--read-bundle", type=Path)
    parser.add_argument("--delegated-projects", action="store_true")
    parser.add_argument("--sdk-profile", action="store_true", help="Run the same CLI workload on the generated HTTPS SDK profile")
    parser.add_argument("--report-only", action="store_true", help="Run a single independent, write-only CSV export")
    parser.add_argument("--logs-owner", choices=("tenka", "aws-emulator"), default="tenka")
    args = parser.parse_args()
    if args.report_only and (not args.read_bundle or args.delegated_projects):
        parser.error("--report-only requires --read-bundle and native projects")
    if args.read_bundle and not args.node_worker:
        parser.error("--read-bundle requires --node-worker")
    if args.node_image and not (args.delegated_projects and args.read_bundle):
        parser.error("--node-image requires --delegated-projects and --read-bundle")
    run(args.emulator_dir, args.node_worker, args.read_bundle, args.delegated_projects, args.node_image,
        args.report_only, logs_owner=args.logs_owner, sdk_profile=args.sdk_profile)
