//! Native SSM command messages only. These tests do not dispatch any work.
use super::*;
use crate::{ec2::command_journal::Authority, parameters::wire::encode};

const SEND: &str = r#"{"DocumentName":"AWS-RunShellScript","InstanceIds":["i-0123456789abcdef0"],"Parameters":{"commands":["fixture"]}}"#;
const LIST: &str = r#"{"Filters":[{"key":"InvokedAfter","value":"2026-11-11T00:00:00.001Z"}]}"#;
const GET: &str =
    r#"{"CommandId":"01234567-89ab-4def-8123-456789abcdef","InstanceId":"i-0123456789abcdef0"}"#;

fn send(raw: &str) -> Request {
    let Some(Input::Send(request)) = decode("SendCommand", raw.as_bytes()) else {
        panic!("expected valid send")
    };
    request
}
fn append(raw: &str, field: &str) -> String {
    format!("{},{field}}}", raw.strip_suffix('}').unwrap())
}

#[test]
fn native_shapes_and_defaults() {
    let request = send(SEND);
    assert_eq!(request.timeout_seconds, 3600);
    assert_eq!(request.comment, "");
    let body = append(SEND, r#""Comment":"operation-1","TimeoutSeconds":30"#);
    let request = send(&body.replace(
        r#""i-0123456789abcdef0""#,
        r#""i-1123456789abcdef0","i-0123456789abcdef0""#,
    ));
    assert_eq!(request.timeout_seconds, 30);
    assert_eq!(request.comment, "operation-1");
    assert_eq!(
        request.instance_ids,
        ["i-0123456789abcdef0", "i-1123456789abcdef0"]
    );
    assert!(
        matches!(decode("GetCommandInvocation",GET.as_bytes()),Some(Input::Get{command_id,instance_id}) if command_id=="01234567-89ab-4def-8123-456789abcdef" && instance_id=="i-0123456789abcdef0")
    );
    assert!(
        matches!(decode("ListCommands",LIST.as_bytes()),Some(Input::List{invoked_after,next_token,max_results:50}) if invoked_after=="2026-11-11T00:00:00.001Z" && next_token.is_empty())
    );
    let paged = append(LIST, r#""MaxResults":1,"NextToken":"page""#);
    assert!(
        matches!(decode("ListCommands",paged.as_bytes()),Some(Input::List{next_token,max_results:1,..}) if next_token=="page")
    );
}
#[test]
fn strict_input_and_bounded_work() {
    for field in [
        r#""TimeoutSeconds":null"#,
        r#""Comment":null"#,
        r#""TimeoutSeconds":29"#,
        r#""TimeoutSeconds":0"#,
        r#""TimeoutSeconds":3601"#,
        r#""TimeoutSeconds":30.0"#,
        r#""ServiceRoleArn":"ignored""#,
        r#""comment":"wrong""#,
    ] {
        assert!(decode("SendCommand", append(SEND, field).as_bytes()).is_none());
    }
    for (a, b) in [
        (
            r#""i-0123456789abcdef0""#,
            r#""i-0123456789abcdef0","i-0123456789abcdef0""#,
        ),
        ("i-012", "i-01A"),
        (r#"{"commands":["fixture"]}"#, "null"),
        (r#"["fixture"]"#, "null"),
        (r#"["fixture"]"#, r#"["fixture",null]"#),
        (r#"["fixture"]"#, r#"["fixture"],"executionTimeout":["30"]"#),
        (r#"["fixture"]"#, r#"["fixture"],"\u0063ommands":["new"]"#),
    ] {
        assert!(decode("SendCommand", SEND.replace(a, b).as_bytes()).is_none());
    }
    let mut padded = SEND.as_bytes().to_vec();
    padded.resize(48 << 10, b' ');
    assert!(decode("SendCommand", &padded).is_some());
    padded.push(b' ');
    assert!(decode("SendCommand", &padded).is_none());
    let mut broken = SEND.as_bytes().to_vec();
    broken[SEND.find("fixture").unwrap()] = 0xff;
    assert!(decode("SendCommand", &broken).is_none());
    let deep = format!("{}1{}", "[".repeat(17), "]".repeat(17));
    assert!(
        decode(
            "SendCommand",
            SEND.replace(r#"["fixture"]"#, &deep).as_bytes()
        )
        .is_none()
    );
    assert!(decode("SendCommand", SEND.replace("fixture", r"\udc00").as_bytes()).is_some());
    assert!(decode("Unknown", GET.as_bytes()).is_none());
    for body in [
        GET.replace("-4def", "-5def"),
        GET.replace("i-0", "i-A"),
        append(GET, r#""InstanceId":"i-0123456789abcdef0""#),
    ] {
        assert!(decode("GetCommandInvocation", body.as_bytes()).is_none());
    }
}

#[test]
fn filters_and_time_boundaries() {
    for body in [
        "null".into(),
        "[]".into(),
        r#"{"Filters":null}"#.into(),
        format!("{LIST} {{}}"),
        append(LIST, r#""MaxResults":null"#),
        append(LIST, r#""NextToken":null"#),
        append(LIST, r#""MaxResults":0"#),
        append(LIST, r#""MaxResults":51"#),
        append(LIST, &format!(r#""NextToken":"{}""#, "界".repeat(171))),
        LIST.replace(r#""key""#, r#""key":"Status","key""#),
        LIST.replace("key", "Key"),
        r#"{"Filters":[["InvokedAfter","1970-01-01T00:00:00Z"]]}"#.into(),
        LIST.replace("InvokedAfter", "Status"),
    ] {
        assert!(decode("ListCommands", body.as_bytes()).is_none());
    }
    for (time, ok) in [
        ("bad", false),
        ("1969-12-31T23:59:59.999999999Z", false),
        ("1970-01-01T01:00:00+01:00", true),
        ("2025-01-01T1:01:01,01234567890Z", true),
    ] {
        let body = LIST.replace("2026-11-11T00:00:00.001Z", time);
        assert_eq!(decode("ListCommands", body.as_bytes()).is_some(), ok);
    }
}

#[test]
fn summary_seconds_and_exact_order() {
    let request = send(SEND);
    let wire = summary("id", &request, 1762819200123);
    assert_eq!(
        encode(&wire),
        r#"{"CommandId":"id","DocumentName":"AWS-RunShellScript","InstanceIds":["i-0123456789abcdef0"],"Parameters":{"commands":["fixture"]},"Comment":"","RequestedDateTime":1762819200.123,"TimeoutSeconds":3600}"#
    );
    assert!(encode(&summary("id", &request, 1000)).contains(r#""RequestedDateTime":1,"#));
}

#[test]
fn no_implied_exit_and_utc_dates() {
    let c = Command {
        command_id: "id".into(),
        request: send(SEND),
        authority: Authority {
            account: String::new(),
            region: String::new(),
            principal: String::new(),
            deployment: String::new(),
        },
        requested_at: 1,
        targets: vec![],
    };
    let mut o = Observed::default();
    assert!(invocation(&c, "instance", &o).is_none());
    o.state = State::Success;
    o.cleanup_required = true;
    assert!(invocation(&c, "instance", &o).is_none());
    o.cleanup_required = false;
    o.output_truncated = true;
    assert!(invocation(&c, "instance", &o).is_none());
    o.state = State::InProgress;
    assert_eq!(
        encode(&invocation(&c, "instance", &o).unwrap()),
        r#"{"CommandId":"id","InstanceId":"instance","DocumentName":"AWS-RunShellScript","Comment":"","Status":"InProgress","StatusDetails":"InProgress","ResponseCode":-1,"StandardOutputContent":"","StandardErrorContent":""}"#
    );
    o.state = State::Rejected;
    assert!(encode(&invocation(&c,"instance",&o).unwrap()).contains(r#""Status":"Failed","StatusDetails":"Delivery rejected without execution","ResponseCode":-1"#));
    o.started_at = 1000;
    o.finished_at = 2120;
    o.stdout = "result".into();
    o.stderr = "detail".into();
    o.output_truncated = false;
    for (state, status, exit) in [
        (State::Success, "Success", 0),
        (State::Failed, "Failed", 5),
        (State::TimedOut, "TimedOut", 9),
    ] {
        o.state = state;
        o.exit_code = exit;
        let v = serde_json::to_value(invocation(&c, "instance", &o).unwrap()).unwrap();
        assert_eq!(v["Status"], status);
        assert_eq!(v["ResponseCode"], exit);
        assert_eq!(v["StandardOutputContent"], "result");
        assert_eq!(v["StandardErrorContent"], "detail");
        assert_eq!(v["ExecutionStartDateTime"], "1970-01-01T00:00:01Z");
        assert_eq!(v["ExecutionEndDateTime"], "1970-01-01T00:00:02.12Z");
    }
}
