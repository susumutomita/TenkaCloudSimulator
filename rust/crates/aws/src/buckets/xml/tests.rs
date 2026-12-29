use super::region;

#[test]
fn reads_one_configuration_and_preserves_xml_validation() {
    let child = "<p:LocationConstraint>us-west-2</p:LocationConstraint>";
    let doc =
        format!("<x:CreateBucketConfiguration a='1' a='>'>{child}</x:CreateBucketConfiguration>");
    for suffix in ["", "trailing", "<next/>", "<!--"] {
        assert_eq!(
            region(format!("{doc}{suffix}").as_bytes()).unwrap(),
            "us-west-2"
        );
    }
    for malformed in [
        doc.replace("</p:", "</q:"),
        doc.replace("a='>'", "a='&bad;'"),
        doc.replace("a='>'", "a=unquoted"),
        doc.replace("a='>'", "a='<'"),
        doc.replace("us-west-2", "&bad;"),
        format!("<?xml version='1.1'?>{doc}"),
        format!("<?xml version='1.0' encoding='ISO-8859-1'?>{doc}"),
        format!("<other/>{doc}"),
    ] {
        assert_eq!(
            region(malformed.as_bytes()).unwrap_err().code,
            "MalformedXML"
        );
    }
}
