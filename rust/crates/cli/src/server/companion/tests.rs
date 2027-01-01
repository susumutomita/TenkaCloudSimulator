#![expect(clippy::disallowed_methods, reason = "the engine of a test")]
use super::*;
use std::os::unix::fs::PermissionsExt;

/// A process that another test starts can hold a script open for writing, and then
/// nobody can run it.
static TURN: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());

struct Computer {
    directory: tempfile::TempDir,
    environment: Environment,
}

impl Computer {
    fn new() -> Self {
        let directory = tempfile::tempdir().unwrap();
        let environment = Environment {
            path: directory.path().into(),
            ..Environment::default()
        };
        Self {
            directory,
            environment,
        }
    }

    fn engine(&self) -> PathBuf {
        self.directory.path().join("docker")
    }

    fn write(&self, script: &str) {
        std::fs::write(self.engine(), format!("#!/bin/sh\n{script}\n")).unwrap();
        let mode = std::fs::Permissions::from_mode(0o700);
        std::fs::set_permissions(self.engine(), mode).unwrap();
    }

    async fn choose(
        &self,
        choice: &Choice,
        change: impl FnOnce(&mut Companion),
    ) -> (Choice, String) {
        let mut start = Companion {
            emulator: clean("/tide/9328/"),
            buildable: true,
            runnable: true,
            ..Companion::default()
        };
        change(&mut start);
        let (mut choice, mut told) = (choice.clone(), String::new());
        let mut tell = |line: &str| {
            told += line;
            told += "\n";
            Ok(())
        };
        start
            .choose(&mut choice, &self.environment, &mut tell)
            .await
            .unwrap();
        (choice, told)
    }
}

#[tokio::test]
async fn the_simulator_chooses_what_the_operator_leaves_open() {
    let _turn = TURN.lock().await;
    let mut computer = Computer::new();
    let none = Choice::default();
    let (without, text) = computer.choose(&none, |_| {}).await;
    assert!(without.builds.engine.is_empty() && without.functions.engine.is_empty());
    assert!(text.contains(r#"can run: exec: "docker": executable file not found in $PATH"#));
    computer.write("echo the daemon is away >&2; exit 1");
    let (away, text) = computer.choose(&none, |_| {}).await;
    assert_eq!(away, without);
    assert!(text.contains("docker: exit status 1: the daemon is away\n"));

    computer.write(r#"[ "$1" = version ] && echo 29.0.0"#);
    let engine = computer.engine().display().to_string();
    let (open, text) = computer.choose(&none, |_| {}).await;
    let functions = Containers {
        engine: engine.clone(),
        network: "bridge".into(),
        later: true,
        ..Containers::default()
    };
    let builds = Containers {
        privileged: true,
        ..functions.clone()
    };
    let all = Choice {
        support: "/tide/9328.tenkacloud".into(),
        hosts: vec!["*=direct".into()],
        builds,
        functions,
    };
    assert_eq!(open, all);
    assert_eq!(text.lines().count(), 7, "{text}");

    let own = Choice {
        support: "/tide/own".into(),
        hosts: vec!["api.example.com=direct".into()],
        functions: Containers {
            engine: "/tide/podman".into(),
            ..Containers::default()
        },
        ..Choice::default()
    };
    assert_eq!(computer.choose(&own, |_| {}).await.0, own);
    let (plain, text) = computer
        .choose(&none, |c| (c.privilege, c.runnable) = (true, false))
        .await;
    assert!(plain.builds.engine == engine && !plain.builds.privileged);
    assert!(plain.functions.engine.is_empty() && !text.contains("privileged"));
    let (worker, _) = computer.choose(&none, |c| c.worker = true).await;
    assert!(worker.builds.engine.is_empty());

    // Another home directory does not hide the settings of the account.
    let home = tempfile::tempdir().unwrap();
    let settings = home.path().join(".docker");
    std::fs::create_dir(&settings).unwrap();
    computer.write(&format!(
        r#"[ "$DOCKER_CONFIG" = '{}' ]"#,
        settings.display()
    ));
    computer.environment.account = Some(home.path().into());
    let (found, text) = computer.choose(&none, |_| {}).await;
    assert_eq!(found.builds.settings, Some(settings));
    assert!(text.contains("because HOME is another directory"));
    computer.environment.named = true;
    assert!(
        computer
            .choose(&none, |_| {})
            .await
            .0
            .builds
            .engine
            .is_empty()
    );
}

#[tokio::test]
async fn the_emulator_gets_enough_memory() {
    const GIB: i64 = 1 << 30;
    let _turn = TURN.lock().await;
    let computer = Computer::new();
    let updated = computer.directory.path().join("updated");
    for (name, container, limit, swap, total, end, update, told) in [
        (
            "raised",
            "c0ffee",
            2,
            4,
            16,
            0,
            "update --memory 4294967296 --memory-swap 6442450944 c0ffee",
            "It now has 4096 MiB",
        ),
        (
            "without a swap limit",
            "c0ffee",
            2,
            -1,
            16,
            0,
            "update --memory 4294967296 --memory-swap -1 c0ffee",
            "It now has 4096 MiB",
        ),
        (
            "half of a small one",
            "c0ffee",
            2,
            2,
            6,
            0,
            "update --memory 3221225472 --memory-swap 3221225472 c0ffee",
            "It now has 3072 MiB",
        ),
        (
            "nothing to give",
            "c0ffee",
            2,
            4,
            4,
            0,
            "",
            "has only 2048 MiB of memory, and the container engine has no more",
        ),
        (
            "refused",
            "c0ffee",
            2,
            4,
            16,
            1,
            "update --memory 4294967296 --memory-swap 6442450944 c0ffee",
            "update --memory 4294967296 --memory-swap 6442450944 c0ffee",
        ),
        ("enough", "c0ffee", 6, 6, 16, 0, "", ""),
        ("no limit", "c0ffee", 0, 0, 16, 0, "", ""),
        ("no container", "", 2, 4, 16, 0, "", ""),
        ("two containers", "c0ffee\\ndecaf", 2, 4, 16, 0, "", ""),
        ("another host port", "decaf", 2, 4, 16, 0, "", ""),
    ] {
        let _ = std::fs::remove_file(&updated);
        let swap = if swap < 0 { swap } else { swap * GIB };
        let (limit, total) = (limit * GIB, total * GIB);
        computer.write(&format!(
            r#"case "$1" in
ps) [ "$*" = "ps --quiet --no-trunc --filter publish=9328" ] && printf '{container}' ;;
inspect) case "$4" in c0ffee) echo '{limit} {swap} 443 9328' ;; *) echo '{limit} {swap} 32768' ;; esac ;;
info) echo {total} ;;
update) echo "$*" >'{}'; exit {end} ;;
esac"#,
            updated.display()
        ));
        let engine = Engine {
            command: computer.engine(),
            settings: None,
        };
        let line = memory::give(Path::new("/tide/9328"), &engine)
            .await
            .unwrap_or_default();
        let sent = std::fs::read_to_string(&updated).unwrap_or_default();
        assert_eq!(sent.trim(), update, "{name}");
        assert!(
            line.contains(told) && line.is_empty() == told.is_empty(),
            "{name}: {line}"
        );
    }
}

#[test]
fn a_directory_has_one_text() {
    for (path, short) in [
        ("/tide/9328/", "/tide/9328"),
        ("/tide/./x/../9328//", "/tide/9328"),
        ("/../a", "/a"),
        ("../a", "../a"),
        ("", "."),
    ] {
        assert_eq!(clean(path), Path::new(short), "{path}");
    }
}
