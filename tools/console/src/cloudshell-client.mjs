// What the page of AWS CloudShell asks of the simulator: docs/cloudshell.md.
import {inputFrames, readFrame, sizeFrame} from './terminal-frames.mjs';

const path = '/_simulator/v1/cloudshell';
export const cloudShellPollMs = 2000;

// onState gets {phase, status, message}. The phases are:
//   starting, connecting, open    on the way to the shell
//   closed                        the machine runs, but the shell or the connection ended
//   stopping, stopped             the machine; status.Reason says why
//   refused                       message says why, and open() tries again
//   signedout                     the sign-in is over
// onOutput gets the bytes, and whether the terminal showed them before this page did.
export function createCloudShellClient({request, socket, origin, size, onState, onClear, onOutput,
  pause = () => new Promise(resolve => setTimeout(resolve, cloudShellPollMs))}) {
  let phase = 'starting', status = null, channel = null, turn = 0;
  const show = (next, message = '') => { phase = next; onState({phase, status, message}); };

  // begin ends whatever this page was doing. Its answers no longer count.
  function begin() {
    channel?.close();
    channel = null;
    return ++turn;
  }

  async function call(method) {
    const response = await request(path, {method, credentials: 'same-origin', redirect: 'error', cache: 'no-store', signal: AbortSignal.timeout(20000)});
    if (response.ok) return response.json();
    throw Object.assign(Error((await response.text()).trim().slice(0, 1000) || `The simulator answered ${response.status}.`), {signedOut: response.status === 401});
  }

  async function run(mine, steps) {
    try {
      await steps(async method => {
        const answer = await call(method);
        if (mine === turn) status = answer;
        return mine === turn;
      });
    } catch (error) {
      if (mine === turn) show(error.signedOut ? 'signedout' : 'refused', error.message);
    }
  }

  function connect(mine) {
    const ws = channel = socket(origin.replace(/^http/, 'ws') + path + '/channel');
    const current = () => mine === turn && channel === ws;
    let sent;
    show('connecting');
    ws.onopen = () => {
      if (!current()) return;
      sent = size();
      ws.send(JSON.stringify({type: 'open', rows: sent.rows, cols: sent.cols}));
      onClear();
    };
    ws.onmessage = event => {
      if (!current()) return;
      try {
        const output = readFrame(event.data);
        if (output) { onOutput(output, phase === 'connecting'); return; }
        const {rows, cols} = size();
        if (rows !== sent.rows || cols !== sent.cols) ws.send(sizeFrame(rows, cols));
        show('open');
      } catch { ended(); }
    };
    const ended = () => {
      if (!current()) return;
      void run(begin(), async ask => {
        if (!await ask('GET')) return;
        if (status.Status === 'CREATING') void client.open(); // another page restarted it
        else show(status.Status === 'RUNNING' ? 'closed' : 'stopped');
      });
    };
    ws.onerror = ws.onclose = ended;
  }

  const client = {
    // open starts the machine if none runs, and shows its shell.
    open() {
      const mine = begin();
      show('starting');
      return run(mine, async ask => {
        if (!await ask('POST')) return;
        let started = false;
        while (status.Status !== 'RUNNING') {
          const before = status.Status;
          started ||= before === 'CREATING';
          await pause();
          if (mine !== turn || !await ask('GET')) return;
          // A machine that was in the way is gone. This page has not started its own yet.
          if (status.Status === 'SUSPENDED' && before === 'SUSPENDING' && !started) { if (!await ask('POST')) return; }
          else if (!['CREATING', 'RUNNING', 'SUSPENDING'].includes(status.Status)) return show('stopped');
        }
        connect(mine);
      });
    },
    // stop ends the machine and deletes its files.
    async stop() {
      const mine = begin();
      show('stopping');
      await run(mine, async ask => {
        if (!await ask('DELETE')) return;
        while (status.Status === 'SUSPENDING') {
          await pause();
          if (mine !== turn || !await ask('GET')) return;
        }
        show('stopped');
      });
      return phase === 'stopped' && mine === turn;
    },
    input(text) { if (phase === 'open') for (const frame of inputFrames(text)) channel.send(frame); },
    resize(rows, cols) { if (phase === 'open') channel.send(sizeFrame(rows, cols)); },
    dispose() { begin(); phase = 'closed'; },
  };
  return client;
}
