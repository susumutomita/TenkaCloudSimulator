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
