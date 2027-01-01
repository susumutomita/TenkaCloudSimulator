//! Permissions that an application gets when it first needs them.
use super::State;
use super::applications::Permit;
use tenka_sim_rules::entra::permissions::{Scope, additions};

impl State {
    /// Tries the additions from the smallest to the largest until `serve`
    /// answers, and then keeps the one that was enough.
    pub(super) fn consent_until<T>(
        &mut self,
        client: &str,
        scope: Scope,
        mut serve: impl FnMut(&mut Self, Scope) -> Option<T>,
    ) -> Option<T> {
        let report = self.consent.clone()?;
        let name = self.apps.get(client)?.name.clone();
        let mut ids = [self.id().ok()?, self.id().ok()?].into_iter();
        for (one, two) in additions() {
            let added = || [Some(one), two].into_iter().flatten();
            let Some(answer) = serve(self, added().fold(scope, Scope::with)) else {
                continue;
            };
            for (permission, id) in added().zip(ids.by_ref()) {
                if let Some(app) = self.apps.get_mut(client) {
                    // A second permission of the same kind replaces the first.
                    // The one for applications keeps its assignment.
                    let permits = &mut app.permits;
                    permits
                        .entry(permission.kind())
                        .and_modify(|held| held.renew(permission, &id))
                        .or_insert(Permit { permission, id });
                }
                report(&name, permission.name());
            }
            for session in self.sessions.values_mut() {
                if session.application == client {
                    session.scope = added().fold(session.scope, Scope::with);
                }
            }
            return Some(answer);
        }
        None
    }
}
