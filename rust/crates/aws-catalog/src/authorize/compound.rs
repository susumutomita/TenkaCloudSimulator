//! Operations checking more than one identity. A missing policy snapshot
//! must never be replaced by two independently acquired decisions.
use super::*;

impl Checks<'_> {
    pub(crate) fn msk_create(&mut self, row: &Row) -> Result<(), Failure> {
        let mut targets = vec![("kafka:CreateCluster", row.arn.as_str())];
        let Some(Raw::Object(info)) = row.document.get("CurrentBrokerSoftwareInfo") else {
            return Err(internal());
        };
        if let Some(value) = info.get("ConfigurationArn") {
            let Raw::String(arn) = value else {
                return Err(internal());
            };
            targets.push(("kafka:CreateCluster", arn));
        }
        if !row.tags.is_empty() {
            targets.push(("kafka:TagResource", &row.arn));
        }
        if targets.len() == 1 {
            return self.authorize(&row.arn);
        }
        let decisions = self
            .policy
            .snapshot_actions(self.call.principal, &targets)?;
        if targets.len() != decisions.len() {
            return Err(internal());
        }
        for decision in decisions {
            self.check(decision)?;
        }
        Ok(())
    }

    fn pair(&mut self, action: &str, targets: [&str; 2]) -> Result<[String; 2], Failure> {
        self.policy
            .snapshot(self.call.principal, action, &targets)?
            .try_into()
            .map_err(|_| internal())
    }

    pub(super) fn alternate_contact(&mut self, legacy: &str) -> Result<(), Failure> {
        let account = format!("arn:aws:account::{}:account", self.account);
        let action = format!("account:{}", self.action_name());
        let decisions = self.pair(&action, [&account, legacy])?;
        let mut grant = false;
        for decision in decisions {
            match decision.as_str() {
                "allowed" => grant = true,
                "implicitDeny" | "boundaryDeny" => {}
                _ => return self.check(decision),
            }
        }
        self.check(if grant { "allowed" } else { "implicitDeny" }.into())
    }

    pub(super) fn pcs(
        &mut self,
        resource: &str,
        parent: Option<&Row>,
    ) -> Option<Result<(), Failure>> {
        match self.call.name {
            "CreateCluster" | "ListClusters" | "ListTagsForResource" => Some(self.authorize("*")),
            "CreateComputeNodeGroup" | "CreateQueue" | "ListComputeNodeGroups" | "ListQueues" => {
                Some(self.cluster(parent).and_then(|arn| self.authorize(arn)))
            }
            "GetComputeNodeGroup"
            | "UpdateComputeNodeGroup"
            | "DeleteComputeNodeGroup"
            | "GetQueue"
            | "UpdateQueue"
            | "DeleteQueue" => Some(self.pcs_child(resource, parent)),
            "TagResource" | "UntagResource" => Some(self.authorize(resource)),
            _ => None,
        }
    }

    fn cluster<'r>(&self, parent: Option<&'r Row>) -> Result<&'r str, Failure> {
        let row = parent.ok_or_else(internal)?;
        if row.service != "pcs"
            || row.kind != "cluster"
            || row.region != self.call.region
            || !row.parent.is_empty()
            || row.arn
                != format!(
                    "arn:aws:pcs:{}:{}:cluster/{}",
                    self.call.region, self.account, row.id
                )
            || !matches!(row.document.get("id"),Some(Raw::String(id)) if id==&row.id)
            || !matches!(row.document.get("arn"),Some(Raw::String(arn)) if arn==&row.arn)
        {
            return Err(internal());
        }
        Ok(&row.arn)
    }

    fn pcs_child(&mut self, resource: &str, parent: Option<&Row>) -> Result<(), Failure> {
        let cluster = self.cluster(parent)?;
        let kind = match self.call.spec["Resource"].as_str() {
            Some("computeNodeGroup") => "computenodegroup",
            Some("queue") => "queue",
            _ => return Err(internal()),
        };
        let id = resource.rsplit('/').next().unwrap_or_default();
        let canonical = format!("{cluster}/{kind}/{id}");
        let flat = format!(
            "arn:aws:pcs:{}:{}:{kind}/{id}",
            self.call.region, self.account
        );
        if resource != canonical && resource != flat {
            return Err(internal());
        }
        let decisions = self.pair(&self.operation(), [cluster, &canonical])?;
        for decision in decisions {
            self.check(decision)?;
        }
        Ok(())
    }

    pub(super) fn lex(&mut self, resource: &str) -> Result<(), Failure> {
        self.action(&format!("lex:{}", self.action_name()), resource)?;
        let dependent: &[&str] = match self.call.name {
            "DeleteBot" => &[
                "DeleteBotChannel",
                "DeleteBotLocale",
                "DeleteBotVersion",
                "DeleteCustomVocabulary",
                "DeleteIntent",
                "DeleteResourcePolicy",
                "DeleteSlot",
                "DeleteSlotType",
            ],
            "DeleteBotLocale" => &[
                "DeleteCustomVocabulary",
                "DeleteIntent",
                "DeleteSlot",
                "DeleteSlotType",
            ],
            "DeleteBotAlias" => &["DeleteResourcePolicy"],
            "CreateBot" | "DescribeBot" | "UpdateBot" => &["DescribeBotVersion"],
            _ => &[],
        };
        for action in dependent {
            self.action(&format!("lex:{action}"), resource)?;
        }
        // The Lex service owns the authoritative alias lookup and deletion list.
        // Refuse to infer there are no aliases when that lookup is unavailable.
        if matches!(
            self.call.name,
            "DescribeBot" | "UpdateBot" | "DescribeBotVersion" | "DeleteBot"
        ) && resource.starts_with(&format!(
            "arn:aws:lex:{}:{}:bot/",
            self.call.region, self.account
        )) {
            return Err(self.unsupported());
        }
        Ok(())
    }
}

// SWF accepts both published domain ARN forms. All decisions must come
// from one policy revision, including the additional list-only spelling.
impl Checks<'_> {
    pub(crate) fn swf_domain(&mut self, name: &str) -> Result<(), Failure> {
        self.swf_resource(self.account, name)
    }
    pub(crate) fn swf_resource(&mut self, account: &str, name: &str) -> Result<(), Failure> {
        let action = format!("swf:{}", self.action_name());
        let global = format!("arn:aws:swf::{account}:/domain/{name}");
        let regional = format!("arn:aws:swf:{}:{account}:/domain/{name}", self.call.region);
        let list = format!("arn:aws:swf::{}:domain/*", self.account);
        let mut targets = vec![global.as_str(), regional.as_str()];
        if self.call.name == "ListDomains" {
            targets.push(&list);
        }
        let decisions = self
            .policy
            .snapshot(self.call.principal, &action, &targets)?;
        if decisions.len() != targets.len() {
            return Err(internal());
        }
        let mut allowed = false;
        for decision in decisions {
            match decision.as_str() {
                "allowed" => allowed = true,
                "implicitDeny" | "boundaryDeny" => {}
                _ => return self.check(decision),
            }
        }
        self.check(if allowed { "allowed" } else { "implicitDeny" }.into())
    }
}
