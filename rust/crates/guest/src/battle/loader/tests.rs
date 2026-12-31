#![allow(
    clippy::disallowed_methods,
    reason = "local archive fixtures and cleanup observations only"
)]
use super::*;
use flate2::{Compression, write::GzEncoder};
use serde_json::{Value, json};
use std::{
    fs,
    os::unix::fs::{PermissionsExt, symlink},
};
const NOW: i64 = 1_700_000_000_000;

struct Inputs {
    _temp: tempfile::TempDir,
    dir: PathBuf,
    path: PathBuf,
    archive: PathBuf,
    manifest: PathBuf,
    cfg: Value,
}

type MockState = ((), fn(&mut ()) -> Result<()>);
fn hash(data: &[u8]) -> String {
    format!("{:x}", Sha256::digest(data))
}
impl Inputs {
    fn new() -> Result<Self> {
        let temp = tempfile::Builder::new()
            .permissions(fs::Permissions::from_mode(0o700))
            .tempdir()?;
        let dir = temp.path().canonicalize()?;
        let path = dir.join("runtime.json");
        let archive = dir.join("assets.tar.gz");
        let manifest = dir.join("manifest.json");
        let mut tar = tar::Builder::new(GzEncoder::new(Vec::new(), Compression::fast()));
        let mut files = Vec::new();
        for name in ["qemu", "firmware", "disk"] {
            let data = format!("inert bytes: {name}");
            let mut h = tar::Header::new_ustar();
            h.set_path(name)?;
            h.set_mode(0o600);
            h.set_size(data.len() as u64);
            h.set_uid(0);
            h.set_gid(0);
            h.set_mtime(0);
            h.set_cksum();
            tar.append(&h, data.as_bytes())?;
            files.push(json!({"path":name,"size":data.len(),"sha256":hash(data.as_bytes()),"executable":name=="qemu"}));
        }
        let bytes = tar.into_inner()?.finish()?;
        fs::write(&archive, &bytes)?;
        let raw = serde_json::to_vec(&json!({
            "os": if cfg!(target_os="macos"){"darwin"}else{"linux"},
            "arch":if cfg!(target_arch="aarch64"){"arm64"}else{"amd64"},
            "archiveSha256":hash(&bytes),"files":files
        }))?;
        fs::write(&manifest, &raw)?;
        let cfg = json!({
            "runtimeDirectory":dir,"bundleManifest":manifest,"bundleArchive":archive,
            "manifestSha256":hash(&raw),"sessionImageSha256":hash(b"inert bytes: disk"),
            "layout":{"emulator":"qemu","firmware":"firmware","baseDisk":"disk"},
            "clock":{"domain":"loader-domain","validFromMs":NOW,"validUntilMs":NOW+7_200_000},
            "lifetimeUntilMs":NOW+3_600_000,"imageIds":["ami-12345678"]
        });
        fs::write(&path, serde_json::to_vec(&cfg)?)?;
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600))?;
        Ok(Self {
            _temp: temp,
            dir,
            path,
            archive,
            manifest,
            cfg,
        })
    }

    fn extracted(&self) -> Result<usize> {
        Ok(fs::read_dir(&self.dir)?
            .collect::<std::io::Result<Vec<_>>>()?
            .iter()
            .filter(|entry| {
                entry
                    .file_name()
                    .as_encoded_bytes()
                    .starts_with(b"guest-assets-")
            })
            .count())
    }
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
#[test]
fn configured_and_owned_clocks_share_the_same_shutdown() -> Result<()> {
    let f = Inputs::new()?;
    // As in the Go fixture, resample if scheduling exceeded the 1 ms window.
    let owned = (0..50)
        .find_map(|_| crate::probeclock::new(&[1; 48][..]).ok())
        .ok_or_else(|| anyhow::anyhow!("owned monotonic clock unavailable"))?;
    for clock in [None, Some(owned)] {
        let domain = clock.as_ref().map(|c| c.domain().to_owned());
        let mut server = new_battle_server(
            &Context::default(),
            &f.path,
            NOW,
            clock,
            |command, monotonic, runtime| {
                assert_eq!(command.domain, "loader-domain");
                assert_eq!(command.valid_from_ms, NOW);
                assert_eq!(command.valid_until_ms, NOW + 7_200_000);
                assert_eq!(monotonic.as_ref().map(|c| c.domain()), domain.as_deref());
                Ok((runtime, |r: &mut Runtime| {
                    assert!(r.lifetime.is_cancelled());
                    assert!(r.bundle.path("disk")?.exists());
                    Ok(())
                }))
            },
        )?;
        assert!(server.handler().is_some());
        assert_eq!(f.extracted()?, 1);
        server.close()?;
        assert!(server.handler().is_none());
        assert_eq!(f.extracted()?, 0);
    }
    Ok(())
}

#[tokio::test]
async fn shutdown_joins_asset_user_before_state_close() -> Result<()> {
    let f = Inputs::new()?;
    let parent = Context::default();
    let mut server = load_battle_server(&parent, &f.path, NOW, |_, runtime| {
        let lifetime = runtime.lifetime.clone();
        let assets = runtime.bundle.clone();
        let worker = tokio::spawn(async move {
            lifetime.cancelled().await;
            assert_eq!(fs::read(assets.path("disk")?)?, b"inert bytes: disk");
            Ok::<_, anyhow::Error>(())
        });
        Ok((
            worker,
            |worker: &mut tokio::task::JoinHandle<Result<()>>| {
                assert!(worker.is_finished());
                assert_eq!(f.extracted()?, 1);
                Ok(())
            },
        ))
    })?;
    assert_eq!(f.extracted()?, 1);
    tokio::time::timeout(
        Duration::from_secs(5),
        server.shutdown(async |worker| worker.await?),
    )
    .await??;
    assert!(server.handler().is_none());
    assert_eq!(f.extracted()?, 0);
    assert!(!parent.is_cancelled());
    server.shutdown(async |_| panic!("already closed")).await?;
    Ok(())
}

#[tokio::test]
async fn shutdown_retries_only_the_unfinished_step() -> Result<()> {
    let f = Inputs::new()?;
    let mut server = load_battle_server(&Context::default(), &f.path, NOW, |_, runtime| {
        let mut first = true;
        Ok((runtime, move |_: &mut Runtime| {
            ensure!(!std::mem::take(&mut first), "state still busy");
            Ok(())
        }))
    })?;
    assert!(
        server
            .shutdown(async |_| bail!("still draining"))
            .await
            .is_err()
    );
    assert!(server.close().is_err());
    assert_eq!(f.extracted()?, 1);
    assert_eq!(
        server
            .shutdown(async |_| Ok(()))
            .await
            .unwrap_err()
            .to_string(),
        "state still busy"
    );
    assert_eq!(f.extracted()?, 1);
    server.shutdown(async |_| panic!("already drained")).await?;
    assert_eq!(f.extracted()?, 0);
    Ok(())
}

#[tokio::test(start_paused = true)]
async fn state_close_precedes_retirement_and_failure_can_be_retried() -> Result<()> {
    let f = Inputs::new()?;
    let parent = Context::until(Instant::now() + Duration::from_secs(10));
    let mut server = load_battle_server(&parent, &f.path, NOW, |clock, runtime| {
        assert_eq!(runtime.directory, f.dir);
        assert_eq!(runtime.layout.base_disk, "disk");
        assert_eq!(runtime.image_ids, ["ami-12345678"]);
        assert_eq!(runtime.session_image_sha256, hash(b"inert bytes: disk"));
        assert_eq!(clock.domain, "loader-domain");
        assert_eq!(clock.valid_from_ms, NOW);
        assert_eq!(clock.valid_until_ms, NOW + 7_200_000);
        assert_eq!(runtime.lifetime.deadline(), parent.deadline());
        assert!(!runtime.lifetime.is_cancelled());
        let mut blocked = true;
        Ok((runtime, move |r: &mut Runtime| {
            assert!(r.lifetime.is_cancelled());
            assert!(r.bundle.path("qemu")?.exists());
            if std::mem::take(&mut blocked) {
                bail!("retained cleanup debt")
            }
            Ok(())
        }))
    })?;
    let asset = server.handler().unwrap().bundle.path("qemu")?;
    assert_eq!(fs::read(&asset)?, b"inert bytes: qemu");
    assert_eq!(
        server.close().unwrap_err().to_string(),
        "retained cleanup debt"
    );
    assert!(asset.exists());
    assert!(server.handler().is_some());
    assert!(!parent.is_cancelled());
    server.close()?;
    assert!(server.handler().is_none());
    assert!(!asset.exists());
    server.close()?;
    assert_eq!(f.extracted()?, 0);
    Ok(())
}

#[test]
fn abandoned_receipt_never_deletes_in_use_files() -> Result<()> {
    for attempt_close in [false, true] {
        let f = Inputs::new()?;
        let mut server = load_battle_server(&Context::default(), &f.path, NOW, |_, r| {
            Ok((r, |_: &mut Runtime| bail!("closure failed")))
        })?;
        let r = server.handler().unwrap();
        let lifetime = r.lifetime.clone();
        let path = r.bundle.path("disk")?;
        if attempt_close {
            assert!(server.close().is_err());
        }
        drop(server);
        assert!(lifetime.is_cancelled());
        assert_eq!(fs::read(path)?, b"inert bytes: disk");
    }
    Ok(())
}

#[test]
fn users_outliving_the_handler_block_retirement() -> Result<()> {
    let f = Inputs::new()?;
    let mut server = load_battle_server(&Context::default(), &f.path, NOW, |_, r| {
        Ok((r, |_: &mut Runtime| Ok(())))
    })?;
    let bundle = server.handler().unwrap().bundle.clone();
    assert!(server.close().is_err());
    assert!(server.handler().is_none());
    assert!(bundle.path("disk")?.exists());
    drop(bundle);
    server.close()?;
    assert_eq!(f.extracted()?, 0);
    Ok(())
}

#[test]
fn construction_failure_cancels_and_retires_verified_assets() -> Result<()> {
    let f = Inputs::new()?;
    let mut observed = None;
    let result = load_battle_server(
        &Context::default(),
        &f.path,
        NOW,
        |_, r| -> Result<MockState> {
            assert!(r.bundle.path("firmware")?.exists());
            observed = Some(r.lifetime);
            bail!("constructor refused")
        },
    );
    assert_eq!(result.err().unwrap().to_string(), "constructor refused");
    assert!(observed.unwrap().is_cancelled());
    assert_eq!(f.extracted()?, 0);
    Ok(())
}

#[test]
fn reject_before_construction_and_remove_unverified_assets() -> Result<()> {
    let refusals = [
        "session image pin",
        "bundle role mismatch",
        "bundle role mismatch",
        "",
        "invalid pinned archive",
        "invalid pinned archive",
        "invalid pinned archive",
        "duplicate runtime key",
        "no such file",
        "no such file",
        "bundle manifest pin mismatch",
        "context canceled",
    ];
    for (case, expected) in refusals.iter().enumerate() {
        let mut f = Inputs::new()?;
        let ctx = Context::default();
        match case {
            0 => f.cfg["sessionImageSha256"] = json!("0".repeat(64)),
            1 => {
                f.cfg["layout"]["emulator"] = json!("firmware");
                f.cfg["layout"]["firmware"] = json!("qemu");
            }
            2 => f.cfg["layout"]["baseDisk"] = json!("missing"),
            3 => {
                let mut bytes = fs::read(&f.archive)?;
                bytes.push(0);
                fs::write(&f.archive, bytes)?;
            }
            4 => {
                let real = f.dir.join("real.tar.gz");
                fs::rename(&f.archive, &real)?;
                symlink(real, &f.archive)?;
            }
            5 => fs::remove_file(&f.archive)?,
            6 => f.cfg["bundleArchive"] = json!(format!("{}/./assets.tar.gz", f.dir.display())),
            7 => {
                let mut raw = br#"{"os":"linux","#.to_vec();
                raw.extend_from_slice(&fs::read(&f.manifest)?[1..]);
                fs::write(&f.manifest, &raw)?;
                f.cfg["manifestSha256"] = json!(hash(&raw));
            }
            8 => fs::remove_file(&f.manifest)?,
            9 => fs::remove_file(&f.path)?,
            10 => fs::write(&f.manifest, b"{}")?,
            _ => ctx.cancel(),
        }
        if case != 9 {
            fs::write(&f.path, serde_json::to_vec(&f.cfg)?)?;
        }
        let result = load_battle_server(&ctx, &f.path, NOW, |_, _| -> Result<MockState> {
            panic!("unexpected handoff")
        });
        let error = result.err().unwrap().to_string();
        assert!(
            error.to_ascii_lowercase().contains(expected),
            "{case}: {error}"
        );
        assert_eq!(f.extracted()?, 0);
    }
    Ok(())
}

#[test]
fn failed_constructor_retains_a_retryable_receipt_while_assets_are_busy() -> Result<()> {
    let f = Inputs::new()?;
    let mut held = None;
    let mut error = load_battle_server(
        &Context::default(),
        &f.path,
        NOW,
        |_, r| -> Result<MockState> {
            held = Some(r.bundle);
            bail!("constructor refused")
        },
    )
    .err()
    .unwrap();
    assert!(error.to_string().contains("still in use"));
    assert_eq!(error.root_cause().to_string(), "constructor refused");
    let receipt = error.downcast_mut::<PendingCleanup>().unwrap();
    assert!(receipt.retry().is_err());
    assert!(held.as_ref().unwrap().path("disk")?.exists());
    drop(held);
    receipt.retry()?;
    receipt.retry()?;
    assert_eq!(f.extracted()?, 0);
    Ok(())
}
