//! The served operations with their members, as the official API names them.
//! The checks and the console are both made from this table.
use serde_json::{Value, json};
use tenka_sim_rules::partners::vmware_cloud::{
    Fault, MULTI_AZ, NOTHING_RUNS, SINGLE_AZ, SINGLE_HOST, unsupported,
};

#[derive(Clone, Copy, PartialEq)]
pub enum Kind {
    Text,
    Integer,
    Boolean,
    Object,
}

#[derive(Clone, Copy)]
pub struct Field {
    pub name: &'static str,
    pub kind: Kind,
    pub list: bool,
    pub required: bool,
    pub options: &'static [&'static str],
    pub fields: &'static [Field],
    /// A member of the official API that is refused when it has a value.
    pub unserved: bool,
}

const fn field(name: &'static str, kind: Kind) -> Field {
    Field {
        name,
        kind,
        list: false,
        required: false,
        options: &[],
        fields: &[],
        unserved: false,
    }
}
const fn text(name: &'static str) -> Field {
    field(name, Kind::Text)
}
const fn choice(name: &'static str, options: &'static [&'static str]) -> Field {
    Field {
        options,
        ..text(name)
    }
}
const fn number(name: &'static str) -> Field {
    field(name, Kind::Integer)
}
const fn flag(name: &'static str) -> Field {
    field(name, Kind::Boolean)
}
const fn object(name: &'static str, fields: &'static [Field]) -> Field {
    Field {
        fields,
        ..field(name, Kind::Object)
    }
}
const fn required(field: Field) -> Field {
    Field {
        required: true,
        ..field
    }
}
const fn list(field: Field) -> Field {
    Field {
        list: true,
        ..field
    }
}
const fn unserved(field: Field) -> Field {
    Field {
        unserved: true,
        ..field
    }
}

const HOST_TYPES: &[&str] = &[
    "i3.metal",
    "r5.metal",
    "i3en.metal",
    "i4i.metal",
    "c6i.metal",
    "m7i.metal-48xl",
    "m7i.metal-24xl",
];
const LICENCES: &[&str] = &[
    "DISABLED",
    "CUSTOMER_SUPPLIED",
    "ENABLED",
    "disabled",
    "enabled",
];
const LICENSING: Field = object(
    "msft_license_config",
    &[
        choice("mssql_licensing", LICENCES),
        choice("windows_licensing", LICENCES),
        flag("academic_license"),
    ],
);

const SDDC: &[Field] = &[
    required(text("name")),
    required(choice("provider", &["AWS"])),
    required(number("num_hosts")),
    required(text("region")),
    choice("sddc_type", &[SINGLE_HOST, "DEFAULT", SINGLE_AZ, MULTI_AZ]),
    choice("deployment_type", &[SINGLE_AZ, MULTI_AZ]),
    choice("host_instance_type", HOST_TYPES),
    list(object(
        "account_link_sddc_config",
        &[
            required(text("connected_account_id")),
            required(list(text("customer_subnet_ids"))),
        ],
    )),
    object("account_link_config", &[flag("delay_account_link")]),
    text("vpc_cidr"),
    text("vxlan_subnet"),
    flag("skip_creating_vxlan"),
    text("sso_domain"),
    choice(
        "size",
        &[
            "medium",
            "large",
            "nsx_small",
            "nsx_large",
            "MEDIUM",
            "LARGE",
            "NSX_SMALL",
            "NSX_LARGE",
        ],
    ),
    choice("vsan_version", &["vsan1", "vsanesa", "novsan"]),
    LICENSING,
    unserved(text("existing_vpc_id")),
    unserved(text("outpost_id")),
    unserved(text("billing_account_id")),
    unserved(text("sddc_id")),
    unserved(text("sddc_template_id")),
    unserved(number("storage_capacity")),
];
const CLUSTER: &[Field] = &[
    required(number("num_hosts")),
    choice("host_instance_type", HOST_TYPES),
    number("host_cpu_cores_count"),
    LICENSING,
    unserved(number("storage_capacity")),
    unserved(list(text("availability_zones"))),
];
const HOSTS: &[Field] = &[
    required(number("num_hosts")),
    text("cluster_id"),
    list(text("esxs")),
    unserved(flag("strict_placement")),
    unserved(text("availability_zone")),
];
const NAME: &[Field] = &[required(text("name"))];
const FILTER: Field = unserved(text("$filter"));

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Action {
    ListOrgs,
    GetOrg,
    ListAccounts,
    ListSubnets,
    ListConnections,
    ListSddcs,
    CreateSddc,
    GetSddc,
    RenameSddc,
    DeleteSddc,
    GetPrimaryCluster,
    AddCluster,
    RemoveCluster,
    ChangeHosts,
    ListTasks,
    GetTask,
    CancelTask,
}

/// One operation with the name that the official Go client gives it.
pub struct Operation {
    pub name: &'static str,
    pub method: &'static str,
    /// Below the organizations.
    pub path: &'static str,
    pub query: &'static [Field],
    pub body: &'static [Field],
    pub status: u16,
    pub action: Action,
}

const fn operation(
    name: &'static str,
    method: &'static str,
    path: &'static str,
    action: Action,
) -> Operation {
    Operation {
        name,
        method,
        path,
        query: &[],
        body: &[],
        status: 200,
        action,
    }
}

pub const ROOT: &str = "/vmc/api/orgs";

// Read in order. A path that differs in one literal comes first.
pub const OPERATIONS: &[Operation] = &[
    operation("Orgs.List", "GET", "", Action::ListOrgs),
    operation("Orgs.Get", "GET", "/{org}", Action::GetOrg),
    Operation {
        query: &[choice("provider", &["AWS", "ZEROCLOUD", "ZeroCloud"])],
        ..operation(
            "ConnectedAccounts.Get",
            "GET",
            "/{org}/account-link/connected-accounts",
            Action::ListAccounts,
        )
    },
    Operation {
        query: &[
            required(text("linkedAccountId")),
            text("region"),
            text("sddc"),
            flag("forceRefresh"),
            choice("instanceType", HOST_TYPES),
            choice("sddcType", &[SINGLE_HOST, SINGLE_AZ, MULTI_AZ]),
            number("numOfHosts"),
        ],
        ..operation(
            "CompatibleSubnets.Get",
            "GET",
            "/{org}/account-link/compatible-subnets",
            Action::ListSubnets,
        )
    },
    Operation {
        query: &[text("sddc")],
        ..operation(
            "SddcConnections.Get",
            "GET",
            "/{org}/account-link/sddc-connections",
            Action::ListConnections,
        )
    },
    Operation {
        query: &[flag("includeDeleted"), FILTER],
        ..operation("Sddcs.List", "GET", "/{org}/sddcs", Action::ListSddcs)
    },
    Operation {
        query: &[flag("validateOnly")],
        body: SDDC,
        status: 201,
        ..operation("Sddcs.Create", "POST", "/{org}/sddcs", Action::CreateSddc)
    },
    operation("Sddcs.Get", "GET", "/{org}/sddcs/{sddc}", Action::GetSddc),
    Operation {
        body: NAME,
        ..operation(
            "Sddcs.Patch",
            "PATCH",
            "/{org}/sddcs/{sddc}",
            Action::RenameSddc,
        )
    },
    Operation {
        query: &[
            flag("retain_configuration"),
            text("template_name"),
            flag("force"),
        ],
        ..operation(
            "Sddcs.Delete",
            "DELETE",
            "/{org}/sddcs/{sddc}",
            Action::DeleteSddc,
        )
    },
    operation(
        "Primarycluster.Get",
        "GET",
        "/{org}/sddcs/{sddc}/primarycluster",
        Action::GetPrimaryCluster,
    ),
    Operation {
        body: CLUSTER,
        status: 201,
        ..operation(
            "Clusters.Create",
            "POST",
            "/{org}/sddcs/{sddc}/clusters",
            Action::AddCluster,
        )
    },
    operation(
        "Clusters.Delete",
        "DELETE",
        "/{org}/sddcs/{sddc}/clusters/{cluster}",
        Action::RemoveCluster,
    ),
    Operation {
        query: &[text("action")],
        body: HOSTS,
        status: 201,
        ..operation(
            "Esxs.Create",
            "POST",
            "/{org}/sddcs/{sddc}/esxs",
            Action::ChangeHosts,
        )
    },
    Operation {
        query: &[FILTER],
        ..operation("Tasks.List", "GET", "/{org}/tasks", Action::ListTasks)
    },
    operation("Tasks.Get", "GET", "/{org}/tasks/{task}", Action::GetTask),
    Operation {
        query: &[choice("action", &["cancel"])],
        ..operation(
            "Tasks.Update",
            "POST",
            "/{org}/tasks/{task}",
            Action::CancelTask,
        )
    },
];

/// Operations that talk to vCenter Server, NSX or a running host.
const NEEDS_SDDC: &[(&str, &str)] = &[
    ("POST", "/{org}/sddcs/{sddc}/add-hosts-precheck"),
    ("POST", "/{org}/sddcs/{sddc}/convert"),
    ("GET", "/{org}/sddcs/{sddc}/sddc-template"),
    ("GET", "/{org}/sddcs/{sddc}/enablements"),
    ("POST", "/{org}/sddcs/{sddc}/enablements/{enablement}"),
    ("GET", "/{org}/sddcs/{sddc}/addons/{type}/credentials"),
    ("POST", "/{org}/sddcs/{sddc}/addons/{type}/credentials"),
    (
        "GET",
        "/{org}/sddcs/{sddc}/addons/{type}/credentials/{name}",
    ),
    (
        "PUT",
        "/{org}/sddcs/{sddc}/addons/{type}/credentials/{name}",
    ),
    ("POST", "/{org}/sddcs/{sddc}/clusters/{cluster}/reconfigure"),
    (
        "GET",
        "/{org}/sddcs/{sddc}/clusters/{cluster}/config/constraints",
    ),
    (
        "POST",
        "/{org}/sddcs/{sddc}/clusters/{cluster}/msft-licensing/publish",
    ),
    ("PUT", "/{org}/sddcs/{sddc}/dns/private"),
    ("PUT", "/{org}/sddcs/{sddc}/dns/public"),
    ("PUT", "/{org}/sddcs/{sddc}/management-vms/{vm}/dns/{type}"),
    ("GET", "/{org}/sddcs/{sddc}/networking/connectivity-tests"),
    ("POST", "/{org}/sddcs/{sddc}/networking/connectivity-tests"),
];

/// The other operations of the official client. They need the link template of
/// VMware, billing, reservations or the limits of a real organization.
const NOT_SERVED: &[(&str, &str)] = &[
    ("GET", "/{org}/account-link"),
    ("GET", "/{org}/account-link/compatible-subnets-async"),
    ("POST", "/{org}/account-link/compatible-subnets-async"),
    ("POST", "/{org}/account-link/compatible-subnets"),
    ("POST", "/{org}/account-link/map-customer-zones"),
    ("DELETE", "/{org}/account-link/connected-accounts/{account}"),
    ("GET", "/{org}/payment-methods"),
    ("GET", "/{org}/providers"),
    ("GET", "/{org}/tos"),
    ("GET", "/{org}/reservations"),
    ("GET", "/{org}/reservations/{reservation}/mw"),
    ("PUT", "/{org}/reservations/{reservation}/mw"),
    ("GET", "/{org}/sddc-templates"),
    ("GET", "/{org}/sddc-templates/{template}"),
    ("DELETE", "/{org}/sddc-templates/{template}"),
    ("GET", "/{org}/sddcs/provision-spec"),
    ("GET", "/{org}/storage/cluster-constraints"),
    ("GET", "/{org}/subscriptions"),
    ("POST", "/{org}/subscriptions"),
    ("GET", "/{org}/subscriptions/offer-instances"),
    ("GET", "/{org}/subscriptions/products"),
    ("GET", "/{org}/subscriptions/{subscription}"),
    ("GET", "/{org}/aws/resources/servicequotas/requests"),
    (
        "GET",
        "/{org}/aws/resources/servicequotas/requests/{request}",
    ),
    ("POST", "/{org}/tbrs/reservation"),
    ("GET", "/{org}/tbrs/support-window"),
    ("PUT", "/{org}/tbrs/support-window/{id}"),
];

/// The names in the path of a request.
#[derive(Default)]
pub struct Names {
    pub org: Option<String>,
    pub sddc: String,
    pub cluster: String,
    pub task: String,
}

fn matches(template: &str, segments: &[String]) -> bool {
    let mut parts = ROOT.split('/').skip(1).chain(template.split('/').skip(1));
    segments
        .iter()
        .all(|s| parts.next().is_some_and(|p| p.starts_with('{') || p == s))
        && parts.next().is_none()
}

/// The operation for a path that is split at its slashes. Without one, the
/// refusal says whether the official API has it, takes another method, or has
/// no such path.
pub fn find(method: &str, segments: &[String]) -> Result<(&'static Operation, Names), Fault> {
    let listed = |group: &[(&str, &str)]| {
        group
            .iter()
            .any(|(verb, path)| *verb == method && matches(path, segments))
    };
    if listed(NEEDS_SDDC) {
        return Err(unsupported(format!(
            "The operation needs a running vCenter Server, NSX or ESXi host. {NOTHING_RUNS}"
        )));
    }
    let path: Vec<&str> = segments.iter().map(String::as_str).collect();
    if listed(NOT_SERVED)
        || method == "POST" && path == ["vmc", "api", "locale"]
        || method == "GET" && path == ["vmc", "api", "customer-support", "inputs"]
    {
        return Err(unsupported(
            "TenkaCloud Simulator does not serve this operation of VMware Cloud on AWS.",
        ));
    }
    let mut refusal = Fault(404, "NOT_FOUND", "The API has no such path.".into());
    for operation in OPERATIONS {
        if !matches(operation.path, segments) {
            continue;
        }
        if operation.method != method {
            refusal = Fault(
                405,
                "METHOD_NOT_ALLOWED",
                format!("The path does not take the method {method}."),
            );
            continue;
        }
        let mut names = Names::default();
        for (part, value) in operation.path.split('/').skip(1).zip(&segments[3..]) {
            let value = value.clone();
            match part {
                "{org}" => names.org = Some(value),
                "{sddc}" => names.sddc = value,
                "{cluster}" => names.cluster = value,
                "{task}" => names.task = value,
                _ => (),
            }
        }
        return Ok((operation, names));
    }
    Err(refusal)
}

/// What the provider does not do and where it stops.
const BOUNDS: &[&str] = &[
    "Nothing here runs vSphere. An SDDC, its clusters and its hosts are configuration in the state FAILED, never READY, and have no address of a vCenter Server or NSX. The task that would provision them ends as FAILED with the reason. Tasks that only change or delete configuration end as FINISHED.",
    "Because no SDDC is ever READY, clusters and hosts can be added to and removed from a FAILED one. The real service allows that only for an SDDC that is READY.",
    "The connected AWS account is the one that this simulator serves, 000000000000. It is connected from the start and stays connected. Compatible subnets are the subnets made with the EC2 API in that account, with a CIDR block of /26 or larger. Nothing is created in the VPC, so every connection of an SDDC is BROKEN.",
    "Free capacity, the Availability Zones and Regions that VMware offers, and the host types and core counts that fit together are not checked.",
    "Limits: 10 SDDCs that are not deleted, 20 clusters per SDDC and 2 to 16 hosts per cluster (1 for the type 1NODE). The newest 10 deleted SDDCs and the newest 500 tasks are kept. A request body has at most 64 KiB. Only the numbers for clusters and hosts come from VMware.",
    "The values of error_code and task_type are those of the simulator, because the official model does not list them.",
];

fn described(field: &Field) -> Value {
    let mut out = json!({"name": field.name, "type": match field.kind {
        Kind::Text => "string",
        Kind::Integer => "integer",
        Kind::Boolean => "boolean",
        Kind::Object => "object",
    }});
    for (name, set) in [("list", field.list), ("required", field.required)] {
        if set {
            out[name] = true.into();
        }
    }
    if !field.options.is_empty() {
        out["enum"] = json!(field.options);
    }
    if !field.fields.is_empty() {
        out["fields"] = field.fields.iter().map(described).collect();
    }
    out
}

/// The fields that a form of the console can offer.
fn form(fields: &[Field], without: &[&str]) -> Value {
    fields
        .iter()
        .filter(|f| !f.unserved && !without.contains(&f.name))
        .map(described)
        .collect()
}

fn resources() -> Value {
    let columns = |pairs: &[(&str, &str)]| -> Value {
        pairs
            .iter()
            .map(|(field, label)| json!({"field": field, "label": label}))
            .collect()
    };
    let action = |id: &str, label: &str, method: &str, path: &str, row: bool, fields: Value| json!({"id": id, "label": label, "method": method, "path": format!("{ROOT}{path}"), "row": row, "fields": fields});
    let hosts = |id: &str, label: &str, change: &str| {
        let mut out = action(
            id,
            label,
            "POST",
            &format!("/{{org}}/sddcs/{{sddc}}/esxs?action={change}"),
            true,
            form(HOSTS, &["cluster_id", "esxs"]),
        );
        out["fixed"] = json!({"cluster_id": "{cluster}"});
        out
    };
    const ONE: &str = "/{org}/sddcs/{sddc}";
    json!([
        {"id": "sddcs", "label": "SDDCs", "path": format!("{ROOT}/{{org}}/sddcs"), "key": "id", "query": [],
            "columns": columns(&[("name", "Name"), ("id", "ID"), ("sddc_state", "State"), ("resource_config.region", "Region"),
                ("resource_config.vpc_info.vpc_cidr", "Management CIDR"), ("account_link_state", "Account link")]),
            "actions": [
                action("create", "Create SDDC", "POST", "/{org}/sddcs", false, form(SDDC, &[])),
                action("rename", "Rename", "PATCH", ONE, true, form(NAME, &[])),
                action("delete", "Delete", "DELETE", ONE, true, json!([])),
            ]},
        {"id": "clusters", "label": "Clusters", "path": format!("{ROOT}{ONE}"), "items": "resource_config.clusters",
            "key": "cluster_id", "parent": "sddcs", "query": [],
            "columns": columns(&[("cluster_name", "Name"), ("cluster_id", "ID"), ("cluster_state", "State"),
                ("esx_host_info.instance_type", "Host type"), ("esx_host_list.length", "Hosts")]),
            "actions": [
                action("add-cluster", "Add cluster", "POST", "/{org}/sddcs/{sddc}/clusters", false, form(CLUSTER, &[])),
                hosts("add-hosts", "Add hosts", "add"),
                hosts("remove-hosts", "Remove hosts", "remove"),
                action("delete-cluster", "Delete cluster", "DELETE", "/{org}/sddcs/{sddc}/clusters/{cluster}", true, json!([])),
            ]},
        {"id": "tasks", "label": "Tasks", "path": format!("{ROOT}/{{org}}/tasks"), "key": "id", "query": [], "actions": [],
            "columns": columns(&[("task_type", "Type"), ("id", "ID"), ("status", "Status"), ("error_message", "Reason"),
                ("resource_id", "SDDC"), ("created", "Created")])},
        {"id": "accounts", "label": "Connected AWS accounts", "path": format!("{ROOT}/{{org}}/account-link/connected-accounts"),
            "key": "id", "query": [], "actions": [],
            "columns": columns(&[("account_number", "Account"), ("id", "ID"), ("state", "State")])},
        {"id": "subnets", "label": "Compatible subnets", "path": format!("{ROOT}/{{org}}/account-link/compatible-subnets"),
            "items": "vpc_map.*.subnets", "key": "subnet_id", "actions": [],
            "query": form(&[required(text("linkedAccountId")), required(text("region"))], &[]),
            "columns": columns(&[("subnet_id", "Subnet"), ("vpc_id", "VPC"), ("availability_zone", "Availability Zone"),
                ("subnet_cidr_block", "CIDR"), ("compatible", "Compatible"), ("note", "Note")])},
        {"id": "connections", "label": "SDDC connections", "path": format!("{ROOT}/{{org}}/account-link/sddc-connections"),
            "key": "id", "query": [], "actions": [],
            "columns": columns(&[("sddc_id", "SDDC"), ("subnet_id", "Subnet"), ("vpc_id", "VPC"),
                ("subnet_availability_zone", "Availability Zone"), ("state", "State")])},
    ])
}

/// What the owner sees of the provider. It grants no authority.
pub fn capabilities(organization: &str) -> Value {
    json!({
        "endpoint": "/_simulator/providers/vmware-cloud",
        "organization": organization,
        "resources": resources(),
        "operations": OPERATIONS.iter().map(|o| o.name).collect::<Vec<_>>(),
        "bounds": BOUNDS,
        "console": true,
        "reference": "/_simulator/docs/vmware-cloud.html",
        "authorization": "Local configured owner only (--vmware-cloud-owner); the roles of the VMware Cloud services are not modeled"
    })
}
