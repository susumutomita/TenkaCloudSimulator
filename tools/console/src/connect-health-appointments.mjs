const operations = ['ListDomains','StartPractice','GetPractice','RecordInteraction','EndPractice'];
export const visitors = ['Visitor1','Visitor2'];
export const slots = ['09:00','10:00','11:00'];

export function healthAppointmentsAdvertised(capabilities) {
  const service = capabilities?.services?.['connect-health-appointments'];
  return !capabilities?.consoleScope && service?.console === true && service.scope === 'operator'
    && Array.isArray(service.operations) && operations.every(op => service.operations.includes(op));
}

export function practiceRegion(region) {
  return region === 'us-east-1' || region === 'us-west-2';
}

function check(condition) {
  if (!condition) throw Error('Invalid appointment practice data.');
}

const matches = (value, pattern) => typeof value === 'string' && pattern.test(value);
const unique = values => new Set(values).size === values.length;

export function appointmentFor(appointments, visitor) {
  return appointments.find(row => row.visitor === visitor)?.slot ?? 'none';
}

// The interaction log reports the slot before and after the action, even for a lookup.
function outcome(action, before, after) {
  const booked = slots.includes(before);
  switch (action) {
    case 'Lookup': if (before === after) return booked ? 'Found' : 'NotBooked'; break;
    case 'RequestInterpreter': if (before === after) return 'NeedsStaff'; break;
    case 'Book': if (!booked && slots.includes(after)) return 'Booked'; break;
    case 'Reschedule': if (booked && slots.includes(after) && before !== after) return 'Rescheduled'; break;
    case 'Cancel': if (booked && after === 'none') return 'Cancelled'; break;
  }
  throw Error('Invalid appointment transition.');
}

function schedule(data) {
  check(matches(data?.revision, /^[a-zA-Z0-9_-]{1,128}$/));
  const {appointments, interactions} = data;
  check(Array.isArray(appointments) && appointments.length <= visitors.length
    && appointments.every(row => visitors.includes(row?.visitor) && slots.includes(row.slot))
    && unique(appointments.map(row => row.visitor)) && unique(appointments.map(row => row.slot)));
  check(Array.isArray(interactions) && interactions.length <= 20);
  const current = new Map(visitors.map(visitor => [visitor, appointmentFor(appointments, visitor)]));
  for (const row of interactions) {
    check(visitors.includes(row?.visitor) && current.get(row.visitor) === row.slot
      && (row.previousSlot === 'none' || slots.includes(row.previousSlot))
      && outcome(row.action, row.previousSlot, row.slot) === row.outcome);
    current.set(row.visitor, row.previousSlot);
  }
  return data;
}

export function healthAppointmentsClient(request, region) {
  async function call(signal, path = '', body, status = 200) {
    signal.throwIfAborted();
    check(practiceRegion(region));
    const options = {signal, method:'GET', mode:'same-origin', cache:'no-store', redirect:'error'};
    if (body) {
      options.method = 'POST';
      options.headers = {'Content-Type':'application/json'};
      options.body = JSON.stringify(body);
    }
    const response = await request('/_simulator/v1/connect-health-appointments/' + region + '/domains' + path, options);
    signal.throwIfAborted();
    if (!response.ok) throw Object.assign(Error('Appointment practice request failed.'), {status:response.status});
    check(response.status === status);
    if (status === 204) return;
    const data = await response.json();
    signal.throwIfAborted();
    return data;
  }

  async function load(id, signal) {
    const domains = (await call(signal))?.domains;
    check(Array.isArray(domains) && domains.length <= 10
      && domains.every(row => matches(row?.domainId, /^dom-[a-zA-Z0-9]+$/)
        && typeof row.name === 'string' && typeof row.enabled === 'boolean')
      && unique(domains.map(row => row.domainId)));
    const selected = domains.find(row => row.domainId === id) ?? domains[0];
    if (!selected) return {domains};
    const path = '/' + selected.domainId + '/practice';

    async function start(signal) {
      const data = schedule(await call(signal, path, {fixture:'TrainingDay'}, 201));
      check(!data.appointments.length && !data.interactions.length);
      return data;
    }

    async function record(data, visitor, action, slot, signal) {
      const {revision, appointments} = schedule(data);
      check(visitors.includes(visitor));
      if (action === 'Book' || action === 'Reschedule') {
        check(slots.includes(slot) && !appointments.some(row => row.slot === slot));
      } else check(slot === 'none');
      const before = appointmentFor(appointments, visitor);
      const after = action === 'Cancel' ? 'none' : slot === 'none' ? before : slot;
      const expected = outcome(action, before, after);
      const saved = schedule(await call(signal, path + '/interactions', {revision, visitor, action, slot}));
      const latest = saved.interactions[0];
      check(saved.revision !== revision && latest?.visitor === visitor && latest.action === action
        && latest.previousSlot === before && latest.slot === after && latest.outcome === expected
        && visitors.every(id => id === visitor
          || appointmentFor(appointments, id) === appointmentFor(saved.appointments, id)));
      return saved;
    }

    function end(data, signal) {
      return call(signal, path + '/end', {revision:schedule(data).revision}, 204);
    }

    // Keep the domain picker usable if this practice disappears during loading.
    const board = {domains, selected, start, record, end};
    if (!selected.enabled) return board;
    try {
      return {...board, data:schedule(await call(signal, path))};
    } catch (error) {
      signal.throwIfAborted();
      return {...board, error};
    }
  }
  return {load};
}
