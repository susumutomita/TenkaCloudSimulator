use super::*;
use std::collections::BTreeSet;

const PASS: &str = "iam:PassRole";

impl<'a> Checks<'a> {
    pub(super) fn text(&self, key: &str) -> Option<&'a str> {
        match self.input.get(key)? {
            Raw::String(s) => Some(s),
            _ => None,
        }
    }

    pub(super) fn fis_actions(&mut self) -> Result<(), Failure> {
        let Some(Raw::Object(actions)) = self.input.get("actions") else {
            return Ok(());
        };
        let ids = actions
            .values()
            .filter_map(|item| {
                let Raw::Object(action) = item else {
                    return None;
                };
                let Raw::String(id) = action.get("actionId")? else {
                    return None;
                };
                (!id.is_empty()).then_some(id)
            })
            .collect::<BTreeSet<_>>();
        let action = format!("fis:{}", self.call.name);
        for id in ids {
            self.action(
                &action,
                &format!(
                    "arn:aws:fis:{}:{}:action/{id}",
                    self.call.region, self.account
                ),
            )?;
        }
        Ok(())
    }

    fn named_role(&mut self, path: &str) -> Result<(), Failure> {
        if let Some(role) = ref_values(self.input, path)
            .first()
            .copied()
            .filter(|r| !r.is_empty())
        {
            if role.starts_with("arn:") {
                return self.action(PASS, role);
            }
            return self.action(PASS, &format!("arn:aws:iam::{}:role/{role}", self.account));
        }
        Ok(())
    }

    fn role(&mut self, key: &str, skip_empty: bool) -> Result<(), Failure> {
        if let Some(role) = self.text(key).filter(|r| !skip_empty || !r.is_empty()) {
            self.action(PASS, role)?;
        }
        Ok(())
    }

    /// Run once after preflight, before entering the operation handler. Advisory
    /// checks record every decision without overwriting the response header.
    pub fn pass_roles(&mut self) -> Result<(), Failure> {
        let op = (self.model(), self.call.name);
        match op {
            ("codebuild", "CreateProject" | "UpdateProject") => self.named_role("serviceRole")?,
            ("personalize", "CreateDatasetGroup") => self.role("roleArn", true)?,
            ("personalize", "CreateDataset" | "CreateFilter") => {
                self.authorize(self.text("datasetGroupArn").unwrap_or_default())?
            }
            ("kendra", "CreateIndex" | "UpdateIndex" | "CreateDataSource" | "UpdateDataSource") => {
                self.role("RoleArn", false)?
            }
            ("sagemaker", "CreateFlowDefinition") => self.role("RoleArn", true)?,
            ("greengrassv2", "AssociateServiceRoleToAccount")
            | ("iot", "UpdateAccountAuditConfiguration") => self.role("roleArn", false)?,
            _ => {}
        }
        for key in ["PassRoles", "NotePassRoles"] {
            let Some(paths) = self.call.spec.get(key) else {
                continue;
            };
            for path in paths.as_array().ok_or_else(internal)? {
                let path = path
                    .as_str()
                    .filter(|p| !p.is_empty())
                    .ok_or_else(internal)?;
                for role in ref_values(self.input, path) {
                    if key == "PassRoles" {
                        self.action(PASS, role)?;
                    } else {
                        let decision = self.policy.decide(self.call.principal, PASS, role)?;
                        self.passed.insert(role.to_owned(), decision == "allowed");
                    }
                }
            }
        }
        match op {
            ("appflow", _) => {
                for path in [
                    "connectorProfileConfig.connectorProfileProperties.Redshift.roleArn",
                    "connectorProfileConfig.connectorProfileProperties.Redshift.dataApiRoleArn",
                ] {
                    self.nonempty_roles(path)?;
                }
            }
            ("medialive", "CreateChannel" | "UpdateChannel") => self.role("RoleArn", true)?,
            ("glue", "CreateJob") => self.named_role("Role")?,
            ("glue", "UpdateJob") => self.named_role("JobUpdate.Role")?,
            ("ssm-incidents", "CreateResponsePlan" | "UpdateResponsePlan") => {
                self.nonempty_roles("actions[].ssmAutomation.roleArn")?;
                if matches!(self.input.get("incidentTemplateTags"),Some(Raw::Object(tags)) if !tags.is_empty())
                {
                    let plan = self
                        .text("arn")
                        .and_then(|v| v.split_once(":response-plan/"))
                        .map_or("", |(_, p)| p);
                    let arn = format!(
                        "arn:aws:ssm-incidents::{}:incident-record/{plan}/*",
                        self.account
                    );
                    self.action("ssm-incidents:TagResource", &arn)?;
                }
            }
            _ => {}
        }
        Ok(())
    }

    fn nonempty_roles(&mut self, path: &str) -> Result<(), Failure> {
        for role in ref_values(self.input, path) {
            if !role.is_empty() {
                self.action(PASS, role)?;
            }
        }
        Ok(())
    }
}
