use super::*;
use crate::{model::Model, raw::Fault};
use serde_json::json;

struct Fixture(Option<FileInfo>);
impl FileSource for Fixture {
    fn lstat(&self, path: &str) -> anyhow::Result<FileInfo> {
        self.0
            .ok_or_else(|| anyhow::anyhow!("lstat {path}: no such file or directory"))
    }
    fn read(&self, path: &str) -> anyhow::Result<Vec<u8>> {
        assert_eq!(self.0, Some(FileInfo::Regular(FILE_LIMIT)));
        if path == "closed" {
            anyhow::bail!("open closed: permission denied");
        }
        Ok(br#"{"ok":true}"#.to_vec())
    }
}

#[test]
fn inspect_before_read() {
    let read = |info, path| read_document(&Fixture(info), "data", path);
    assert_eq!(
        read(None, "none").unwrap_err().to_string(),
        "data: lstat none: no such file or directory"
    );
    assert_eq!(
        read(Some(FileInfo::Other), "link").unwrap_err().to_string(),
        "data must be a regular file, not a link or device"
    );
    assert_eq!(
        read(Some(FileInfo::Regular(FILE_LIMIT + 1)), "big")
            .unwrap_err()
            .to_string(),
        "data is larger than 1048576 bytes"
    );
    let at_limit = Some(FileInfo::Regular(FILE_LIMIT));
    assert_eq!(
        read(at_limit, "closed").unwrap_err().to_string(),
        "data: open closed: permission denied"
    );
    assert_eq!(read(at_limit, "file").unwrap()["ok"], Raw::Bool(true));
}

#[test]
fn unique_document() {
    for bytes in [
        "",
        " ",
        "null",
        "[]",
        "{} {}",
        "{}]",
        r#"{"a":[{"x":0,"\u0078":1}]}"#,
    ] {
        assert_eq!(
            document("file", bytes.as_bytes()).unwrap_err().to_string(),
            "file must hold exactly one JSON object, and no object may repeat a member"
        );
    }
    assert_eq!(
        document("file", br#"{"a":1.500,"b":{"a":true}}"#).unwrap()["a"],
        Raw::Number("1.500".into())
    );
}

#[test]
fn take_and_validate_one_list() {
    let model:Model=serde_json::from_value(json!({
        "source":{"package":"botocore","version":"test","file":"","sha256":"0".repeat(64),"license":"Apache-2.0"},
        "metadata":{"apiVersion":"1","endpointPrefix":"sample","protocol":"json","serviceFullName":"sample","serviceId":"sample"},
        "routes":{},"operations":{},"shapes":{
            "Station":{"type":"structure","members":{"id":{"shape":"Text"},"count":{"shape":"Count"}}},
            "Text":{"type":"string"},"Count":{"type":"integer"}
        }
    })).unwrap();
    let take = |doc: &mut Fields| records(&model, doc, "sites", "Station", &["id", "count"]);
    let mut doc = document(
        "file",
        br#"{"sites":[{"id":"B","count":"7"},{"id":"A","count":2}],"extra":null}"#,
    )
    .unwrap();
    let rows = take(&mut doc).unwrap();
    assert_eq!(rows[0]["count"], Raw::Number("7".into()));
    assert_eq!(rows[1]["id"], Raw::String("A".into()));
    assert_eq!(doc, Fields::from([("extra".into(), Raw::Null)]));
    assert!(take(&mut doc).unwrap().is_empty());
    for (body, reason) in [
        ("null", "sites must be a list"),
        (
            r#"[{"id":"A"}]"#,
            "sites[0] must have exactly the members [id count]",
        ),
        (
            r#"[{"bad":0}]"#,
            "Unknown member sites[0].bad is not part of the official input shape.",
        ),
        (
            r#"[{"id":"A","count":1},{"id":"A","count":2}]"#,
            "sites[1]: A is listed twice",
        ),
    ] {
        let mut doc = document("file", format!(r#"{{"sites":{body}}}"#).as_bytes()).unwrap();
        assert_eq!(take(&mut doc).unwrap_err().to_string(), reason);
        assert!(doc.is_empty());
    }
}

struct Records(Vec<Fields>);
impl Hooks for Records {
    fn supplied(&self, site: &str) -> store::Result<&[Fields]> {
        assert_eq!(site, "records");
        Ok(&self.0)
    }
    fn advance(&self, site: &str, doc: &mut Fields, now: OffsetDateTime) -> store::Result<()> {
        assert_eq!(site, "tick");
        assert_eq!(now.offset(), time::UtcOffset::UTC);
        assert_eq!(now.nanosecond(), 123_000_000);
        doc.insert("time".into(), Raw::Number(now.unix_timestamp().to_string()));
        Ok(())
    }
}

#[test]
fn scoped_rows_keep_original_sequence_and_leave_source_unchanged() {
    let hooks = Records(vec![
        document("", br#"{"id":"one","$region":"west"}"#).unwrap(),
        document(
            "",
            br#"{"id":"two","name":"","$region":"east","arn":"old"}"#,
        )
        .unwrap(),
        document("", br#"{"id":"three","name":"shared"}"#).unwrap(),
    ]);
    let env = Environment {
        account: "123",
        principal: "",
        region: "east",
        now: (OffsetDateTime::UNIX_EPOCH + time::Duration::nanoseconds(123_999_999))
            .to_offset(time::macros::offset!(+9)),
        entropy: &mut |_: &mut [u8]| panic!("unexpected entropy"),
    };
    let supplied = json!({"Kind":"station","IDMember":"id","NameMember":"name","ARNMember":"arn",
        "ARN":"arn:{partition}:station:{region}:{account}:{id}/{name}","Supplied":"records","At":"tick"});
    let stored = Row {
        seq: 99,
        ..Row::default()
    };
    let rows = materialize(
        "model",
        &env,
        &Fields::new(),
        &supplied,
        vec![stored.clone()],
        &hooks,
    )
    .unwrap();
    assert_eq!(rows.len(), 2);
    assert_eq!(rows[0].seq, 2);
    assert_eq!(rows[1].seq, 3);
    assert_eq!(rows[1].name, "shared");
    assert_eq!(rows[0].arn, "arn:aws:station:east:123:two/two");
    assert_eq!(rows[0].document["arn"], Raw::String(rows[0].arn.clone()));
    assert!(!rows[0].document.contains_key(SUPPLIED_REGION));
    assert_eq!(hooks.0[1]["arn"], Raw::String("old".into()));
    assert!(!hooks.0[1].contains_key("time"));
    assert!(
        rows.iter()
            .all(|r| r.document["time"] == Raw::Number("0".into()) && r.tags.is_empty())
    );
    assert!(matches!(
        supplied_row(rows.clone(), |r| r.id == "one"),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows))
    ));
    assert_eq!(supplied_row(rows, |_| true).unwrap().id, "two");
    let rows = materialize(
        "model",
        &env,
        &Fields::new(),
        &json!({"At":"tick"}),
        vec![stored],
        &hooks,
    )
    .unwrap();
    assert_eq!(rows[0].seq, 99);
    assert_eq!(rows[0].document["time"], Raw::Number("0".into()));
}

#[test]
fn control_faults_preserve_nonservice_errors() {
    use store::Error as E;
    for (kind, status) in [
        ("limit", 409),
        ("notfound", 404),
        ("conflict", 400),
        ("validation", 400),
    ] {
        let fault = Fault {
            kind: kind.into(),
            message: "service explanation".into(),
        };
        let mapped = refusal(Error::Store(E::Fault(fault))).unwrap();
        assert_eq!(mapped.status.as_u16(), status);
        assert_eq!(mapped.message, "service explanation");
    }
    assert!(matches!(
        refusal(Error::Store(E::Stale)),
        Err(Error::Store(E::Stale))
    ));
    assert_eq!(quote("a\n\"\u{1}"), r#""a\n\"\x01""#);
}

#[cfg(any(feature = "all-services", feature = "service-groundstation"))]
#[test]
fn binding_needs_both_model_and_region() {
    let index = Index::new(vec![crate::load("groundstation").unwrap()]).unwrap();
    let regions = ["east".to_owned()];
    let result = request(&index, &regions, "groundstation", "east").unwrap();
    assert_eq!(result.region, "east");
    assert_eq!(result.service.definition().model, "groundstation");
    for (model, region) in [("other", "east"), ("groundstation", "west")] {
        assert_eq!(
            request(&index, &regions, model, region).err().unwrap(),
            Refusal {
                status: StatusCode::BAD_REQUEST,
                message: format!("Region \"{region}\" is not served.")
            }
        );
    }
}
