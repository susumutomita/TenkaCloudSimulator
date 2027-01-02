//! Builds with an engine that isolates nothing, so they use only loopback
//! ports that are free and files below a directory of the test.
use super::*;
use std::{io::Write, os::unix::fs::PermissionsExt, path::Path};
use zip::write::SimpleFileOptions;

const IMAGE: &str = "sha256:00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff";

fn engine(dir: &Path) -> String {
    let place = dir.display();
    let script = format!(
        r#"#!/bin/sh
case "$1" in
image)
  [ "$5" = tides:1 ] && echo {IMAGE} && exit
  echo "No such image: $5" >&2; exit 1 ;;
run)
  for source; do :; done
  for arg; do [ "$arg" = "$source" ] || printf '%s\n' "$arg" >> '{place}/run'; done
  echo $$ > '{place}/pid'
  export HOME='{place}'
  exec node -e "const all = JSON.parse; JSON.parse = text => all(String(text).split('/codebuild/').join('{place}/'));
$(printf %s "$source" | sed 's#/codebuild/#{place}/#g')" ;;
cp) tar -C '{place}/output/src/src' -cf - . ;;
rm)
  echo "$*" > '{place}/rm'
  kill -9 "$(cat '{place}/pid')" ;;
esac
"#
    );
    let path = dir.join("engine");
    std::fs::write(&path, script).unwrap();
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o700)).unwrap();
    path.to_str().unwrap().into()
}

fn options(engine: &str) -> Options {
    Options {
        engine: engine.into(),
        images: vec!["aws/codebuild/*=tides:1".into()],
        ..Options::default()
    }
}

/// A real container has a loopback of its own.
fn free(_: u16) -> u16 {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    listener.local_addr().unwrap().port()
}

fn source(files: &[(&str, &str)]) -> Vec<u8> {
    let mut archive = zip::ZipWriter::new(std::io::Cursor::new(Vec::new()));
    for (name, text) in files {
        let options = SimpleFileOptions::default().unix_permissions(0o755);
        archive.start_file(*name, options).unwrap();
        archive.write_all(text.as_bytes()).unwrap();
    }
    archive.finish().unwrap().into_inner()
}

const SPEC: &str = r#"version: 0.2
env:
  variables: {TIDE: low, KEPT: spec}
  parameter-store: {KEY: /tides/key}
  secrets-manager: {MOON: "tides/moon:user"}
  exported-variables: [HIGHEST, TIDE]
phases:
  install:
    commands:
      - ./measure.sh > high.txt
      - export HIGHEST=$(cat high.txt); cd out
  build:
    commands:
      - echo "key $KEY moon $MOON in ${PWD##*/}, tide $TIDE"
      - |
        node -e '
        const get = (url, options) => new Promise((done, failed) => require(url.split(":")[0]).request(url, options, answer => {
          let text = ""; answer.on("data", part => text += part).on("end", () => done(answer.statusCode + " " + text));
        }).on("error", failed).end());
        (async () => {
          const role = process.env.AWS_CONTAINER_CREDENTIALS_FULL_URI, token = process.env.AWS_CONTAINER_AUTHORIZATION_TOKEN;
          console.log("without a token", await get(role, {}));
          const session = JSON.parse((await get(role, { headers: { authorization: token } })).slice(4));
          console.log("role", session.RoleArn, session.AccessKeyId);
          const headers = { authorization: "AWS4-HMAC-SHA256 Credential=" + session.AccessKeyId, "x-amz-security-token": session.Token };
          const ca = require("fs").readFileSync(process.env.AWS_CA_BUNDLE);
          console.log("object", await get(process.env.AWS_ENDPOINT_URL + "/tides/note.txt", { headers, ca }));
        })();'
      - head -c 9000000 /dev/zero > large.bin; exit 3
  post_build:
    commands:
      - echo "after a failure $CODEBUILD_BUILD_SUCCEEDING $HIGHEST"
artifacts:
  files: ["**/*"]
  base-directory: out
"#;

#[tokio::test]
async fn a_build_runs_its_phases_as_its_service_role() {
    let dir = tempfile::tempdir().unwrap();
    let harbour = Harbour {
        lifetime: Duration::from_secs(3600),
        ..Harbour::default()
    };
    let measure = "#!/bin/sh\nmkdir -p out && echo north > out/first && ln out/first out/second && echo north\n";
    harbour.objects.lock().unwrap().extend([
        (
            "/tides/source.zip".into(),
            source(&[("buildspec.yml", SPEC), ("measure.sh", measure)]),
        ),
        ("/tides/note.txt".into(), b"deep water".into()),
    ]);
    let stand = Stand::new(options(&engine(dir.path())), harbour, free).await;
    let id = stand.start(
        1,
        r#"{"environment": {"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0", "computeType": "BUILD_GENERAL1_SMALL",
            "environmentVariables": [{"name": "TIDE", "value": "high"}]},
          "source": {"type": "S3", "location": "tides/source.zip"},
          "artifacts": {"type": "S3", "location": "tides", "path": "/built/", "name": "all", "namespaceType": "BUILD_ID"}}"#,
    );
    let course = stand.ended(&id).await;
    let log = stand.harbour.log();
    // A failed BUILD still runs POST_BUILD and uploads.
    assert_eq!(course.status, "FAILED", "{log}");
    let failed = failures(&course);
    assert!(
        failed.len() == 1
            && failed[0].starts_with("BUILD FAILED")
            && failed[0].ends_with("exit status 3"),
        "{failed:?}\n{log}"
    );
    let exported = course.exported.iter().map(|e| (&*e.name, &*e.value));
    assert_eq!(
        exported.collect::<Vec<_>>(),
        [("HIGHEST", "north"), ("TIDE", "high")]
    );
    for line in [
        "key *** moon *** in out, tide high",
        "without a token 404 not found",
        &format!("role {ROLE} ***"),
        "object 200 deep water",
        "after a failure 0 north",
        "Phase complete: FINALIZING State: SUCCEEDED",
    ] {
        assert!(log.contains(line), "no {line:?} in\n{log}");
    }
    assert!(!log.contains("-secret") && !log.contains("tide-session"));
    let uuid = id.split_once(':').unwrap().1;
    let objects = stand.harbour.objects.lock().unwrap();
    let object = |name: &str| objects[&format!("/tides/built/{uuid}/all/{name}")].clone();
    assert_eq!(
        (object("first"), object("second")),
        (b"north\n".into(), b"north\n".into())
    );
    assert_eq!(object("large.bin").len(), 9_000_000);
    let run = std::fs::read_to_string(dir.path().join("run")).unwrap();
    let want = format!(
        "run\n--interactive\n--rm\n--pull=never\n--name\ntenkacloud-build-{uuid}\n--network\nnone\n--user\n0\n--entrypoint\nnode\n{IMAGE}\n-e\n"
    );
    assert_eq!(run, want);
    assert!(dir.path().join(".pki/nssdb/cert9.db").exists());
    let told = stand.harbour.told.lock().unwrap();
    assert_eq!(told[0], "Build tides 00000001: phase PROVISIONING false");
    assert!(
        told.last()
            .unwrap()
            .contains("FAILED, because Error while executing command")
    );
}

#[tokio::test]
async fn a_build_ends_with_its_stop_and_with_the_simulator() {
    let dir = tempfile::tempdir().unwrap();
    // Every session is too short to hand out twice.
    let harbour = Harbour {
        lifetime: Duration::from_secs(60),
        ..Harbour::default()
    };
    let stand = Stand::new(options(&engine(dir.path())), harbour, free).await;
    let project = r#"{"environment": {"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0"},
        "source": {"type": "NO_SOURCE", "buildspec": "version: 0.2\nphases: {build: {commands: ['echo begun; sleep 600'], finally: ['echo never']}}"},
        "artifacts": {"type": "NO_ARTIFACTS"}}"#;
    let building = |course: &Course| course.phases.last().is_some_and(|p| p.kind == "BUILD");
    let first = stand.start(1, project);
    stand.until(&first, building).await;
    stand.builds.stop(&first);
    let course = stand.ended(&first).await;
    assert_eq!(failures(&course), ["BUILD STOPPED "]);
    assert!(course.status == "STOPPED" && !stand.harbour.log().contains("never"));
    let removed = std::fs::read_to_string(dir.path().join("rm")).unwrap();
    assert!(removed.starts_with("rm --force --volumes tenkacloud-build-00000001"));
    let second = stand.start(2, project);
    stand.until(&second, building).await;
    stand.builds.close().await;
    assert_eq!(stand.course(&second).status, "FAULT");
}

#[tokio::test]
async fn options_are_refused_in_the_order_of_their_checks() {
    let dir = tempfile::tempdir().unwrap();
    let engine = engine(dir.path());
    let office = || Arc::new(Office(Mutex::new(Connection::open_in_memory().unwrap())));
    let host = |text: &str| Options {
        hosts: vec![text.into()],
        ..options(&engine)
    };
    for (want, options) in [
        (
            "require --build-engine",
            Options {
                engine: String::new(),
                ..options("")
            },
        ),
        ("absolute path of a Docker", options("engine")),
        (
            "other than host",
            Options {
                network: "host".into(),
                ..options(&engine)
            },
        ),
        (
            "at least one --build-image",
            Options {
                images: vec![],
                ..options(&engine)
            },
        ),
        (
            "No such image: other:2",
            Options {
                images: vec!["a=other:2".into()],
                ..options(&engine)
            },
        ),
        (
            "once for each name",
            Options {
                images: vec!["a=tides:1".into(), "a=tides:1".into()],
                ..options(&engine)
            },
        ),
        (
            "--build-host must be",
            host("tides.example.test=http://127.0.0.1:9000,/ca.pem"),
        ),
        (
            "--build-host must be",
            host("tides.example.test=https://127.0.0.1:9000/path,/ca.pem"),
        ),
        (
            "--build-host must be",
            host("tides.example.test=https://127.0.0.1:9000"),
        ),
        (
            "--build-host must be",
            host("*.example.test=https://127.0.0.1:9000,/ca.pem"),
        ),
        (
            "service on 127.0.0.1",
            host("tides.example.test=https://192.0.2.1:9000,/ca.pem"),
        ),
    ] {
        let routes: Arc<Harbour> = Arc::default();
        let error = Setup::new(options, Some(routes), office()).await.err();
        assert!(
            error.as_ref().is_some_and(|e| e.contains(want)),
            "{want}: {error:?}"
        );
    }
    let alone = Setup::new(options(&engine), None, office()).await.err();
    assert!(
        alone
            .unwrap()
            .starts_with("--build-engine requires CodeBuild builds in tenka")
    );
    let none = Setup::new(Options::default(), None, office()).await;
    assert!(matches!(none, Ok(None)));
}
