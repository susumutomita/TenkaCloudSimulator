//! Only after shared model validation. No image lookups or execution.
use super::super::{ARN, check_tags};
use super::{operations::record, *};

fn source(value: &Value, account: &str) -> Result<Value> {
    let mut out = value.clone();
    let code = value["CodeRepository"].is_object();
    if code == value["ImageRepository"].is_object() {
        return Err(Error::InvalidRequest(
            "SourceConfiguration needs exactly one of CodeRepository and ImageRepository.",
        ));
    }
    if code {
        return Err(Error::InvalidRequest(
            "Source code repositories are not supported: the simulator neither fetches Git repositories nor builds them. Use ImageRepository.",
        ));
    }
    let image = &value["ImageRepository"];
    let id = image["ImageIdentifier"].as_str().ok_or(Error::Storage)?;
    let kind = image["ImageRepositoryType"]
        .as_str()
        .ok_or(Error::Storage)?;
    let private = id
        .split_once(".dkr.ecr.")
        .is_some_and(|(n, _)| n.len() == 12 && n.bytes().all(|b| b.is_ascii_digit()));
    if !matches!((kind, private), ("ECR", true) | ("ECR_PUBLIC", false))
        || (!private && !id.starts_with("public.ecr.aws/"))
    {
        return Err(Error::InvalidConfiguration(format!(
            "ImageRepositoryType {kind} does not match the image identifier."
        )));
    }
    let auth = &value["AuthenticationConfiguration"];
    if auth.get("ConnectionArn").is_some() {
        return Err(Error::InvalidRequest(
            "ConnectionArn applies to source code repositories, which are not supported.",
        ));
    }
    if private && auth.get("AccessRoleArn").is_none() {
        return Err(Error::InvalidRequest(
            "AuthenticationConfiguration.AccessRoleArn is required for an ECR image repository.",
        ));
    }
    if let Some(config) = image.get("ImageConfiguration") {
        if config["RuntimeEnvironmentVariables"].get("PORT").is_some() {
            return Err(Error::InvalidRequest(
                "PORT is a reserved environment variable of App Runner.",
            ));
        }
        let config = fill(config, json!({"Port":"8080"}))?;
        let port = config["Port"].as_str().ok_or(Error::Storage)?;
        if port.len() > 5
            || !port.bytes().all(|b| b.is_ascii_digit())
            || port.parse::<u16>().unwrap_or(0) == 0
        {
            return Err(Error::InvalidRequest(
                "ImageConfiguration.Port must be a TCP port number from 1 to 65535.",
            ));
        }
        out["ImageRepository"]["ImageConfiguration"] = config;
    }
    fill(
        &out,
        json!({"AutoDeploymentsEnabled":id.starts_with(&format!("{account}.dkr.ecr."))}),
    )
}

fn keep(doc: &mut Value) {
    if doc["_instance"].is_null() {
        return;
    }
    let mut previous = json!({});
    for key in [
        "SourceConfiguration",
        "InstanceConfiguration",
        "HealthCheckConfiguration",
        "NetworkConfiguration",
        "ObservabilityConfiguration",
        "AutoScalingConfigurationArn",
        "AutoScalingConfigurationSummary",
    ] {
        if let Some(v) = doc.get(key) {
            previous[key] = v.clone()
        }
    }
    doc["_rollback"] = previous;
}

impl Services<'_> {
    /// Some(service_id) creates, None updates. The catalog callback must
    /// insert with a fresh sequence and tags, or update preserving both.
    pub fn configure(
        &mut self,
        input: &Value,
        service_id: Option<&str>,
        operation_id: &str,
        mut authorize: impl FnMut(&str, &str) -> bool,
        write: impl FnOnce(&Transaction<'_>, &Value, Option<&Value>) -> Result<()>,
    ) -> Result<Value> {
        let mut config = input.clone();
        if let Some(v) = input.get("SourceConfiguration") {
            config["SourceConfiguration"] = source(v, self.account)?
        }
        if let Some(v) = input.get("InstanceConfiguration") {
            instance(v)?;
        }
        validate_references(input)?;
        if let Some(arn) = input["AutoScalingConfigurationArn"].as_str()
            && !ARN.is_match(arn)
        {
            return Err(Error::InvalidRequest(
                "AutoScalingConfigurationArn must name an App Runner auto scaling configuration of this partition.",
            ));
        }
        let (action, target, kind) = if service_id.is_some() {
            check_tags(input)?;
            let name = input["ServiceName"].as_str().ok_or(Error::Storage)?;
            (
                "apprunner:CreateService",
                format!(
                    "arn:aws:apprunner:{}:{}:service/{name}/*",
                    self.region, self.account
                ),
                "CREATE_SERVICE",
            )
        } else {
            (
                "apprunner:UpdateService",
                input["ServiceArn"]
                    .as_str()
                    .ok_or(Error::Storage)?
                    .to_owned(),
                "UPDATE_SERVICE",
            )
        };
        if !authorize(action, &target) {
            return Err(Error::Denied);
        }
        for reference in [
            &input["AutoScalingConfigurationArn"],
            &input["NetworkConfiguration"]["EgressConfiguration"]["VpcConnectorArn"],
            &input["ObservabilityConfiguration"]["ObservabilityConfigurationArn"],
        ] {
            if let Some(arn) = reference.as_str()
                && !authorize(action, arn)
            {
                return Err(Error::Denied);
            }
        }
        let tx = self.db.transaction()?;
        let mut doc = if let Some(id) = service_id {
            if id.len() != 32
                || !id.bytes().all(|b| b.is_ascii_hexdigit())
                || config.get("SourceConfiguration").is_none()
            {
                return Err(Error::Storage);
            }
            if input["Tags"].as_array().is_some_and(|v| v.len() > 50) {
                return Err(Error::TooManyTags);
            }
            let name = input["ServiceName"].as_str().ok_or(Error::Storage)?;
            let cutoff = self
                .now_ms
                .checked_sub(rules::WINDOW_MS)
                .ok_or(Error::Storage)?;
            let (count,duplicate):(i64,bool)=tx.query_row("SELECT count(*),COALESCE(MAX(r.name=?),0) FROM aws_catalog_resources r
 WHERE service='apprunner' AND kind='service' AND region=? AND NOT EXISTS(SELECT 1 FROM aws_apprunner_operations o WHERE o.service_arn=r.arn AND o.type='DELETE_SERVICE' AND o.started_ms<=?)",(name,self.region,cutoff),|r|Ok((r.get(0)?,r.get(1)?)))?;
            if duplicate {
                return Err(Error::InvalidConfiguration(format!(
                    "An App Runner service named {name} already exists in this Region."
                )));
            }
            if count >= 30 {
                return Err(Error::ServiceQuota);
            }
            config = fill(
                &config,
                json!({"InstanceConfiguration":{},"HealthCheckConfiguration":{},"NetworkConfiguration":{}}),
            )?;
            let mut base = json!({"ServiceName":name,"ServiceArn":format!("arn:aws:apprunner:{}:{}:service/{name}/{id}",self.region,self.account),"ServiceId":id,"CreatedAt":timestamp(self.now_ms)?,"ServiceUrl":format!("{}.{}.awsapprunner.com",&id[..10],self.region)});
            if let Some(v) = input.get("EncryptionConfiguration") {
                base["EncryptionConfiguration"] = v.clone()
            }
            base
        } else {
            let mut existing = find(&tx, self.region, &target)?;
            let (status, _) =
                latest(&tx, &target)?.state(!existing["_instance"].is_null(), self.now_ms)?;
            if !matches!(status, "RUNNING" | "CREATE_FAILED") {
                return Err(Error::InvalidState(format!(
                    "UpdateService cannot run while the service status is {status}."
                )));
            }
            if input.as_object().ok_or(Error::Storage)?.len() < 2 && status != "CREATE_FAILED" {
                return Err(Error::InvalidRequest(
                    "UpdateService needs at least one configuration member to change.",
                ));
            }
            keep(&mut existing);
            existing
        };
        if let Some(v) = config.get("SourceConfiguration") {
            doc["SourceConfiguration"] = v.clone()
        }
        let doc = settings(&tx, self.region, self.account, &doc, &config)?;
        let arn = doc["ServiceArn"].as_str().ok_or(Error::Storage)?;
        let mut tags = json!({});
        if let Some(items) = input["Tags"].as_array() {
            for tag in items {
                tags[tag["Key"].as_str().ok_or(Error::Storage)?] =
                    tag["Value"].as_str().unwrap_or_default().into();
            }
        }
        write(&tx, &doc, service_id.map(|_| &tags))?;
        if find(&tx, self.region, arn)? != doc {
            return Err(Error::Storage);
        }
        record(&tx, arn, operation_id, kind, self.now_ms)?;
        let service = view(&tx, &doc, self.region, self.account, self.now_ms, false)?;
        tx.commit()?;
        Ok(json!({"Service":service,"OperationId":operation_id}))
    }
}
