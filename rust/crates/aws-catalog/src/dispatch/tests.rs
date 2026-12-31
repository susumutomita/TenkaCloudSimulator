use super::*;

#[derive(Default)]
struct Probe {
    calls: usize,
    audited: Vec<u16>,
}
impl Executor for Probe {
    fn available(&self, _: &Service, _: &str) -> bool {
        true
    }

    fn execute(
        &mut self,
        c: &Context<'_>,
        input: BTreeMap<String, Canonical>,
        decision: &mut Option<String>,
    ) -> Option<Result<Fields, Failure>> {
        assert_eq!(c.name, "DescribeDBInstances");
        assert_eq!(c.region, "us-east-1");
        assert_eq!(c.principal, "reader");
        assert_eq!(input.get("MaxRecords"), Some(&Canonical::Integer(50)));
        self.calls += 1;
        if self.calls == 2 {
            *decision = Some("allowed".into());
        } else if self.calls == 3 {
            *decision = Some("explicit-deny".into());
            return Some(Err(Fault {
                kind: "denied".into(),
                message: "IAM evaluation: explicit-deny".into(),
            }
            .into()));
        }
        (self.calls == 2).then(|| Ok(Fields::new()))
    }
    fn audit(&mut self, _: &Context<'_>, reply: &Reply) {
        self.audited.push(reply.status().as_u16());
    }
}
#[test]
fn query_validation_and_auditing_boundaries() {
    let index = Index::new(vec![crate::load("rds").unwrap()]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "reader",
    };
    let mut p = Probe::default();
    let mut send = |fields: &str| {
        let r = Request::post("/")
            .header("x-simulator-service", "rds")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(fields.as_bytes().to_vec())
            .unwrap();
        d.serve(&r, "rid", &mut p)
    };
    assert_eq!(send("Action=Unknown").status(), 400);
    let action = "Action=DescribeDBInstances&Version=2014-10-31";
    assert_eq!(send(&format!("{action}&MaxRecords=oops")).status(), 400);
    let valid = format!("{action}&MaxRecords=50");
    assert_eq!(send(&valid).status(), 501);
    let success = send(&valid);
    assert_eq!(success.status(), 200);
    assert_eq!(success.headers()["x-simulator-iam-decision"], "allowed");
    let denied = send(&valid);
    assert_eq!(
        denied.headers()["x-simulator-iam-decision"],
        "explicit-deny"
    );
    assert_eq!(denied.status(), 403);
    assert!(
        !send(&format!("{action}&MaxRecords=oops"))
            .headers()
            .contains_key("x-simulator-iam-decision")
    );
    assert!(String::from_utf8_lossy(success.body()).contains("<RequestId>rid</RequestId>"));
    assert_eq!(p.audited, [400, 501, 200, 403, 400]);
    assert_eq!(p.calls, 3);
}
