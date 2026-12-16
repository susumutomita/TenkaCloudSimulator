// Runs only in the disposable, network-isolated job. The SDK's signing
// material is generated here and has no authority outside the container.
const { randomBytes } = require("node:crypto");
const { crc32 } = require("node:zlib");
const fs = require("node:fs");
const maxObject = 16 << 20;

function checksum(data) {
  const result = Buffer.alloc(4);
  result.writeUInt32BE(crc32(data));
  return result.toString("base64");
}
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
  const scope = /^AWS4-HMAC-SHA256 Credential=[^/\s]{1,128}\/\d{8}\/([a-z0-9-]{1,32})\/(dynamodb|ssm|codebuild|s3)\/aws4_request,/.exec(req.headers.authorization || "");
  let target = req.headers["x-amz-target"];
  let prefix = "";
  const s3 = scope?.[2] === "s3";
  if (s3) {
    const action = { GET: "GetObject", HEAD: "HeadObject", PUT: "PutObject" }[req.method];
    const [path, query = "", ...extra] = req.url.split("?");
    const crc64 = req.headers["x-amz-checksum-crc64nvme"];
    const crc32Header = req.headers["x-amz-checksum-crc32"];
    const algorithm = req.headers["x-amz-sdk-checksum-algorithm"];
    if (!action || extra.length || query && query !== "x-id=" + action ||
        (crc64 || crc32Header || algorithm) && action !== "PutObject" ||
        crc64 && crc32Header || algorithm && algorithm !== (crc64 ? "CRC64NVME" : "CRC32") ||
        algorithm && !(crc32Header || crc64) ||
        !/^\/[a-z0-9.-]+\/[a-zA-Z0-9_./-]+$/.test(path) || req.headers.range ||
        req.headers["content-encoding"] || req.headers["if-match"] || req.headers["if-none-match"] ||
        Object.keys(req.headers).some(k => k.startsWith("x-amz-") &&
          !/^x-amz-(date|security-token|content-sha256|user-agent|checksum-mode|checksum-crc32|checksum-crc64nvme|sdk-checksum-algorithm)$/.test(k))) {
      res.writeHead(400);
      return res.end("<Error><Code>InvalidRequest</Code></Error>");
    }
    target = "S3." + action;
    prefix = path.slice(1) + "\n";
    if (action === "PutObject") {
      const mime = req.headers["content-type"] || "application/octet-stream";
      if (mime.includes("\t") || crc64 && !/^[A-Za-z0-9+/]{11}=$/.test(crc64)) {
        res.writeHead(400);
        return res.end("<Error><Code>InvalidRequest</Code></Error>");
      }
      prefix += mime + (crc64 ? "\t" + crc64 : "") + "\n";
    }
  }
  const codebuild = scope?.[2] === "codebuild" &&
    (target === "CodeBuild_20161006.StartBuild" || target === "CodeBuild_20161006.BatchGetBuilds");
  const ssm = target === "AmazonSSM.GetParameter";
  if (!s3) res.setHeader("Content-Type", ssm || codebuild ? "application/x-amz-json-1.1" : "application/x-amz-json-1.0");
  if (!scope || remaining <= 0 || !s3 && (req.method !== "POST" || req.url !== "/" ||
      !(codebuild || ssm && scope[2] === "ssm" || scope[2] === "dynamodb" &&
        (target === "DynamoDB_20120810.GetItem" || target === "DynamoDB_20120810.PutItem")))) {
    res.writeHead(403);
    return res.end('{"__type":"AccessDeniedException","message":"Local build operation unavailable."}');
  }
  remaining--;
  try {
    const start = Buffer.from(scope[1] + "\n" + target + "\n" + prefix);
    const chunks = [];
    let size = 0;
    for await (const data of req) {
      size += data.length;
      if (s3 ? size > maxObject : start.length + size > 16384) {
        res.writeHead(400);
        if (s3) return res.end("<Error><Code>EntityTooLarge</Code></Error>");
        return res.end('{"__type":"ValidationException","message":"Request too large."}');
      }
      chunks.push(data);
    }
    const frame = Buffer.concat([Buffer.alloc(4), start, ...chunks]);
    if (s3 && (start.length > 2048 ||
        req.headers["x-amz-checksum-crc32"] && req.headers["x-amz-checksum-crc32"] !== checksum(frame.subarray(4 + start.length)))) {
      res.writeHead(400);
      return res.end("<Error><Code>BadDigest</Code></Error>");
    }
    frame.writeUInt32BE((s3 ? 0x80000000 : 0) + frame.length - 4);
    for (let offset = 0; offset < frame.length;) {
      offset += fs.writeSync(1, frame, offset, frame.length - offset);
    }
    const header = read(6);
    const n = header.readUInt32BE(2);
    if (n > (s3 ? maxObject + 1 : 524288)) process.exit(125);
    const status = header.readUInt16BE(0);
    let body = read(n);
    if (s3 && status === 200) {
      if (body[0] !== 0) process.exit(125);
      body = body.subarray(1);
      if (req.method === "HEAD") {
        const metadata = JSON.parse(body.toString());
        for (const key of ["content-length", "last-modified", "etag", "content-type"]) {
          if (metadata[key] !== undefined) res.setHeader(key, metadata[key]);
        }
        body = undefined;
      } else if (req.method === "GET") {
        res.setHeader("content-length", body.length);
        if (req.headers["x-amz-checksum-mode"] === "ENABLED") res.setHeader("x-amz-checksum-crc32", checksum(body));
      }
    }
    res.writeHead(status);
    res.end(body);
  } catch {
    process.exit(125);
  }
});
function run(endpoint) {
  // Keep the CLI's transfer size in the single-operation range of the
  // local service. No host profile or credential file enters the job.
  if (endpoint) fs.writeFileSync("/job/cli-config",
    "[default]\ns3 =\n    addressing_style = path\n    multipart_threshold = 17MB\n    preferred_transfer_client = classic\n",
    { flag: "wx", mode: 0o600 });
  const build = spawn("/bin/sh", ["-e", "/job/build.sh"], {
    stdio: "ignore",
    env: endpoint ? {
      ...process.env,
      AWS_CONTAINER_CREDENTIALS_FULL_URI: endpoint + "/role",
      AWS_CONFIG_FILE: "/job/cli-config",
      AWS_ENDPOINT_URL: endpoint,
      AWS_ENDPOINT_URL_DYNAMODB: endpoint,
      AWS_ENDPOINT_URL_SSM: endpoint,
      AWS_ENDPOINT_URL_CODEBUILD: endpoint,
      AWS_ENDPOINT_URL_S3: endpoint,
    } : process.env,
  });
  build.on("error", () => process.exit(125));
  build.on("exit", code => {
    if (process.argv[2] === "install" && !fs.existsSync("/job/build.ready")) {
      fs.writeSync(1, Buffer.from([0x40, 0, 0, 0]));
      process.exit(code || 125);
    }
    process.exit(code ?? 125);
  });
}

if (process.argv[1] === "sdk") api.listen(0, "127.0.0.1", () => run("http://127.0.0.1:" + api.address().port));
else run();
