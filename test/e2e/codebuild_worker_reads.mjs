// Bundle with the AWS SDK for JavaScript v3 and run only inside the test worker.
import assert from "node:assert/strict";
import { copyFileSync, readFileSync, writeFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { networkInterfaces } from "node:os";
import { DynamoDBClient, GetItemCommand, PutItemCommand } from "@aws-sdk/client-dynamodb";
import { SSMClient, GetParameterCommand } from "@aws-sdk/client-ssm";
import { CodeBuildClient, StartBuildCommand, BatchGetBuildsCommand } from "@aws-sdk/client-codebuild";
import { S3Client, GetObjectCommand, HeadObjectCommand, PutObjectCommand } from "@aws-sdk/client-s3";

function runTool(name, ...args) {
  return execFileSync(name, args, { stdio: ["ignore", "pipe", "ignore"], timeout: 3500 });
}

function uploadCheckout(uri) {
  // The repository exists only inside the disposable job.
  runTool("curl", "--version");
  runTool("git", "init", "-q", "/job/repo");
  copyFileSync(process.env.INPUT_PATH, "/job/repo/input.zip");
  runTool("git", "-C", "/job/repo", "add", "input.zip");
  runTool("git", "-C", "/job/repo", "-c", "user.name=Fixture", "-c",
    "user.email=build@example.invalid", "commit", "-qm", "test");
  runTool("git", "clone", "-q", "--depth=1", "file:///job/repo", "/job/checkout");
  runTool("aws", "s3", "cp", "/job/checkout/input.zip", uri, "--no-progress");
}

async function nested(mode, Bucket) {
  const cb = new CodeBuildClient({ maxAttempts: 1 });
  const s3 = new S3Client({ maxAttempts: 1 });
  const run = (projectName, opts = {}) => cb.send(new StartBuildCommand({ projectName, ...opts }));
  const fetchBuild = ids => cb.send(new BatchGetBuildsCommand({ ids }));
  const Key = "artifacts/result.json";
  const input = { Bucket, Key: "artifacts/input.zip" };
  const Body = JSON.stringify({ result: "built", number: mode.startsWith("cli-") ? 124 : 123 });
  const write = () => s3.send(new PutObjectCommand({ Bucket, Key, Body, ContentType: "application/json" }));
  const read = () => s3.send(new GetObjectCommand({ Bucket, Key }));
  const forbidden = { name: "AccessDeniedException" };
  try {
    const uri = "s3://" + Bucket + "/" + input.Key;
    if (mode === "child" || mode === "cli-child") {
      await assert.rejects(run("worker-logs"), forbidden);
      await assert.rejects(read(), { name: "AccessDenied" });
      const head = await s3.send(new HeadObjectCommand(input));
      assert.equal(head.ContentLength, 10 << 20);
      assert.equal(head.ContentType, "application/zip");
      await assert.rejects(s3.send(new HeadObjectCommand({ Bucket, Key })), e => e.$metadata?.httpStatusCode === 403);
      if (mode === "cli-child") {
        runTool("aws", "s3", "cp", uri, "received.zip", "--no-progress");
        assert.deepEqual(readFileSync("received.zip"), readFileSync(process.env.INPUT_PATH));
        runTool("unzip", "-q", "received.zip", "-d", "src");
        writeFileSync("result.json", Body);
        runTool("zip", "-q", "result.zip", "src/source.bin", "result.json");
        assert.equal(runTool("unzip", "-p", "result.zip", "result.json").toString(), Body);
        runTool("aws", "s3", "cp", "result.json", "s3://" + Bucket + "/" + Key, "--no-progress");
        return;
      }
      const source = await s3.send(new GetObjectCommand(input));
      assert.equal(source.ContentLength, 10 << 20);
      assert.deepEqual(Buffer.from(await source.Body.transformToByteArray()), readFileSync(process.env.INPUT_PATH));
      await write();
      return;
    }
    await assert.rejects(run("zip-project"), forbidden);
    await assert.rejects(run("worker-child", { buildspecOverride: "unavailable" }), forbidden);
    await assert.rejects(write(), { name: "AccessDenied" });
    if (mode === "revoked") {
      await assert.rejects(run("worker-child"), forbidden);
      return;
    }
    if (mode === "cli-parent") uploadCheckout(uri);
    else await s3.send(new PutObjectCommand({ ...input, ContentType: "application/zip", Body: readFileSync(process.env.INPUT_PATH) }));
    const { build } = await run("worker-child", {
      environmentVariablesOverride: [{ name: "EXPECT_READ", value: mode === "cli-parent" ? "cli-child" : "child" }, { name: "TEST_TABLE", value: Bucket }],
    });
    assert.match(build.id, /^worker-child:/);
    const { builds } = await fetchBuild([build.id]);
    assert.equal(builds[0].buildComplete, true);
    assert.equal(builds[0].buildStatus, "SUCCEEDED");
    await assert.rejects(fetchBuild([build.id, process.env.CODEBUILD_BUILD_ID]), forbidden);
    assert.equal(await (await read()).Body.transformToString(), Body);
  } finally {
    cb.destroy();
    s3.destroy();
  }
}

async function main() {
  const { TEST_TABLE: TableName, EXPECT_READ } = process.env;
  assert.deepEqual(Object.keys(networkInterfaces()).filter(n => n !== "lo"), []);
  assert.equal(process.env.AWS_SECRET_ACCESS_KEY, undefined);
  assert.match(process.env.AWS_ENDPOINT_URL, /^http:\/\/127\.0\.0\.1:\d+$/);
  if (process.env.REPORT_BUCKET) {
    const s3 = new S3Client({ maxAttempts: 1 });
    const Bucket = process.env.REPORT_BUCKET;
    try {
      await assert.rejects(s3.send(new GetObjectCommand({ Bucket, Key: "input.zip" })),
        e => e.$metadata?.httpStatusCode === 403);
      await s3.send(new PutObjectCommand({
        Bucket, Key: process.env.REPORT_KEY, ContentType: "text/csv; charset=utf-8",
        Body: "name,count\nsample,42\n",
      }));
    } finally {
      s3.destroy();
    }
    return;
  }
  if (["parent", "child", "revoked", "cli-parent", "cli-child"].includes(EXPECT_READ)) return nested(EXPECT_READ, TableName);
  const ddb = new DynamoDBClient({ maxAttempts: 1 });
  const ssm = new SSMClient({ maxAttempts: 1 });
  const parameter = (Name, WithDecryption = true) => ssm.send(new GetParameterCommand({ Name, WithDecryption }));
  const path = "/worker/" + TableName;
  const Key = { id: { S: "one" } };
  const read = (table, key = Key) => ddb.send(new GetItemCommand({ TableName: table, Key: key, ConsistentRead: true }));
  const denied = { name: "AccessDeniedException" };
  if (EXPECT_READ === "put" || EXPECT_READ === "put-denied") {
    const put = (table) => ddb.send(new PutItemCommand({
      TableName: table, Item: { ...Key, body: { S: "written" } },
      ConditionExpression: "#body = :before", ExpressionAttributeNames: { "#body": "body" },
      ExpressionAttributeValues: { ":before": { S: "read-only" } },
    }));
    await assert.rejects(put(TableName + "-other"), denied);
    if (EXPECT_READ === "put") {
      await put(TableName);
      await assert.rejects(put(TableName), { name: "ConditionalCheckFailedException" });
      assert.equal((await read(TableName)).Item.body.S, "written");
    } else {
      await assert.rejects(put(TableName), denied);
    }
  } else if (EXPECT_READ === "yes") {
    assert.notEqual((await parameter(path, false)).Parameter.Value, "test-value");
    assert.equal((await parameter(path)).Parameter.Value, "test-value");
    await assert.rejects(parameter(path + "-other"), denied);
    assert.equal((await read(TableName)).Item.body.S, "read-only");
    assert.equal((await read(TableName, { id: { S: "absent" } })).Item, undefined);
    await assert.rejects(read(TableName + "-other"), denied);
    await assert.rejects(ddb.send(new PutItemCommand({ TableName, Item: Key })), denied);
    assert.equal((await read(TableName)).Item.body.S, "read-only");
  } else {
    await assert.rejects(read(TableName), denied);
    await assert.rejects(parameter(path), denied);
  }
  ddb.destroy();
  ssm.destroy();
}

main().catch(() => process.exit(1));
