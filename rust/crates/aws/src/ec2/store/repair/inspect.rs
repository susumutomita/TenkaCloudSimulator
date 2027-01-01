use super::super::ownership;
use super::*;

const STATE: &str = "inconsistent detached native route table state";
const DOCUMENT: &str = "legacy network document is not the exact supported schema";

fn schema(tx: &Transaction<'_>) -> Result<()> {
    if !matches!(
        tx.query_row("PRAGMA user_version", [], |r| r.get::<_, i64>(0)),
        Ok(1)
    ) {
        return Err(refused("expected existing version 1 simulator state"));
    }
    const TRIGGERS:&str="SELECT EXISTS(
        SELECT 1 FROM sqlite_schema WHERE type='trigger' AND lower(tbl_name)='aws_ec2_network_resources'
        UNION ALL SELECT 1 FROM sqlite_temp_schema WHERE type='trigger' AND lower(tbl_name)='aws_ec2_network_resources')";
    const FOREIGN_KEYS: &str = r#"SELECT EXISTS(
        SELECT 1 FROM sqlite_schema AS s JOIN pragma_foreign_key_list(s.name, 'main') AS fk
        WHERE s.type='table' AND lower(fk."table")='aws_ec2_network_resources'
        AND (lower(coalesce(fk."to",'')) NOT IN ('region','id') OR upper(fk.on_update) NOT IN ('NO ACTION','RESTRICT'))
    )"#;
    for (sql, message) in [
        (TRIGGERS, "unexpected network table trigger"),
        (FOREIGN_KEYS, "unsupported dependent network foreign key"),
    ] {
        if !matches!(tx.query_row(sql, [], |r| r.get::<_, bool>(0)), Ok(false)) {
            return Err(refused(message));
        }
    }
    Ok(())
}
fn exact(tx: &Transaction<'_>, row: &Network) -> Result<()> {
    let raw = tx.query_row(
        "SELECT document FROM aws_ec2_network_resources WHERE region=? AND id=?",
        [&row.region, &row.id],
        |r| r.get::<_, String>(0),
    );
    if !raw.is_ok_and(|s| s == encode(row)) {
        return Err(refused(DOCUMENT));
    }
    Ok(())
}
fn reserve(tx: &Transaction<'_>, plan: &Plan, declared: &Declarations) -> Result<()> {
    let region = plan.region.as_str();
    for reserved in [&plan.main_route_table_id, &plan.main_association_id] {
        let occupied = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_ec2_network_resources WHERE region=? AND id=?)",
            [region, reserved],
            |r| r.get::<_, bool>(0),
        );
        if !matches!(occupied, Ok(false)) {
            return Err(refused("a reserved identity already exists"));
        }
        declared
            .unclaimed(tx, region, reserved)
            .map_err(|_| STATE)?;
    }
    let retired = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_ec2_native_route_table_replay
             WHERE region=? AND route_table_id=?)",
        [region, &plan.main_route_table_id],
        |r| r.get::<_, bool>(0),
    );
    if !matches!(retired, Ok(false)) {
        return Err(refused("reserved table cannot reuse replay history"));
    }
    let count = tx.query_row("SELECT count(*) FROM aws_ec2_network_resources", [], |r| {
        r.get::<_, i64>(0)
    });
    if !matches!(count, Ok(0..=999)) {
        return Err(refused(
            "no free slot under the local 1000-row network bound",
        ));
    }
    Ok(())
}

pub(super) fn select(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Selection> {
    validate(region, id)?;
    schema(tx)?;
    // Preserve SQLite diagnostics for an incomplete state schema before the
    // normal service reader translates failures to HTTP InternalError.
    tx.prepare("SELECT id,document FROM aws_cfn_stacks WHERE region=? LIMIT 0")?;
    let declared = Declarations::new(tx, region).map_err(|_| STATE)?;
    let vpc = read(tx, region, id)
        .map_err(|_| {
            let raw = tx.query_row(
                "SELECT document FROM aws_ec2_network_resources WHERE region=? AND id=?",
                [region, id],
                |r| r.get::<_, String>(0),
            );
            if let Ok(s) = raw {
                match serde_json::from_str::<Network>(&s) {
                    Err(_) => return refused(DOCUMENT),
                    Ok(v)
                        if v.main_route_table_id.is_empty()
                            && v.revision.checked_sub(1) != Some(v.native_dns_updates) =>
                    {
                        return refused("unsupported native VPC generation");
                    }
                    _ => {}
                }
            }
            Error::from(STATE)
        })?
        .filter(|r| r.kind == VPC)
        .ok_or("InvalidVpcID.NotFound: The parent VPC does not exist in this region.")?;
    if vpc.stack_id != NATIVE {
        return Err("UnsupportedOperation: Native route tables require an EC2-managed VPC.".into());
    }
    verify_main(tx, &vpc, &declared).map_err(|_| STATE)?;
    let mut plan = Plan {
        format: FORMAT,
        status: "ready",
        region: region.into(),
        vpc_id: id.into(),
        vpc_revision: vpc.revision,
        main_route_table_id: main_table(region, id),
        main_association_id: main_id("rtbassoc-", region, id),
        custom_route_table_ids: Vec::new(),
        extra_persisted_rows: 0,
        plan_digest: String::new(),
    };
    if vpc.main_route_table_id.is_empty() {
        plan.extra_persisted_rows = 1;
        reserve(tx, &plan, &declared)?;
        exact(tx, &vpc)?;
    } else if let Some(marker) = &vpc.main_route_repair {
        plan.status = "already-repaired";
        plan.plan_digest.clone_from(&marker.plan_digest);
    } else {
        plan.status = "already-native";
    }
    let mut tables = Vec::new();
    let regional = crate::ec2::routes::repair_tables(tx, region)
        .map_err(|reason| format!("verify regional route table inventory: {reason}"))?;
    for (table_id, parent) in regional {
        if parent != id || table_id == plan.main_route_table_id {
            continue;
        }
        let table = super::super::load(tx, region, &table_id).map_err(|_| STATE)?;
        ownership::table(tx, &table, &declared)
            .map_err(|_| format!("verify selected saved route table: {STATE}"))?;
        if table.vpc_id != id {
            return Err(refused(
                "a selected route table has no verified native owner",
            ));
        }
        if plan.status == "ready" {
            if table.revision != 1 || !table.cidr.is_empty() {
                return Err(refused("unsupported legacy table generation"));
            }
            exact(tx, &table)?;
        }
        plan.custom_route_table_ids.push(table_id);
        tables.push(table);
    }
    plan.custom_route_table_ids.sort();
    Ok(Selection { plan, vpc, tables })
}
