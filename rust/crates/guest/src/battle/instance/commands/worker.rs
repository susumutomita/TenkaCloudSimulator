use super::*;
use std::sync::atomic::{AtomicBool, Ordering};
use tokio::sync::Mutex as Gate;

/// Ends the machine of a command whose outcome nobody can learn. It gets the
/// reason, unless the machine was to end anyway.
type Revoke = dyn Fn(Option<&str>) + Send + Sync;

pub struct Owner {
    pub(super) lifetime: Context,
    pub(super) runtime: std::sync::OnceLock<tokio::runtime::Handle>,
    driver: command::Driver,
    current: Box<dyn Fn() -> bool + Send + Sync>,
    revoke: Box<Revoke>,
    gate: Gate<()>,
    sealing: AtomicBool,
    pub(super) closed: Completion,
}

impl Owner {
    pub fn new(
        lifetime: Context,
        client: qga::Client,
        current: impl Fn() -> bool + Send + Sync + 'static,
        revoke: impl Fn(Option<&str>) + Send + Sync + 'static,
    ) -> Arc<Self> {
        let runtime = std::sync::OnceLock::new();
        if let Ok(handle) = tokio::runtime::Handle::try_current() {
            let _ = runtime.set(handle);
        }
        Arc::new(Self {
            runtime,
            lifetime,
            driver: command::Driver::new(client),
            current: Box::new(current),
            revoke: Box::new(revoke),
            gate: Gate::new(()),
            sealing: AtomicBool::new(false),
            closed: watch::channel(None).0,
        })
    }

    fn lost(&self, why: &str) {
        let asked = self.sealing.load(Ordering::Acquire);
        (self.revoke)((!asked).then_some(why));
    }

    /// Close first to wake a submission blocked in QGA, then drain the gate.
    pub fn request_seal(self: &Arc<Self>) {
        if self.sealing.swap(true, Ordering::AcqRel) {
            return;
        }
        let owner = self.clone();
        let publish = Publish(owner.closed.clone());
        if let Some(runtime) = self
            .runtime
            .get()
            .cloned()
            .or_else(|| tokio::runtime::Handle::try_current().ok())
        {
            runtime.spawn(async move {
                let result = owner.driver.close().await;
                let _gate = owner.gate.lock().await;
                publish.finish(result.map_err(Into::into));
            });
        }
    }
}

pub(super) fn completed(
    i: &Intent,
    started_at: i64,
    finished_at: i64,
    status: qga::Status,
) -> Option<Observed> {
    let exit_code = status
        .exit_code
        .filter(|n| (0..=255).contains(n))
        .or_else(|| {
            status
                .signal
                .filter(|n| (1..128).contains(n))
                .map(|n| 128 + n)
        })?;
    let mut o = Observed {
        intent: i.clone(),
        state: State::Failed,
        started_at,
        finished_at,
        exit_code,
        stdout: String::from_utf8(status.stdout).ok()?,
        stderr: String::from_utf8(status.stderr).ok()?,
        ..Default::default()
    };
    for text in [&mut o.stdout, &mut o.stderr] {
        if text.len() > 4096 {
            text.truncate(text.floor_char_boundary(4096));
            o.output_truncated = true;
        }
    }
    if exit_code == 0 && !o.output_truncated {
        o.state = State::Success;
    }
    Some(o)
}

pub(super) async fn run(p: &impl Provider, owner: &Owner, i: &Intent) -> Result<()> {
    let lifetime = &owner.lifetime;
    // As on AWS, the time of the request limits the wait for the start. A
    // command that runs has the hour of AWS-RunShellScript.
    let wait = i
        .timeout_seconds
        .checked_mul(1000)
        .and_then(|v| i.requested_at.checked_add(v))
        .context(UNKNOWN)?;
    ensure!(p.now_ms() <= wait, UNKNOWN);
    let end = lifetime
        .deadline()
        .context(UNKNOWN)?
        .min(Instant::now() + command::MAX_EXECUTION_TIMEOUT);
    let ctx = lifetime.child(end);
    let scripts: Vec<String> = serde_json::from_str(&i.script_json).context(UNKNOWN)?;
    ensure!(ctx.check().is_ok() && (owner.current)(), UNKNOWN);
    let started = p.now_ms();
    ensure!(started >= i.requested_at, UNKNOWN);
    let cmd = qga::Command {
        path: "/bin/bash".into(),
        args: vec!["-c".into(), scripts.join("\n")],
        stdin: vec![],
    };
    let timeout = end.saturating_duration_since(Instant::now());
    let submission = {
        let _gate = owner.gate.lock().await;
        if owner.sealing.load(Ordering::Acquire) || !(owner.current)() || ctx.check().is_err() {
            Err(command::Error::Closed)
        } else {
            owner.driver.start(&ctx, &cmd, timeout).await
        }
    };
    let rejected = || {
        persist(
            p,
            lifetime,
            &Observed {
                intent: i.clone(),
                state: State::Rejected,
                finished_at: p.now_ms(),
                ..Default::default()
            },
        )
    };
    let uncertain = |cause: Option<command::Error>| {
        let saved = persist(p, lifetime, &unknown(i, started));
        let why = cause.as_ref().map(ToString::to_string);
        owner.lost(why.as_deref().unwrap_or("it did not end in time"));
        match (cause, saved) {
            (Some(e), Err(other)) => Err(other.context(e)),
            (Some(e), Ok(())) => Err(e.into()),
            (None, result) => result,
        }
    };
    let save = |o: Observed| persist(p, lifetime, &o).inspect_err(|e| owner.lost(&e.to_string()));
    let handle = match submission {
        Err(command::Error::Busy | command::Error::InvalidTimeout) => return rejected(),
        Err(e) => return uncertain(Some(e)),
        Ok((_, out))
            if out.snapshot.state == command::State::Rejected && !out.snapshot.cleanup_required =>
        {
            return rejected();
        }
        Ok((handle, out))
            if out.snapshot.state == command::State::Accepted && out.error.is_none() =>
        {
            handle
        }
        Ok((_, out)) => return uncertain(out.error),
    };
    save(Observed {
        intent: i.clone(),
        started_at: started,
        state: State::InProgress,
        ..Default::default()
    })?;
    let accepted = Instant::now();
    for _ in 0..command::MAX_POLLS {
        tokio::select! {
            _=ctx.cancelled()=>{
                let _=owner.driver.request_cancellation(&handle).await;
                return uncertain(None);
            }
            _=tokio::time::sleep(command::pause(accepted.elapsed()))=>{}
        }
        let mut poll = std::pin::pin!(owner.driver.poll(&ctx, &handle));
        let result = tokio::select! {
            result=&mut poll=>result,
            _=ctx.cancelled()=>{
                let _=owner.driver.request_cancellation(&handle).await;
                poll.await
            }
        };
        let out = match result {
            Err(e) => return uncertain(Some(e)),
            Ok(out) => out,
        };
        if let Some(e) = out.error {
            return uncertain(Some(e));
        }
        match out.snapshot.state {
            command::State::Accepted => continue,
            command::State::Exited if !out.snapshot.cleanup_required => {
                if let Some(done) = completed(i, started, p.now_ms(), out.snapshot.result) {
                    return save(done);
                }
            }
            _ => {}
        }
        return uncertain(None);
    }
    uncertain(Some(command::Error::PollLimit))
}
