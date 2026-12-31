use super::*;

pub fn chain_id(identifier: &str) -> &str {
    if identifier.starts_with("arn:") {
        identifier.rsplit('/').next().unwrap_or(identifier)
    } else {
        identifier
    }
}

impl Lookup<'_, '_, '_, '_> {
    fn resource(&self, kind: &str) -> Result<Value> {
        self.call
            .service
            .definition()
            .resources
            .iter()
            .find(|r| field(r, "Kind") == kind)
            .cloned()
            .ok_or_else(|| store::Error::Invalid("unknown catalog parent kind").into())
    }
    fn missing_arn(&self, res: &Value, id: &str, parent: Option<&Row>) -> String {
        if flag(self.call.spec, "AuthorizeChain") && id.starts_with("arn:") {
            id.into()
        } else {
            self.arn(res, id, parent)
        }
    }
    fn missing_chain(
        &mut self,
        res: &Value,
        owner: &Value,
        ancestor: &str,
        missing: bool,
    ) -> Result<()> {
        let spec = self.call.spec;
        if !flag(spec, "AuthorizeChain") {
            return Ok(());
        }
        let id = text(self.input.get(field(spec, "Parent")));
        if missing {
            let root = Row {
                id: ancestor.into(),
                ..Row::default()
            };
            let arn = self.missing_arn(owner, id, Some(&root));
            self.auth.authorize(&arn)?;
        }
        if !flag(spec, "AuthorizeParent") && !field(spec, "Lookup").is_empty() {
            let parent = Row {
                id: chain_id(id).into(),
                parent: ancestor.into(),
                ..Row::default()
            };
            let arn = self.missing_arn(res, &self.identifier(res), Some(&parent));
            self.auth.authorize(&arn)?;
        }
        Ok(())
    }

    pub fn parent_row(&mut self, res: &Value) -> Result<Option<Row>> {
        let kind = field(res, "Parent");
        let spec = self.call.spec;
        let input = self.input.get(field(spec, "Parent"));
        if kind.is_empty() || flag(spec, "EveryParent") && matches!(input, None | Some(Raw::Null)) {
            return Ok(None);
        }
        if let Some(owner) = &self.owner {
            return Ok(Some(owner.clone()));
        }
        let through = field(spec, "Through");
        if !through.is_empty() {
            return self.through(res, through).map(Some);
        }
        let parent = self.resource(kind)?;
        let id = text(input);
        let mut ancestor_id = String::new();
        let ancestor = field(spec, "Ancestor");
        if !ancestor.is_empty() {
            let root_kind = field(&parent, "Parent");
            let root = self.resource(root_kind)?;
            let key = text(self.input.get(ancestor));
            let Some(row) = optional(read::find(
                self.db,
                self.model(),
                &self.call.region,
                root_kind,
                "",
                key,
            ))?
            else {
                let arn = self.missing_arn(&root, key, None);
                self.auth.authorize(&arn)?;
                self.missing_chain(res, &parent, chain_id(key), true)?;
                return Err(self.missing(&root, key));
            };
            ancestor_id = row.id.clone();
            self.ancestor = Some(row);
        }
        let find = if flag(&parent, "IdentityOnly") {
            read::find_identity
        } else {
            read::find
        };
        let mut found = optional(find(
            self.db,
            self.model(),
            &self.call.region,
            kind,
            &ancestor_id,
            id,
        ))?;
        let also = field(res, "AlsoParent");
        if found.is_none() && !also.is_empty() {
            found = optional(read::find(
                self.db,
                self.model(),
                &self.call.region,
                also,
                "",
                id,
            ))?;
        }
        if found.is_some() {
            return Ok(found);
        }
        if flag(spec, "AuthorizeChain")
            && let Some(root) = &self.ancestor
        {
            self.auth.authorize(&root.arn)?;
        }
        let arn = self.missing_arn(&parent, id, self.ancestor.as_ref());
        self.auth.authorize(&arn)?;
        self.missing_chain(res, &parent, &ancestor_id, false)?;
        Err(self.missing(&parent, id))
    }

    fn through(&mut self, res: &Value, path: &str) -> Result<Row> {
        let id = text(lookup_path(self.input, path));
        let kind = field(res, "Kind");
        let named = read::list_where(
            self.db,
            "service=? AND region=? AND kind=? AND id=?",
            [self.model(), self.call.region.as_str(), kind, id],
        )?;
        if let Some(child) = named.first()
            && let Some(parent) = optional(read::find_by(
                self.db,
                self.model(),
                &self.call.region,
                field(res, "Parent"),
                "",
                &child.parent,
                "id",
            ))?
        {
            return Ok(parent);
        }
        let arn = self.arn(res, id, None);
        self.auth.authorize(&arn)?;
        let code = format!("{}NotFound", field(res, "Shape"));
        let model = self.call.service.model();
        let missing = model.shapes.contains_key(&code)
            && !model.operations[self.call.name].errors.contains(&code);
        Err(Failure {
            fault: Fault {
                kind: if missing { "missing" } else { "notfound" }.into(),
                message: format!("The {kind} {id} does not exist."),
            },
            code: Some(code),
            fields: Default::default(),
        }
        .into())
    }
}
