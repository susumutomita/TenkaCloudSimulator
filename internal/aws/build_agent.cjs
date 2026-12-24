// The main process of a build container. All it knows arrives on stdin, and
// it ends with stdin, so the container cannot outlive the simulator.
// A frame is an ID (4 bytes), a type (1 byte), a length (4 bytes) and data.
const net = require("net"), fs = require("fs"), path = require("path"), os = require("os");
const { spawn } = require("child_process");
const home = "/codebuild/output/tmp", file = home + "/script.sh", bundle = "/codebuild/ca-bundle.pem", sockets = new Map();
let nextSocket = 1;

const send = (type, id, data = "") => {
  const body = Buffer.from(data), head = Buffer.alloc(9);
  head.writeUInt32BE(id, 0); head.write(type, 4); head.writeUInt32BE(body.length, 5);
  process.stdout.write(Buffer.concat([head, body]));
};

// Each listener on the container's loopback leads to one target of the host.
const listen = (port, target) => new Promise((ready, failed) => {
  const server = net.createServer({ allowHalfOpen: true }, socket => {
    const id = nextSocket++;
    sockets.set(id, socket);
    send("o", id, Buffer.from([target]));
    socket.on("data", data => send("d", id, data));
    socket.on("end", () => send("e", id));
    socket.on("error", () => {});
    socket.on("close", () => { if (sockets.delete(id)) send("z", id); });
  });
  server.on("error", failed);
  server.listen(port, "127.0.0.1", () => ready(server.address().port));
});

// run starts a shell and reports its output and its end for the request child.id.
const run = (id, shell, args, env, stdio) => {
  const child = spawn(shell, args, { env: env ? { ...process.env, ...env } : { PATH: process.env.PATH }, stdio });
  child.id = id;
  let status = 127, done = false;
  const finish = () => { if (!done) { done = true; send("x", child.id, String(status)); } };
  child.stdout.on("data", text => send("p", child.id, text));
  child.stderr.on("data", text => send("q", child.id, text));
  child.on("error", error => { send("q", child.id, error.message + "\n"); finish(); });
  child.on("exit", (code, signal) => {
    status = signal ? 128 + os.constants.signals[signal] : code;
    // A background process may keep the output open after its command.
    setTimeout(finish, 500);
  });
  child.on("close", finish);
  return child;
};

// The commands of a build share one shell. It runs the script once for each
// line on descriptor 9, and writes the exit status to descriptor 8. The script
// sees neither of them. It can keep a status in __build_status and succeed, so
// that the status of a command is no second error for an ERR trap.
const loop = 'while command read -r _ <&9; do command unset __build_status; . "$0" 8>&- 9<&-; command echo "${__build_status:-$?}" >&8; done';
const loopStdio = ["ignore", "pipe", "pipe", null, null, null, null, null, "pipe", "pipe"];
let shared;

const receive = {
  async c(id, data) {
    const config = JSON.parse(data), ports = [];
    fs.mkdirSync(home, { recursive: true });
    const roots = ["/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"].find(fs.existsSync);
    fs.writeFileSync(bundle, (roots ? fs.readFileSync(roots, "utf8") + "\n" : "") + config.ca);
    // Chromium reads its roots from here, and nothing else reads this file.
    const trust = os.homedir() + "/.pki/nssdb/cert9.db";
    if (config.browser && !fs.existsSync(trust)) {
      fs.mkdirSync(path.dirname(trust), { recursive: true, mode: 0o700 });
      fs.writeFileSync(trust, Buffer.from(config.browser, "base64"), { mode: 0o600 });
    }
    for (const [target, port] of config.ports.entries()) ports.push(await listen(port, target));
    send("c", id, JSON.stringify(ports));
  },
  f(id, data) {
    const length = data.readUInt32BE(0), file = JSON.parse(data.subarray(4, 4 + length));
    if (file.directory) {
      fs.mkdirSync(file.path, { recursive: true });
    } else {
      fs.mkdirSync(path.dirname(file.path), { recursive: true });
      fs.writeFileSync(file.path, data.subarray(4 + length));
    }
    fs.chmodSync(file.path, file.mode);
    if (id) send("f", id);
  },
  x(id, data) {
    const { shell, script, env } = JSON.parse(data);
    fs.writeFileSync(file, script);
    run(id, shell, [file], env, ["ignore", "pipe", "pipe"]);
  },
  s(id, data) {
    const { shell, script, env } = JSON.parse(data);
    fs.writeFileSync(file, script);
    if (env || shared?.spawnfile !== shell || shared.exitCode !== null || shared.signalCode !== null) {
      shared?.stdio[9].end();
      const child = shared = run(id, shell, ["-c", loop, file], env, loopStdio);
      // The output of the script is in the pipes already. Send it first.
      child.stdio[8].on("data", status => setImmediate(() => send("x", child.id, String(status).trim())));
      child.stdio[9].on("error", () => {}); // The shell has ended.
    }
    shared.id = id;
    shared.stdio[9].write("\n");
  },
  // Names and ports that lead to a target from now on. A port that a program of
  // the build already uses stays with that program.
  h(id, data) {
    const { names, ports, target } = JSON.parse(data);
    fs.appendFileSync("/etc/hosts", names.map(name => `127.0.0.1 ${name}\n`).join(""));
    for (const port of ports) listen(port, target).catch(() => {});
  },
  d(id, data) { sockets.get(id)?.write(data); },
  e(id) { sockets.get(id)?.end(); },
  z(id) { const socket = sockets.get(id); sockets.delete(id); socket?.destroy(); },
};

let chunks = [], size = 0;
const take = length => {
  const all = chunks.length === 1 ? chunks[0] : Buffer.concat(chunks);
  chunks = [all.subarray(length)]; size -= length;
  return all.subarray(0, length);
};
let head = null;
process.stdin.on("data", chunk => {
  chunks.push(chunk); size += chunk.length;
  for (;;) {
    if (!head) {
      if (size < 9) return;
      const h = take(9);
      head = { id: h.readUInt32BE(0), type: String.fromCharCode(h[4]), length: h.readUInt32BE(5) };
    }
    if (size < head.length) return;
    const { id, type, length } = head;
    head = null;
    Promise.resolve(receive[type](id, take(length))).catch(error => { process.stderr.write(error.message + "\n"); process.exit(1); });
  }
});
process.stdin.on("end", () => process.exit(0));
