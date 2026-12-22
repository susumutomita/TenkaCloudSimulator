// Stands in for a container image in the AWS Emulator, which cannot run one.
// Tenka runs the image and answers this function (docs/aws-service-routing.md).
"use strict";

require("/opt/nodejs/tenka-compat.cjs");

const ask = async (path, body) => {
  const request = {method: "POST", body: JSON.stringify(body)};
  const response = await fetch(`https://function-images.tenka.internal${path}`, request).catch(error => {
    throw new Error(error.cause?.message ?? error.message);
  });
  return response.json();
};

exports.handler = async (event, context) => {
  const {env} = process, id = context.awsRequestId;
  let answer = await ask("/invoke", {
    id, event: event ?? null, deadline: Date.now() + context.getRemainingTimeInMillis(), arn: context.invokedFunctionArn, trace: env._X_AMZN_TRACE_ID,
    client: context.clientContext, identity: context.identity, group: context.logGroupName, stream: context.logStreamName,
    credentials: {key: env.AWS_ACCESS_KEY_ID, secret: env.AWS_SECRET_ACCESS_KEY, token: env.AWS_SESSION_TOKEN},
  });
  while (answer.running) answer = await ask("/wait", {id});
  if (answer.log) process.stdout.write(answer.log);
  if (answer.expired) await new Promise(resolve => setTimeout(resolve, 900_000)); // Lambda reports the timeout.
  if (!answer.error) return answer.payload;
  const {type, message, trace} = answer.error, failure = new Error(message);
  failure.name = type;
  failure.stack = trace.join("\n");
  throw failure;
};
