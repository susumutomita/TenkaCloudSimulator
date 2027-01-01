use super::data::check;
use base64::{Engine as _, engine::general_purpose::STANDARD};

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
