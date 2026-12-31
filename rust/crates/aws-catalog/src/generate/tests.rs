use super::*;

struct Source(u8);
impl Entropy for Source {
    fn fill(&mut self, bytes: &mut [u8]) -> Result<()> {
        bytes.fill(self.0);
        Ok(())
    }
}
#[test]
fn bounded_id_formats() {
    for (format, expected) in [
        ("name", "resource"),
        ("digits:4", "5555"),
        ("hex:4:prefix:", "prefix:ffff"),
        ("alnum:6", "333333"),
        ("base32:4", "7777"),
        (
            "uuid:prefix-",
            "prefix-ffffffff-ffff-4fff-bfff-ffffffffffff",
        ),
    ] {
        assert_eq!(
            Generator::parse(format)
                .unwrap()
                .issue("resource", &mut Source(255))
                .unwrap(),
            expected
        );
    }
    for format in [
        "name2",
        "digits:3",
        "digits:33",
        "digits:4:x",
        "uuidv7",
        "hex:65",
        "alnum:0",
        "base32:3",
    ] {
        assert!(Generator::parse(format).is_err());
    }
    assert_eq!(id::activation(&mut Source(35)).unwrap(), "jj999999");
}

#[test]
fn substitutions_are_literal_and_parent_fields_are_optional() {
    let mut entropy = Source(0);
    let mut env = Environment {
        account: "1234",
        principal: "inspector",
        region: "aws-global",
        now: OffsetDateTime::UNIX_EPOCH
            .replace_nanosecond(230_999_001)
            .unwrap(),
        entropy: &mut entropy,
    };
    let input = BTreeMap::from([("Name".to_owned(), Raw::String("ToKyO".into()))]);
    let row = Row {
        id: "{account}".into(),
        name: "main".into(),
        ..Row::default()
    };
    let parent = Row {
        id: "aaa".into(),
        name: "bbb".into(),
        ..Row::default()
    };
    assert_eq!(env.arn("arn:{partition}:svc:{region}:{account}:{id}/{name}/{parent}/{grandparent}/{parentName}/{member:Name}/{lower:Name}/{member:Missing}",&row,Some(&parent),&input),"arn:aws:svc::1234:{account}/main/aaa/*/bbb/ToKyO/tokyo/*");
    let v = serde_json::json!({"key":["$name","$now","$parentId","$unknown","$fmt:{id}/{account}/{member:Name}"],"missing":"$parentName"});
    let rendered = env.generated(&v, &row, None).unwrap().unwrap();
    assert_eq!(
        crate::raw::encode(&rendered).unwrap(),
        br#"{"key":["main","1970-01-01T00:00:00.23Z","{account}/1234/{member:Name}"]}"#
    );
}

#[test]
fn all_declared_generators_parse() {
    for model in crate::names() {
        let service = crate::load(model).unwrap();
        for res in &service.definition().resources {
            if let Some(id) = res["ID"].as_str().filter(|s| !s.is_empty()) {
                Generator::parse(id).unwrap_or_else(|e| panic!("{model}: {e}"));
            }
        }
    }
}
