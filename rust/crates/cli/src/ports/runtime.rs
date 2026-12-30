use super::*;
use tenka_simulator::{NativeHost, PortIdentity, Simulator};

type Engine = Simulator<NativeHost>;
struct Authority(Arc<Engine>);
struct Principal(Arc<Engine>, PortIdentity);
impl Identity for Principal {
    fn live_principal(&self) -> Option<String> {
        self.0.port_live(&self.1)
    }
}
impl Identities for Authority {
    fn token(&self, token: &[u8]) -> Option<Arc<dyn Identity>> {
        Some(Arc::new(Principal(
            self.0.clone(),
            self.0.port_token(token)?,
        )))
    }
    fn key(&self, id: &str, password: &[u8]) -> Option<Arc<dyn Identity>> {
        Some(Arc::new(Principal(
            self.0.clone(),
            self.0.port_password(id, password)?,
        )))
    }
    fn signed(&self, signature: Signature<'_>) -> Option<Arc<dyn Identity>> {
        Some(Arc::new(Principal(
            self.0.clone(),
            self.0.port_signed(signature)?,
        )))
    }
}

/// A binding lists only targets whose owning service is enabled.
pub type Binding = fn(&Arc<Engine>) -> (String, Option<Vec<Target>>);
impl LocalPorts {
    pub async fn run(mut self, engine: Arc<Engine>, closing: watch::Receiver<bool>) {
        self.run_bindings(engine, closing, &[]).await;
    }
    pub(super) async fn run_bindings(
        &mut self,
        engine: Arc<Engine>,
        mut closing: watch::Receiver<bool>,
        bindings: &[Binding],
    ) {
        self.admit(Arc::new(Authority(engine.clone())));
        let mut tick = tokio::time::interval(Duration::from_secs(1));
        tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        while !*closing.borrow() {
            tokio::select! {
                biased;
                _=closing.changed()=>break,
                _=tick.tick()=>{
                    let services=bindings.iter().map(|binding|binding(&engine)).collect();
                    self.reconcile(&*engine,services).await;
                }
            }
        }
        self.shutdown().await;
    }
}
