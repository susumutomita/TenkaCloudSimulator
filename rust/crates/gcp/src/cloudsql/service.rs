service! {
 name:"cloudsql",requires:&[],
 owns:|name:&str| name.starts_with("gcp_sql_"),
 capabilities:|_,actor,out|{
 use tenka_sim_rules::gcp::{OWNER,PROJECT,cloudsql::REGIONS};
 if actor.console_scope.is_none() && actor.selected==OWNER {
 out["gcpCloudSQL"]=serde_json::json!({"console":false,"project":PROJECT,"regions":REGIONS,"endpoint":"/_simulator/providers/gcp/sqladmin/v1","methods":tenka_sim_gcp::cloudsql::METHODS});
 }
 },
 before:None,
 handle:|sim,actor,request,db|{
 if actor.console_scope.is_some(){return Ok(Some(error(StatusCode::FORBIDDEN,"Forbidden")))}
 Ok(tenka_sim_gcp::cloudsql::handle(db.get()?,&sim.host,&actor.selected,request))
 },
}
