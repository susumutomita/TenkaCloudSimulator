// Bundle with the AWS SDK for JavaScript v3 and run only inside the test worker.
import assert from "node:assert/strict";
import { networkInterfaces } from "node:os";
import { DynamoDBClient, GetItemCommand, PutItemCommand } from "@aws-sdk/client-dynamodb";
import { SSMClient, GetParameterCommand } from "@aws-sdk/client-ssm";

async function main() {
  const { TEST_TABLE: TableName, EXPECT_READ } = process.env;
  assert.deepEqual(Object.keys(networkInterfaces()).filter(n => n !== "lo"), []);
  assert.equal(process.env.AWS_SECRET_ACCESS_KEY, undefined);
  assert.match(process.env.AWS_ENDPOINT_URL_DYNAMODB, /^http:\/\/127\.0\.0\.1:\d+$/);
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
