//! Azure reference documents for DefaultCloudStorageConfig. The data-plane
//! operation declarations follow internal/azure/{appconfig,table,keyvault}.
mod queue;
use serde_json::{Value, json};

const ACCOUNT: &str = "tenkacloudlocal";
const BASE: &str = "/_simulator/providers/";

#[derive(Clone, Copy)]
enum Plane {
    AppConfig,
    Table,
    KeyVault,
}

impl Plane {
    fn model(self) -> &'static str {
        match self {
            Self::AppConfig => "azure-appconfig",
            Self::Table => "azure-table",
            Self::KeyVault => "azure-keyvault",
        }
    }
    fn title(self) -> &'static str {
        match self {
            Self::AppConfig => "App Configuration",
            Self::Table => "Table Storage",
            Self::KeyVault => "Key Vault",
        }
    }

    fn reference(self) -> Value {
        let version = match self {
            Self::Table => "2019-02-02",
            _ => "2026-04-01",
        };
        let (suffix, about, operations) = match self {
            Self::AppConfig => (
                "{store}",
                format!(
                    "Send api-version={version}. Replace {{store}} with the name of a configuration store that was created through Azure Resource Manager."
                ),
                app_config(),
            ),
            Self::Table => (
                ACCOUNT,
                format!(
                    "Send x-ms-version: {version}. An entity group transaction is a POST of multipart/mixed to /$batch; use an official client for it."
                ),
                table(),
            ),
            Self::KeyVault => (
                "{vault}",
                format!(
                    "Send api-version={version}. Replace {{vault}} with the name of a key vault that was created through Azure Resource Manager. Use dummy values only: secrets and private keys are stored without encryption."
                ),
                key_vault(),
            ),
        };
        let url = format!("{BASE}{}/{suffix}", self.model());
        let mut paths = json!({});
        for op in operations {
            let mut parameters = Vec::new();
            for part in op.path.split('{').skip(1) {
                let (name, _) = part.split_once('}').expect("closed path template");
                parameters.push(
                    json!({"name":name, "in":"path", "required":true,"schema":{"type":"string"}}),
                );
            }
            let table = matches!(self, Self::Table);
            for name in (!table)
                .then_some("api-version")
                .into_iter()
                .chain(op.query.iter().copied())
            {
                parameters.push(json!({"name": name,"in":"query","schema":{"type":"string"}}));
            }
            if table {
                // Preserve declaration order for Go's header map.
                parameters.push(header("x-ms-version", version));
                if op.conditional {
                    parameters.push(header("If-Match", "*"));
                }
            }
            let mut operation = json!({"operationId":op.id, "summary":op.id,"parameters":parameters,
                "responses":{"default":{"description":"The response of the simulator."}}});
            if let Some(example) = op.example {
                operation["requestBody"] =
                    json!({"content":{"application/json":{"example":example}}});
            }
            paths[op.path][op.method] = operation;
        }
        json!({"openapi":"3.1.0", "info":{"title":self.title(),"version":version,"description":about}, "servers":[{"url":url}],"paths":paths})
    }
}

fn header(name: &str, default: &str) -> Value {
    json!({"name":name, "in":"header", "required":true, "schema":{"type":"string","default":default}})
}

pub(crate) fn document(name: &str) -> Option<Value> {
    if name == "azure-queue/openapi.json" {
        return Some(queue::openapi(ACCOUNT));
    }
    let model = name.strip_prefix("azure-data/")?.strip_suffix(".json")?;
    let planes = [Plane::AppConfig, Plane::Table, Plane::KeyVault];
    if model == "index" {
        return Some(Value::Array(
            planes
                .map(|p| json!({"title":p.title(),"model":p.model()}))
                .into(),
        ));
    }
    planes
        .into_iter()
        .find(|p| p.model() == model)
        .map(Plane::reference)
}

struct Operation {
    id: &'static str,
    method: &'static str,
    path: &'static str,
    query: &'static [&'static str],
    conditional: bool,
    example: Option<Value>,
}

fn op(id: &'static str, method: &'static str, path: &'static str) -> Operation {
    Operation {
        id,
        method,
        path,
        query: &[],
        conditional: false,
        example: None,
    }
}
impl Operation {
    fn query(mut self, names: &'static [&'static str]) -> Self {
        self.query = names;
        self
    }
    fn conditional(mut self) -> Self {
        self.conditional = true;
        self
    }
    fn example(mut self, body: Value) -> Self {
        self.example = Some(body);
        self
    }
}

fn app_config() -> Vec<Operation> {
    vec![
        op("GetKeys", "get", "/keys")
            .query(&["name", "$Select", "After"]),
        op("GetKeyValues", "get", "/kv")
            .query(&["key", "label", "tags", "snapshot", "$Select", "After"]),
        op("GetKeyValue", "get", "/kv/{key}")
            .query(&["label", "tags", "$Select"]),
        op("PutKeyValue", "put", "/kv/{key}")
            .query(&["label"])
            .example(json!({"value": "blue", "content_type": "text/plain", "tags": {"env": "prod"}})),
        op("DeleteKeyValue", "delete", "/kv/{key}")
            .query(&["label"]),
        op("GetLabels", "get", "/labels")
            .query(&["name", "$Select", "After"]),
        op("PutLock", "put", "/locks/{key}")
            .query(&["label"]),
        op("DeleteLock", "delete", "/locks/{key}")
            .query(&["label"]),
        op("GetRevisions", "get", "/revisions")
            .query(&["key", "label", "tags", "$Select", "After"]),
        op("GetSnapshots", "get", "/snapshots")
            .query(&["name", "status", "$Select", "After"]),
        op("GetSnapshot", "get", "/snapshots/{name}")
            .query(&["$Select"]),
        op("CreateSnapshot", "put", "/snapshots/{name}")
            .example(json!({"filters": [{"key": "app1/*", "label": "prod"}], "composition_type": "key", "retention_period": 3600})),
        op("UpdateSnapshot", "patch", "/snapshots/{name}")
            .example(json!({"status": "archived"})),
        op("GetOperationDetails", "get", "/operations")
            .query(&["snapshot"]),
    ]
}

fn table() -> Vec<Operation> {
    const ENTITY: &str = "/{table}(PartitionKey='{partitionKey}',RowKey='{rowKey}')";
    vec![
        op("Table_Query", "get", "/Tables")
            .query(&["$filter", "$select", "$top", "NextTableName"]),
        op("Table_Create", "post", "/Tables")
            .example(json!({"TableName": "Orders"})),
        op("Table_Query_One", "get", "/Tables('{table}')"),
        op("Table_Delete", "delete", "/Tables('{table}')"),
        op("Table_QueryEntities", "get", "/{table}()")
            .query(&["$filter", "$select", "$top", "NextPartitionKey", "NextRowKey"]),
        op("Table_InsertEntity", "post", "/{table}")
            .example(json!({"PartitionKey": "sales", "RowKey": "0001", "Amount": 12.5, "Count@odata.type": "Edm.Int64", "Count": "3"})),
        op("Table_QueryEntityWithPartitionAndRowKey", "get", ENTITY)
            .query(&["$select"]),
        op("Table_UpdateEntity", "put", ENTITY)
            .conditional()
            .example(json!({"Amount": 15.5})),
        op("Table_MergeEntity", "patch", ENTITY)
            .conditional()
            .example(json!({"Amount": 15.5})),
        op("Table_DeleteEntity", "delete", ENTITY)
            .conditional(),
    ]
}

fn key_vault() -> Vec<Operation> {
    vec![
        op("GetSecrets", "get", "/secrets")
            .query(&["maxresults", "$skiptoken"]),
        op("SetSecret", "put", "/secrets/{secret-name}")
            .example(json!({"value": "dummy value", "contentType": "text/plain", "tags": {"env": "test"}})),
        op("DeleteSecret", "delete", "/secrets/{secret-name}"),
        op("GetSecretVersions", "get", "/secrets/{secret-name}/versions")
            .query(&["maxresults", "$skiptoken"]),
        op("GetSecret", "get", "/secrets/{secret-name}/{secret-version}"),
        op("UpdateSecret", "patch", "/secrets/{secret-name}/{secret-version}")
            .example(json!({"attributes": {"enabled": false}})),
        op("GetDeletedSecrets", "get", "/deletedsecrets")
            .query(&["maxresults", "$skiptoken"]),
        op("GetDeletedSecret", "get", "/deletedsecrets/{secret-name}"),
        op("PurgeDeletedSecret", "delete", "/deletedsecrets/{secret-name}"),
        op("RecoverDeletedSecret", "post", "/deletedsecrets/{secret-name}/recover"),
        op("GetKeys", "get", "/keys")
            .query(&["maxresults", "$skiptoken"]),
        op("ImportKey", "put", "/keys/{key-name}")
            .example(json!({"key": {"kty": "EC", "crv": "P-256", "x": "", "y": "", "d": ""}})),
        op("DeleteKey", "delete", "/keys/{key-name}"),
        op("CreateKey", "post", "/keys/{key-name}/create")
            .example(json!({"kty": "RSA", "key_size": 2048})),
        op("RotateKey", "post", "/keys/{key-name}/rotate"),
        op("GetKeyVersions", "get", "/keys/{key-name}/versions")
            .query(&["maxresults", "$skiptoken"]),
        op("GetKey", "get", "/keys/{key-name}/{key-version}"),
        op("UpdateKey", "patch", "/keys/{key-name}/{key-version}")
            .example(json!({"attributes": {"enabled": false}})),
        op("encrypt", "post", "/keys/{key-name}/{key-version}/encrypt")
            .example(json!({"alg": "RSA-OAEP-256", "value": "ZHVtbXk"})),
        op("decrypt", "post", "/keys/{key-name}/{key-version}/decrypt")
            .example(json!({"alg": "RSA-OAEP-256", "value": "ZHVtbXk"})),
        op("sign", "post", "/keys/{key-name}/{key-version}/sign")
            .example(json!({"alg": "RS256", "value": "n4bQgYhMfWWaL-qgxVrQFaO_TxsrC4Is0V1sFbDwCgg"})),
        op("verify", "post", "/keys/{key-name}/{key-version}/verify")
            .example(json!({"alg": "RS256", "digest": "n4bQgYhMfWWaL-qgxVrQFaO_TxsrC4Is0V1sFbDwCgg", "value": ""})),
        op("wrapKey", "post", "/keys/{key-name}/{key-version}/wrapkey")
            .example(json!({"alg": "RSA-OAEP-256", "value": "ZHVtbXk"})),
        op("unwrapKey", "post", "/keys/{key-name}/{key-version}/unwrapkey")
            .example(json!({"alg": "RSA-OAEP-256", "value": "ZHVtbXk"})),
        op("GetDeletedKeys", "get", "/deletedkeys")
            .query(&["maxresults", "$skiptoken"]),
        op("GetDeletedKey", "get", "/deletedkeys/{key-name}"),
        op("PurgeDeletedKey", "delete", "/deletedkeys/{key-name}"),
        op("RecoverDeletedKey", "post", "/deletedkeys/{key-name}/recover"),
    ]
}
