use super::*;

impl Tx<'_> {
    /// Complete selection before modifying any matching row.
    pub(in crate::docdb) fn matching(
        &mut self,
        c: Option<&Collection>,
        query: &Query,
        sort: Option<&Sort>,
        limit: usize,
    ) -> Result<Vec<Row>> {
        if let Some(sort) = sort {
            return self.sorted(c, query, sort, 0, limit);
        }
        let mut found = Vec::new();
        if let Some(c) = c {
            self.scan(c, Some(query), |_, row| {
                found.push(row);
                Ok(found.len() != limit)
            })?;
        }
        Ok(found)
    }

    pub(in crate::docdb) fn sorted(
        &mut self,
        c: Option<&Collection>,
        query: &Query,
        sort: &Sort,
        skip: usize,
        limit: usize,
    ) -> Result<Vec<Row>> {
        let mut items = Vec::new();
        if let Some(c) = c {
            self.scan(c, Some(query), |tx, mut row| {
                let key = sort.key(&mut tx.work, &row.d)?;
                row.d = Vec::new();
                items.push((key, row));
                Ok(true)
            })?;
        }
        let mut rows = sort.in_order(&mut self.work, items)?;
        rows.drain(..skip.min(rows.len()));
        if limit != 0 {
            rows.truncate(limit)
        }
        for row in &mut rows {
            if !self.work.spend(row.raw.len()) {
                return Err(work_error());
            }
            row.d = bson::decode(&row.raw)?;
        }
        Ok(rows)
    }
}
