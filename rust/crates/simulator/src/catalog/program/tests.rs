use super::*;
fn args(code: &str) -> Vec<String> {
    ["python3", "-c", code, "from-argv"]
        .map(str::to_string)
        .to_vec()
}
#[test]
fn native_exit_status_begin_and_logs() {
    let native = Native::new().unwrap();
    let owner = Row {
        arn: "task".to_string(),
        parent: "cluster".into(),
        region: "us-east-1".into(),
        ..Row::default()
    };
    let slot = Worker::default();
    for code in [0, 42, -1] {
        let (logs, end) = slot.run_container(
            &owner,
            &args(&format!(
                "import sys,os\nprint(sys.argv,os.getenv('TASK'))\nsys.exit({code})"
            )),
            BTreeMap::from([("TASK".into(), "local".into())]),
            |_| Ok(&native),
            |line| panic!("{line}"),
            |guest| {
                assert_eq!(guest.arn, "task");
                assert_eq!(guest.parent, "cluster");
                assert!(!guest.cancelled());
                Ok(())
            },
        );
        assert_eq!(end.exit, Some(code & 255), "{end:?}");
        assert!(end.began);
        assert_eq!(
            String::from_utf8_lossy(&logs),
            "['-c', 'from-argv'] local\n"
        );
        slot.stop_guest(|_| panic!("finished guest still visible"));
    }
    let (logs, end) = slot.run_container(
        &owner,
        &args("print('should never run')"),
        BTreeMap::new(),
        |_| Ok(&native),
        |line| panic!("{line}"),
        |_| Err(ChangeError::NotStarted("log stream refused".into())),
    );
    assert!(logs.is_empty() && !end.began);
    assert_eq!(
        end.reason,
        "ResourceInitializationError: log stream refused"
    );
    let (logs, end) = slot.run_container(
        &owner,
        &args("print('should never run')"),
        BTreeMap::new(),
        |g| {
            slot.stop_guest(|g| g.region == "us-west-2");
            assert!(!g.cancelled());
            slot.stop_guest(|g| g.arn == "task");
            assert!(g.cancelled());
            Ok(&native)
        },
        |line| panic!("{line}"),
        |_| panic!("cancelled before begin"),
    );
    assert!(logs.is_empty() && !end.began && end.exit.is_none());
    assert_eq!(
        end.reason,
        "The program was stopped by a request or with the simulator."
    );
    native.close();
}
#[test]
fn worker_stops_registered_guests_and_remembers_shutdown() {
    let w = Worker::default();
    let row = Row::default();
    let mut message = String::new();
    let (_, end) = w.run_container(
        &row,
        &args(""),
        BTreeMap::new(),
        |_| Err(StartError::Failed("unavailable".into())),
        |line| message = line.into(),
        |_| unreachable!(),
    );
    assert!(end.r#final);
    assert_eq!(
        message,
        "The interpreter for a container could not start: unavailable"
    );
    let (_, end) = w.run_container(
        &row,
        &args(""),
        BTreeMap::new(),
        |_| Err(StartError::Deadline),
        |_| unreachable!(),
        |_| unreachable!(),
    );
    assert!(end.reason.contains("30s"));
    for first in [true, false] {
        let (_, end) = w.run_container(
            &row,
            &args(""),
            BTreeMap::new(),
            |g| {
                assert!(first);
                assert!(!g.cancelled());
                w.stop();
                assert!(g.cancelled());
                Err(StartError::Failed("cancelled".into()))
            },
            |_| unreachable!(),
            |_| unreachable!(),
        );
        assert!(!end.began && end.reason.contains("stopped by a request"));
    }
}
