// The messages of a terminal, for Session Manager and for CloudShell: docs/ssm-terminal.md.
const maxBytes = 8192; // in one message
const maxPaste = 65536;
const encode = bytes => btoa(Array.from(bytes, byte => String.fromCharCode(byte)).join(''));

export function outputBytes(text) {
  if (typeof text !== 'string' || text.length > 10924 || !/^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(text)) throw Error('Invalid terminal output.');
  const bytes = Uint8Array.from(atob(text), c => c.charCodeAt(0));
  if (bytes.length > maxBytes) throw Error('Terminal output exceeds frame limit.');
  return bytes;
}

// readFrame returns the output of a message, or null for the message `ready`.
export function readFrame(data) {
  if (typeof data !== 'string' || data.length > 12000) throw Error('Invalid terminal frame.');
  const frame = JSON.parse(data), keys = Object.keys(frame).sort().join(',');
  if (frame.type === 'ready' && keys === 'type') return null;
  if (frame.type !== 'output' || keys !== 'data,type') throw Error('Invalid terminal frame.');
  return outputBytes(frame.data);
}

// inputFrames splits what was typed or pasted, a text or bytes, into messages.
export function inputFrames(input) {
  const bytes = typeof input === 'string' ? new TextEncoder().encode(input) : input;
  if (bytes.length > maxPaste) throw Error('Paste at most 64 KiB at once.');
  const frames = [];
  for (let start = 0; start < bytes.length; start += maxBytes) frames.push(JSON.stringify({type: 'input', data: encode(bytes.subarray(start, start + maxBytes))}));
  return frames;
}

export function sizeFrame(rows, cols) {
  if (!Number.isInteger(rows) || rows < 1 || rows > 300 || !Number.isInteger(cols) || cols < 1 || cols > 500) throw Error('Invalid terminal size.');
  return JSON.stringify({type: 'resize', rows, cols});
}
