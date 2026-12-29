//! Console metadata for implementing native catalog requests. Derive it
//! from the reviewed operation set and the corresponding SDK model.
use super::{Catalog, data, shape::wire, text};
use serde_json::{Value, json};
use std::{collections::BTreeMap, sync::OnceLock};

include!(concat!(env!("OUT_DIR"), "/aws_fields.rs"));

fn entries(value: &Value) -> BTreeMap<&str, &Value> {
    value
        .as_object()
        .into_iter()
        .flatten()
        .map(|(k, v)| (k.as_str(), v))
        .collect()
}

fn has(values: &Value, name: &str) -> bool {
    values
        .as_array()
        .is_some_and(|a| a.iter().any(|v| v == name))
}

fn empty(v: &Value) -> bool {
    match v {
        Value::Null => true,
        Value::Bool(b) => !*b,
        Value::String(s) => s.is_empty(),
        Value::Array(a) => a.is_empty(),
        Value::Object(o) => o.is_empty(),
        Value::Number(_) => false, // min/max are pointers, including zero
    }
}

fn emit(out: &mut Vec<u8>, kind: &str, v: &Value) {
    if let Some(item) = kind.strip_prefix("[]")
        && let Some(values) = v.as_array()
    {
        out.push(b'[');
        for (i, value) in values.iter().enumerate() {
            if i != 0 {
                out.push(b',')
            }
            emit(out, item, value);
        }
        out.push(b']');
    } else if v.is_object() {
        out.push(b'{');
        let mut first = true;
        let mut member = |key: &str, ty: &str, value: &Value| {
            if !first {
                out.push(b',')
            }
            first = false;
            serde_json::to_writer(&mut *out, key).unwrap();
            out.push(b':');
            emit(out, ty, value);
        };
        let fields = fields(kind.trim_start_matches('*'));
        if fields.is_empty() {
            for (name, value) in entries(v) {
                member(
                    name,
                    kind.strip_prefix("map[string]").unwrap_or("any"),
                    value,
                );
            }
        } else {
            for &(key, ty, omit) in fields {
                if !omit || !empty(&v[key]) {
                    member(key, ty, &v[key])
                }
            }
        }
        out.push(b'}');
    } else if kind == "*float64" {
        out.extend_from_slice(v.as_f64().unwrap().to_string().as_bytes());
    } else {
        serde_json::to_writer(out, v).unwrap();
    }
}

pub(crate) fn descriptors() -> Vec<u8> {
    static CACHE: OnceLock<Vec<u8>> = OnceLock::new();
    CACHE
        .get_or_init(|| {
            let services: Value =
                serde_json::from_slice(include_bytes!(concat!(env!("OUT_DIR"), "/aws_index.json")))
                    .unwrap();
            let mut bytes = br#"{"services":["#.to_vec();
            for (i, service) in services.as_array().unwrap().iter().enumerate() {
                if i != 0 {
                    bytes.push(b',')
                }
                let (spec, model) = data(&format!("{}.json", text(&service["model"]))).unwrap();
                let mut catalog = Catalog {
                    spec: serde_json::from_slice(spec).unwrap(),
                    model: serde_json::from_slice(model).unwrap(),
                    schemas: json!({}),
                };
                catalog.normalize_descriptors();
                emit(&mut bytes, "Descriptor", &catalog.describe(service));
            }
            bytes.extend_from_slice(b"]}\n");
            String::from_utf8(bytes)
                .unwrap()
                .replace('&', "\\u0026")
                .replace('<', "\\u003c")
                .replace('>', "\\u003e")
                .replace('\u{2028}', "\\u2028")
                .replace('\u{2029}', "\\u2029")
                .into_bytes()
        })
        .clone()
}

impl Catalog {
    fn target(&self, r: &Value) -> &Value {
        &self.model["shapes"][text(&r["shape"])]
    }
    fn query_protocol(&self) -> bool {
        self.model["metadata"]["protocol"] == "query"
    }

    fn flat(&self, r: &Value) -> bool {
        r["flattened"] == true || self.target(r)["flattened"] == true
    }

    fn query_key<'a>(&'a self, name: &'a str, r: &'a Value) -> &'a str {
        let own = self.serial_name(r, name);
        if self.target(r)["type"] == "list" && self.flat(r) {
            self.serial_name(&self.target(r)["member"], own)
        } else {
            own
        }
    }

    // Both encodings have recursive shapes. Reserve a key before following
    // references so shared definitions are emitted exactly once.
    fn register(&self, name: &str, shapes: &mut Value, xml: bool) {
        if !shapes[name].is_null() {
            return;
        }
        shapes[name] = json!({});
        let shape = &self.model["shapes"][name];
        let mut item = json!({"type":shape["type"]});
        if !xml {
            for field in ["enum", "min", "max", "document", "union"] {
                item[field] = shape[field].clone()
            }
        }
        match text(&shape["type"]) {
            "structure" if xml || shape["document"] != true => {
                let mut members = vec![];
                for (key, r) in entries(&shape["members"]) {
                    if !xml && has(&self.spec["NeverTaken"], &format!("{name}.{key}")) {
                        continue;
                    }
                    self.register(text(&r["shape"]), shapes, xml);
                    let field = wire(key, r);
                    let mut member = json!({"shape":r["shape"]});
                    if xml {
                        member["name"] = json!(field);
                        member["element"] = json!(self.query_key(key, r));
                        member["flattened"] = json!(self.flat(r));
                    } else {
                        member["name"] = json!(key);
                        member["required"] = json!(has(&shape["required"], key));
                        if key != field {
                            member["wire"] = json!(field)
                        }
                        if self.query_protocol() {
                            let segment = self.query_key(key, r);
                            if key != segment {
                                member["key"] = json!(segment)
                            }
                            let own = self.serial_name(r, key);
                            if own != segment {
                                member["emptyKey"] = json!(own)
                            }
                            member["flattened"] = json!(self.flat(r));
                        }
                    }
                    members.push(member)
                }
                item["members"] = Value::Array(members);
            }
            "list" | "map" => {
                for field in ["key", "value", "member"] {
                    let r = &shape[field];
                    if r.is_null() {
                        continue;
                    }
                    self.register(text(&r["shape"]), shapes, xml);
                    let mut member = json!({"shape":r["shape"]});
                    if xml {
                        member["name"] = json!("");
                        member["element"] = json!(self.serial_name(r, field));
                    } else if self.query_protocol() {
                        member["key"] = json!(self.serial_name(r, field))
                    }
                    item[if xml && field == "member" {
                        "item"
                    } else {
                        field
                    }] = member;
                }
            }
            _ => {}
        }
        shapes[name] = item;
    }

    fn describe_member(
        &self,
        op: &Value,
        input: &Value,
        name: &str,
        r: &Value,
        inputs: &mut Value,
    ) -> Value {
        let shape = self.target(r);
        let offered = has(&op["Offer"], name);
        let list = shape["type"] == "list";
        let element = &self.target(&shape["member"])["type"];
        let mut md = json!({
            "name":name,"location":r["location"],"locationName":r["locationName"],
            "type":shape["type"],"enum":shape["enum"],"min":shape["min"],"max":shape["max"],
            "pattern":shape["pattern"],"required":has(&input["required"],name) || op["Kind"]=="list" && offered
        });
        if list {
            md["element"] = element.clone()
        }
        if (offered || matches!(text(&op["Kind"]), "create" | "update" | "put" | "tag"))
            && (matches!(text(&shape["type"]), "structure" | "map") || list && element != "string")
        {
            md["shape"] = r["shape"].clone();
            self.register(text(&r["shape"]), inputs, false);
        }
        if self.query_protocol() {
            let key = self.query_key(name, r);
            md["key"] = json!(key);
            if list {
                if self.flat(r) {
                    md["flattened"] = json!(true)
                } else {
                    md["itemKey"] = json!(self.serial_name(&shape["member"], "member"))
                }
                let own = self.serial_name(r, name);
                if own != key {
                    md["emptyKey"] = json!(own)
                }
            }
        }
        md
    }
    fn tag_shape(&self, r: &Value) -> bool {
        let shape = self.target(r);
        if shape["type"] == "map" {
            return ["key", "value"]
                .iter()
                .all(|key| self.target(&shape[*key])["type"] == "string");
        }
        let item = self.target(&shape["member"]);
        let members = &item["members"];
        shape["type"] == "list"
            && item["type"] == "structure"
            && members.as_object().is_some_and(|m| m.len() == 2)
            && [
                ["Tags", "ResourceType"],
                ["Key", "Value"],
                ["key", "value"],
                ["TagKey", "TagValue"],
                ["tagKey", "tagValue"],
            ]
            .iter()
            .any(|pair| pair.iter().all(|key| !members[*key].is_null()))
    }

    fn resource_wire<'a>(&'a self, res: &Value, name: &'a str) -> &'a str {
        for key in ["Shape", "Summary"] {
            let r = &self.model["shapes"][text(&res[key])]["members"][name];
            if !r.is_null() {
                return wire(name, r);
            }
        }
        name
    }

    fn editable<'a>(&self, op: &Value, res: &Value, input: &'a Value) -> Vec<&'a str> {
        let resource = &self.model["shapes"][text(&res["Shape"])]["members"];
        entries(&input["members"])
            .into_keys()
            .filter(|&key| {
                if ["Lookup", "Parent", "Ancestor", "Names", "Token"]
                    .iter()
                    .any(|field| op[*field] == key)
                    || ["LookupAlt", "Accept", "Match", "Hide"]
                        .iter()
                        .any(|field| has(&op[*field], key))
                    || op["Children"]["Member"] == key
                    || text(&op["Lookup"]).split('.').next() == Some(key)
                    || !op["Fixed"][key].is_null()
                    || has(&self.spec["AccountMembers"], key)
                    || self.spec["Model"] == "ec2" && key == "DryRun"
                {
                    return false;
                }
                let target = res["Aliases"]
                    .as_array()
                    .into_iter()
                    .flatten()
                    .find(|a| a["Input"] == key)
                    .map(|a| text(&a["Stored"]))
                    .unwrap_or(key);
                resource[target].is_null() || has(&op["Fields"], key)
            })
            .collect()
    }

    fn output_keys(&self, op: &Value, res: &Value, input: &Value, output: &Value, od: &mut Value) {
        let resource = |shape: &Value| {
            !shape.is_null() && (shape == &res["Shape"] || shape == &res["Summary"])
        };
        let list = op["Kind"] == "list";
        for (name, r) in entries(&output["members"]) {
            let field = wire(name, r);
            if (resource(&r["shape"]) || op["Element"] == r["shape"]) && output["payload"] != name {
                od["wrapper"] = json!(field);
            }
            if op["Kind"] == "list-tags" && self.tag_shape(r) {
                od["tagsKey"] = json!(field)
            }
            let shape = self.target(r);
            if shape["type"] != "list" {
                continue;
            }
            let item = self.target(&shape["member"]);
            if resource(&shape["member"]["shape"]) {
                item_keys(od, res, item, field);
            } else if list && !empty(&res["Summary"]) && item["union"] == true {
                for (variant, m) in entries(&item["members"]) {
                    if m["shape"] == res["Summary"] {
                        od["itemMember"] = json!(wire(variant, m));
                        item_keys(od, res, self.target(m), field)
                    }
                }
            }
        }
        if !list {
            return;
        }
        if empty(&od["items"])
            && let Some(payload) = output["payload"].as_str()
        {
            for (name, r) in entries(&self.target(&output["members"][payload])["members"]) {
                let shape = self.target(r);
                if shape["type"] == "list" && resource(&shape["member"]["shape"]) {
                    item_keys(od, res, self.target(&shape["member"]), wire(name, r));
                }
            }
        }
        if empty(&od["items"])
            && let Some(value) = op["ListValue"].as_str()
        {
            for (name, r) in entries(&output["members"]) {
                let shape = self.target(r);
                if shape["type"] == "list" && self.target(&shape["member"])["type"] == "string" {
                    od["valueItems"] = json!(wire(name, r));
                    od["valueMember"] = json!(self.resource_wire(res, value));
                    break;
                }
            }
        }
        let page = &self.model["operations"][text(&op["Name"])]["paginator"];
        let mut from = text(&page["input_token"]);
        let mut to = text(&page["output_token"]).to_owned();
        if page.is_null() {
            for key in ["NextToken", "nextToken", "Marker", "marker"] {
                if input["members"][key].is_null() {
                    continue;
                }
                let title = format!("{}{}", key[..1].to_uppercase(), &key[1..]);
                for candidate in [
                    format!("Next{title}"),
                    format!("next{title}"),
                    key.to_owned(),
                ] {
                    if !output["members"][&candidate].is_null() {
                        from = key;
                        to = candidate;
                        break;
                    }
                }
            }
        }
        if self.spec["Model"] == "firehose" && op["Name"] == "ListDeliveryStreams" {
            from = "ExclusiveStartDeliveryStreamName";
            od["moreResults"] = json!("HasMoreDeliveryStreams");
        }
        od["inputToken"] = json!(from);
        od["outputToken"] = json!(wire(&to, &output["members"][&to]));
    }

    fn describe_op(&self, op: &Value, res: &Value, inputs: &mut Value) -> Value {
        let official = &self.model["operations"][text(&op["Name"])];
        let input = &self.model["shapes"][text(&official["input"])];
        let output = &self.model["shapes"][text(&official["output"])];
        let mut od = json!({"name":op["Name"],"method":official["http"]["method"],"uri":official["http"]["requestUri"],
            "lookup":op["Lookup"],"parent":op["Parent"],"fixed":op["Fixed"],"token":op["Token"],"offer":op["Offer"],
            "replaces":op["Replaces"],"clears":op["Clears"],"reads":op["Reads"]});
        if self.model["metadata"]["protocol"] == "json" {
            od["method"] = json!("POST");
            od["uri"] = json!("/");
        }
        if op["Replaces"] == true {
            od["from"] = op["From"].clone()
        }
        if let Some(lookup) = op["Lookup"].as_str() {
            let last = lookup.rsplit('.').next().unwrap();
            let lower = last.to_ascii_lowercase();
            od["lookupKey"] = json!(if res["ARNMember"] == last || lower.ends_with("arn") {
                "arn"
            } else if res["IDMember"] == last
                || !empty(&res["IDMember"])
                    && (lower.ends_with("id") || lower.ends_with("identifier"))
            {
                "id"
            } else {
                "name"
            });
        }
        let members = entries(&input["members"]);
        if !members.is_empty() {
            od["members"] = members
                .into_iter()
                .map(|(name, r)| self.describe_member(op, input, name, r, inputs))
                .collect();
        }
        if op["Kind"] == "update" {
            od["editable"] = json!(self.editable(op, res, input))
        }
        if self.query_protocol() {
            od["output"] = official["output"].clone();
            od["resultWrapper"] = official["resultWrapper"].clone();
        }
        self.output_keys(op, res, input, output, &mut od);
        od
    }

    fn resource(&self, res: &Value, tagging: &Value, inputs: &mut Value) -> Value {
        let mut rd = json!({"kind":res["Kind"],"parent":res["Parent"],"parentService":res["ParentService"],
            "limit":res["Limit"].as_u64().filter(|v|*v!=0).unwrap_or(100),"operations":{}});
        for (field, prefix) in [
            ("ARNMember", "arn"),
            ("NameMember", "name"),
            ("IDMember", "id"),
            ("Token", "token"),
        ] {
            if field != "Token" {
                rd[format!("{prefix}Member")] = res[field].clone()
            }
            rd[format!("{prefix}Wire")] = json!(self.resource_wire(res, text(&res[field])));
        }
        if empty(&res["ARNMember"]) && res["Supplied"].is_null() && !empty(tagging) {
            rd["arnTemplate"] = res["ARN"].clone()
        }
        if tagging["list-tags"].is_null() {
            for (name, r) in entries(&self.model["shapes"][text(&res["Shape"])]["members"]) {
                if name.to_ascii_lowercase().contains("tag") && self.tag_shape(r) {
                    rd["tagsWire"] = json!(wire(name, r))
                }
            }
        }
        let ops: Vec<_> = self.spec["Ops"]
            .as_array()
            .unwrap()
            .iter()
            .filter_map(|op| {
                if let Some((fixed, _)) = entries(&op["Kinds"])
                    .into_iter()
                    .find(|(_, kind)| **kind == res["Kind"])
                {
                    let mut own = op.clone();
                    own["Fixed"] = json!({(text(&op["KindBy"])):fixed});
                    own["Resource"] = res["Kind"].clone();
                    Some(own)
                } else if op["Resource"] == res["Kind"] {
                    Some(op.clone())
                } else {
                    None
                }
            })
            .collect();
        let marked = ops
            .iter()
            .any(|o| o["Kind"] == "update" && o["Edit"] == true);
        let mut best = None;
        for op in &ops {
            let kind = text(&op["Kind"]);
            let name = text(&op["Name"]);
            if !op["Handle"].is_null() {
                if self.spec["Model"] == "budgets" {
                    rd["operations"][name] = self.describe_op(op, res, inputs)
                }
                if op["Described"] != true {
                    continue;
                }
            }
            if kind == "update" {
                let input = &self.model["shapes"][text(&self.model["operations"][name]["input"])];
                if op["Edit"] != true && (marked || self.editable(op, res, input).is_empty()) {
                    continue;
                }
            }
            let mut od = self.describe_op(op, res, inputs);
            if kind == "list" {
                let rank = if !empty(&op["Names"]) {
                    od["names"] = op["Names"].clone();
                    rd["operations"]["describe"] = od.clone();
                    0
                } else if !empty(&od["items"]) {
                    2
                } else {
                    u8::from(!empty(&od["valueItems"]))
                };
                if best.is_some_and(|previous| previous >= rank) {
                    continue;
                }
                best = Some(rank);
                if op["EveryParent"] == true {
                    rd["parent"] = Value::Null
                }
            }
            rd["operations"][kind] = od;
        }
        rd
    }
    fn describe(&self, summary: &Value) -> Value {
        let meta = &self.model["metadata"];
        let spec = &self.spec;
        let mut service = json!({
            "model":spec["Model"],"title":spec["Title"],"serviceId":meta["serviceId"],"apiVersion":meta["apiVersion"],
            "protocol":meta["protocol"],"jsonVersion":meta["jsonVersion"],"targetPrefix":meta["targetPrefix"],
            "signingName":meta["signingName"].as_str().unwrap_or(text(&meta["endpointPrefix"])),
            "iamPrefix":spec["IAMPrefix"],"global":spec["Global"],"account":"000000000000",
            "accountMembers":spec["AccountMembers"],"issues":spec["Issues"],"officialOperations":summary["official"],
            "bounds":spec["Bounds"],"source":self.model["source"]
        });
        let mut names = vec![];
        let mut inputs = json!({});
        for op in spec["Ops"].as_array().unwrap() {
            let name = text(&op["Name"]);
            names.push(name);
            if self.query_protocol()
                && let Some(output) = self.model["operations"][name]["output"].as_str()
            {
                self.register(output, &mut service["xmlShapes"], true);
            }
            let kind = text(&op["Kind"]);
            match kind {
                "query" => {
                    service["queries"][name] = self.describe_op(op, &Value::Null, &mut inputs)
                }
                "tag" | "untag" | "list-tags" => {
                    let od = self.describe_op(op, &Value::Null, &mut inputs);
                    if kind != "list-tags" || !self.query_protocol() || !empty(&od["tagsKey"]) {
                        service["tagging"][kind] = od;
                    }
                }
                _ => {}
            }
        }
        names.sort_unstable();
        service["operations"] = json!(names);
        if let Some(resources) = spec["Resources"].as_array() {
            service["resources"] = resources
                .iter()
                .map(|res| self.resource(res, &service["tagging"], &mut inputs))
                .collect();
        }
        service["inputShapes"] = inputs;
        service
    }

    // Match the binding-time corrections of SDK patterns in engine.go.
    fn normalize_descriptors(&mut self) {
        let shapes = &mut self.model["shapes"];
        let (target, from, to) = match text(&self.spec["Model"]) {
            "ec2" => {
                ec2_query(&mut self.model);
                return;
            }
            "forecast" => {
                for (parent, member, alias) in [
                    ("S3Config", "RoleArn", "ForecastIAMRoleArn"),
                    ("EncryptionConfig", "RoleArn", "ForecastIAMRoleArn"),
                    ("Filter", "Value", "ForecastFilterValue"),
                ] {
                    if shapes[parent]["members"][member]["shape"] == "Arn" {
                        shapes[alias] = shapes["Arn"].clone();
                        shapes[alias]["pattern"] = json!(if member == "RoleArn" {
                            r"^arn:([a-z\d-]+):iam::[0-9]{12}:role/.+$"
                        } else {
                            ""
                        });
                        shapes[parent]["members"][member]["shape"] = json!(alias);
                    }
                }
                (
                    "Frequency",
                    "^Y|M|W|D|H|30min|15min|10min|5min|1min$",
                    "^([1-9][0-9]?)?(Y|M|W|D|H)$|^[1-9][0-9]?min$",
                )
            }
            "ivs" | "ivs-realtime" | "ivschat" => ("ResourceArn", ":[a-z-]/", ":[a-z-]+/"),
            "managedblockchain" => ("ArnString", "^arn:.+:.+:.+:.+:.+", "^arn:.+:.+:.+:.*:.+"),
            "codeguru-reviewer" => (
                "Arn",
                r":[a-z-]+:[\w-]+$",
                r":([a-z-]+|[a-z-]+:[\w-]+:[a-z-]+):[\w-]+$",
            ),
            "appsync" => ("MappingTemplate", "^.*$", "(?s)^.*$"),
            _ => return,
        };
        if let Some(pattern) = shapes[target]["pattern"].as_str() {
            shapes[target]["pattern"] = json!(pattern.replacen(from, to, 1));
        }
    }
}

// EC2 requests flatten lists and capitalize parameter names. Keep a
// separate copy of shared shapes to preserve the original output XML.
fn ec2_query(model: &mut Value) {
    use std::collections::BTreeSet;
    let reachable = |root: &str| {
        let mut seen = BTreeSet::new();
        let mut todo: Vec<_> = entries(&model["operations"])
            .into_values()
            .filter_map(|o| o[root].as_str())
            .collect();
        while let Some(name) = todo.pop() {
            if !seen.insert(name.to_owned()) {
                continue;
            }
            let shape = &model["shapes"][name];
            todo.extend(
                entries(&shape["members"])
                    .into_values()
                    .chain([&shape["member"], &shape["key"], &shape["value"]])
                    .filter_map(|r| r["shape"].as_str()),
            );
        }
        seen
    };
    let output = reachable("output");
    let input = reachable("input");
    let rename = |name: &str| {
        if output.contains(name) {
            format!("{name}Parameter")
        } else {
            name.to_owned()
        }
    };
    let mut normalized = BTreeMap::new();
    for name in input {
        let mut shape = model["shapes"][&name].clone();
        shape["locationName"] = Value::Null;
        if shape["type"] == "list" {
            shape["flattened"] = json!(true);
            shape["member"] = json!({"shape":rename(text(&shape["member"]["shape"]))});
        }
        if let Some(members) = shape["members"].as_object_mut() {
            for r in members.values_mut() {
                let child = text(&r["shape"]);
                let mut key = text(&r["queryName"]).to_owned();
                if key.is_empty() {
                    key = [&r["locationName"], &model["shapes"][child]["locationName"]]
                        .into_iter()
                        .map(text)
                        .find(|v| !v.is_empty())
                        .unwrap_or_default()
                        .to_owned();
                    if let Some(first) = key.get_mut(..1) {
                        first.make_ascii_uppercase()
                    }
                }
                r["shape"] = json!(rename(child));
                r["locationName"] = json!(key);
            }
        }
        normalized.insert(rename(&name), shape);
    }
    model["metadata"]["protocol"] = json!("query");
    model["shapes"].as_object_mut().unwrap().extend(normalized);
    for op in model["operations"].as_object_mut().unwrap().values_mut() {
        if let Some(name) = op["input"].as_str() {
            op["input"] = json!(rename(name))
        }
    }
}

fn item_keys(od: &mut Value, res: &Value, item: &Value, field: &str) {
    od["items"] = json!(field);
    for (key, source, generator) in [
        ("itemName", "NameMember", "$name"),
        ("itemArn", "ARNMember", "$arn"),
        ("itemId", "IDMember", "$id"),
    ] {
        let member = text(&res[source]);
        if member.is_empty() {
            continue;
        }
        let members = &item["members"];
        let identity = if !members[member].is_null() {
            Some(member)
        } else {
            entries(&res["Generate"])
                .into_iter()
                .find(|(k, v)| **v == generator && !members[*k].is_null())
                .map(|(k, _)| k)
        };
        if let Some(name) = identity {
            od[key] = json!(wire(name, &members[name]))
        }
    }
    if res["IdentityOnly"] == true && empty(&od["itemId"]) {
        od["itemId"] = od["itemArn"].clone()
    }
}
