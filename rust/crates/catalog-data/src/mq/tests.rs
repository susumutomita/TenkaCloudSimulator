use super::{data::check, replay::earlier};
use base64::{Engine as _, engine::general_purpose::STANDARD};
use tenka_sim_aws_catalog::raw::json_object;

fn xml(text: &str) -> String {
    match check("ACTIVEMQ", &STANDARD.encode(text)) {
        Ok(()) => "accepted".into(),
        Err(failure) => failure.fault.message,
    }
}

/// What the reference decoder accepts beyond the usual parsers, and what it
/// refuses.
#[test]
fn documents_are_read_as_the_reference_reads_them() {
    const OPEN: &str = r#"<broker xmlns="http://activemq.apache.org/schema/core""#;
    const PREFIX: &str = r#"<a:broker xmlns:a="http://activemq.apache.org/schema/core""#;
    let inside = |text: &str| xml(&format!("{OPEN}>{text}</broker>"));
    for text in [
        "",
        "<a/><b x='1' x='2'y=\"&lt;&#x41;&#65;\"/>",
        "]] ><![CDATA[]]]]>&amp;",
        "<?xml version='1.0' encoding='utf-8'?>",
        "<?x a?b?>\r\n<!-- - -->",
        "<a:/><:a/>&#xD800;",
    ] {
        assert_eq!(inside(text), "accepted", "{text}");
    }
    assert_eq!(xml(&format!("\u{feff} {PREFIX}/><!---->\n")), "accepted");
    for text in [
        "<a>",
        "</a>",
        "<a></b>",
        "<a:b:c/>",
        "<a x=1/>",
        "<a x/>",
        "<a x='<'/>",
        "<1/>",
        "< a/>",
        "]]>",
        "&unknown;",
        "&lt",
        "&#0;",
        "&#;",
        "&#X41;",
        "&#x110000;",
        "\u{1}",
        "<!-- -- -->",
        "<![CDATA[",
        "<!DOCTYPE",
        "<?xml version='1.1'?>",
        "<?xml encoding='latin1'?>",
    ] {
        assert_eq!(inside(text), "Data is not well-formed XML.", "{text}");
    }
    for text in ["<!DOCTYPE a>", "<!>'>' <!-- > --> < >>", "<!DOCTYPE"] {
        let expected = if text == "<!DOCTYPE" {
            "Data is not well-formed XML."
        } else {
            "XML directives such as DOCTYPE are not accepted."
        };
        assert_eq!(xml(text), expected, "{text}");
    }
    let root = "The ActiveMQ document must have one <broker> root in the http://activemq.apache.org/schema/core namespace.";
    for text in [
        "<broker/>",
        &format!("{OPEN}/><a>"),
        r#"<b:broker xmlns="http://activemq.apache.org/schema/core"/>"#,
    ] {
        assert_eq!(xml(text), root, "{text}");
    }
    assert_eq!(
        xml(&format!("{OPEN}/><![CDATA[x]]>")),
        "Text outside the <broker> root is not accepted."
    );
    assert_eq!(
        xml(" <!-- -->"),
        "The ActiveMQ document has no <broker> root."
    );
}

/// The hashes come from broker rows that two earlier releases stored for these
/// requests. A changed identity would turn a repeated request into a conflict.
#[test]
fn brokers_of_earlier_releases_keep_their_replay() {
    for (member, position, stored) in [
        (
            r#""BrokerName":"zone-utc","Users":[{"Username":"alice1"}],"MaintenanceWindowStartTime":{"DayOfWeek":"MONDAY","TimeOfDay":"01:00","TimeZone":"UTC"}"#,
            0,
            "e515a4ee0681603ba3006d1934301d4b5f306732e1cab24ceefddb1dfed26c9a",
        ),
        (
            r#""BrokerName":"zone-empty","Users":[{"Username":"alice1"}],"MaintenanceWindowStartTime":{"DayOfWeek":"MONDAY","TimeOfDay":"01:00","TimeZone":""}"#,
            0,
            "d2bbb688de6e96ab5816e0529d1694d90bea6707c1b94e46d0a91ba30adf829b",
        ),
        (
            r#""BrokerName":"legacy-plain","Users":[{"Username":"alice1"}]"#,
            1,
            "edf8a19f69a62ea86285a157a47775b74d84fab8bb77defa35dc94bc93c3b322",
        ),
        (
            r#""BrokerName":"legacy-defaults","Users":[{"Username":"alice1","ConsoleAccess":false}],"AuthenticationStrategy":"SIMPLE","AutoMinorVersionUpgrade":true"#,
            1,
            "173993b7e270bfe3a42bf344f741643529fdb8738051e0f1f4992385e967b5da",
        ),
    ] {
        let request = format!(
            r#"{{"EngineType":"ACTIVEMQ","EngineVersion":"5.17.6","HostInstanceType":"mq.t3.micro","DeploymentMode":"SINGLE_INSTANCE","PubliclyAccessible":false,"SubnetIds":["subnet-1"],{member}}}"#
        );
        let hashes = json_object(request.as_bytes()).and_then(|request| earlier(&request));
        assert_eq!(
            hashes.expect("a readable request")[position],
            stored,
            "{member}"
        );
    }
}
