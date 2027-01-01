use super::*;

struct Fence<'a, R> {
    session: &'a Session<R>,
    ctx: &'a Context,
    shared: Option<&'a dyn Fn() -> Result<()>>,
}
impl<R: Resource> outcome::Gate for Fence<'_, R> {
    fn owner(&self) -> Result<()> {
        self.session.current(&self.session.ctx)
    }
    fn child(&self) -> Result<()> {
        check(self.ctx)
    }
    fn shared(&self) -> Result<()> {
        self.shared.map_or(Ok(()), |test| test())
    }
    fn revoke(&self) {
        self.session.revoke();
    }
}
fn invalid() -> Failure {
    Failure::new(Error::OwnedSession)
}

impl<R: Resource> Session<R> {
    fn route(&self, r: TcpRoute) -> bool {
        (PROBE_SOURCE_PORT..PROBE_SOURCE_PORT + MAX_PROBE_SESSIONS as u16).contains(&r.local_port)
            && self.config.nic.service_ports.contains(&r.peer_port)
            && self.config.route(r.peer_port, r.local_port) == r
    }
    fn frame(&self, d: TcpDirection, b: &[u8]) -> bool {
        if let Some(p) = &self.policy {
            if let Some(arp) = &p.arp
                && b.get(12..14) == Some(&[8, 6])
            {
                return match d {
                    TcpDirection::FromPeer => arp.reply(b).is_ok(),
                    TcpDirection::ToPeer => arp.matches_reply(b),
                };
            }
            if p.passive.classify(d, b).is_ok() {
                return true;
            }
        }
        let Ok(p) = parse_tcp_frame(b) else {
            return false;
        };
        let src = (p.source_ip, p.source_mac, p.source_port);
        let dst = (p.destination_ip, p.destination_mac, p.destination_port);
        let (local, peer) = match d {
            TcpDirection::ToPeer => (src, dst),
            TcpDirection::FromPeer => (dst, src),
        };
        self.route(TcpRoute {
            local_ip: local.0,
            local_mac: local.1,
            local_port: local.2,
            peer_ip: peer.0,
            peer_mac: peer.1,
            peer_port: peer.2,
            any_peer_port: false,
        })
    }
    async fn enter(
        &self,
        ctx: &Context,
    ) -> std::result::Result<tokio::sync::MutexGuard<'_, Vec<Observation>>, Failure> {
        self.current(ctx).map_err(|_| invalid())?;
        let guard = tokio::select! {
            _=ctx.cancelled()=>return Err(Failure::new(check(ctx).unwrap_err())),
            _=self.ctx.cancelled()=>return Err(invalid()),
            guard=self.gate.lock()=>guard,
        };
        self.current(ctx).map_err(Failure::new)?;
        Ok(guard)
    }
    fn transaction(
        &self,
        ctx: &Context,
        payload: Payload<'_>,
        shared: Option<&dyn Fn() -> Result<()>>,
        apply: impl FnOnce() -> Result<()>,
    ) -> Outcome {
        let kind = match payload {
            Payload::Observation(_) => Kind::Observation,
            Payload::Frame(TcpDirection::FromPeer, _) if shared.is_some() => Kind::LocalInjection,
            Payload::Frame(TcpDirection::FromPeer, _) => Kind::Inbound,
            Payload::Frame(TcpDirection::ToPeer, _) => Kind::Outbound,
        };
        let inspection = Acceptance {
            nic: &self.config.nic,
            descriptor: self.descriptor(),
            payload,
        };
        outcome::transaction(
            &Fence {
                session: self,
                ctx,
                shared,
            },
            kind,
            |callback| self.resource.transact(ctx, inspection, callback),
            apply,
        )
    }
    pub async fn commit_frame(
        &self,
        ctx: &Context,
        d: TcpDirection,
        b: &[u8],
        apply: impl FnOnce() -> Result<()>,
    ) -> Outcome {
        if !self.frame(d, b) {
            return Err(invalid());
        }
        let _gate = self.enter(ctx).await?;
        self.transaction(ctx, Payload::Frame(d, b), None, apply)
    }
    /// Hands one frame to the guest while the owner holds its authority. To wait
    /// for room comes before that, so a full cable holds up no revocation.
    pub async fn send(&self, ctx: &Context, frame: &[u8]) -> Outcome {
        let _io = self.io.try_read().map_err(|_| invalid())?;
        let packet = frame::pack(frame).map_err(|_| invalid())?;
        let mut sent = false;
        while !sent {
            self.current(ctx).map_err(Failure::new)?;
            self.resource.writable().await.map_err(Failure::new)?;
            self.commit_frame(ctx, TcpDirection::ToPeer, frame, || {
                sent = self.resource.deliver(&packet)?;
                Ok(())
            })
            .await?;
        }
        Ok(())
    }
    /// For trusted, synchronous inbound delivery only. Caller provides an
    /// independent shared-owner check. No local exemption exists for writes.
    pub async fn inject(
        &self,
        ctx: &Context,
        b: &[u8],
        shared: impl Fn() -> Result<()>,
        apply: impl FnOnce() -> Result<()>,
    ) -> Outcome {
        let d = TcpDirection::FromPeer;
        if !self.frame(d, b) {
            return Err(invalid());
        }
        let _gate = self.enter(ctx).await?;
        self.transaction(ctx, Payload::Frame(d, b), Some(&shared), apply)
    }
    pub async fn commit(&self, ctx: &Context, v: Observation) -> Outcome {
        if !self.route(v.route)
            || !(100..=599).contains(&v.status)
            || v.received_at.monotonic < v.started_at.monotonic
            || v.received_at.monotonic > Instant::now().into_std()
            || !self.config.paths.contains(&v.path)
        {
            return Err(invalid());
        }
        let mut rows = self.enter(ctx).await?;
        // Stage until the provider accepts. Holding the gate through
        // publication makes rejection and panic leave no tentative rows.
        self.transaction(ctx, Payload::Observation(&v), None, || Ok(()))?;
        if rows.len() == self.config.evidence_limit {
            rows.remove(0);
        }
        rows.push(v);
        Ok(())
    }
    pub async fn evidence(&self, ctx: &Context) -> Result<Vec<Observation>> {
        let rows = tokio::select! {
            _=ctx.cancelled()=>return Err(check(ctx).unwrap_err()),
            rows=self.gate.lock()=>rows,
        };
        check(ctx)?;
        Ok(rows.clone())
    }
}
