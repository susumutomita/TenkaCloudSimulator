use super::{HOST_TYPES, LICENCES, VMWARE_OPS, fields, operation};
use serde_json::{Value, json};

fn text(options: &[&str]) -> Value {
    if options.is_empty() {
        json!({"type":"string"})
    } else {
        json!({"type":"string","enum":options})
    }
}

fn list(item: Value) -> Value {
    json!({"type":"array","items":item})
}

fn licensing() -> Value {
    fields(
        json!({
            "mssql_licensing":text(LICENCES),"windows_licensing":text(LICENCES),"academic_license":{"type":"boolean"}
        }),
        &[],
    )
}

// Mirror served() in vmwarecloud/spec.go. The local provider deliberately
// omits fields such as storage_capacity and $filter that it cannot serve.
fn body(op: &str) -> Option<Value> {
    let number = json!({"type":"integer"});
    let string = text(&[]);
    Some(match op {
        "Sddcs.Create" => {
            let account = fields(
                json!({"connected_account_id":string,"customer_subnet_ids":list(string.clone())}),
                &["connected_account_id", "customer_subnet_ids"],
            );
            let link = fields(json!({"delay_account_link":{"type":"boolean"}}), &[]);
            fields(
                json!({
                    "name":string,"provider":text(&["AWS"]),"num_hosts":number,"region":string,
                    "sddc_type":text(&["1NODE","DEFAULT","SingleAZ","MultiAZ"]),
                    "deployment_type":text(&["SingleAZ","MultiAZ"]),"host_instance_type":text(HOST_TYPES),
                    "account_link_sddc_config":list(account),"account_link_config":link,"vpc_cidr":string,
                    "vxlan_subnet":string,"skip_creating_vxlan":{"type":"boolean"},"sso_domain":string,
                    "size":text(&["medium","large","nsx_small","nsx_large","MEDIUM","LARGE","NSX_SMALL","NSX_LARGE"]),
                    "vsan_version":text(&["vsan1","vsanesa","novsan"]),"msft_license_config":licensing()
                }),
                &["name", "provider", "num_hosts", "region"],
            )
        }
        "Sddcs.Patch" => fields(json!({"name":string}), &["name"]),
        "Clusters.Create" => fields(
            json!({
                "num_hosts":number,"host_instance_type":text(HOST_TYPES),"host_cpu_cores_count":number,"msft_license_config":licensing()
            }),
            &["num_hosts"],
        ),
        "Esxs.Create" => fields(
            json!({"num_hosts":number,"cluster_id":string,"esxs":list(string.clone())}),
            &["num_hosts"],
        ),
        _ => return None,
    })
}

fn parameters(path: &str, op: &str) -> Vec<Value> {
    let mut params = Vec::new();
    for name in path
        .split('/')
        .filter_map(|p| p.strip_prefix('{')?.strip_suffix('}'))
    {
        params.push(json!({"name":name,"in":"path","required":true,"schema":text(&[])}));
    }
    let mut query = |name: &str, schema: Value| {
        params.push(
            json!({"name":name,"in":"query","required":name=="linkedAccountId","schema":schema}),
        );
    };
    let flag = json!({"type":"boolean"});
    match op {
        "ConnectedAccounts.Get" => query("provider", text(&["AWS", "ZEROCLOUD", "ZeroCloud"])),
        "CompatibleSubnets.Get" => {
            for name in ["linkedAccountId", "region", "sddc"] {
                query(name, text(&[]))
            }
            query("forceRefresh", flag);
            query("instanceType", text(HOST_TYPES));
            query("sddcType", text(&["1NODE", "SingleAZ", "MultiAZ"]));
            query("numOfHosts", json!({"type":"integer"}));
        }
        "SddcConnections.Get" => query("sddc", text(&[])),
        "Sddcs.List" => query("includeDeleted", flag),
        "Sddcs.Create" => query("validateOnly", flag),
        "Sddcs.Delete" => {
            query("retain_configuration", flag.clone());
            query("template_name", text(&[]));
            query("force", flag);
        }
        "Esxs.Create" => query("action", text(&[])),
        "Tasks.Update" => query("action", text(&["cancel"])),
        _ => {}
    }
    params
}

pub(super) fn paths() -> Value {
    let mut paths = json!({});
    for &(method, path, op) in VMWARE_OPS {
        let responses = json!({"default":{"description":"The answer of the simulator. An error has the members status, path, retryable, error_code and error_messages."}});
        paths[path][method] = operation(op, parameters(path, op), responses, body(op).as_ref());
    }
    paths
}
