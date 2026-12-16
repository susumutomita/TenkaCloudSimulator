// Bundle with the AWS SDK for JavaScript v3 and run only inside the test worker.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { networkInterfaces } from "node:os";
import { DynamoDBClient, GetItemCommand, PutItemCommand } from "@aws-sdk/client-dynamodb";
import { SSMClient, GetParameterCommand } from "@aws-sdk/client-ssm";
import { CodeBuildClient, StartBuildCommand, BatchGetBuildsCommand } from "@aws-sdk/client-codebuild";
import { S3Client, GetObjectCommand, PutObjectCommand } from "@aws-sdk/client-s3";

async function nested(mode, Bucket) {
  const cb = new CodeBuildClient({ maxAttempts: 1 });
  const s3 = new S3Client({ maxAttempts: 1 });
  const run = (projectName, opts = {}) => cb.send(new StartBuildCommand({ projectName, ...opts }));
  const fetchBuild = ids => cb.send(new BatchGetBuildsCommand({ ids }));
  const Key = "artifacts/result.json";
  const input = { Bucket, Key: "artifacts/input.zip" };
  const Body = JSON.stringify({ result: "built", number: 123 });
  const write = () => s3.send(new PutObjectCommand({ Bucket, Key, Body, ContentType: "application/json" }));
  const read = () => s3.send(new GetObjectCommand({ Bucket, Key }));
  const forbidden = { name: "AccessDeniedException" };
  try {
    if (mode === "child") {
      await assert.rejects(run("worker-logs"), forbidden);
      await assert.rejects(read(), { name: "AccessDenied" });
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
    await s3.send(new PutObjectCommand({ ...input, ContentType: "application/zip", Body: readFileSync(process.env.INPUT_PATH) }));
    const { build } = await run("worker-child", {
      environmentVariablesOverride: [{ name: "EXPECT_READ", value: "child" }, { name: "TEST_TABLE", value: Bucket }],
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
  assert.match(process.env.AWS_ENDPOINT_URL_DYNAMODB, /^http:\/\/127\.0\.0\.1:\d+$/);
  if (["parent", "child", "revoked"].includes(EXPECT_READ)) return nested(EXPECT_READ, TableName);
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
