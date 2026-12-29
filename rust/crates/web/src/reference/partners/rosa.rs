use super::{
    ACCOUNT, CLUSTERS, ID_PATTERN, NAME_PATTERN, REGIONS, ROSA_OPS, content, fields, operation,
};
use serde_json::{Value, json};

fn link(kind: &str, id: &Value) -> Value {
    fields(
        json!({"kind":{"type":"string","const":kind},"id":id}),
        &["id"],
    )
}

pub(super) fn paths() -> Value {
    let name = json!({"type":"string","pattern":NAME_PATTERN,"example":"demo"});
    let id = json!({"type":"string","pattern":ID_PATTERN});
    let multi = json!({"type":"boolean","default":false});
    let region = json!({"type":"string","enum":REGIONS});
    let product = json!({"type":"string","const":"rosa"});
    let role = format!("arn:aws:iam::{ACCOUNT}:role/");
    let sts = fields(
        json!({"role_arn":{
            "type":"string","pattern":format!("^{role}[A-Za-z0-9_-]{{1,64}}$"),"example":format!("{role}demo-installer")
        }}),
        &["role_arn"],
    );
    let aws = fields(
        json!({"account_id":{"type":"string","const":ACCOUNT},"sts":sts}),
        &["account_id", "sts"],
    );
    let nodes = fields(
        json!({"compute":{
            "type":"integer","minimum":2,"maximum":12,
            "description":"Desired workers. Use multiples of three for multi-AZ. Defaults to two or three on creation."
        }}),
        &["compute"],
    );
    let kind = json!({"type":"string","const":"Cluster"});
    let create = fields(
        json!({
            "kind":kind, "name":name,"product":link("Product",&product),"region":link("CloudRegion",&region),
            "aws":aws,"nodes":nodes,"multi_az":multi
        }),
        &["name", "product", "region", "aws"],
    );
    let update = fields(json!({"kind":kind,"nodes":nodes}), &["nodes"]);
    let pending = json!({"type":"string","const":"pending"});
    let text = json!({"type":"string"});
    let status = fields(
        json!({"state":pending,"description":text}),
        &["state", "description"],
    );
    let item = fields(
        json!({
            "kind":kind,"id":id,"href":text,"name":name,"product":link("ProductLink",&product),
            "region":link("CloudRegionLink",&region),"aws":aws,"nodes":nodes,"multi_az":multi,
            "state":pending,"creation_timestamp":{"type":"string","format":"date-time"},"status":status
        }),
        &["kind", "id", "name", "state", "region", "nodes"],
    );
    let num = json!({"type":"integer"});
    let page = fields(
        json!({
            "kind":{"const":"ClusterList"},"items":{"type":"array","items":item},"page":num,"size":num,"total":num
        }),
        &["items", "page", "size", "total"],
    );
    let failure = fields(
        json!({"kind":{"const":"Error"},"status":num,"code":text,"reason":text}),
        &["status", "code", "reason"],
    );
    let mut paths = json!({});
    for &(method, path, op, code) in ROSA_OPS {
        let mut params = Vec::new();
        if path != CLUSTERS {
            params.push(json!({"name":"id","in":"path","required":true,"schema":id}));
        }
        let result = if op == "ListClusters" {
            for (name, max, default) in [("page", 1_000_000, 1), ("size", 100, 100)] {
                params.push(json!({"name":name,"in":"query","schema":{"type":"integer","minimum":1,"maximum":max,"default":default}}));
            }
            &page
        } else {
            &item
        };
        let mut responses =
            json!({"default":{"description":"Local OCM error","content":content(&failure)}});
        if code != 204 {
            responses[code.to_string()] =
                json!({"description":"Cluster configuration","content":content(result)});
        }
        if matches!(method, "post" | "delete") {
            params.push(json!({"name":"dry_run","in":"query","description":"Validate without saving changes. The CLI spelling dryRun is also accepted.","schema":multi}));
            responses["204"] =
                json!({"description":"Valid preview or successful deletion. No content."});
        }
        let body = match method {
            "post" => Some(&create),
            "patch" => Some(&update),
            _ => None,
        };
        paths[path][method] = operation(op, params, responses, body);
    }
    paths
}
