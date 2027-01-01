use super::*;
const REGION: &str = "us-east-1";
const ID: &str = "vpc-00000000000000419";
const CUSTOM: &str = "rtb-00000000000000420";

fn legacy() -> Connection {
    let mut db = crate::schema::test_db().unwrap();
    db.execute_batch("PRAGMA user_version=1").unwrap();
    let tx = db.transaction().unwrap();
    for row in [
        Network {
            id: ID.into(),
            region: REGION.into(),
            kind: VPC.into(),
            stack_id: NATIVE.into(),
            cidr: "10.44.0.0/16".into(),
            dns_support: true,
            revision: 1,
            ..Default::default()
        },
        Network {
            id: CUSTOM.into(),
            region: REGION.into(),
            kind: TABLE.into(),
            stack_id: NATIVE.into(),
            vpc_id: ID.into(),
            revision: 1,
            ..Default::default()
        },
    ] {
        super::super::write(&tx, &row, true).unwrap()
    }
    tx.commit().unwrap();
    db
}

#[test]
fn exclusive_repair_preserves_custom_tables_and_checks_final_witness() -> Result<()> {
    let mut db = legacy();
    let digest = "a".repeat(64);
    let initial = plan(&mut db, REGION, ID)?;
    assert_eq!(initial.status, "ready");
    assert_eq!(initial.custom_route_table_ids, [CUSTOM]);
    assert_eq!(initial.extra_persisted_rows, 1);
    let failed = apply(
        &mut db,
        REGION,
        ID,
        &digest,
        |_| Ok(()),
        |_| Err("original changed".into()),
    );
    assert_eq!(failed.unwrap_err().to_string(), "original changed");
    assert_eq!(plan(&mut db, REGION, ID)?.json(), initial.json());
    let applied = apply(&mut db, REGION, ID, &digest, |_| Ok(()), |_| Ok(()))?;
    assert_eq!(applied.status, "applied");
    assert_eq!(applied.vpc_revision, 2);
    let again = plan(&mut db, REGION, ID)?;
    assert_eq!(again.status, "already-repaired");
    assert_eq!(again.extra_persisted_rows, 0);
    assert_eq!(again.plan_digest, digest);
    assert!(apply(&mut db, REGION, ID, &digest, |_| Ok(()), |_| Ok(())).is_err());
    let tx = db.transaction()?;
    for (id, revision) in [(CUSTOM, 2), (again.main_route_table_id.as_str(), 1)] {
        let table = super::super::load(&tx, REGION, id).unwrap();
        assert_eq!(table.cidr, "10.44.0.0/16");
        assert_eq!(table.revision, revision);
        assert_eq!(table.vpc_id, ID);
    }
    Ok(())
}

#[test]
fn rejects_schema_changes_but_does_not_install_optional_catalog_tables() -> Result<()> {
    let mut db = legacy();
    db.execute_batch(
        "DROP TABLE IF EXISTS aws_ec2_gateway_routes;
        DROP TABLE IF EXISTS aws_ec2_edge_associations;
        DROP TABLE IF EXISTS aws_ec2_route_propagation;
        DROP TABLE IF EXISTS aws_ec2_cidr_blocks;
        DROP TABLE IF EXISTS aws_ec2_vpc_dhcp_options;",
    )?;
    assert_eq!(plan(&mut db, REGION, ID)?.status, "ready");
    db.execute_batch(
        "CREATE TRIGGER extra AFTER UPDATE ON aws_ec2_network_resources BEGIN SELECT 1; END;",
    )?;
    assert!(
        plan(&mut db, REGION, ID)
            .unwrap_err()
            .to_string()
            .contains("unexpected network table trigger")
    );
    db.execute_batch("DROP TRIGGER extra;
       CREATE TABLE dependent (doc TEXT REFERENCES aws_ec2_network_resources(document) ON UPDATE CASCADE)")?;
    assert!(
        plan(&mut db, REGION, ID)
            .unwrap_err()
            .to_string()
            .contains("unsupported dependent network foreign key")
    );
    db.execute_batch(
        "DROP TABLE dependent; UPDATE aws_ec2_network_resources SET document=document||' ';",
    )?;
    assert!(
        plan(&mut db, REGION, ID)
            .unwrap_err()
            .to_string()
            .contains("exact supported schema")
    );
    Ok(())
}

#[test]
fn malformed_ingress_never_reaches_the_plan_digest() {
    for ingress in [r#"[{"Protocol":3}]"#, "[null]", "[{}]"] {
        let mut db = legacy();
        db.execute("UPDATE aws_ec2_network_resources SET document=replace(document,'\"Ingress\":null','\"Ingress\":'||?) WHERE id=?", [ingress, ID]).unwrap();
        assert!(
            plan(&mut db, REGION, ID)
                .unwrap_err()
                .to_string()
                .contains("exact supported schema")
        );
    }
}
