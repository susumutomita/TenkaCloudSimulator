use super::*;
use crate::{dispatch::Dispatcher, route::Index};
use http::Request;
use serde_json::json;
struct Random(u8);
impl Entropy for Random {
    fn fill(&mut self, bytes: &mut [u8]) -> anyhow::Result<()> {
        self.0 += 1;
        bytes.fill(self.0);
        Ok(())
    }
}
struct Caller(bool);
impl Policy for Caller {
    fn decide(&mut self, _: &str, _: &str, _: &str) -> std::result::Result<String, Failure> {
        Ok(if self.0 { "allowed" } else { "explicit-deny" }.into())
    }
}
#[test]
fn adapter_lifecycle_through_dispatch() {
    let index = Index::new(vec![crate::load("textract").unwrap()]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let mut rng = Random(0);
    let mut send = |op: &str, body: Value, allow: bool, status: u16| {
        let req = Request::post("/")
            .header("x-amz-target", format!("Textract.{op}"))
            .header("content-type", "application/x-amz-json-1.1")
            .body(body.to_string().into_bytes())
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut rng,
                policy: &mut Caller(allow),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{op}: {}",
            String::from_utf8_lossy(rep.body())
        );
        serde_json::from_slice::<Value>(rep.body()).unwrap()
    };
    let create = json!({"AdapterName":"demo","FeatureTypes":["QUERIES"],"ClientRequestToken":"same","Tags":{"team":"a"}});
    let id = send("CreateAdapter", create.clone(), true, 200)["AdapterId"].clone();
    assert_eq!(id, "111111111111");
    assert_eq!(
        send("CreateAdapter", create.clone(), true, 200)["AdapterId"],
        id
    );
    let mut changed = create.clone();
    changed["AdapterName"] = "different".into();
    send("CreateAdapter", changed, true, 400);
    let key = json!({"AdapterId":id});
    send("DeleteAdapter", key.clone(), false, 403);
    assert_eq!(
        send("GetAdapter", key.clone(), true, 200)["Tags"]["team"],
        "a"
    );
    assert_eq!(
        send("ListAdapters", json!({}), true, 200)["Adapters"][0]["AdapterId"],
        id
    );
    send(
        "UpdateAdapter",
        json!({"AdapterId":id,"Description":"updated"}),
        true,
        200,
    );
    let arn = "arn:aws:textract:us-east-1:000000000000:/adapters/111111111111";
    send(
        "TagResource",
        json!({"ResourceARN":arn,"Tags":{"k":"v"}}),
        true,
        200,
    );
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceARN":arn}), true, 200)["Tags"]["k"],
        "v"
    );
    send(
        "UntagResource",
        json!({"ResourceARN":arn,"TagKeys":["k"]}),
        true,
        200,
    );
    let row = store::read::find_arn(&db, "textract", arn).unwrap();
    assert_eq!(
        row.document["Description"],
        crate::raw::Raw::String("updated".into())
    );
    assert_eq!((row.seq, row.generation, row.tags.len()), (1, 4, 1));
    send("DeleteAdapter", key.clone(), true, 200);
    send("GetAdapter", key, true, 400);
    send("CreateAdapter", create, true, 400);
    assert!(
        store::read::list_kind(&db, "textract", "adapter")
            .unwrap()
            .is_empty()
    );
}

#[cfg(feature = "all-services")]
#[test]
fn foreign_account_precedes_provider_and_iam_checks() {
    let index = Index::new(vec![crate::load("appmesh").unwrap()]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let req=Request::put("/v20190125/meshes/example/virtualServices?meshOwner=111111111111")
       .header("x-simulator-service","appmesh")
       .body(json!({"virtualServiceName":"service","spec":{"provider":{"virtualNode":{"virtualNodeName":"node"}}}}).to_string().into_bytes()).unwrap();
    let response = dispatcher.serve(
        &req,
        "rid",
        &mut Tables {
            rds: Default::default(),
            quota: None,
            objects: None,
            db: &store::testing::db(),
            account: "000000000000",
            now: OffsetDateTime::UNIX_EPOCH,
            entropy: &mut Random(0),
            policy: &mut Caller(false),
            audit: &mut |_, _| {},
        },
    );
    let body = String::from_utf8_lossy(response.body());
    assert_eq!(response.status(), 400, "{body}");
    assert!(
        body.contains("meshOwner must be the simulator account 000000000000."),
        "{body}"
    );
}

#[cfg(feature = "all-services")]
#[test]
fn terminology_put_merges_tags_preserves_creation_and_rejects_bad_file() {
    let index = Index::new(vec![crate::load("translate").unwrap()]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let send = |time: i64, file: &str, key: &str, status: u16| {
        let req=Request::post("/").header("x-amz-target","AWSShineFrontendService_20170701.ImportTerminology")
            .body(json!({"Name":"demo","MergeStrategy":"OVERWRITE","TerminologyData":{"File":file,"Format":"CSV"},"Tags":[{"Key":key,"Value":"one"}]}).to_string().into_bytes()).unwrap();
        let reply = dispatcher.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::from_unix_timestamp(time).unwrap(),
                entropy: &mut Random(0),
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            reply.status(),
            status,
            "{}",
            String::from_utf8_lossy(reply.body())
        );
        store::read::find(&db, "translate", "us-east-1", "terminology", "", "demo").unwrap()
    };
    let before = send(1, "ZW4samEKYSxiCg==", "team", 200);
    let after = send(2, "ZW4sZnIKYSxiCg==", "kind", 200);
    assert_eq!(after.tags.len(), 2);
    assert_eq!(before.seq, after.seq);
    assert_eq!(before.document["CreatedAt"], after.document["CreatedAt"]);
    assert_ne!(
        before.document["TargetLanguageCodes"],
        after.document["TargetLanguageCodes"]
    );
    assert!(!after.document.contains_key("TerminologyData"));
    assert_eq!(send(3, "YQ==", "other", 400), after);
}

#[cfg(feature = "all-services")]
#[test]
fn rds_describe_uses_the_checked_identifier() {
    let index = Index::new(vec![crate::load("rds").unwrap()]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let mut rng = Random(0);
    for body in [
        "Action=CreateDBInstance&DBInstanceIdentifier=Sample&DBInstanceClass=db.t3.micro&Engine=mysql",
        "Action=DescribeDBInstances&DBInstanceIdentifier=SaMpLe",
    ] {
        let req = Request::post("/")
            .header("x-simulator-service", "rds")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(format!("Version=2014-10-31&{body}").into_bytes())
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut rng,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        let xml = String::from_utf8_lossy(rep.body());
        assert_eq!(rep.status(), 200, "{xml}");
        assert!(
            xml.contains("<DBInstanceIdentifier>sample</DBInstanceIdentifier>"),
            "{xml}"
        );
    }
}
