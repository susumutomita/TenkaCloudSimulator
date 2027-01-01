use super::{settings::*, *};
use serde_json::json;
use std::fs;

#[tokio::test]
#[expect(clippy::disallowed_methods, reason = "private synthetic child fixture")]
async fn local_child() -> Result<()> {
    let root = tempfile::tempdir()?;
    let binary = root.path().join("aws-emulator");
    assert!(discover(root.path().as_os_str(), &binary).is_err());
    let stopped = root.path().join("stopped");
    let marker = root.path().join("pid");
    fs::write(
        &binary,
        format!(
            r#"#!/usr/bin/python3
import signal,sys,os,pathlib
assert sys.argv[1:4]==['-b','127.0.0.1','-p']
assert sys.argv[5:]==['--telemetry','off']
assert os.environ['EMULATOR_TELEMETRY']=='off'
def finish(*_):
    pathlib.Path('{}').touch()
    sys.exit(0)
signal.signal(signal.SIGTERM,finish)
pathlib.Path('{}').write_text(str(os.getpid()))
(pathlib.Path.home()/'.aws/emulator'/sys.argv[4]).mkdir(parents=True)
signal.pause()
"#,
            stopped.display(),
            marker.display()
        ),
    )?;
    fs::set_permissions(&binary, fs::Permissions::from_mode(0o700))?;
    let wait = Duration::from_secs(3);
    assert_eq!(discover(root.path().as_os_str(), &binary)?, binary);
    let mut owner = Official::start(&binary, wait, async |p| Ok(p.is_dir())).await?;
    let path = owner.directory().to_owned();
    let other = Official::start(&binary, wait, async |p| Ok(p.is_dir())).await?;
    assert_ne!(other.directory(), path);
    other.stop(wait).await?;
    assert!(stopped.exists() && path.exists());
    owner.check()?;
    owner.stop(wait).await?;
    assert!(!path.exists());

    // Restart the same executable after both owners have shut down.
    fs::remove_file(&stopped)?;
    let mut restarted = Official::start(&binary, wait, async |p| Ok(p.is_dir())).await?;
    let restarted_path = restarted.directory().to_owned();
    restarted.check()?;
    assert!(!stopped.exists());
    restarted.stop(wait).await?;
    assert!(stopped.exists() && !restarted_path.exists());

    let err = Official::start(&binary, wait, async |p| {
        ensure!(!p.is_dir(), "failed probe");
        Ok(false)
    })
    .await
    .err()
    .context("expected startup failure")?;
    assert_eq!(err.to_string(), "failed probe");
    assert!(
        !Path::new("/proc")
            .join(fs::read_to_string(&marker)?)
            .exists()
    );
    assert!(
        Official::start(&binary, Duration::from_millis(50), async |_| {
            std::future::pending().await
        })
        .await
        .is_err()
    );
    // Cancel while the probe is pending, after the child reported its own PID.
    let (ready, mut notified) = tokio::sync::mpsc::channel(1);
    let profile = tokio::select! {
        _ = Official::start(&binary, wait, async |p| {
            if p.is_dir() {
                ready.send(p.to_owned()).await?;
                std::future::pending::<()>().await;
            }
            Ok(false)
        }) => panic!("start finished before cancellation"),
        profile = notified.recv() => profile.context("missing profile")?,
    };
    assert!(!profile.exists());
    assert!(
        !Path::new("/proc")
            .join(fs::read_to_string(&marker)?)
            .exists()
    );
    let script = fs::read_to_string(&binary)?.replace("SIGTERM,finish", "SIGTERM,signal.SIG_IGN");
    fs::write(&binary, script)?;
    let stubborn = Official::start(&binary, wait, async |p| Ok(p.is_dir())).await?;
    let pid = fs::read_to_string(&marker)?;
    stubborn.stop(Duration::from_millis(30)).await?;
    assert!(!Path::new("/proc").join(pid).exists());
    fs::write(&binary, "#!/bin/sh\nexit 12\n")?;
    let err = Official::start(&binary, wait, async |_| Ok(false))
        .await
        .err()
        .context("expected exit")?;
    assert!(err.to_string().contains("12"));
    Ok(())
}

#[tokio::test]
#[expect(
    clippy::disallowed_methods,
    reason = "temporary private support directory"
)]
async fn restart() -> Result<()> {
    let root = tempfile::Builder::new()
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir()?;
    let store = Store::open(root.path())?;
    let p = Setting::Parameter {
        region: "us-west-2".into(),
        input: json!({"Name":"/test","Type":"String","Value":"sample"}),
    };
    store.save(&Setting::Shield)?;
    store.save(&p)?;
    let oversized = Setting::Parameter {
        region: "us-west-2".into(),
        input: json!({"Name":"/test","Type":"String","Value":"x".repeat(1 << 20)}),
    };
    let mut retry = Replay::begin(Store::open(root.path())?, |s| s == "ssm")?;
    assert!(!retry.attempt(async |_| Reply::Retry).await);
    let error = retry.changed(&oversized, false).unwrap_err();
    assert_eq!(error.to_string(), "setting exceeds 1 MiB");
    assert!(store.load()?.iter().any(|s| matches!(
        s, Setting::Parameter { region, input }
            if region == "us-west-2" && input["Name"] == "/test" && input["Value"] == "sample"
    )));
    assert!(
        retry
            .attempt(async |_| panic!("superseded parameter replayed"))
            .await
    );
    drop(store);
    let key = root.path().join("settings.key");
    let backup = root.path().join("backup");
    fs::rename(&key, &backup)?;
    assert!(Store::open(root.path()).is_err());
    assert!(!key.exists());
    fs::rename(backup, key)?;
    let store = Store::open(root.path())?;
    let mut replay = Replay::begin(Store::open(root.path())?, |_| true)?;
    assert!(!replay.attempt(async |_| Reply::Offline).await);
    assert!(
        !replay
            .attempt(async |s| match s {
                Setting::Shield => Reply::ExistingSubscription,
                _ => Reply::Retry,
            })
            .await
    );
    assert!(
        replay
            .attempt(async |s| {
                assert!(matches!(s, Setting::Parameter { .. }));
                Reply::ExistingParameter("other".into())
            })
            .await
    );
    assert_eq!(replay.refused.len(), 1);
    let mut next = Replay::begin(Store::open(root.path())?, |s| s == "ssm")?;
    assert!(
        next.attempt(async |s| {
            assert!(matches!(s, Setting::Parameter { .. }));
            Reply::ExistingParameter("sample".into())
        })
        .await
            && next.refused.is_empty()
    );
    let mut late = Replay::begin(Store::open(root.path())?, |s| s == "ssm")?;
    assert!(!late.attempt(async |_| Reply::Retry).await);
    late.changed(&p, true)?;
    assert!(
        late.attempt(async |_| panic!("deleted parameter replayed"))
            .await
    );
    store.remove(&p)?;
    assert!(matches!(&store.load()?[..], [Setting::Shield]));
    let path = fs::read_dir(root.path().join("settings"))?
        .next()
        .unwrap()?
        .path();
    let mut bytes = fs::read(&path)?;
    bytes[12] ^= 1;
    fs::write(path, bytes)?;
    assert!(Replay::begin(Store::open(root.path())?, |_| true).is_err());
    Ok(())
}

#[tokio::test]
async fn update_during_retry_survives_restart_in_its_region() -> Result<()> {
    let root = tempfile::Builder::new()
        .permissions(fs::Permissions::from_mode(0o700))
        .tempdir()?;
    let parameter = |region: &str, value: &str| Setting::Parameter {
        region: region.into(),
        input: json!({"Name":"/shared","Type":"String","Value":value}),
    };
    let store = Store::open(root.path())?;
    store.save(&parameter("us-east-1", "east"))?;
    store.save(&parameter("us-west-2", "west"))?;
    let mut replay = Replay::begin(store, |s| s == "ssm")?;
    assert!(!replay.attempt(async |_| Reply::Retry).await);
    replay.changed(&parameter("us-west-2", "updated"), false)?;

    async fn sent(replay: &mut Replay) -> Vec<(String, String)> {
        let mut records = Vec::new();
        let complete = replay
            .attempt(async |s| {
                let Setting::Parameter { region, input } = s else {
                    panic!("unexpected subscription")
                };
                records.push((region.clone(), input["Value"].as_str().unwrap().to_owned()));
                Reply::Created
            })
            .await;
        assert!(complete);
        records.sort();
        records
    }

    let east = ("us-east-1".to_owned(), "east".to_owned());
    assert_eq!(sent(&mut replay).await, std::slice::from_ref(&east));
    drop(replay);
    let mut restarted = Replay::begin(Store::open(root.path())?, |s| s == "ssm")?;
    assert_eq!(
        sent(&mut restarted).await,
        [east, ("us-west-2".into(), "updated".into())]
    );
    assert!(sent(&mut restarted).await.is_empty());
    Ok(())
}
