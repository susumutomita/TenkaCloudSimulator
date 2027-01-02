use super::{
    course::{Course, IN_PROGRESS, STOPPED, TIMED_OUT},
    line::{CONTAINERS, Line, QUEUED, WORKING},
    pattern::{Location, image_option},
    spec::{self, OnFailure},
};

const BUILD: &str = "version: 0.2\nphases: {build: {commands: [echo]}}\n";

#[test]
fn a_buildspec_keeps_text_and_order() {
    let spec = spec::parse(
        r#"version: 0.2
env:
  shell: bash
  variables: {ONE: 1, EMPTY: "", YES: yes}
  parameter-store: {KEY: /sky}
  exported-variables: ONE
  git-credential-helper: yes
phases:
  build:
    on-failure: CONTINUE
    commands: |-
      echo one
      echo two
  install: {runtime-versions: {nodejs: 24}, commands: [echo first, 7], finally: [echo last]}
  post_build:
artifacts: {files: '**/*', base-directory: out, discard-paths: no}
cache: {paths: [a]}
"#,
    )
    .unwrap();
    assert_eq!(spec.shell, "bash");
    assert_eq!(spec.variables["ONE"], "1");
    assert_eq!(spec.variables["YES"], "yes");
    assert_eq!(spec.exported, ["ONE"]);
    assert_eq!(spec.phases[0].commands, ["echo first", "7"]);
    assert_eq!(spec.phases[0].finally, ["echo last"]);
    assert_eq!(spec.phases[2].commands, ["echo one\necho two"]);
    assert_eq!(spec.phases[2].on_failure, OnFailure::Continue);
    assert_eq!(spec.artifacts.unwrap().base, "out");
    assert_eq!(spec.notices.len(), 2);
    // A JSON buildspec is YAML.
    let json = r#"{"version":"0.2","phases":{"build":{"commands":"a\nb"}}}"#;
    assert_eq!(spec::parse(json).unwrap().phases[2].commands, ["a\nb"]);
}

#[test]
fn a_buildspec_outside_the_subset_is_refused_by_name() {
    let with = |text: &str| format!("{BUILD}{text}\n");
    for (text, want) in [
        (" \n".into(), "the build needs a buildspec"),
        ("[".into(), "the buildspec is not a YAML buildspec"),
        (
            "# nothing\n".into(),
            "the buildspec is not a YAML buildspec",
        ),
        ("text".into(), "the buildspec must be a plain YAML mapping"),
        (with("---\na: 1"), "the buildspec must be one YAML document"),
        (
            "version: 0.1\nphases: {}".into(),
            "the buildspec version must be 0.2",
        ),
        (
            "version: 0.2\n".into(),
            "the buildspec needs version and phases",
        ),
        (
            with("run-as: root"),
            "the buildspec key \"run-as\" is not supported by a container build",
        ),
        (
            with("version: 0.2"),
            "the buildspec repeats the key \"version\"",
        ),
        (
            with("env: {shell: zsh}"),
            "env/shell must be bash or /bin/sh",
        ),
        (
            with("env: {proxy: {}}"),
            "env/proxy is not supported by a container build",
        ),
        (
            with("env: {variables: {1A: x}}"),
            "env/variables holds the invalid variable name \"1A\"",
        ),
        (
            with("env: {variables: {A: }}"),
            "env/variables/A must be text",
        ),
        (
            with("env: {variables: &a {A: b}}"),
            "env/variables must be a plain YAML mapping",
        ),
        (
            with("env: {exported-variables: [AWS_REGION]}"),
            "env/exported-variables cannot export \"AWS_REGION\"",
        ),
        (
            with("artifacts: {name: x}"),
            "artifacts/files names no file",
        ),
        (
            with("artifacts: {files: x, discard-paths: maybe}"),
            "artifacts/discard-paths must be yes or no",
        ),
        (
            with("cache: {where: x}"),
            "cache/where is not a key of the buildspec reference",
        ),
        (
            "version: 0.2\nphases: {test: {}}".into(),
            "the buildspec phase \"test\" is not a build phase",
        ),
        (
            "version: 0.2\nphases: {build: {on-failure: RETRY}}".into(),
            "phases/build/on-failure is not supported by a container build",
        ),
        (
            "version: 0.2\nphases: {build: {runtime-versions: {}}}".into(),
            "phases/build/runtime-versions is not supported by a container build",
        ),
        (
            "version: 0.2\nphases: {build: {commands: {a: b}}}".into(),
            "phases/build/commands must be a list of text",
        ),
        (
            format!(
                "version: 0.2\nphases: {{build: {{commands: [{}",
                "[".repeat(5000)
            ),
            "the buildspec is not a YAML buildspec",
        ),
        (
            "x".repeat(spec::LIMIT + 1),
            "the buildspec is longer than the simulator limit of 262144 bytes",
        ),
    ] as [(String, &str); 24]
    {
        assert_eq!(spec::parse(&text).unwrap_err(), want, "{text:.60}");
    }
}

#[test]
fn locations_and_image_names_select() {
    for (pattern, yes, no) in [
        ("**/*", vec!["a", "a/b", "a/b/c"], vec![]),
        ("*", vec!["a"], vec!["a/b"]),
        (
            "./out/*.js",
            vec!["out/a.js"],
            vec!["out/a/b.js", "out/a.jsx"],
        ),
        (
            "a/**/z",
            vec!["a/z", "a/b/z", "a/b/c/z"],
            vec!["az", "a/bz"],
        ),
        ("a**", vec!["a", "ab/c"], vec!["b"]),
        ("a.c", vec!["a.c"], vec!["abc"]),
        ("**/a/**/b", vec!["a/b", "x/a/y/a/b"], vec!["xa/b"]),
    ] {
        let location = Location::new(pattern);
        for (names, want) in [(yes, true), (no, false)] {
            for name in names {
                assert_eq!(location.matches(name), want, "{pattern} {name}");
            }
        }
    }
    assert!(!Location::new(&"*a".repeat(200)).matches(&"a".repeat(199)));
    let options = ["aws/*", "aws/codebuild/*", "aws/codebuild/a", "other"];
    for (image, want) in [
        ("aws/codebuild/a", Some("aws/codebuild/a")),
        ("aws/codebuild/b", Some("aws/codebuild/*")),
        ("aws/x", Some("aws/*")),
        ("others", None),
    ] {
        assert_eq!(image_option(options, image), want);
    }
}

#[test]
fn a_course_reads_as_it_is_stored() {
    let mut course = Course::admitted(1000, true);
    assert_eq!(
        course.text(),
        r#"{"phases":[{"kind":"SUBMITTED","status":"SUCCEEDED","start":1000,"end":1000},{"kind":"QUEUED","status":"IN_PROGRESS","start":1000}]}"#
    );
    assert_eq!(course.latest(1000, 5), 1000 + 480 * 60_000);
    let view = course.view(5000, None, 4000);
    assert_eq!((view.status.as_str(), view.complete), (IN_PROGRESS, false));
    assert_eq!(view.current, "QUEUED");
    let view = course.view(5000, None, 5000);
    assert_eq!((view.status.as_str(), view.end), (TIMED_OUT, 5000));
    assert_eq!(view.phases[1].status, TIMED_OUT);
    let view = course.view(5000, Some(2000), 9000);
    assert_eq!((view.status.as_str(), view.end), (STOPPED, 2000));
    course.phases[1].end = 3000;
    course.phases[1].status = "SUCCEEDED".into();
    course.phases[1].message = "<a & b>".into();
    assert_eq!(course.latest(1000, 5), 3000 + 5 * 60_000);
    assert!(
        course
            .text()
            .contains(r#""message":"\u003ca \u0026 b\u003e""#)
    );
    assert_eq!(Course::read(&course.text()).unwrap(), course);
}

#[test]
fn builds_wait_for_their_turn_and_a_parent_gives_its_place() {
    let mut line = Line::default();
    let name = |n: usize| format!("p:{n}");
    for n in 0..WORKING {
        assert_eq!(line.admit(&name(n), ""), Ok(true));
    }
    for n in WORKING..WORKING + QUEUED {
        assert_eq!(line.admit(&name(n), ""), Ok(false));
    }
    // A full queue refuses, and keeps nothing of the build.
    assert!(line.admit("p:x", "").is_err());
    assert_eq!(line.release("p:x"), [""; 0]);
    // The first build that leaves lets the first one in.
    assert_eq!(line.release(&name(3)), [name(WORKING)]);
    // The first child takes the place of its parent, the second one waits.
    assert_eq!(line.release(&name(WORKING + 1)), [""; 0]);
    assert_eq!(line.release(&name(WORKING + 2)), [""; 0]);
    assert_eq!(line.admit("c:1", "AWSCodeBuild-0"), Ok(true));
    assert_eq!(line.admit("c:2", "AWSCodeBuild-0"), Ok(false));
    // The next child takes the place again, before its parent counts.
    assert_eq!(line.release("c:1"), ["c:2"]);
    assert_eq!(line.release("c:2"), [""; 0]);
}

#[test]
fn nested_builds_end_at_the_limit_of_containers() {
    let mut line = Line::default();
    for n in 0..WORKING {
        assert_eq!(line.admit(&format!("p:{n}-0"), ""), Ok(true));
    }
    let mut running = WORKING;
    'all: for level in 1.. {
        for n in 0..WORKING {
            let started = line.admit(
                &format!("p:{n}-{level}"),
                &format!("AWSCodeBuild-{n}-{}", level - 1),
            );
            if started != Ok(true) {
                break 'all;
            }
            running += 1;
        }
    }
    assert_eq!(running, CONTAINERS);
    // The children of a build that ends belong to the one that started it.
    assert_eq!(line.release("p:0-1").len(), 1);
}
