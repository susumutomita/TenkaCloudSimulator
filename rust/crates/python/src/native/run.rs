//! Native invocation with a per-call task tree and an explicit provider channel.
use super::*;
use crate::{
    Exchange,
    exchange::{self, Channel, MAX_OUTPUT, RESULT},
    package::validate_code,
};
use serde_json::value::RawValue;
use std::{
    collections::BTreeMap,
    sync::{
        Condvar, Mutex,
        atomic::{AtomicBool, Ordering},
    },
};

#[derive(Default)]
pub struct Invocation {
    pub code: Vec<u8>,
    pub handler: String,
    pub event: Vec<u8>,
    pub context: BTreeMap<String, String>,
    pub environment: BTreeMap<String, String>,
    pub modules: BTreeMap<String, Vec<u8>>,
    pub timeout: Duration,
    pub answer: Duration,
    pub background: bool,
    pub nested: bool,
    pub begin: Option<Box<dyn FnOnce() -> Result<()> + Send>>,
    pub exchange: Option<Exchange>,
    pub cancelled: Arc<AtomicBool>,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Termination {
    Deadline,
    Answer,
    Cancelled,
    Protocol,
    Overflow,
    Exit(i32),
    Trap(String),
    MissingResult,
    InvalidResult,
}

#[derive(Debug, Default)]
pub struct Execution {
    pub payload: Vec<u8>,
    pub function_error: bool,
    pub logs: Vec<u8>,
    pub log_end: Vec<u8>,
    pub log_tail: Vec<u8>,
    pub stopped: Option<Termination>,
}

#[derive(Default)]
pub(super) struct Slots {
    used: Mutex<[usize; 3]>,
    changed: Condvar,
    pub(super) closed: Arc<AtomicBool>,
}
struct Permit<'a>(&'a Slots, &'static [usize]);
impl Drop for Permit<'_> {
    fn drop(&mut self) {
        let mut usage = self.0.used.lock().unwrap_or_else(|e| e.into_inner());
        for &i in self.1 {
            usage[i] -= 1;
        }
        self.0.changed.notify_all();
    }
}
impl Slots {
    pub(super) fn foreground(&self, deadline: Instant) -> Result<impl Drop + '_> {
        self.acquire(&Invocation::default(), Some(deadline))
    }

    fn acquire(&self, input: &Invocation, deadline: Option<Instant>) -> Result<Permit<'_>> {
        let indices: &'static [usize] = if input.nested {
            &[2]
        } else if input.background {
            &[0, 1]
        } else {
            &[0]
        };
        let mut used = self.used.lock().unwrap_or_else(|e| e.into_inner());
        loop {
            ensure!(!self.closed.load(Ordering::Acquire), "context canceled");
            ensure!(!input.cancelled.load(Ordering::Acquire), "context canceled");
            let mut wait = Duration::from_millis(10);
            if let Some(limit) = deadline {
                wait = wait.min(limit.saturating_duration_since(Instant::now()));
                ensure!(!wait.is_zero(), "context deadline exceeded");
            }
            if indices.iter().all(|&i| used[i] < [2, 1, 1][i]) {
                for &i in indices {
                    used[i] += 1;
                }
                return Ok(Permit(self, indices));
            }
            used = self
                .changed
                .wait_timeout(used, wait)
                .unwrap_or_else(|e| e.into_inner())
                .0;
        }
    }
}

impl Native {
    /// Cancel the interpreter instances and wait for their permits to return.
    pub fn close(&self) {
        let used = self.slots.used.lock().unwrap_or_else(|e| e.into_inner());
        self.slots.closed.store(true, Ordering::Release);
        self.slots.changed.notify_all();
        drop(
            self.slots
                .changed
                .wait_while(used, |used| *used != [0; 3])
                .unwrap_or_else(|e| e.into_inner()),
        );
        // Both launch sites hold a permit until preparation is registered.
        // Keep concurrent close callers waiting until the join also completes.
        let mut worker = self.compiler.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(handle) = worker.take() {
            let _ = handle.join();
        }
    }

    /// Execute an admitted ZIP in its own interpreter. A terminal failure can
    /// carry bounded log output, including a guest-initiated nonzero exit.
    pub fn run(&self, mut input: Invocation) -> Result<Execution> {
        ensure!(
            !self.slots.closed.load(Ordering::Acquire),
            "context canceled"
        );
        let mut task = validate_code(&input.code, &input.handler)?.tree();
        let event = std::str::from_utf8(&input.event)
            .ok()
            .and_then(|text| serde_json::from_str::<&RawValue>(text).ok());
        ensure!(
            input.event.len() <= MAX_OUTPUT && event.is_some(),
            "Event must be JSON of at most 256 KiB"
        );
        ensure!(
            !input.timeout.is_zero() && input.timeout <= Duration::from_secs(60),
            "Use a function timeout from greater than zero through sixty seconds"
        );
        ensure!(
            input.environment.len() <= 64 && input.context.len() <= 32,
            "Too many function environment or context entries"
        );
        ensure!(
            input
                .environment
                .iter()
                .chain(&input.context)
                .map(|(k, v)| k.len() + v.len())
                .sum::<usize>()
                <= 8192,
            "Function environment and context exceed 8 KiB"
        );
        let limit = (!input.background && !input.nested).then(|| Instant::now() + input.timeout);
        let _slot = self.slots.acquire(&input, limit)?;
        if let Some(begin) = input.begin.take() {
            begin()?;
        }
        let deadline = limit.unwrap_or_else(|| Instant::now() + input.timeout);
        if input.exchange.is_some() {
            for (path, data) in input.modules {
                ensure!(
                    path.split('/').all(
                        |part| !matches!(part, "" | "." | "..") && !part.contains(['\0', '\\'])
                    ),
                    "Invalid module name"
                );
                task.insert(&format!("simulator/modules/{path}"), data);
            }
        }
        #[derive(serde::Serialize)]
        struct Envelope<'a> {
            capabilities: bool,
            context: &'a BTreeMap<String, String>,
            event: &'a RawValue,
            handler: &'a str,
        }
        let mut bytes = serde_json::to_vec(&Envelope {
            capabilities: input.exchange.is_some(),
            context: &input.context,
            event: event.unwrap(),
            handler: &input.handler,
        })?;
        // The bootstrap reads one line. Valid JSON strings can only contain
        // escaped newlines, so this preserves strings and exact number tokens.
        bytes.retain(|byte| !matches!(byte, b'\r' | b'\n'));
        bytes.push(b'\n');
        let library = self
            .runtime
            .cached
            .get()
            .unwrap_or(&self.runtime.library)
            .clone();
        let mut host = Host::new(
            Files([library, Arc::new(task)]),
            BOOTSTRAP,
            bytes,
            deadline,
            MAX_OUTPUT,
        );
        for (key, value) in input.environment {
            ensure!(
                !key.is_empty() && !key.contains(['=', '\0']) && !value.contains('\0'),
                "Invalid function environment"
            );
            host.environment.push(format!("{key}={value}"));
        }
        host.exchange = input.exchange.map(Channel::new);
        host.cancelled = Some(input.cancelled);
        host.closed = Some(self.slots.closed.clone());
        host.answer = (!input.answer.is_zero()).then_some(input.answer);
        let result = self.runtime.start(host);
        self.prepare_library();
        let (machine, call) = result?;
        Ok(capture(machine, call))
    }
}

fn capture(machine: Machine, call: Result<()>) -> Execution {
    let mut h = machine.host;
    let pending = h.exchange.as_ref().map_or(&[][..], |c| &c.pending);
    let mut answer = Execution {
        log_tail: exchange::tail(&h.stdout, pending, &h.stderr),
        ..Execution::default()
    };
    let mut end = h.stdout.len();
    answer.stopped = if h.stopped() {
        Some(Termination::Cancelled)
    } else if Instant::now() >= h.deadline {
        Some(if h.answer_timed_out {
            Termination::Answer
        } else {
            Termination::Deadline
        })
    } else if h
        .exchange
        .as_ref()
        .is_some_and(|c| !c.finish(&mut h.stdout))
    {
        return Execution {
            stopped: Some(Termination::Protocol),
            ..answer
        };
    } else {
        end = h.stdout.len();
        if h.overflow {
            Some(Termination::Overflow)
        } else if let Some(status) = machine.exit.filter(|code| *code != 0) {
            Some(Termination::Exit(status))
        } else if let Err(e) = call
            && machine.exit.is_none()
        {
            Some(Termination::Trap(e.to_string()))
        } else if let Some(i) = h.stdout.windows(RESULT.len()).rposition(|w| w == RESULT) {
            #[derive(serde::Deserialize)]
            struct Frame<'a> {
                #[serde(borrow)]
                payload: &'a RawValue,
                #[serde(default)]
                error: bool,
            }
            let Ok(frame) = serde_json::from_slice::<Frame<'_>>(&h.stdout[i + RESULT.len()..])
            else {
                return Execution {
                    stopped: Some(Termination::InvalidResult),
                    ..answer
                };
            };
            answer.payload = frame.payload.get().as_bytes().to_vec();
            answer.function_error = frame.error;
            end = i;
            None
        } else {
            Some(Termination::MissingResult)
        }
    };
    let text = [&h.stdout[..end], &h.stderr[..]].concat();
    answer.logs = text[..text.len().min(65536)].to_vec();
    answer.log_end = text[text.len().saturating_sub(65536)..].to_vec();
    answer
}

#[cfg(test)]
pub(super) fn verify_bridge(native: &Native) -> Result<()> {
    use std::io::{Cursor, Write};
    let mut zip = zip::ZipWriter::new(Cursor::new(vec![]));
    zip.start_file("entry.py", zip::write::SimpleFileOptions::default())?;
    zip.write_all(
        br#"
import os,sys
def main(event,context):
    if event=='wait':
        import time
        time.sleep(5)
    import local_module
    print('before')
    print('error log',file=sys.stderr)
    return [local_module.request(event),context.name,os.environ['VALUE']]
"#,
    )?;
    let code = zip.finish()?.into_inner();
    let mut input = Invocation {
        code: code.clone(),
        handler: "entry.main".into(),
        event: b"{\r\n\"data\": \"one\\ntwo\",\n\"id\": 18446744073709551617\n}".to_vec(),
        timeout: Duration::from_secs(15),
        exchange: Some(Box::new(|request, _| {
            assert_eq!(
                request,
                br#"{"key":{"data":"one\ntwo","id":18446744073709551617}}"#
            );
            Ok(br#"{"ok":true}"#.to_vec())
        })),
        ..Default::default()
    };
    input.context.insert("name".into(), "test".into());
    input.environment.insert("VALUE".into(), "sandbox".into());
    input.modules.insert(
        "local_module.py".into(),
        b"from _simulator_bridge import call\ndef request(value): return call({'key':value})\n"
            .to_vec(),
    );
    let out = native.run(input)?;
    assert_eq!(out.stopped, None);
    assert!(
        !out.function_error,
        "{}",
        String::from_utf8_lossy(&out.payload)
    );
    assert_eq!(
        serde_json::from_slice::<Value>(&out.payload)?,
        json!([{"ok":true},"test","sandbox"])
    );
    assert_eq!(out.logs, b"before\n\n\nerror log\n");
    assert_eq!(out.log_tail, out.logs);
    let expired = native.run(Invocation {
        code,
        handler: "entry.main".into(),
        event: br#""wait""#.to_vec(),
        timeout: Duration::from_secs(10),
        answer: Duration::from_millis(150),
        ..Default::default()
    })?;
    assert_eq!(expired.stopped, Some(Termination::Answer));
    use crate::package::{
        Program,
        server::{Visit, read_served},
    };
    let program = Program {
        source:
            "import socket\ns=socket.socket()\ns.bind(('0.0.0.0',8080))\ns.listen()\ns.accept()\n"
                .into(),
        argv: Some(vec!["script.py".into()]),
    };
    let visit = program.serve(Visit {
        port: 8080,
        request: vec![],
        limit: 1024,
        check: None,
    })?;
    let result = native.run(Invocation {
        code: visit.code,
        handler: visit.handler,
        event: visit.event,
        timeout: Duration::from_secs(15),
        ..Default::default()
    })?;
    let report = read_served(&result)?;
    assert!(report.healthy, "{}", report.note);
    let program = Program {
        source: "import time; time.sleep(40)".into(),
        argv: Some(vec!["script.py".into()]),
    };
    let make_call = || -> Result<Invocation> {
        let bundle = program.invocation()?;
        Ok(Invocation {
            code: bundle.code,
            handler: bundle.handler,
            event: bundle.event,
            timeout: Duration::from_secs(45),
            ..Default::default()
        })
    };
    std::thread::scope(|scope| -> Result<()> {
        let (tx, rx) = std::sync::mpsc::channel();
        let mut call = make_call()?;
        call.begin = Some(Box::new(move || {
            tx.send(())?;
            Ok(())
        }));
        let run = scope.spawn(move || native.run(call));
        rx.recv_timeout(Duration::from_secs(3))?;
        let source = "def handler(event, context):\n    while True: pass";
        let direct =
            scope.spawn(move || native.invoke(source, &Value::Null, Duration::from_secs(30)));
        let start = Instant::now();
        while native.slots.used.lock().unwrap()[0] != 2 {
            ensure!(
                start.elapsed() < Duration::from_secs(3),
                "invoke did not join the foreground pool"
            );
            std::thread::sleep(Duration::from_millis(2));
        }
        // Both foreground permits are occupied. Admission uses the caller's
        // deadline even before a third interpreter can be started.
        let waiting = native.invoke(source, &Value::Null, Duration::from_millis(50));
        assert_eq!(
            waiting.unwrap_err().to_string(),
            "context deadline exceeded"
        );
        let closing = Instant::now();
        native.close();
        assert_eq!(*native.slots.used.lock().unwrap(), [0; 3]);
        assert!(closing.elapsed() < Duration::from_secs(5));
        assert_eq!(
            direct.join().unwrap().unwrap_err().to_string(),
            "context canceled"
        );
        assert_eq!(
            native
                .invoke(source, &Value::Null, Duration::from_secs(1))
                .unwrap_err()
                .to_string(),
            "context canceled"
        );
        assert_eq!(run.join().unwrap()?.stopped, Some(Termination::Cancelled));
        assert!(native.run(make_call()?).is_err());
        assert_eq!(
            native.run(Invocation::default()).unwrap_err().to_string(),
            "context canceled"
        );
        Ok(())
    })?;
    Ok(())
}
