//! Kinds that AWS or the operator of this process owns. They have no stored
//! rows: each request reads their records in the scope of its own Region.
use super::*;

const REGION: &str = "$region";

impl Lookup<'_, '_, '_, '_> {
    /// None for a kind with stored rows.
    pub(crate) fn supplied(&self, res: &Value) -> Result<Option<Vec<Row>>> {
        if res["Supplied"].is_null() {
            return Ok(None);
        }
        let Some(Hook::Supplied(records)) = self.call.service.attached(res, "Supplied") else {
            return Err(self.unsupported());
        };
        let mut rows = Vec::new();
        for (seq, mut document) in (1..).zip(records(self.operator())?) {
            if let Some(region) = document.remove(REGION)
                && text(Some(&region)) != self.call.region
            {
                continue;
            }
            let id = text(document.get(field(res, "IDMember"))).to_owned();
            let name = match text(document.get(field(res, "NameMember"))) {
                "" => id.clone(),
                name => name.to_owned(),
            };
            let mut row = Row {
                service: self.model().into(),
                region: self.call.region.clone(),
                kind: field(res, "Kind").into(),
                id,
                name,
                document,
                seq,
                ..Row::default()
            };
            row.arn = self.env.arn(field(res, "ARN"), &row, None, self.input);
            let key = field(res, "ARNMember");
            if !key.is_empty() {
                row.document
                    .insert(key.into(), Raw::String(row.arn.clone()));
            }
            rows.push(row);
        }
        Ok(Some(rows))
    }
}
