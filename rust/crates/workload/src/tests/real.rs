//! A build with a real engine. Opt-in, because it needs the engine and a local
//! image with node, bash, unzip and the AWS CLI. It pulls nothing.
use super::*;
use harbour::{Echo, listen};

const SPEC: &str = r#"version: 0.2
env:
  shell: bash
  exported-variables: [CLOSED, NOTE]
phases:
  build:
    commands:
      - set -e
      - aws s3 cp s3://tides/note.txt note.txt
      - export NOTE=$(cat note.txt)
      - aws s3 cp s3://tides/closed.txt /tmp/closed.txt && CLOSED=readable || CLOSED="refused with $?"
      - printf '%s\n' 'require("https").get(process.argv[2], a => a.pipe(process.stdout)).on("error", e => { console.error(e); process.exit(1); });' > /tmp/get.js
      - node /tmp/get.js https://mapped.example.test/now > now.txt
      - for i in 1 2 3 4 5; do node /tmp/get.js https://d1tide.cloudfront.net/ > site.txt && break || sleep 1; done
      - cat now.txt site.txt
      - cat /etc/resolv.conf > /dev/null; ls /sys/class/net
artifacts:
  files: ["*.txt"]
"#;

#[tokio::test]
#[ignore = "set TENKACLOUD_BUILD_ENGINE and TENKACLOUD_BUILD_IMAGE"]
async fn a_build_runs_in_a_container_of_a_real_engine() {
    let set = |name: &str| std::env::var(name).expect(name);
    let engine = set("TENKACLOUD_BUILD_ENGINE");
    let (mapped, ca) = listen(Arc::new(Echo)).await;
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("ca.pem");
    std::fs::write(&file, ca).unwrap();
    let harbour = Harbour {
        lifetime: Duration::from_secs(3600),
        ..Harbour::default()
    };
    let note = ("/tides/note.txt".into(), b"deep water".to_vec());
    harbour.objects.lock().unwrap().extend([note]);
    let site = ("d1tide.cloudfront.net".to_owned(), Arc::new(Echo) as _);
    harbour.sites.lock().unwrap().extend([site]);
    let options = Options {
        engine: engine.clone(),
        images: vec![format!("aws/codebuild/*={}", set("TENKACLOUD_BUILD_IMAGE"))],
        hosts: vec![format!(
            "mapped.example.test=https://{mapped},{}",
            file.display()
        )],
        ..Options::default()
    };
    let stand = Stand::new(options, harbour, |port| port).await;
    let project = |spec: &str| {
        serde_json::json!({
            "environment": {"type": "LINUX_CONTAINER", "image": "aws/codebuild/amazonlinux2023-x86_64-standard:5.0"},
            "source": {"type": "NO_SOURCE", "buildspec": spec},
            "artifacts": {"type": "S3", "location": "tides", "name": "out.zip", "packaging": "ZIP"},
        })
        .to_string()
    };
    let id = stand.start(3, &project(SPEC));
    let course = stand.ended(&id).await;
    let log = stand.harbour.log();
    assert_eq!(course.status, "SUCCEEDED", "{:?}\n{log}", failures(&course));
    let exported: Vec<_> = course.exported.iter().map(|e| &*e.value).collect();
    assert_eq!(exported, ["refused with 1", "deep water"], "{log}");
    for line in [
        &*format!("high water, asked as {mapped}"),
        "high water, asked as d1tide.cloudfront.net",
    ] {
        assert!(log.contains(line), "no {line:?} in\n{log}");
    }
    let archive = stand.harbour.objects.lock().unwrap()["/tides/out.zip"].clone();
    let archive = zip::ZipArchive::new(std::io::Cursor::new(archive)).unwrap();
    let mut names: Vec<_> = archive
        .file_names()
        .map(|name| name.unwrap().into_owned())
        .collect();
    names.sort();
    assert_eq!(names, ["note.txt", "now.txt", "site.txt"]);

    // StopBuild and the end of the simulator remove the container.
    let waits = project("version: 0.2\nphases: {build: {commands: [sleep 600]}}");
    let containers = || {
        let mut list = std::process::Command::new(&engine);
        list.args([
            "ps",
            "--all",
            "--quiet",
            "--filter",
            "name=tenkacloud-build-0000000[45]-",
        ]);
        String::from_utf8(list.output().unwrap().stdout).unwrap()
    };
    let building = |course: &Course| course.phases.last().is_some_and(|p| p.kind == "BUILD");
    let id = stand.start(4, &waits);
    stand.until(&id, building).await;
    assert_ne!(containers(), "");
    stand.builds.stop(&id);
    assert_eq!(stand.ended(&id).await.status, "STOPPED");
    assert_eq!(containers(), "");
    let id = stand.start(5, &waits);
    stand.until(&id, building).await;
    stand.builds.close().await;
    assert_eq!((&*stand.course(&id).status, &*containers()), ("FAULT", ""));
}

/// The engine gives this build control over its host.
#[tokio::test]
#[ignore = "set TENKACLOUD_BUILD_ENGINE and TENKACLOUD_DOCKER_IMAGE, which also has dockerd"]
async fn a_privileged_build_has_a_docker_daemon() {
    let set = |name: &str| std::env::var(name).expect(name);
    let options = Options {
        engine: set("TENKACLOUD_BUILD_ENGINE"),
        images: vec![format!(
            "aws/codebuild/*={}",
            set("TENKACLOUD_DOCKER_IMAGE")
        )],
        privileged: true,
        ..Options::default()
    };
    let harbour = Harbour {
        lifetime: Duration::from_secs(3600),
        ..Harbour::default()
    };
    let stand = Stand::new(options, harbour, |port| port).await;
    let project = |privileged: bool| {
        serde_json::json!({
            "environment": {"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0", "privilegedMode": privileged},
            "source": {"type": "NO_SOURCE", "buildspec": "version: 0.2
phases:
  build:
    commands:
      - printf 'FROM scratch\\nCOPY note.txt /\\n' > Dockerfile; echo tide > note.txt
      - docker build --tag tides:1 . && docker save tides:1 | tar -tf - | grep -c manifest.json
"},
            "artifacts": {"type": "NO_ARTIFACTS"},
        })
        .to_string()
    };
    for (number, privileged, status) in [(6, true, "SUCCEEDED"), (7, false, "FAILED")] {
        let id = stand.start(number, &project(privileged));
        let course = stand.ended(&id).await;
        let log = stand.harbour.log();
        assert_eq!(course.status, status, "{:?}\n{log}", failures(&course));
    }
    stand.builds.close().await;
}
