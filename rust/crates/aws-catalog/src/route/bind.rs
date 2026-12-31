use super::*;
use crate::model::Model;
use anyhow::{bail, ensure};

// The generated name index is sorted for lookup. Shared selectors instead
// consult candidates in internal/aws/catalog/services.go registration order.
// These are the only service groups sharing a REST name or a JSON prefix.
fn priority(service: &Service) -> u8 {
    match service.definition().model.as_str() {
        "timestream-write"
        | "ivs"
        | "chime-sdk-voice"
        | "lexv2-models"
        | "bedrock-agentcore-control"
        | "sagemaker-a2i-runtime" => 0,
        "timestream-query" | "ivs-realtime" | "chime-sdk-identity" | "lexv2-runtime"
        | "bedrock-agentcore" | "sagemaker-runtime" => 1,
        "chime-sdk-media-pipelines" => 2,
        "chime-sdk-meetings" => 3,
        "chime-sdk-messaging" => 4,
        _ => 5,
    }
}

fn compatible(model: &Model) -> anyhow::Result<()> {
    // Event, eventPayload, streaming member and XML attribute bindings
    // are already excluded by the strict model schema.
    for (name, shape) in &model.shapes {
        ensure!(
            !shape.document && !shape.streaming,
            "query shape {name} is a document or stream"
        );
        for (member, m) in &shape.members {
            ensure!(
                m.location.as_deref().is_none_or(str::is_empty),
                "query member {name}.{member} uses an unsupported XML or HTTP binding"
            );
        }
    }
    Ok(())
}

impl Index {
    pub fn new(mut services: Vec<Service>) -> anyhow::Result<Self> {
        services.sort_by(|a, b| a.definition().model.cmp(&b.definition().model));
        for pair in services.windows(2) {
            let name = &pair[0].definition().model;
            ensure!(
                *name != pair[1].definition().model,
                "catalog service {name} is registered twice"
            );
        }
        for service in &mut services {
            service.effective()?;
        }
        let listed = services.len();
        let mut order: Vec<usize> = (0..listed).collect();
        order.sort_by_key(|&i| priority(&services[i]));
        let mut index = Self {
            services,
            listed,
            targets: BTreeMap::new(),
            signing: BTreeMap::new(),
            queries: BTreeMap::new(),
        };
        for i in order {
            index.add(i)?;
        }
        Ok(index)
    }

    fn add(&mut self, i: usize) -> anyhow::Result<()> {
        let service = &self.services[i];
        let model = service.model();
        let name = &service.definition().model;
        let signing = model.signing_name();
        match model.metadata.protocol.as_str() {
            "json" => {
                let full = model.metadata.target_prefix.clone().unwrap_or_default();
                let legacy = if name == "codeconnections" {
                    Some(service.code_star()?)
                } else {
                    None
                };
                self.add_target(i, &full)?;
                if let Some((_, short)) = full.rsplit_once('.') {
                    self.add_target(i, short)?;
                }
                if let Some(alias) = legacy {
                    let j = self.services.len();
                    self.services.push(alias);
                    self.add_target(
                        j,
                        "com.amazonaws.codestar.connections.CodeStar_connections_20191201",
                    )?;
                    self.add_target(j, "CodeStar_connections_20191201")?;
                }
            }
            "rest-json" => {
                ensure!(
                    !self.queries.contains_key(signing),
                    "catalog service {name} shares signing name {signing} with a Query service"
                );
                let routes = model
                    .routes
                    .iter()
                    .map(|(op, route)| rest::Route::parse(op, &route.http))
                    .collect();
                self.signing
                    .entry(signing.into())
                    .or_default()
                    .push(Routes { service: i, routes });
            }
            "query" | "ec2" => {
                ensure!(
                    !self.queries.contains_key(signing) && !self.signing.contains_key(signing),
                    "catalog service {name} shares signing name {signing} with another service"
                );
                compatible(model).map_err(|e| anyhow::anyhow!("catalog service {name}: {e}"))?;
                self.queries.insert(signing.into(), i);
            }
            protocol => bail!("catalog service {name} uses unsupported protocol {protocol}"),
        }
        Ok(())
    }

    fn add_target(&mut self, i: usize, prefix: &str) -> anyhow::Result<()> {
        let service = &self.services[i];
        self.targets.entry(prefix.into()).or_insert(i);
        for op in service.model().routes.keys() {
            let key = format!("{prefix}.{op}");
            if let Some(&previous) = self.targets.get(&key) {
                if prefix != "Timestream_20181101" {
                    bail!("catalog has duplicate official JSON target {key}");
                }
                let declared = |s: &Service| matches!(s.route(op), Route::Declared { .. });
                if !declared(service) {
                    continue;
                }
                if declared(&self.services[previous]) {
                    if op == "DescribeEndpoints" {
                        continue;
                    }
                    bail!("catalog has duplicate official JSON target {key}");
                }
            }
            self.targets.insert(key, i);
        }
        Ok(())
    }
}
