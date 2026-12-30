#![expect(
    clippy::disallowed_methods,
    reason = "Native Wasmtime host threads enforce guest deadlines independently of guest execution."
)]

pub(crate) mod run;
use crate::tree::{Files, Tree};
use crate::wasi::{Guest, Host, Stop};
use crate::{Python, Response};
use anyhow::{Context, Result, ensure};
use base64::Engine as _;
use regex::Regex;
use serde_json::{Value, json};
use std::io::Read;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};
use wasmtime::{
    Caller, Config, Engine, Linker, Memory, Module, Store, StoreLimits, StoreLimitsBuilder,
    UpdateDeadline, Val,
};

const PYTHON: &[u8] = include_bytes!("../../../../internal/workload/python/assets/python.wasm.gz");
const LIBRARY: &[u8] = include_bytes!("../../../../internal/workload/python/assets/stdlib.zip");
const BOOTSTRAP: &str = include_str!("../../../../internal/workload/python/bootstrap.py");
const PREPARE: &str = include_str!("../../../../internal/workload/python/compile_library.py");
const MAX_BYTES: usize = 256 << 10;

/// One compiled module per runtime. Each call gets its own interpreter, streams and task tree.
pub struct Native {
    runtime: Arc<Runtime>,
    compiler: Mutex<Option<std::thread::JoinHandle<()>>>,
    slots: run::Slots,
}

struct Runtime {
    engine: Arc<Engine>,
    module: Module,
    linker: Linker<Machine>,
    library: Arc<Tree>,
    cached: OnceLock<Arc<Tree>>,
}

struct Machine {
    host: Host,
    limits: StoreLimits,
    memory: Option<Memory>,
    exit: Option<i32>,
}

fn dispatch(
    mut caller: Caller<'_, Machine>,
    name: &str,
    given: &[Val],
    results: &mut [Val],
) -> wasmtime::Result<()> {
    let mut args = [0; 9];
    for (slot, v) in args.iter_mut().zip(given) {
        *slot = match v {
            Val::I32(i) => u64::from(*i as u32),
            Val::I64(i) => *i as u64,
            _ => wasmtime::bail!("invalid WASI argument"),
        };
    }
    if name == "proc_exit" {
        caller.data_mut().exit = Some(args[0] as i32);
        wasmtime::bail!("proc_exit")
    }
    let memory = caller
        .data()
        .memory
        .ok_or_else(|| wasmtime::format_err!("missing guest memory"))?;
    let (bytes, machine) = memory.data_and_store_mut(&mut caller);
    let code = match machine
        .host
        .call(&mut Guest(bytes), name, &args[..given.len()])
    {
        Ok(()) => 0,
        Err(Stop(code)) => code,
    };
    results.fill(Val::I32(code));
    Ok(())
}

impl Native {
    fn prepare_library(&self) {
        let mut worker = self.compiler.lock().unwrap_or_else(|e| e.into_inner());
        let closed = self.slots.closed.clone();
        if worker.is_some() || closed.load(std::sync::atomic::Ordering::Acquire) {
            return;
        }
        let runtime = self.runtime.clone();
        // Source files remain available if optional preparation fails.
        *worker = std::thread::Builder::new()
            .name("python-library".into())
            .spawn(move || {
                if let Ok(tree) = runtime.compile_library(closed) {
                    let _ = runtime.cached.set(Arc::new(tree));
                }
            })
            .ok();
    }

    /// Compiles only the pinned CPython module. User code is always data in its filesystem.
    pub fn new() -> Result<Self> {
        let mut code = Vec::new();
        flate2::read::GzDecoder::new(PYTHON).read_to_end(&mut code)?;
        let engine = Arc::new(Engine::new(Config::new().epoch_interruption(true))?);
        let module = Module::new(&engine, &code)?;
        let mut linker = Linker::new(&engine);
        for import in module.imports() {
            let name = import.name().to_owned();
            ensure!(
                import.module() == "wasi_snapshot_preview1" && Host::accepts(&name),
                "unexpected CPython import {name}"
            );
            let ty = import
                .ty()
                .func()
                .context("expected a WASI function")?
                .clone();
            ensure!(ty.params().len() <= 9, "unexpected WASI arity");
            linker.func_new(
                import.module(),
                import.name(),
                ty,
                move |caller, params, results| dispatch(caller, &name, params, results),
            )?;
        }
        let library = Arc::new(Tree::library(LIBRARY)?);
        // Interrupt pure Python loops as well as WASI calls. The weak reference
        // lets the ticker exit as soon as the last runtime user goes away.
        let ticker = Arc::downgrade(&engine);
        std::thread::Builder::new()
            .name("python-epoch".into())
            .spawn(move || {
                loop {
                    std::thread::sleep(Duration::from_millis(2));
                    let Some(engine) = ticker.upgrade() else {
                        break;
                    };
                    engine.increment_epoch();
                }
            })?;
        Ok(Self {
            runtime: Arc::new(Runtime {
                engine,
                module,
                linker,
                library,
                cached: OnceLock::new(),
            }),
            compiler: Mutex::default(),
            slots: Default::default(),
        })
    }
}

impl Runtime {
    fn start(&self, host: Host) -> Result<(Machine, Result<()>)> {
        let mut store = Store::new(
            &self.engine,
            Machine {
                host,
                limits: StoreLimitsBuilder::new().memory_size(128 << 20).build(),
                memory: None,
                exit: None,
            },
        );
        store.limiter(|m| &mut m.limits);
        store.set_epoch_deadline(1);
        store.epoch_deadline_callback(|ctx| {
            if ctx.data().host.stopped() || Instant::now() >= ctx.data().host.deadline {
                wasmtime::bail!("Python deadline exceeded");
            }
            Ok(UpdateDeadline::Continue(1))
        });
        let instance = self.linker.instantiate(&mut store, &self.module)?;
        store.data_mut().memory = instance.get_memory(&mut store, "memory");
        let start = instance.get_typed_func::<(), ()>(&mut store, "_start")?;
        let result = start.call(&mut store, ());
        Ok((store.into_data(), result.map_err(Into::into)))
    }
    fn execute(&self, host: Host) -> Result<Vec<u8>> {
        let (machine, result) = self.start(host)?;
        ensure!(!machine.host.stopped(), "context canceled");
        ensure!(
            Instant::now() < machine.host.deadline,
            "Python deadline exceeded"
        );
        if let Some(status) = machine.exit {
            ensure!(status == 0, "Python exited with status {status}");
        } else {
            result?;
        }
        ensure!(!machine.host.overflow, "Python output limit exceeded");
        Ok(machine.host.stdout)
    }

    /// As in library.go, only the trusted library compiler can populate the
    /// bytecode cache. It runs with no handler, event or capability.
    fn compile_library(&self, closed: Arc<std::sync::atomic::AtomicBool>) -> Result<Tree> {
        let files = Files([self.library.clone(), Arc::new(Tree::default())]);
        let mut host = Host::new(
            files,
            PREPARE,
            vec![],
            Instant::now() + Duration::from_secs(60),
            8 << 20,
        );
        host.closed = Some(closed);
        ensure!(!host.stopped(), "context canceled");
        let output = self.execute(host)?;
        let valid = Regex::new(r"^([a-z0-9_]+/)*__pycache__/[A-Za-z0-9_]+\.cpython-312\.pyc$")?;
        let mut library = (*self.library).clone();
        for line in std::str::from_utf8(&output)?.lines() {
            let (name, data) = line.split_once(' ').context("malformed library bytecode")?;
            ensure!(valid.is_match(name), "unexpected bytecode path");
            library.insert(
                &format!("python/lib/python3.12/{name}"),
                base64::engine::general_purpose::STANDARD.decode(data)?,
            );
        }
        Ok(library)
    }
}

impl Python for Native {
    fn invoke(&self, source: &str, event: &Value, timeout: Duration) -> Result<Response> {
        ensure!(
            !self.slots.closed.load(std::sync::atomic::Ordering::Acquire),
            "context canceled"
        );
        ensure!(
            !timeout.is_zero() && timeout <= Duration::from_secs(30),
            "invalid Python timeout"
        );
        ensure!(source.len() <= MAX_BYTES, "handler too large");
        let deadline = Instant::now() + timeout;
        let mut input = serde_json::to_vec(&json!({"handler":"index.handler","event":event}))?;
        ensure!(input.len() <= MAX_BYTES, "invocation too large");
        input.push(b'\n');
        let _slot = self.slots.foreground(deadline)?;
        let mut task = Tree::default();
        task.insert("var/task/index.py", source.as_bytes());
        let library = self
            .runtime
            .cached
            .get()
            .unwrap_or(&self.runtime.library)
            .clone();
        let files = Files([library, Arc::new(task)]);
        let mut host = Host::new(files, BOOTSTRAP, input, deadline, MAX_BYTES);
        host.closed = Some(self.slots.closed.clone());
        let output = self.runtime.execute(host);
        self.prepare_library();
        let output = output?;
        let frame = output
            .split(|b| *b == 0x1e)
            .next_back()
            .and_then(|s| s.strip_prefix(b"TCSIM_RESULT "))
            .context("no Python result")?;
        Ok(serde_json::from_slice(frame)?)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sandbox_is_private_and_deadlines_interrupt_guest_code() -> Result<()> {
        let native = Native::new()?;
        let cold = Native {
            runtime: native.runtime.clone(),
            compiler: Mutex::default(),
            slots: Default::default(),
        };
        cold.prepare_library();
        assert!(cold.compiler.lock().unwrap().is_some());
        cold.close();
        cold.prepare_library();
        assert!(cold.compiler.lock().unwrap().is_none());
        let canceled = cold.runtime.compile_library(cold.slots.closed.clone());
        assert_eq!(canceled.err().unwrap().to_string(), "context canceled");
        let python: &dyn Python = &native;
        let timeout = Duration::from_secs(30);
        let probe = r#"
def handler(event, context):
    import os, socket, sys
    assert "PATH" not in os.environ
    assert "_simulator_bridge" not in sys.modules
    for path, mode in (("/etc/hosts", "r"), ("/var/task/../../etc/hosts", "r"),
                      ("/var/task/index.py","w"), ("/python/lib/python3.12/os.py","w")):
        try:
            open(path, mode)
        except OSError:
            continue
        raise AssertionError(path)
    for operation in (lambda: os.system("true"), lambda: socket.socket(socket.AF_INET, socket.SOCK_STREAM)):
        try:
            operation()
        except (AttributeError, OSError):
            continue
        raise AssertionError("unexpected host authority")
    sys.first_request = True
    print("private log")
    return event
"#;
        let event = json!({"message":"テスト"});
        let result = python.invoke(probe, &event, timeout)?;
        assert!(!result.error, "{:?}", result.payload);
        assert_eq!(result.payload, event);
        // Wait for the background compiler only in the test. A source fallback
        // would otherwise hide regressions in the measured warm path.
        let preparing = Instant::now();
        while native.runtime.cached.get().is_none() {
            ensure!(
                preparing.elapsed() < Duration::from_secs(61),
                "library compilation failed"
            );
            std::thread::sleep(Duration::from_millis(10));
        }
        for body in ["while True: pass", "import time; time.sleep(60)"] {
            let started = Instant::now();
            let interrupted = python
                .invoke(
                    &format!("def handler(e,c):\n    {body}"),
                    &Value::Null,
                    Duration::from_secs(1),
                )
                .unwrap_err();
            assert!(
                interrupted.to_string().contains("deadline"),
                "{interrupted}"
            );
            assert!(
                started.elapsed() < Duration::from_secs(5),
                "guest blocked past deadline"
            );
        }
        let fresh = r#"
import sys
def handler(event, context):
    assert not hasattr(sys, "first_request")
    from importlib.machinery import SourceFileLoader
    def refuse(*args, **kwargs):
        raise AssertionError("compiled again")
    SourceFileLoader.source_to_code = refuse
    import urllib.request
    assert open(urllib.request.__cached__, "rb").read(4)
    raise ValueError("expected")
"#;
        let next = python.invoke(fresh, &Value::Null, timeout)?;
        assert!(next.error);
        assert_eq!(next.payload["errorType"], "ValueError", "{next:?}");
        assert_eq!(next.payload["errorMessage"], "expected");
        run::verify_bridge(&native)?;
        Ok(())
    }
}
