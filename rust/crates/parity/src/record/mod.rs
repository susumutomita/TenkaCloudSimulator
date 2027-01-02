//! Local e2e recorder. Only the outer command needs a PATH or a checkout.
//! The copied wrapper always forwards bytes to its own child's loopback port.
mod http;
mod redact;
pub(crate) mod replay;
mod state;

use std::env;
use std::ffi::OsString;
use std::fs::{self, DirBuilder, File};
use std::io::{self, BufRead, BufReader, Write};
use std::net::{SocketAddr, TcpListener};
use std::os::unix::fs::DirBuilderExt;
use std::os::unix::process::{CommandExt, ExitStatusExt};
use std::path::{Path, PathBuf};
use std::process::{Command, ExitStatus, Stdio};
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::mpsc::{self, Sender};
use std::thread::{self, JoinHandle};
use std::time::Duration;

use anyhow::{Context, Result, bail, ensure};
use rustix::net::{self, AddressFamily, SocketType};
use rustix::process::{Pid, Signal, kill_process, kill_process_group};
use rustix::time::{ClockId, clock_gettime};
use serde_json::json;
use signal_hook::consts::{SIGHUP, SIGINT, SIGTERM};

use crate::simulator::Process;

const DIRECT: &str = "TENKA_PARITY_DIRECT";
const PARENT: &str = "TENKA_PARITY_PARENT";
const BINARY: &str = "TENKA_PARITY_BINARY";
const SALT: &str = "TENKA_PARITY_SALT";
const RECORDS: &str = "TENKA_PARITY_RECORDS";

pub fn is_wrapper() -> bool {
    env::var_os(RECORDS).is_some()
}

fn propagate(status: ExitStatus) -> Result<()> {
    if let Some(sig) = status.signal() {
        signal_hook::low_level::emulate_default_handler(sig)?;
    }
    if !status.success() {
        std::process::exit(status.code().unwrap_or(1));
    }
    Ok(())
}

pub fn run(binary: &Path, out: &Path, command: &[OsString], direct: bool) -> Result<()> {
    let binary = binary.canonicalize().context("--binary")?;
    let wrapper = env::current_exe()?;
    ensure!(binary != wrapper, "expected a simulator for --binary");
    DirBuilder::new()
        .mode(0o700)
        .create(out)
        .context("create new --out directory")?;
    fs::write(out.join(".gitignore"), "*\n")?;
    // Digest-pinned acceptance checks must copy the exact simulator. Some
    // deliberately clear the environment, so even a forwarding wrapper would
    // change the artifact under test. Never publish a replay index for them.
    if direct && env::var_os("SIMULATOR_BINARY_SHA256").is_some() {
        let reason = "pinned direct simulator: HTTP and SQLite not recorded";
        eprintln!("{reason}");
        fs::write(out.join("not-recorded.txt"), reason)?;
        return Err(Command::new(&command[0])
            .args(&command[1..])
            .env("SIMULATOR_BINARY", binary)
            .exec()
            .into());
    }
    let signal = signals()?;
    let mut child = Process(
        Command::new(&command[0])
            .process_group(0)
            .env(
                SALT,
                format!("{:016x}{:016x}", getrandom::u64()?, getrandom::u64()?),
            )
            .args(&command[1..])
            .env("SIMULATOR_BINARY", wrapper)
            .env(BINARY, binary)
            .env_remove(PARENT)
            .env(DIRECT, direct.to_string())
            .env(RECORDS, out.canonicalize()?)
            .spawn()?,
    );
    let status = loop {
        if let Some(status) = child.0.try_wait()? {
            break status;
        }
        if let Some(sig) = pending(&signal) {
            kill_process_group(Pid::from_child(&child.0), sig)?;
        }
        thread::sleep(Duration::from_millis(10));
    };
    propagate(status)?;

    let mut launches = Vec::new();
    let mut requests = 0;
    for entry in fs::read_dir(out)? {
        let entry = entry?;
        if entry.file_name() == ".gitignore" {
            continue;
        }
        let dir = entry.path();
        let manifest = dir.join("launch.json");
        let record: serde_json::Value = serde_json::from_reader(
            File::open(&manifest)
                .with_context(|| format!("incomplete launch: {}", dir.display()))?,
        )?;
        requests += record["requests"]
            .as_u64()
            .context("missing request count")?;
        for kind in record["not_recorded"]
            .as_array()
            .context("missing omissions")?
        {
            eprintln!("{}: not recorded: {kind}", dir.display());
        }
        launches.push(
            entry
                .file_name()
                .into_string()
                .map_err(|_| anyhow::anyhow!("invalid launch name"))?,
        );
    }
    ensure!(
        !launches.is_empty(),
        "e2e did not launch SIMULATOR_BINARY with --listen"
    );
    launches.sort();
    // Publish the index last. Never replay a partial or failed e2e as a success.
    let mut index = tempfile::NamedTempFile::new_in(out)?;
    serde_json::to_writer(&mut index, &json!({"version":1, "launches": launches}))?;
    index.persist_noclobber(out.join("index.json"))?;
    eprintln!(
        "{requests} HTTP exchanges, {} launches in {} (dedicated ports not recorded)",
        launches.len(),
        out.display()
    );
    Ok(())
}

fn reserve(root: &Path) -> Result<PathBuf> {
    // The e2e may run multiple teams concurrently and restart them on the same port.
    for i in 1.. {
        let path = root.join(format!("{i:06}"));
        match DirBuilder::new().mode(0o700).create(&path) {
            Ok(()) => return Ok(path),
            Err(e) if e.kind() == io::ErrorKind::AlreadyExists => continue,
            Err(e) => return Err(e.into()),
        }
    }
    unreachable!()
}

fn option<'a>(args: &'a [String], name: &str) -> Option<&'a str> {
    args.iter().enumerate().rev().find_map(|(i, arg)| {
        let flag = arg.strip_prefix("--").or_else(|| arg.strip_prefix('-'))?;
        if flag == name {
            return args.get(i + 1).map(String::as_str);
        }
        flag.strip_prefix(name)?.strip_prefix('=')
    })
}

fn now() -> u64 {
    let t = clock_gettime(ClockId::Monotonic);
    t.tv_sec as u64 * 1_000_000_000 + t.tv_nsec as u64
}

fn signals() -> Result<Arc<AtomicUsize>> {
    let signal = Arc::new(AtomicUsize::new(0));
    for sig in [SIGTERM, SIGINT, SIGHUP] {
        signal_hook::flag::register_usize(sig, signal.clone(), sig as usize)?;
    }
    Ok(signal)
}

fn pending(signal: &AtomicUsize) -> Option<Signal> {
    match signal.swap(0, Ordering::Relaxed) as i32 {
        SIGTERM => Some(Signal::TERM),
        SIGINT => Some(Signal::INT),
        SIGHUP => Some(Signal::HUP),
        _ => None,
    }
}

fn reserve_port(address: SocketAddr) -> Result<TcpListener> {
    // Reserve the port before spawning Go. A readiness probe must not queue
    // until startup and arrive with a stale (often still empty) token.
    let domain = if address.is_ipv4() {
        AddressFamily::INET
    } else {
        AddressFamily::INET6
    };
    let socket = net::socket(domain, SocketType::STREAM, None)?;
    rustix::io::fcntl_setfd(&socket, rustix::io::FdFlags::CLOEXEC)?;
    net::sockopt::set_socket_reuseaddr(&socket, true)?;
    net::bind(&socket, &address)?;
    let listener = TcpListener::from(socket);
    listener.set_nonblocking(true)?;
    Ok(listener)
}

pub fn wrap() -> Result<()> {
    let started = now();
    let signal = signals()?;
    redact::init(env::var(SALT)?)?;
    let mut cmd = Command::new(env::var_os(BINARY).context(BINARY)?);
    cmd.env_remove(RECORDS)
        .env_remove(BINARY)
        .env_remove(SALT)
        .env_remove(DIRECT)
        .env_remove(PARENT);
    // Arm this in the child, before exec, without a pre_exec hook. A parent
    // check after arming closes the race with a kill during launch.
    #[cfg(target_os = "linux")]
    if let Ok(parent) = env::var(PARENT) {
        rustix::process::set_parent_process_death_signal(Some(Signal::KILL))?;
        ensure!(
            rustix::process::getppid() == Pid::from_raw(parent.parse()?),
            "recorder stopped during launch"
        );
        return Err(cmd.args(env::args_os().skip(1)).exec().into());
    }
    let args: Vec<_> = env::args().skip(1).collect();
    let Some(address) = option(&args, "listen") else {
        // CLI probes such as --help have no HTTP transport.
        return Err(cmd.args(args).exec().into());
    };
    let address: SocketAddr = address.parse().context("expected numeric --listen")?;
    ensure!(address.ip().is_loopback(), "record only accepts loopback");
    // The fixture signs its real issuer URL. Relocating its socket or editing
    // the readiness JSON would change the identity under test.
    let entra = args
        .first()
        .is_some_and(|v| v == "entra-verification-fixture");
    let direct = entra || env::var(DIRECT)?.parse::<bool>()?;
    let listener = if direct {
        None
    } else {
        Some(reserve_port(address)?)
    };
    let public = listener
        .as_ref()
        .map(TcpListener::local_addr)
        .transpose()?
        .unwrap_or(address);
    let private = SocketAddr::new(address.ip(), 0);
    let dir = reserve(Path::new(&env::var_os(RECORDS).context(RECORDS)?))?;
    // Go's flag package takes the last --listen. The OS chooses the private
    // port and only the child's startup message can supply it to the relay.
    #[cfg(target_os = "linux")]
    let mut cmd = {
        let mut launcher = Command::new(env::current_exe()?);
        launcher.env(PARENT, std::process::id().to_string());
        launcher
    };
    cmd.args(&args);
    if !direct {
        cmd.arg(format!("--listen={private}"));
    }
    let mut child = Process(cmd.stdout(Stdio::piped()).spawn()?);
    let stdout = child.0.stdout.take().unwrap();
    let (send, recv) = mpsc::channel();
    let startup_socket = listener.as_ref().map(TcpListener::try_clone).transpose()?;
    let output = thread::spawn(move || startup(stdout, public, startup_socket, send, entra));
    let mut backend = None;
    let mut workers = Vec::new();
    let budget = Arc::new(http::Budget::default());
    let (status, endpoint) = loop {
        if let Some(status) = child.0.try_wait()? {
            break (status, join(output)?);
        }
        if let Some(signum) = pending(&signal) {
            kill_process(Pid::from_child(&child.0), signum)?;
        }
        if backend.is_none() {
            match recv.try_recv() {
                Ok(addr) => backend = Some(addr),
                Err(mpsc::TryRecvError::Empty) => (),
                Err(mpsc::TryRecvError::Disconnected) => {
                    // Surface startup errors immediately. Wait for the child's
                    // real exit status if it failed before printing a URL.
                    let endpoint = join(output)?;
                    break (child.0.wait()?, endpoint);
                }
            }
        }
        if let (Some(addr), Some(listener)) = (backend, &listener) {
            match listener.accept() {
                Ok((client, _)) => {
                    let budget = budget.clone();
                    workers.push(thread::spawn(move || http::relay(client, addr, budget)));
                    continue;
                }
                Err(e) if e.kind() == io::ErrorKind::WouldBlock => (),
                Err(e) => return Err(e.into()),
            }
        }
        thread::sleep(Duration::from_millis(4));
    };
    let stopped = now();
    drop(listener);
    // A refusal can be the expected outcome of a negative e2e. Commit its
    // launch record before propagating the exact status back to that e2e.
    let mut exchanges = Vec::new();
    let mut skipped = Vec::new();
    let listening = endpoint.is_some();
    let public = if direct {
        skipped.push("HTTP on direct listener");
        endpoint.unwrap_or(public)
    } else {
        public
    };
    for worker in workers {
        let stream = join(worker)?;
        exchanges.extend(stream.exchanges);
        skipped.extend(stream.skipped);
    }
    exchanges.sort_by_key(|event| event.order);
    let mut file = io::BufWriter::new(File::create_new(dir.join("http.jsonl"))?);
    for exchange in &exchanges {
        serde_json::to_writer(&mut file, exchange)?;
        writeln!(file)?;
    }
    file.flush()?;
    let state = match option(&args, "state") {
        _ if !listening => {
            skipped.push("no simulator endpoint");
            None
        }
        None | Some(":memory:") => {
            skipped.push("in-memory SQLite");
            None
        }
        Some(path) => {
            state::snapshot(Path::new(path), &dir.join("state.jsonl"))?;
            Some(path_id(path)?)
        }
    };
    let token_file = path_id(option(&args, "token-file").unwrap_or("simulator-token"))?;
    let flags: Vec<_> = args
        .iter()
        .filter_map(|a| a.strip_prefix('-'))
        .map(|a| a.trim_start_matches('-').split('=').next().unwrap())
        .collect();
    let manifest = json!({
        "start_ns": started, "stop_ns": stopped, "listening": listening,
        "exit_code": status.code(), "signal": status.signal(),
        "listen": public, "state": state, "token_file": token_file, "flags": flags,
        "requests": exchanges.len(), "not_recorded": skipped,
    });
    let mut metadata = tempfile::NamedTempFile::new_in(&dir)?;
    serde_json::to_writer_pretty(&mut metadata, &manifest)?;
    metadata.persist_noclobber(dir.join("launch.json"))?;
    propagate(status)
}

fn path_id(path: &str) -> Result<String> {
    // Link restarts without persisting absolute filenames or reading any key files.
    Ok(redact::marker(
        std::path::absolute(path)?.as_os_str().as_encoded_bytes(),
    ))
}

fn join<T>(handle: JoinHandle<Result<T>>) -> Result<T> {
    handle
        .join()
        .map_err(|_| anyhow::anyhow!("recorder thread panicked"))?
}

fn startup(
    stdout: impl io::Read,
    public: SocketAddr,
    listener: Option<TcpListener>,
    send: Sender<SocketAddr>,
    entra: bool,
) -> Result<Option<SocketAddr>> {
    #[derive(serde::Deserialize)]
    struct FixtureReady {
        issuer: String,
    }
    let mut output = io::stdout().lock();
    let mut backend = None;
    for line in BufReader::new(stdout).lines() {
        let mut line = line?;
        let ready = entra
            .then(|| serde_json::from_str::<FixtureReady>(&line).ok())
            .flatten();
        let endpoint = if entra {
            ready.as_ref().map(|r| r.issuer.as_str())
        } else {
            line.strip_prefix("Console ")
        };
        if let Some(endpoint) = endpoint
            && let Some((_, url)) = endpoint.split_once("://")
            && let Some((addr, _)) = url.split_once('/')
        {
            let addr: SocketAddr = addr.parse()?;
            ensure!(
                addr.ip() == public.ip() && addr.port() != 0,
                "unexpected simulator address"
            );
            if backend.is_some() {
                bail!("duplicate startup address");
            }
            if let Some(socket) = &listener {
                net::listen(socket, 128)?;
            }
            send.send(addr)?;
            backend = Some(addr);
        }
        if let Some(addr) = backend
            && listener.is_some()
        {
            line = line.replace(&addr.to_string(), &public.to_string());
        }
        writeln!(output, "{line}")?;
    }
    Ok(backend)
}
