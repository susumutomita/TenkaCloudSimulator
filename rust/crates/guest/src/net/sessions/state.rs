//! All shared admission and retirement decisions run under one registry lock.
//! No callback or async wait runs inside this lock.
use super::*;

pub(super) struct Record {
    lease: Arc<Lease>,
    classifier: TcpRoutes,
    pub incoming: VecDeque<Vec<u8>>,
    pub reading: bool,
    pub inflight: usize,
    frames: usize,
    bytes: usize,
    closed: bool,
    watched: bool,
    retired: Option<Instant>,
}

impl Record {
    pub fn close(&mut self) {
        if !self.closed {
            self.closed = true;
            self.lease.life.ctx.cancel();
            self.incoming.clear();
        }
    }
    fn admit(&mut self) -> Result<()> {
        if self.closed {
            return Err(ProbeError::Closed);
        }
        if let Err(reason) = check(&self.lease.life.ctx) {
            self.close();
            return Err(ProbeError::Closed.join(reason));
        }
        Ok(())
    }
    fn charge(&mut self, n: usize) -> Result<()> {
        if self.frames >= MAX_SESSION_FRAMES || self.bytes > MAX_SESSION_BYTES - n {
            return Err(ProbeError::Capacity);
        }
        self.frames += 1;
        self.bytes += n;
        Ok(())
    }
    fn stale_service(&self, p: &TcpPacket, allowed: &[u16]) -> bool {
        let t = self.lease.route;
        p.source_mac == t.peer_mac
            && p.destination_mac == t.local_mac
            && p.source_ip == t.peer_ip
            && p.destination_ip == t.local_ip
            && p.source_port != t.peer_port
            && allowed.contains(&p.source_port)
    }
}

pub(super) struct Registry {
    life: Arc<Life>,
    nic: ProbeNic,
    records: Box<[Option<Record>]>,
    next: usize,
    live: usize,
    pub sending: bool,
    closed: bool,
    watched: bool,
    permit: Option<SemaphorePermit<'static>>,
}

impl Registry {
    pub fn new(life: Arc<Life>, nic: ProbeNic, permit: SemaphorePermit<'static>) -> Self {
        Self {
            life,
            nic,
            records: (0..MAX_PROBE_SESSIONS).map(|_| None).collect(),
            next: 0,
            live: 0,
            sending: false,
            closed: false,
            watched: false,
            permit: Some(permit),
        }
    }
    fn admission(&mut self) -> Result<()> {
        if self.closed {
            return Err(ProbeError::Closed);
        }
        if let Err(reason) = check(&self.life.ctx) {
            self.close();
            return Err(ProbeError::Closed.join(reason));
        }
        Ok(())
    }

    pub fn open(&mut self, ctx: &Context, port: u16) -> Result<Arc<Lease>> {
        self.admission()?;
        if !self.nic.service_ports.contains(&port) {
            return Err(ProbeError::Session);
        }
        if self.live >= MAX_ACTIVE_PROBE_SESSIONS {
            return Err(ProbeError::Capacity);
        }
        let now = Instant::now();
        let index = (0..MAX_PROBE_SESSIONS)
            .map(|i| (self.next + i) % MAX_PROBE_SESSIONS)
            .find(|&i| {
                self.records[i]
                    .as_ref()
                    .is_none_or(|r| r.retired.is_some_and(|t| now >= t + TUPLE_QUARANTINE))
            })
            .ok_or(ProbeError::Capacity)?;
        let end = self.life.deadline.min(now + MAX_PROBE_SESSION_LIFETIME);
        let life = Life::new(ctx, end)?;
        let route = self.nic.route(index, port);
        let classifier = TcpRoutes::new(&[route]).map_err(ProbeError::Route)?;
        let lease = Arc::new(Lease {
            life,
            route,
            ready: Notify::new(),
        });
        self.records[index] = Some(Record {
            lease: lease.clone(),
            classifier,
            incoming: VecDeque::new(),
            reading: false,
            inflight: 0,
            frames: 0,
            bytes: 0,
            closed: false,
            watched: false,
            retired: None,
        });
        self.next = (index + 1) % MAX_PROBE_SESSIONS;
        self.live += 1;
        Ok(lease)
    }
    // A retired handle might outlive quarantine and the slot's reuse.
    pub fn record(&mut self, lease: &Arc<Lease>) -> Option<&mut Record> {
        self.records[lease.index()]
            .as_mut()
            .filter(|r| Arc::ptr_eq(lease, &r.lease))
    }
    pub fn admitted(&mut self, lease: &Arc<Lease>) -> Result<&mut Record> {
        self.admission()?;
        let rec = self.record(lease).ok_or(ProbeError::Closed)?;
        rec.admit()?;
        Ok(rec)
    }
    pub fn close(&mut self) {
        if self.closed {
            return;
        }
        self.closed = true;
        self.life.ctx.cancel();
        for rec in self.records.iter_mut().flatten() {
            rec.close();
        }
    }
    pub fn watch_registry(&mut self) {
        self.close();
        self.watched = true;
        self.finish();
    }
    pub fn watch_session(&mut self, lease: &Arc<Lease>) {
        if let Some(r) = self.record(lease) {
            r.close();
            r.watched = true;
            self.retire(lease);
        }
    }
    pub fn retire(&mut self, lease: &Arc<Lease>) {
        if let Some(r) = self.record(lease)
            && r.closed
            && r.watched
            && r.inflight == 0
            && r.retired.is_none()
        {
            r.retired = Some(Instant::now());
            self.live -= 1;
            lease.life.drained.send_replace(true);
            self.finish();
        }
    }
    fn finish(&mut self) {
        if self.closed && self.watched && self.live == 0 && self.permit.is_some() {
            self.permit = None;
            self.life.drained.send_replace(true);
        }
    }
    fn size(n: usize) -> Result<()> {
        if !(MIN_FRAME_BYTES..=MAX_FRAME_BYTES).contains(&n) {
            return Err(ProbeError::FrameSize);
        }
        Ok(())
    }

    pub fn incoming(&mut self, frame: &[u8]) -> Result<bool> {
        self.admission()?;
        self.enqueue(frame).inspect_err(|_| self.close())
    }
    fn enqueue(&mut self, frame: &[u8]) -> Result<bool> {
        Self::size(frame.len())?;
        let p = parse_tcp_frame(frame).map_err(|e| ProbeError::Route(RouteError::Packet(e)))?;
        let record = p
            .destination_port
            .checked_sub(PROBE_SOURCE_PORT)
            .and_then(|i| self.records.get_mut(usize::from(i)))
            .and_then(Option::as_mut)
            .ok_or(ProbeError::Route(RouteError::NoMatch))?;
        // Late frames, even for tombstones, consume the per-incarnation budget.
        record.charge(frame.len())?;
        if let Err(err) = record
            .classifier
            .classify_packet(TcpDirection::FromPeer, &p)
        {
            if record.stale_service(&p, &self.nic.service_ports) {
                return Ok(false);
            }
            return Err(ProbeError::Route(err));
        }
        if let Err(reason) = check(&self.life.ctx) {
            return Err(ProbeError::Closed.join(reason));
        }
        if record.admit().is_err() || record.incoming.len() >= QUEUE_SIZE {
            return Ok(false);
        }
        record.incoming.push_back(frame.to_vec());
        record.lease.ready.notify_one();
        Ok(true)
    }

    pub fn outbound(&mut self, lease: &Arc<Lease>, frame: &[u8]) -> Result<()> {
        let busy = self.sending;
        let rec = self.admitted(lease)?;
        let checked = Self::size(frame.len())
            .and_then(|_| rec.charge(frame.len()))
            .and_then(|_| {
                rec.classifier
                    .classify(TcpDirection::ToPeer, frame)
                    .map_err(ProbeError::Route)
            });
        if let Err(e) = checked {
            self.close();
            return Err(e);
        }
        if busy {
            return Err(ProbeError::Busy);
        }
        // One reservation for delivery and one for its cancellation watcher.
        rec.inflight += 2;
        self.sending = true;
        Ok(())
    }
}
