use super::*;

#[test]
fn stored_versions_are_scoped_sorted_and_guarded() {
    let db = store::testing::db();
    db.execute_batch(r#"
    INSERT INTO aws_catalog_resources VALUES
    ('lexv2-models','us-east-1','bot','','ABCDEFGHIJ','demo','arn:aws:lex:us-east-1:000000000000:bot/ABCDEFGHIJ','{"botId":"ABCDEFGHIJ","botName":"demo"}','{}',1,1),
    ('lexv2-models','us-east-1','botAlias','ABCDEFGHIJ','1234567890','saved','arn:aws:lex:us-east-1:000000000000:bot-alias/ABCDEFGHIJ/1234567890','{"botVersion":"2"}','{}',2,1);
    INSERT INTO aws_lex_versions VALUES
    ('us-east-1','ABCDEFGHIJ',2,'{"bot":{"botName":"older"},"locales":{},"sources":{}}',-3000),
    ('us-east-1','ABCDEFGHIJ',10,'{"bot":{"botName":"newer"},"description":"sample","locales":{},"sources":{}}',-2999),
    ('us-west-2','ABCDEFGHIJ',3,'{"bot":{"botName":"west"}}',0),
    ('us-east-1','KLMNOPQRST',4,'{"bot":{"botName":"other"}}',0);
    INSERT INTO aws_lex_version_counters VALUES ('us-east-1','ABCDEFGHIJ',10);
    "#).unwrap();
    let service = crate::load("lexv2-models").unwrap().with_service_checks();
    let signing = service.model().signing_name().to_owned();
    let index = Index::new(vec![service]).unwrap();
    let call = |path: &str, body: Value, status: u16| {
        let req = Request::builder()
            .method(if body.is_null() { "DELETE" } else { "POST" })
            .uri(path)
            .header("x-simulator-service", &signing)
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap();
        let dispatcher = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let rep = dispatcher.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut Random(0),
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{path}: {}",
            String::from_utf8_lossy(rep.body())
        );
        serde_json::from_slice::<Value>(rep.body()).unwrap()
    };
    let path = "/bots/ABCDEFGHIJ/botversions/";
    call("/bots/ZZZZZZZZZZ/botversions/", json!({}), 400);
    let sort = json!({"attribute":"BotVersion","order":"Descending"});
    let first = call(path, json!({"maxResults":1,"sortBy":sort}), 200);
    let item = &first["botVersionSummaries"][0];
    assert_eq!(item["botVersion"], "10");
    assert_eq!(item["botStatus"], "Creating");
    assert_eq!(item["description"], "sample");
    assert!(item.get("locales").is_none());
    let token = first["nextToken"].as_str().unwrap();
    call(path, json!({"nextToken":token}), 400);
    let rest = call(path, json!({"nextToken":token,"sortBy":sort}), 200);
    assert_eq!(rest["botVersionSummaries"].as_array().unwrap().len(), 1);
    assert_eq!(rest["botVersionSummaries"][0]["botStatus"], "Available");
    assert_eq!(rest["botVersionSummaries"][0]["botName"], "older");
    call(&format!("{path}2/"), Value::Null, 412);
    call(
        &format!("{path}10/?skipResourceInUseCheck=true"),
        Value::Null,
        501,
    );
    assert_eq!(
        call(&format!("{path}10/"), Value::Null, 202),
        json!({"botId":"ABCDEFGHIJ","botVersion":"10","botStatus":"Deleting"})
    );
    call(&format!("{path}10/"), Value::Null, 412);
    let after = call(path, json!({}), 200);
    assert_eq!(after["botVersionSummaries"], rest["botVersionSummaries"]);
    assert_eq!(
        db.query_row("SELECT last FROM aws_lex_version_counters", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        10
    );
}
