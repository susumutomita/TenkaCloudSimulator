// Runs only in the disposable, network-isolated job. The SDK's signing
// material is generated here and has no authority outside the container.
const { randomBytes } = require("node:crypto");
const fs = require("node:fs");
const http = require("node:http");
const { spawn } = require("node:child_process");

const local = JSON.stringify({
  AccessKeyId: "TCSIMWORKER",
  SecretAccessKey: randomBytes(32).toString("hex"),
  Token: randomBytes(16).toString("hex"),
  Expiration: new Date(Date.now() + 3600000).toISOString(),
});

function read(n) {
  const data = Buffer.alloc(n);
  for (let offset = 0; offset < n;) {
    const size = fs.readSync(0, data, offset, n - offset);
    if (!size) process.exit(125);
    offset += size;
  }
  return data;
}

// The job never inherits the frame pipes. All bounds and permissions are
// independently enforced by the launcher and simulator.
let remaining = 8;
const api = http.createServer(async (req, res) => {
  if (req.method === "GET" && req.url === "/role") {
    res.writeHead(200, { "Content-Type": "application/json" });
    return res.end(local);
  }
  const scope = /Credential=[^/\s]+\/\d{8}\/([a-z0-9-]{1,32})\/(dynamodb|ssm)\/aws4_request/.exec(req.headers.authorization || "");
  const target = req.headers["x-amz-target"];
  const ssm = target === "AmazonSSM.GetParameter";
  res.setHeader("Content-Type", ssm ? "application/x-amz-json-1.1" : "application/x-amz-json-1.0");
  if (!scope || req.method !== "POST" || req.url !== "/" || remaining <= 0 ||
      !(ssm && scope[2] === "ssm" || scope[2] === "dynamodb" &&
        (target === "DynamoDB_20120810.GetItem" || target === "DynamoDB_20120810.PutItem"))) {
    res.writeHead(403);
    return res.end('{"__type":"AccessDeniedException","message":"Local build operation unavailable."}');
  }
  remaining--;
  try {
    let input = Buffer.from(scope[1] + "\n" + target + "\n");
    for await (const data of req) {
      if (input.length + data.length > 16384) {
        res.writeHead(400);
        return res.end('{"__type":"ValidationException","message":"Request too large."}');
      }
      input = Buffer.concat([input, data]);
    }
    const frame = Buffer.alloc(4 + input.length);
    frame.writeUInt32BE(input.length);
    input.copy(frame, 4);
    for (let offset = 0; offset < frame.length;) {
      offset += fs.writeSync(1, frame, offset, frame.length - offset);
    }
    const header = read(6);
    const n = header.readUInt32BE(2);
    if (n > 524288) process.exit(125);
    res.writeHead(header.readUInt16BE(0));
    res.end(read(n));
  } catch {
    process.exit(125);
  }
});
api.listen(0, "127.0.0.1", () => {
  const endpoint = "http://127.0.0.1:" + api.address().port;
  const build = spawn("/bin/sh", ["-e", "/job/build.sh"], {
    stdio: "ignore",
    env: {
      ...process.env,
      AWS_CONTAINER_CREDENTIALS_FULL_URI: endpoint + "/role",
      AWS_ENDPOINT_URL: endpoint,
      AWS_ENDPOINT_URL_DYNAMODB: endpoint,
      AWS_ENDPOINT_URL_SSM: endpoint,
    },
  });
  build.on("error", () => process.exit(125));
  build.on("exit", code => process.exit(code ?? 125));
});
