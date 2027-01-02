use super::*;
struct NoEntropy;
impl crate::generate::Entropy for NoEntropy {
    fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
        panic!("unexpected entropy request")
    }
}
struct Decisions {
    calls: Vec<String>,
    deny_at: usize,
}
impl crate::authorize::Policy for Decisions {
    fn decide(&mut self, _: &str, _: &str, resource: &str) -> std::result::Result<String, Failure> {
        self.calls.push(resource.into());
        Ok(if self.calls.len() == self.deny_at {
            "implicitDeny"
        } else {
            "allowed"
        }
        .into())
    }
}
fn check(
    db: &Connection,
    model: &str,
    name: &str,
    input: &[u8],
    deny_at: usize,
    test: impl FnOnce(&mut Lookup<'_, '_, '_, '_>, &Value),
) -> Vec<String> {
    let service = crate::load(model).unwrap();
    let crate::Route::Declared { spec, .. } = service.route(name) else {
        panic!("missing declared operation")
    };
    let resource = service
        .definition()
        .resources
        .iter()
        .find(|v| v["Kind"] == spec["Resource"])
        .unwrap();
    let call = Context {
        service: &service,
        name,
        spec,
        request: &http::Request::new(vec![]),
        principal: "caller",
        endpoint: "region",
        region: "region".into(),
        caller_region: "region".into(),
        request_id: "id",
    };
    let mut policy = Decisions {
        calls: Vec::new(),
        deny_at,
    };
    let input = crate::raw::json_object(input).unwrap();
    let mut auth = Checks::new(&call, &input, "account", &mut policy);
    let mut env = Environment {
        region: "region",
        account: "account",
        principal: "caller",
        now: time::OffsetDateTime::UNIX_EPOCH,
        entropy: &mut NoEntropy,
    };
    test(
        &mut Lookup {
            rds: Default::default(),
            call: &call,
            input: &input,
            env: &mut env,
            auth: &mut auth,
            db,
            owner: None,
            ancestor: None,
        },
        resource,
    );
    policy.calls
}
const CHAIN: [&str; 3] = [
    "arn:aws:qbusiness:region:account:application/app",
    "arn:aws:qbusiness:region:account:application/app/index/idx",
    "arn:aws:qbusiness:region:account:application/app/index/idx/data-source/source",
];
const REQUEST: &[u8] = br#"{"applicationId":"app","indexId":"idx","dataSourceId":"source"}"#;
#[test]
fn missing_chain_authorizes_each_requested_arn() {
    let db = store::testing::db();
    for (deny_at, kind) in [(3, "denied"), (0, "notfound")] {
        let calls=check(&db,"qbusiness","GetDataSource",br#"{"applicationId":"arn:aws:qbusiness:region:account:application/app","indexId":"idx","dataSourceId":"source"}"#,deny_at,|q,res|{
            let Error::Modeled(e)=q.lookup(res).unwrap_err() else{panic!()};
            assert_eq!(e.fault.kind,kind);
        });
        assert_eq!(calls, CHAIN);
    }
}
#[test]
fn chain_uses_uncommitted_rows_and_checks_target_when_parent_absent() {
    let mut db = store::testing::db();
    let tx = db.transaction().unwrap();
    for (i, (kind, parent, id)) in [
        ("application", "", "app"),
        ("index", "app", "idx"),
        ("dataSource", "idx", "source"),
    ]
    .into_iter()
    .enumerate()
    {
        store::write::insert_row(
            &tx,
            &Row {
                service: "qbusiness".into(),
                region: "region".into(),
                kind: kind.into(),
                parent: parent.into(),
                name: id.into(),
                id: id.into(),
                arn: CHAIN[i].into(),
                seq: i as i64 + 1,
                generation: 1,
                ..Default::default()
            },
        )
        .unwrap();
        let calls = check(&tx, "qbusiness", "GetDataSource", REQUEST, 0, |q, res| {
            if i == 2 {
                let (row, owner) = q.lookup(res).unwrap();
                assert_eq!(row.id, "source");
                assert_eq!(owner.unwrap().id, "idx");
            } else {
                let Error::Modeled(e) = q.lookup(res).unwrap_err() else {
                    panic!()
                };
                assert_eq!(e.fault.kind, "notfound");
                assert_eq!(
                    e.fault.message,
                    if i == 0 {
                        "The index idx does not exist."
                    } else {
                        "The dataSource source does not exist."
                    }
                );
            }
            assert_eq!(q.ancestor.as_ref().unwrap().id, "app");
        });
        assert_eq!(calls, CHAIN);
    }
}
#[test]
fn through_nested_identifier_checks_volume_before_missing_error() {
    let calls = check(
        &store::testing::db(),
        "fsx",
        "CreateVolume",
        br#"{"OpenZFSConfiguration":{"ParentVolumeId":"vol"}}"#,
        0,
        |q, res| {
            let Error::Modeled(e) = q.parent_row(res).unwrap_err() else {
                panic!()
            };
            assert_eq!(e.fault.kind, "missing");
            assert_eq!(e.code.as_deref(), Some("VolumeNotFound"));
        },
    );
    assert_eq!(calls, ["arn:aws:fsx:region:account:volume/*/vol"]);
}
#[test]
fn identifiers_are_strings_and_dotted_lookup_does_not_index_arrays() {
    let fields = crate::raw::json_object(br#"{"a":{"b":"id"},"list":["id"]}"#).unwrap();
    assert_eq!(text(lookup_path(&fields, "a.b")), "id");
    assert_eq!(lookup_path(&fields, "a.b.c"), None);
    assert_eq!(lookup_path(&fields, "list.0"), None);
    assert_eq!(chain_id("id/path"), "id/path");
    assert_eq!(chain_id("arn:aws:test:r:a:path/id"), "id");
}
