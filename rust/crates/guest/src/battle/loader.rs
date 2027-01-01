//! Verify a local archive and hand the retained assets to an injected
//! constructor. This layer never opens a listener or launches a guest.
use super::{
    Clock, RuntimeFile, admission, bounded_regular, read_runtime_file, strict_manifest,
    validate_platform,
};
use crate::{
    bundle::{self, Bundle, Manifest},
    qga::Context,
    vm::prepare::Layout,
};
use anyhow::{Result, bail, ensure};
use sha2::{Digest, Sha256};
use std::{
    path::{Path, PathBuf},
    sync::Arc,
    time::Duration,
};
use tokio::time::Instant;

#[cfg(test)]
mod tests;

/// Keep a bundle reference for as long as any part of the server uses its
/// assets, including work that outlives a request.
pub struct Runtime {
    pub lifetime: Context,
    pub bundle: Arc<Bundle>,
    pub layout: Layout,
    pub directory: PathBuf,
    pub image_ids: Vec<String>,
    pub session_image_sha256: String,
}

enum Drain {
    NotStarted,
    Pending,
    Complete,
}

#[must_use = "explicitly close the server after all users have drained"]
pub struct Loaded<H, C> {
    state: Option<(H, C)>,
    drain: Drain,
    lifetime: Context,
    bundle: Option<Arc<Bundle>>,
}

impl<H, C> Loaded<H, C>
where
    C: FnMut(&mut H) -> Result<()>,
{
    pub fn handler(&self) -> Option<&H> {
        self.state.as_ref().map(|(handler, _)| handler)
    }

    /// Cancellation requests shutdown. Only a successful state close and
    /// release of all other asset owners permit filesystem cleanup. Retry a
    /// failed close on this same receipt.
    pub fn close(&mut self) -> Result<()> {
        self.lifetime.cancel();
        ensure!(
            !matches!(self.drain, Drain::Pending),
            "Battle shutdown still pending"
        );
        self.finish_close()
    }

    /// Signal the runtime before waiting for asynchronous asset users. Drain
    /// with an independent cleanup deadline, not the cancelled runtime context.
    /// If interrupted, retry shutdown on this receipt with a repeatable drain.
    pub async fn shutdown(&mut self, drain: impl AsyncFnOnce(&mut H) -> Result<()>) -> Result<()> {
        self.lifetime.cancel();
        if !matches!(self.drain, Drain::Complete)
            && let Some((handler, _)) = &mut self.state
        {
            // Record pending before yielding. Dropping this future cannot
            // authorize a synchronous close while workers are still active.
            self.drain = Drain::Pending;
            drain(handler).await?;
            self.drain = Drain::Complete;
        }
        self.finish_close()
    }

    fn finish_close(&mut self) -> Result<()> {
        if let Some((handler, close_state)) = &mut self.state {
            close_state(handler)?;
            self.state = None;
        }
        retire(&mut self.bundle)
    }
}

/// Attached to a constructor error if its last asset owner has not drained.
/// The caller can downcast the error and retry without constructing again.
#[derive(Debug)]
pub struct PendingCleanup {
    bundle: Option<Arc<Bundle>>,
    failure: anyhow::Error,
}
impl std::fmt::Display for PendingCleanup {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "Battle cleanup pending: {}", self.failure)
    }
}
impl PendingCleanup {
    pub fn retry(&mut self) -> Result<()> {
        retire(&mut self.bundle)
    }
}

fn retire(bundle_slot: &mut Option<Arc<Bundle>>) -> Result<()> {
    let Some(shared) = bundle_slot.take() else {
        return Ok(());
    };
    let mut bundle = match Arc::try_unwrap(shared) {
        Ok(bundle) => bundle,
        Err(shared) => {
            *bundle_slot = Some(shared);
            bail!("Battle bundle still in use");
        }
    };
    if let Err(e) = bundle.close() {
        *bundle_slot = Some(Arc::new(bundle));
        return Err(e);
    }
    Ok(())
}
impl<H, C> Drop for Loaded<H, C> {
    fn drop(&mut self) {
        // A dropped handler is not evidence of shutdown. In particular, a
        // failed close_state must not become a recursive delete at scope exit.
        self.lifetime.cancel();
    }
}

/// Pass the verified command window and the launcher's optional monotonic
/// clock to the server together. Only the launcher can supply the latter.
/// A single optional value rules out multiple clock selections.
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub fn new_battle_server<H, C>(
    ctx: &Context,
    path: &Path,
    now_ms: i64,
    monotonic: Option<crate::probeclock::Clock>,
    create: impl FnOnce(
        crate::probe::command::CommandClock,
        Option<crate::probeclock::Clock>,
        Runtime,
    ) -> Result<(H, C)>,
) -> Result<Loaded<H, C>>
where
    C: FnMut(&mut H) -> Result<()>,
{
    load_battle_server(ctx, path, now_ms, |clock, runtime| {
        let command = crate::probe::command::CommandClock {
            domain: clock.domain,
            valid_from_ms: clock.valid_from_ms,
            valid_until_ms: clock.valid_until_ms,
        };
        create(command, monotonic, runtime)
    })
}

/// Capture state, provider options, origin and any selected monotonic clock
/// in the constructor. The caller supplies its wall observation at entry;
/// time spent checking local inputs counts against that same deadline.
pub fn load_battle_server<H, C>(
    ctx: &Context,
    path: &Path,
    now_ms: i64,
    create: impl FnOnce(Clock, Runtime) -> Result<(H, C)>,
) -> Result<Loaded<H, C>>
where
    C: FnMut(&mut H) -> Result<()>,
{
    validate_platform()?;
    let observed = Instant::now();
    let cfg = read_runtime_file(path, now_ms)?;
    let raw = bounded_regular(
        Path::new(&cfg.bundle_manifest),
        bundle::MAX_MANIFEST_BYTES,
        false,
    )?;
    ensure!(
        format!("{:x}", Sha256::digest(&raw)) == cfg.manifest_sha256,
        "bundle manifest pin mismatch"
    );
    let manifest = strict_manifest(&raw)?;
    let lifetime =
        ctx.child(observed + Duration::from_millis(cfg.lifetime_until_ms.abs_diff(now_ms)));
    let swept = bundle::storage::sweep(Path::new(&cfg.runtime_directory));
    let mut assets = match swept.and_then(|()| extract(&cfg, &manifest, &lifetime)) {
        Ok(assets) => assets,
        Err(e) => {
            lifetime.cancel();
            return Err(e);
        }
    };
    if let Err(e) = validate_roles(&cfg, &assets) {
        lifetime.cancel();
        let _ = assets.close();
        return Err(e);
    }
    // The constructor may now retain handles, so even an unwinding
    // constructor or an abandoned receipt must not trigger TempDir cleanup.
    assets.require_explicit_close();
    let shared = Arc::new(assets);
    let mut loaded = Loaded {
        state: None,
        drain: Drain::NotStarted,
        lifetime: lifetime.clone(),
        bundle: Some(shared.clone()),
    };
    let runtime = Runtime {
        lifetime,
        bundle: shared,
        layout: cfg.layout,
        directory: cfg.runtime_directory.into(),
        image_ids: cfg.image_ids,
        session_image_sha256: cfg.session_image_sha256,
    };
    match create(cfg.clock, runtime) {
        Ok(state) => {
            loaded.state = Some(state);
            Ok(loaded)
        }
        Err(e) => match loaded.close() {
            Ok(()) => Err(e),
            Err(failure) => Err(e.context(PendingCleanup {
                bundle: loaded.bundle.take(),
                failure,
            })),
        },
    }
}

fn validate_roles(cfg: &RuntimeFile, assets: &Bundle) -> Result<()> {
    let layout = &cfg.layout;
    for (name, executable) in [
        (&layout.emulator, true),
        (&layout.firmware, false),
        (&layout.base_disk, false),
    ] {
        ensure!(
            assets
                .info(name)
                .is_ok_and(|file| file.executable == executable),
            "bundle role mismatch"
        );
    }
    if !cfg.session_image_sha256.is_empty() {
        ensure!(
            assets.info(&layout.base_disk)?.sha256 == cfg.session_image_sha256,
            "session image pin does not match verified BaseDisk"
        );
    }
    Ok(())
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native operator archive requires descriptor identity and explicit close"
)]
fn extract(cfg: &RuntimeFile, manifest: &Manifest, lifetime: &Context) -> Result<Bundle> {
    use rustix::fs::{Mode, OFlags, open};
    use std::{
        fs::{self, File},
        os::unix::fs::MetadataExt,
    };
    let path = Path::new(&cfg.bundle_archive);
    let Ok(info) = fs::symlink_metadata(path) else {
        bail!("invalid pinned archive")
    };
    ensure!(
        info.is_file()
            && info.len() <= bundle::MAX_ARCHIVE_BYTES as u64
            && admission::canonical(cfg.bundle_archive.as_bytes()),
        "invalid pinned archive"
    );
    let flags = OFlags::RDONLY | OFlags::CLOEXEC | OFlags::NOFOLLOW | OFlags::NONBLOCK;
    let archive = File::from(open(path, flags, Mode::empty())?);
    ensure!(
        archive
            .metadata()
            .is_ok_and(|f| f.dev() == info.dev() && f.ino() == info.ino()),
        "archive changed"
    );
    let result = bundle::extract(
        &|| lifetime.is_cancelled(),
        Path::new(&cfg.runtime_directory),
        &archive,
        manifest,
    );
    match (result, nix::unistd::close(archive)) {
        (result, Ok(())) => result,
        (Ok(mut assets), Err(close)) => {
            let _ = assets.close();
            Err(close.into())
        }
        (Err(read), Err(close)) => bail!("{read}\n{close}"),
    }
}
