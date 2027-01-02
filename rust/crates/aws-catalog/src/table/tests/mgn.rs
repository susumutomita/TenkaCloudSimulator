use super::*;

fn request(op: &str, body: Value) -> Request<Vec<u8>> {
    Request::post(format!("/{op}"))
        .header("x-simulator-service", "mgn")
        .header("content-type", "application/json")
        .body(body.to_string().into_bytes())
        .unwrap()
}

fn client(db: &Connection) -> impl FnMut(&str, Value, u16) -> Value {
    let mut send = inventory_bytes(db, crate::load("mgn").unwrap().with_service_checks());
    move |op, body, status| {
        let bytes = send(request(op, body), status);
        if bytes.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&bytes).unwrap()
        }
    }
}

#[test]
fn application_wave_lifecycle_is_atomic() {
    let db = store::testing::db();
    let mut call = client(&db);
    for op in ["CreateApplication", "CreateWave"] {
        let err = call(op, json!({"name":"sample","tags":{"aWs:demo":"no"}}), 400);
        assert_eq!(err["message"], "Tag keys starting with aws: are reserved.");
    }
    let app = call(
        "CreateApplication",
        json!({"name":"demo","tags":{"team":"test"}}),
        201,
    );
    assert_eq!(app["tags"]["team"], "test");
    let a = &app["applicationID"];
    let b = call("CreateApplication", json!({"name":"demo"}), 201)["applicationID"].clone();
    let first = call("CreateWave", json!({"name":"first"}), 201)["waveID"].clone();
    let second = call("CreateWave", json!({"name":"second"}), 201)["waveID"].clone();
    assert_ne!(a, &b);
    let associate = "AssociateApplications";
    let remove = "DisassociateApplications";
    let one = json!({"waveID":first,"applicationIDs":[a]});
    call(
        associate,
        json!({"waveID":first,"applicationIDs":[a,a]}),
        400,
    );
    call(
        associate,
        json!({"waveID":first,"applicationIDs":[a,"app-xxxxxxxxxxxxxxxxx"]}),
        404,
    );
    assert!(
        call("ListApplications", json!({}), 200)["items"][0]
            .get("waveID")
            .is_none()
    );
    call(associate, one.clone(), 200);
    call(associate, one.clone(), 200);
    call(
        associate,
        json!({"waveID":second,"applicationIDs":[b,a]}),
        409,
    );
    let apps = call("ListApplications", json!({}), 200);
    assert_eq!(apps["items"][0]["waveID"], first);
    assert!(apps["items"][1].get("waveID").is_none());
    call(remove, json!({"waveID":second,"applicationIDs":[a]}), 409);
    call("DeleteWave", json!({"waveID":first}), 409);
    call("ArchiveWave", json!({"waveID":first}), 200);
    call(associate, json!({"waveID":first,"applicationIDs":[b]}), 409);
    call(remove, one.clone(), 200);
    call(remove, one, 200);
    call("DeleteWave", json!({"waveID":first}), 204);
    call("DeleteApplication", json!({"applicationID":a}), 204);
    assert_eq!(
        call("ListApplications", json!({}), 200)["items"][0]["applicationID"],
        b
    );
    assert_eq!(
        call("ListWaves", json!({}), 200)["items"][0]["waveID"],
        second
    );
}

#[test]
fn membership_checks_every_arn_before_lookup_and_tagging_requires_its_action() {
    #[derive(Default)]
    struct Decisions(Vec<(String, String)>);
    impl Policy for Decisions {
        fn decide(
            &mut self,
            _: &str,
            action: &str,
            target: &str,
        ) -> std::result::Result<String, Failure> {
            self.0.push((action.into(), target.into()));
            Ok(
                if action == "mgn:TagResource" || target.ends_with("/app-22222222222222222") {
                    "explicit-deny"
                } else {
                    "allowed"
                }
                .into(),
            )
        }
    }
    let db = store::testing::db();
    let service = crate::load("mgn").unwrap().with_service_checks();
    for op in [
        "StartImport",
        "StartTest",
        "StartCutover",
        "AssociateSourceServers",
        "CreateConnector",
    ] {
        assert!(!supported(&service, op));
    }
    let index = Index::new(vec![service]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let denied = |op: &str, body: Value| {
        let req = request(op, body);
        let mut decisions = Decisions::default();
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
                entropy: &mut Random(0),
                policy: &mut decisions,
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(rep.status(), 403, "{}", String::from_utf8_lossy(rep.body()));
        decisions.0
    };
    let wave = "wave-00000000000000000";
    let a = "app-11111111111111111";
    let b = "app-22222222222222222";
    for op in ["AssociateApplications", "DisassociateApplications"] {
        let checks = denied(op, json!({"waveID":wave,"applicationIDs":[a,b]}));
        assert_eq!(
            checks,
            [
                format!("wave/{wave}"),
                format!("application/{a}"),
                format!("application/{b}")
            ]
            .map(|path| (
                format!("mgn:{op}"),
                format!("arn:aws:mgn:us-east-1:000000000000:{path}")
            ))
        );
    }
    for (op, kind) in [("CreateApplication", "application"), ("CreateWave", "wave")] {
        let checks = denied(op, json!({"name":"demo","tags":{"team":"sample"}}));
        assert_eq!(checks[1], ("mgn:TagResource".into(), checks[0].1.clone()));
        assert_eq!(
            store::read::count_kind(&db, "mgn", "us-east-1", kind, "").unwrap(),
            0
        );
    }
}

#[test]
fn deletion_respects_local_references_and_account() {
    let db = store::testing::db();
    let app = "app-00000000000000000";
    let tx = db.unchecked_transaction().unwrap();
    // A synthetic foreign reference is sufficient. No server lifecycle or content.
    for (kind, id, path, doc) in [
        (
            "application",
            app,
            "application",
            json!({"applicationID":app,"name":"sample"}),
        ),
        (
            "sourceServer",
            "s-11111111111111111",
            "source-server",
            json!({"applicationID":app}),
        ),
    ] {
        let row = Row {
            service: "mgn".into(),
            region: "us-east-1".into(),
            kind: kind.into(),
            id: id.into(),
            name: id.into(),
            arn: format!("arn:aws:mgn:us-east-1:000000000000:{path}/{id}"),
            document: crate::attach::document(&doc).unwrap(),
            seq: write::next_seq(&tx).unwrap(),
            ..Default::default()
        };
        write::insert_row(&tx, &row).unwrap();
    }
    tx.commit().unwrap();
    let mut send = client(&db);
    send(
        "DeleteApplication",
        json!({"applicationID":app,"accountID":"111111111111"}),
        400,
    );
    let err = send("DeleteApplication", json!({"applicationID":app}), 409);
    assert_eq!(
        err["message"],
        format!(
            "The application {app} still has 1 associated sourceServerIDs; disassociate them first."
        )
    );
    assert_eq!(
        send("ListApplications", json!({}), 200)["items"][0]["applicationID"],
        app
    );
}

#[test]
fn regional_definition_and_request_limits() {
    let db = store::testing::db();
    // The shared test RNG repeats after 36 alphanumeric IDs. Seed the first 49
    // and exercise the final admission and refusal through the dispatcher.
    let tx = db.unchecked_transaction().unwrap();
    for (kind, prefix) in [("application", "app"), ("wave", "wave")] {
        for n in 0..49 {
            let id = format!("{prefix}-{n:017}");
            let row = Row {
                service: "mgn".into(),
                region: "us-east-1".into(),
                kind: kind.into(),
                arn: format!("arn:aws:mgn:us-east-1:000000000000:{kind}/{id}"),
                name: format!("sample{n}"),
                id,
                seq: write::next_seq(&tx).unwrap(),
                ..Default::default()
            };
            write::insert_row(&tx, &row).unwrap();
        }
    }
    tx.commit().unwrap();
    let mut send = client(&db);
    for op in ["CreateApplication", "CreateWave"] {
        send(op, json!({"name":"last"}), 201);
        send(op, json!({"name":"over"}), 402);
    }
    let ids: Vec<_> = (0..51).map(|i| format!("app-{i:017}")).collect();
    send(
        "AssociateApplications",
        json!({"waveID":"wave-00000000000000000","applicationIDs":ids}),
        400,
    );
}
