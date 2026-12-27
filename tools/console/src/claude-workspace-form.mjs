// A workspace named Default is also a valid user workspace. The store gives
// only the regional default a creation time of zero.
export const isDefault = item => Date.parse(item?.created_at) === 0;

// Send a patch. Replaying unchanged tags would overwrite concurrent SDK edits.
export function workspaceChanges(original, name, tags) {
  if (name !== original?.name && (!name.trim() || [...name].length > 255)) return {error: 'name'};
  const folded = new Set();
  let bytes = 0;
  for (const [index, [key, value]] of tags.entries()) {
    if (!key || key.startsWith('anthropic') || [...key].length > 128) return {error: 'key', index, column: 0};
    if ([...value].length > 256) return {error: 'value', index, column: 1};
    if (folded.has(key.toLowerCase())) return {error: 'duplicate', index, column: 0};
    folded.add(key.toLowerCase());
    bytes += new TextEncoder().encode(key + value).byteLength;
  }
  if (bytes > 8192 || tags.length > 50) return {error: 'size'};
  const old = new Map(Object.entries(original?.tags ?? {}));
  const removed = [...old.keys()].filter(key => !tags.some(([next]) => key === next));
  const changed = tags.filter(([key, value]) => old.get(key) !== value);
  const body = {};
  if (!isDefault(original) && name !== original?.name) body.name = name;
  if (changed.length || removed.length) body.tags = Object.fromEntries([...changed, ...removed.map(key => [key, null])]);
  return {body};
}
