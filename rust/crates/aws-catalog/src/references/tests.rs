use super::*;
use serde_json::json;

#[test]
fn paths_preserve_list_order_duplicates_and_terminal_nulls() {
    let doc = crate::raw::json_object(
        br#"{"a":[{"b":[["z",null],["a",42]]},null,{},{"b":[["z",""]]}],"n":null}"#,
    )
    .unwrap();
    assert_eq!(ref_values(&doc, "a[].b[][]"), ["z", "a", "z", ""]);
    let items = ref_items(&doc, "a[].b[][]");
    assert_eq!(items.len(), 6);
    assert_eq!(items[1], &Raw::Null);
    assert_eq!(items[3], &Raw::Number("42".into()));
    assert!(ref_items(&doc, "n").is_empty());
    assert!(ref_items(&doc, "a.b").is_empty());
    assert!(ref_items(&doc, "a[].b[][][]").is_empty());
    let spec = json!({"Refs":{"z":"third","b":"second"},"RefIDs":{"a":"first"}});
    let refs = references(&spec);
    assert_eq!(
        refs.iter().map(|r| r.kind).collect::<Vec<_>>(),
        ["first", "second", "third"]
    );
    assert!(refs[0].by_id && !refs[1].by_id);
}

#[cfg(any(
    feature = "all-services",
    feature = "service-directconnect",
    feature = "service-ec2"
))]
mod storage {
    use super::*;
    use crate::store::{testing::db, write::insert_row};

    fn resource<'a>(service: &'a Service, kind: &str) -> &'a Value {
        service
            .definition()
            .resources
            .iter()
            .find(|r| r["Kind"] == kind)
            .unwrap()
    }

    #[test]
    #[cfg(any(feature = "all-services", feature = "service-directconnect"))]
    fn global_id_and_reverse_dependency_inside_transaction() {
        let service = crate::load("directconnect").unwrap();
        let mut db = db();
        let tx = db.transaction().unwrap();
        let gateway = Row {
            service: "directconnect".into(),
            region: "aws-global".into(),
            kind: "gateway".into(),
            name: "hub".into(),
            id: "g".into(),
            arn: "arn:g".into(),
            seq: 1,
            ..Row::default()
        };
        let port = Row {
            service: "directconnect".into(),
            region: "region-b".into(),
            kind: "virtualInterface".into(),
            name: "port".into(),
            id: "v".into(),
            arn: "arn:v".into(),
            seq: 2,
            document: crate::raw::json_object(br#"{"directConnectGatewayId":"g"}"#).unwrap(),
            ..Row::default()
        };
        let target = resource(&service, "gateway");
        insert_row(&tx, &gateway).unwrap();
        referenced(&tx, &service, target, &gateway).unwrap();
        let mut checked = Vec::new();
        check_refs_in(
            &tx,
            &service,
            "region-b",
            resource(&service, "virtualInterface"),
            &port.document,
            || Ok(()),
            |row| {
                checked.push(row.id.clone());
                Ok(())
            },
        )
        .unwrap();
        assert_eq!(checked, ["g"]);
        insert_row(&tx, &port).unwrap();
        let Err(Error::Modeled(f)) = referenced(&tx, &service, target, &gateway) else {
            panic!()
        };
        assert_eq!(f.code.as_deref(), Some("DirectConnectClientException"));
        assert_eq!(f.fault.kind, "dependents");
        assert_eq!(
            f.fault.message,
            "The gateway hub is still referenced by the virtualInterface port."
        );
        let mut custom = target.clone();
        custom["InUseMessage"] = json!("busy");
        assert!(
            matches!(referenced(&tx,&service,&custom,&gateway),Err(Error::Modeled(f)) if f.fault.message=="busy")
        );
        custom["InUse"] = json!("");
        referenced(&tx, &service, &custom, &gateway).unwrap();
        tx.rollback().unwrap();
        referenced(&db, &service, target, &gateway).unwrap();
    }

    #[test]
    #[cfg(any(feature = "all-services", feature = "service-ec2"))]
    fn id_is_regional_and_parentless_arn_checks_kind_and_guards_run_in_order() {
        let service = crate::load("ec2").unwrap();
        let mut db = db();
        let tx = db.transaction().unwrap();
        let row = Row {
            service: "ec2".into(),
            region: "west".into(),
            kind: "vpnGateway".into(),
            parent: "parent".into(),
            name: "gateway".into(),
            id: "g".into(),
            arn: "arn:g".into(),
            seq: 1,
            ..Row::default()
        };
        insert_row(&tx, &row).unwrap();
        let spec = resource(&service, "vpnConnection");
        let doc = crate::raw::json_object(br#"{"VpnGatewayId":"g"}"#).unwrap();
        for region in ["west", "east"] {
            let Err(Error::Modeled(f)) =
                check_refs_in(&tx, &service, region, spec, &doc, || Ok(()), |_| panic!())
            else {
                panic!()
            };
            assert_eq!(f.fault.kind, "notfound");
            assert_eq!(f.code.as_deref(), Some("InvalidVpnGatewayID.NotFound"));
            assert_eq!(
                f.fault.message,
                "The referenced vpnGateway g does not exist."
            );
        }
        let doc = crate::raw::json_object(br#"{"a":"arn:g","z":"absent"}"#).unwrap();
        let spec = json!({"Refs":{"a":"vpnGateway","z":"vpnGateway"}});
        let deny = || Err(Error::Modeled(Fault::invalid("stop").into()));
        assert!(
            matches!(check_refs_in(&tx,&service,"east",&spec,&doc,deny,|_|panic!()),Err(Error::Modeled(f)) if f.fault.message=="stop")
        );
        assert!(
            matches!(check_refs_in(&tx,&service,"east",&spec,&doc,||Ok(()),|r|{assert_eq!(r.id,"g");deny()}),Err(Error::Modeled(f)) if f.fault.message=="stop")
        );
        let wrong = json!({"Refs":{"a":"customerGateway"}});
        assert!(
            matches!(check_refs_in(&tx,&service,"east",&wrong,&doc,||Ok(()),|_|panic!()),Err(Error::Modeled(f)) if f.code.as_deref()==Some("InvalidCustomerGatewayID.NotFound"))
        );
        tx.execute("UPDATE aws_catalog_resources SET document='bad'", [])
            .unwrap();
        assert!(matches!(
            check_refs_in(&tx, &service, "east", &spec, &doc, || Ok(()), |_| panic!()),
            Err(Error::Store(store::Error::Invalid(_)))
        ));
    }
}
