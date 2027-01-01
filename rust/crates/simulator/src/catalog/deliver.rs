//! The native services of this process, as the receivers of messages.
use super::{Neighbors, catalog, internal};
use rusqlite::{Connection, Transaction};
use tenka_sim_aws::shared::deliver::{self, Undelivered};
use tenka_sim_aws_catalog::{
    attach::{Allows, refuse},
    value::Failure,
};

fn failure(error: Undelivered) -> Failure {
    match error {
        Undelivered::Refused(code, message) => refuse(code, message),
        Undelivered::Denied | Undelivered::Internal => internal(),
    }
}

impl catalog::deliver::Deliveries for Neighbors<'_> {
    fn send(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        queue: &str,
        body: &str,
    ) -> Result<String, Failure> {
        deliver::send(tx, self.0, region, queue, body).map_err(failure)
    }

    fn publish(
        &self,
        tx: &Transaction<'_>,
        topic: &str,
        message: &str,
        reaches: &dyn Fn(&str) -> Result<(), Failure>,
    ) -> Result<String, Failure> {
        let mut refusal = None;
        let sent = deliver::publish(tx, self.0, topic, message, &mut |queue| {
            refusal = reaches(queue).err();
            refusal.is_none()
        });
        sent.map_err(|error| refusal.unwrap_or_else(|| failure(error)))
    }

    fn put_item(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        table: &str,
        item: &serde_json::Value,
    ) -> Result<(), Failure> {
        deliver::put_item(tx, region, table, item).map_err(failure)
    }

    fn log(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        stream: (&str, &str),
        message: &str,
        allows: &Allows,
    ) -> Result<(), Failure> {
        deliver::log(tx, self.0, region, stream, message, allows).map_err(failure)
    }

    #[cfg(feature = "python")]
    fn accepts(
        &self,
        db: &Connection,
        function: &str,
        source: Option<(&str, &str)>,
    ) -> Result<(), Failure> {
        deliver::accepts(db, function, source).map_err(failure)
    }
}
