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

#[test]
fn directives_do_not_define_entities() {
    let doc = "<CreateBucketConfiguration><LocationConstraint>eu-west-1</LocationConstraint></CreateBucketConfiguration>";
    for subset in [
        "",
        "<!-- > -->",
        "<!ELEMENT CreateBucketConfiguration ANY>",
        "<!ENTITY unused 'a>b'>",
    ] {
        let input = format!("<!DOCTYPE CreateBucketConfiguration [{subset}]>{doc}");
        assert_eq!(region(input.as_bytes()).unwrap(), "eu-west-1");
    }
    let input = format!(
        "<!DOCTYPE CreateBucketConfiguration [<!ENTITY area 'eu-west-1'>]>{}",
        doc.replace("eu-west-1", "&area;")
    );
    assert_eq!(region(input.as_bytes()).unwrap_err().code, "MalformedXML");
}
