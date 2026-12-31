import React, {useCallback, useContext, useLayoutEffect, useRef, useState} from 'react';
import {useLocale} from './i18n.jsx';
import {SakuraNavigation} from './sakura-console.jsx';
import {networkClient} from './sakura-network.mjs';
import './sakura-network.css';

const types = {
  switch: ['Switch', 'スイッチ', 20],
  bridge: ['Bridge', 'ブリッジ', 4],
  interface: ['Interface', 'インターフェース', 1000],
  packetfilter: ['Packet filter', 'パケットフィルター', 100],
};
const connections = {switch: ['bridge'], interface: ['switch', 'packetfilter']};
const linkFields = {bridge: 'Bridge', switch: 'Switch', packetfilter: 'PacketFilter'};
const ruleFields = [
  ['Protocol', 'Protocol', 'プロトコル', ['tcp', 'udp', 'icmp', 'fragment', 'ip']],
  ['SourceNetwork', 'Source network', '送信元ネットワーク'],
  ['SourcePort', 'Source port', '送信元ポート'],
  ['DestinationPort', 'Destination port', '宛先ポート'],
  ['Action', 'Action', 'アクション', ['allow', 'deny']],
  ['Description', 'Rule description', 'ルールの説明'],
];

function Reference({value}) {
  const {t} = useLocale();
  return value ? <><bdi>{value.Scope === 'shared' ? t('Shared segment', '共有セグメント') : value.Name}</bdi> ({value.ID})</> : '—';
}

function Resources({kind, rows, show, create, createLabel}) {
  const {t} = useLocale();
  const [en, ja, limit] = types[kind];
  const last = {
    switch: t('Bridge', 'ブリッジ'), bridge: t('Switch', 'スイッチ'),
    interface: t('Server', 'サーバ'), packetfilter: t('Rules', 'ルール数'),
  }[kind];
  return <>
    <div className="sakura-toolbar">
      <button className="sakura-primary" disabled={rows.length >= limit} onClick={create}>{createLabel}</button>
      <span>{rows.length} / {limit}</span>
    </div>
    {!rows.length ? <p>{t('No resources of this type.', '該当するリソースがありません。')}</p> :
      <div className="sakura-table-wrap"><table>
        <caption>{t(en + ' list', ja + '一覧')}</caption>
        <thead><tr><th scope="col">ID</th>
          <th scope="col">{kind === 'interface' ? t('MAC address', 'MAC アドレス') : t('Name', '名前')}</th>
          <th scope="col">{last}</th></tr></thead>
        <tbody>{rows.map(row => <tr key={row.ID}>
          <th scope="row"><button className="sakura-name" onClick={() => show(row.ID)}>{row.ID}</button></th>
          <td><bdi>{row.Name ?? row.MACAddress}</bdi></td>
          <td>{kind === 'packetfilter' ? row.Expression.length : <Reference value={row.Bridge ?? row.SwitchInZone ?? row.Server}/>}</td>
        </tr>)}</tbody>
      </table></div>}
  </>;
}

function Connection({to, value, choices, change}) {
  const {t} = useLocale();
  const [en, ja] = types[to];
  if (value) return <div className="network-link">
    <div><strong>{t(en, ja)}</strong><div><Reference value={value}/></div></div>
    <button onClick={() => change(to)}>{t('Disconnect ' + en.toLowerCase(), ja + 'を切断')}</button>
  </div>;
  const available = to === 'switch' || choices.some(row => !row.SwitchInZone);
  return <form className="network-link" onSubmit={event => {
    event.preventDefault();
    const selected = new FormData(event.currentTarget).get('target');
    if (selected) change(to, selected);
  }}>
    <label>{t(en, ja)}<select name="target" defaultValue="" required disabled={!available}>
      <option value="" disabled>{available ? t('Choose a resource', 'リソースを選択') : t('No available resources', '接続先がありません')}</option>
      {to === 'switch' && <option value="shared">{t('Shared segment', '共有セグメント')}</option>}
      {choices.map(row => <option key={row.ID} value={row.ID} disabled={!!row.SwitchInZone}>{row.ID} — {row.Name}</option>)}
    </select></label>
    <button type="submit" disabled={!available}>{t('Connect ' + en.toLowerCase(), ja + 'に接続')}</button>
  </form>;
}

function Details({kind, row, choices, change, edit, remove, deleteLabel}) {
  const {t} = useLocale();
  const [en, ja] = types[kind];
  return <>
    <div className="sakura-toolbar">
      <h2>{t(en + ' details', ja + 'の詳細')}</h2>
      <button className="sakura-primary" onClick={edit}>{t('Edit', '編集')}</button>
      <button onClick={remove}>{deleteLabel}</button>
    </div>
    <dl className="sakura-properties">
      <dt>{t('Resource ID', 'リソース ID')}</dt><dd>{row.ID}</dd>
      {kind === 'interface' ? <>
        <dt>{t('Server', 'サーバ')}</dt><dd><Reference value={row.Server}/></dd>
        <dt>{t('MAC address', 'MAC アドレス')}</dt><dd>{row.MACAddress}</dd>
        <dt>{t('User IP address', 'ユーザ IP アドレス')}</dt><dd>{row.UserIPAddress || '—'}</dd>
      </> : <>
        <dt>{t('Name', '名前')}</dt><dd><bdi>{row.Name}</bdi></dd>
        <dt>{t('Description', '説明')}</dt><dd><bdi>{row.Description || '—'}</bdi></dd>
      </>}
      {kind === 'switch' && <><dt>{t('Servers', 'サーバ数')}</dt><dd>{row.ServerCount}</dd></>}
      {kind === 'bridge' && <><dt>{t('Switch', 'スイッチ')}</dt><dd><Reference value={row.SwitchInZone}/></dd></>}
      {kind === 'packetfilter' && <><dt>{t('Expression hash', 'ルールのハッシュ')}</dt><dd>{row.ExpressionHash}</dd></>}
    </dl>
    {kind === 'bridge' && <p>{t('Manage this connection from the switch details.', '接続と切断はスイッチの詳細画面で操作します。')}</p>}
    {kind === 'interface' && <p>{t('Only the first interface of a server can use the shared segment. It receives no global address.', '共有セグメントにはサーバの先頭のインターフェースだけ接続できます。グローバルアドレスは割り当てられません。')}</p>}
    {connections[kind]?.map(to => <Connection key={to} to={to} value={row[linkFields[to]]}
      choices={choices[to]} change={change}/>)}
    {kind === 'packetfilter' && <>
      <h2>{t('Rules', 'ルール')} ({row.Expression.length})</h2>
      {row.Expression.map((rule, index) => <dl key={index} className="sakura-properties">
        <dt>{t('Rule', 'ルール')}</dt><dd>{index + 1}</dd>
        {ruleFields.map(([key, en, ja]) => <React.Fragment key={key}>
          <dt>{t(en, ja)}</dt><dd><bdi>{rule[key] || '—'}</bdi></dd>
        </React.Fragment>)}
      </dl>)}
    </>}
  </>;
}

function RuleEditor({rules, update}) {
  const {t} = useLocale();
  const controls = useRef([]);
  const add = useRef(null);
  function move(index, to) {
    const next = [...rules];
    next.splice(to, 0, ...next.splice(index, 1));
    update(next);
    controls.current[to].focus();
  }
  function remove(index) {
    update(rules.filter((_, i) => i !== index));
    (index + 1 < rules.length ? controls.current[index] : add.current).focus();
  }
  return <>
    <h2>{t('Rules', 'ルール')} ({rules.length} / 30)</h2>
    <p>{t('Enter an IPv4 address or network, or leave it blank. Only TCP and UDP accept ports from 0 to 65535. One port per rule can be a range such as 1024-2048.',
      '送信元は IPv4 アドレス、ネットワーク、または空欄です。ポートは TCP と UDP のみ 0〜65535 で指定できます。範囲指定（例 1024-2048）は送信元と宛先の片方だけです。')}</p>
    {rules.map((rule, i) => <fieldset key={i}>
      <legend>{t('Rule', 'ルール')} {i + 1}</legend>
      <div className="network-fields">{ruleFields.map(([key, en, ja, options]) => {
        const props = {value: rule[key], onChange: event => update(rules.map((r, j) =>
          j === i ? {...r, [key]: event.target.value} : r))};
        return <label key={key}>{t(en, ja)}{options ?
          <select {...props} ref={key === 'Protocol' ? node => { controls.current[i] = node; } : null}>
            {options.map(value => <option key={value} value={value}>{value}</option>)}
          </select> : <input {...props}/>}</label>;
      })}</div>
      <div className="sakura-actions">
        <button type="button" disabled={!i} onClick={() => move(i, i - 1)}>{t('Move up', '上へ')}</button>
        <button type="button" disabled={i === rules.length - 1} onClick={() => move(i, i + 1)}>{t('Move down', '下へ')}</button>
        <button type="button" onClick={() => remove(i)}>{t('Remove rule', 'ルールを削除')}</button>
      </div>
    </fieldset>)}
    <button type="button" ref={add} disabled={rules.length >= 30} onClick={() => {
      update([...rules, {Protocol: 'tcp', SourceNetwork: '', SourcePort: '', DestinationPort: '', Action: 'allow', Description: ''}]);
      requestAnimationFrame(() => controls.current[rules.length]?.focus());
    }}>{t('Add rule', 'ルールを追加')}</button>
  </>;
}

function validText(value, length) {
  return !/[\p{Cc}\p{Cs}]/u.test(value) && Array.from(value).length <= length;
}

function ipv4(value) {
  const numbers = value.split('.');
  return numbers.length === 4 && numbers.every(n => /^(0|[1-9]\d{0,2})$/.test(n) && Number(n) <= 255);
}

function validNetwork(value) {
  if (!value) return true;
  const [host, mask, extra] = value.split('/');
  if (!ipv4(host) || extra !== undefined) return false;
  if (mask === undefined) return true;
  if (/^\d+$/.test(mask)) return Number(mask) <= 32;
  return ipv4(mask) && /^1*0*$/.test(mask.split('.').map(n => Number(n).toString(2).padStart(8, '0')).join(''));
}

function validPort(value) {
  if (!value) return true;
  const [lo, hi = lo] = value.split('-').map(Number);
  return /^\d+(-\d+)?$/.test(value) && lo <= hi && hi <= 65535;
}

function validRule({Protocol, SourceNetwork, SourcePort, DestinationPort, Description}) {
  return validText(Description, 512) && validNetwork(SourceNetwork) &&
    (!SourcePort && !DestinationPort || Protocol === 'tcp' || Protocol === 'udp') &&
    validPort(SourcePort) && validPort(DestinationPort) && !(SourcePort.includes('-') && DestinationPort.includes('-'));
}

function Settings({kind, row, save, cancel}) {
  const {t} = useLocale();
  const [rules, setRules] = useState(row?.Expression ?? []);
  const [error, setError] = useState('');
  function submit(event) {
    event.preventDefault();
    const fields = Object.fromEntries(new FormData(event.currentTarget));
    if (kind === 'interface') {
      if (!row) {
        const ID = fields.Server;
        if (!/^[1-9]\d{0,18}$/.test(ID) || ID.length === 19 && ID > '9223372036854775807') return setError('id');
        fields.Server = {ID};
      }
      if (fields.UserIPAddress && !ipv4(fields.UserIPAddress)) return setError('address');
      if (!fields.UserIPAddress) fields.UserIPAddress = null;
    } else {
      if (!validText(fields.Name, 64) || !validText(fields.Description, 512)) return setError('text');
      if (kind === 'packetfilter' && rules !== row?.Expression) {
        if (!rules.every(validRule)) return setError('rule');
        // Go's JSON encoder escapes these characters before checking the byte limit.
        const encoded = JSON.stringify(rules).replace(/[<>&\u2028\u2029]/g, c =>
          '\\u' + c.charCodeAt(0).toString(16).padStart(4, '0'));
        if (new TextEncoder().encode(encoded).length > 8192) return setError('size');
        fields.Expression = rules;
      }
    }
    // Submit only changed fields. Never send a stored server reference on edit.
    if (row) {
      for (const key of Object.keys(fields)) {
        if (JSON.stringify(fields[key]) === JSON.stringify(row[key])) delete fields[key];
      }
      if (!Object.keys(fields).length) return setError('unchanged');
    }
    save(fields);
  }
  return <form className="sakura-form" onSubmit={submit} onChange={() => setError('')}>
    {row && <p>{t('Resource ID', 'リソース ID')} {row.ID}</p>}
    {kind === 'interface' ? <>
      {row ? <p>{t('Server', 'サーバ')} <Reference value={row.Server}/></p> :
        <label>{t('Server ID', 'サーバ ID')}<input required autoFocus name="Server" inputMode="numeric"/></label>}
      {!row && <p>{t('Use an existing server ID. You cannot move an interface to another server.', '既存のサーバ ID を入力してください。作成後にサーバは変更できません。')}</p>}
      <label>{t('User IP address', 'ユーザ IP アドレス')}<input autoFocus={!!row} name="UserIPAddress" defaultValue={row?.UserIPAddress ?? ''}/></label>
      <p>{t('An optional IPv4 note. This does not assign an address.', 'IPv4 アドレスのメモです。省略できます。アドレスは割り当てられません。')}</p>
    </> : <>
      <label>{t('Name', '名前')}<input required autoFocus name="Name" defaultValue={row?.Name ?? ''}/></label>
      <label>{t('Description', '説明')}<input name="Description" defaultValue={row?.Description ?? ''}/></label>
      <p>{t('Up to 64 characters for the name and 512 for a description.', '名前は 64 文字以内、説明は 512 文字以内です。')}</p>
      {kind === 'packetfilter' && <RuleEditor rules={rules} update={next => { setRules(next); setError(''); }}/>}
    </>}
    {error && <p role="alert" className="sakura-error">{{
      id: t('Enter a positive server ID.', 'サーバ ID は正の整数で指定してください。'),
      address: t('Enter an IPv4 address or clear the field.', 'IPv4 アドレスを入力するか空欄にしてください。'),
      text: t('Check the lengths and remove control characters.', '文字数を確認し、制御文字を取り除いてください。'),
      rule: t('Check the source network, port ranges and description of each rule.', '各ルールの送信元ネットワーク、ポート範囲、説明を確認してください。'),
      size: t('The rules exceed 8 KiB. Shorten the descriptions or remove rules.', 'ルール全体で 8 KiB を超えています。説明を短くするか、ルールを減らしてください。'),
      unchanged: t('Change at least one setting before saving.', '設定を変更してから保存してください。'),
    }[error]}</p>}
    <div className="sakura-actions">
      <button type="button" onClick={cancel}>{t('Cancel', 'キャンセル')}</button>
      <button type="submit" className="sakura-primary">{row ? t('Save changes', '変更を保存') : t('Create', '作成')}</button>
    </div>
  </form>;
}

function ConfirmDelete({kind, row, remove, cancel}) {
  const {t} = useLocale();
  const [id, setID] = useState('');
  return <form className="sakura-form" onSubmit={event => {
    event.preventDefault();
    if (id === row.ID) remove();
  }}>
    <div id="network-delete">
      <strong><bdi>{row.Name ?? row.MACAddress}</bdi> ({row.ID})</strong>
      <p>{kind === 'interface' ? t('Deleting this interface removes its connections. The server remains.', 'インターフェースの接続も削除されます。サーバは残ります。')
        : t('Disconnect this resource before deleting it.', 'このリソースを削除するには先に接続を解除してください。')}</p>
      <p>{t('Enter the resource ID to confirm deletion.', '削除を確定するにはリソース ID を入力してください。')}</p>
    </div>
    <label>{t('Confirm resource ID', 'リソース ID の確認')}<input required autoFocus autoComplete="off"
      aria-describedby="network-delete" value={id} onChange={event => setID(event.target.value)}/></label>
    <div className="sakura-actions">
      <button type="button" onClick={cancel}>{t('Cancel', 'キャンセル')}</button>
      <button type="submit" className="sakura-danger" disabled={id !== row.ID}>{t('Delete', '削除')}</button>
    </div>
  </form>;
}

function Failure({error}) {
  const {t} = useLocale();
  const {status, stale, writing, ruleEdit} = error;
  function message() {
    if (stale) return t('The connection changed. Refresh to see its current target.', '接続が変更されました。「更新」で現在の接続先を確認してください。');
    if (status === 403) return t('Only the configured owner can manage this network.', '設定された所有者だけがネットワークを管理できます。');
    if (status === 404) return t('Resource not found. Refresh or go back to the list.', 'リソースが見つかりません。更新するか一覧に戻ってください。');
    if (status === 406) return t('The resource limit has been reached. A server can have up to ten interfaces.', 'リソース数が上限に達しました。インターフェースはサーバ 1 台につき 10 個までです。');
    if (status === 409 && ruleEdit) return t('The rules changed in another session. Refresh and review the new rules before editing.', 'ルールが別の操作で変更されました。「更新」で最新のルールを確認してから編集してください。');
    if (status === 409) return t('Check existing connections and shared segment restrictions. Refresh before trying again.', '接続状況と共有セグメントの制限を確認し、更新してから再試行してください。');
    if (status === 400) return t('The API rejected these settings. Check the resource ID and field values.', '設定が受け付けられませんでした。リソース ID と入力値を確認してください。');
    return writing ? t('The change could not be confirmed. Refresh to check before trying again.', '変更結果を確認できません。再試行する前に更新して保存状況を確認してください。')
      : t('Could not read the settings. Try Refresh.', '読み込めませんでした。「更新」で再試行してください。');
  }
  return <p className="sakura-error" role="alert">{status && <strong>HTTP {status} </strong>}{message()}</p>;
}

export default function SakuraNetwork({request, endpoint}) {
  const {t} = useLocale();
  const shell = useContext(SakuraNavigation);
  const active = useRef(null);
  const heading = useRef(null);
  const [view, setView] = useState({kind: 'switch', pending: true});
  const {kind, id, rows, row, choices, panel, pending, writing, saved, error} = view;

  // Only the current task can update the page. A write returns the resource ID
  // to read back, or no ID after deletion. Refresh never repeats that write.
  const load = useCallback(async ({kind, id, change, check, ruleEdit, focus = true}) => {
    if (active.current?.writing) return;
    active.current?.controller.abort();
    const task = {controller: new AbortController(), writing: !!change};
    active.current = task;
    const client = networkClient(request, endpoint, task.controller.signal);
    setView({kind, id, pending: true, writing: !!change});
    if (focus) heading.current?.focus();
    let sent = false;
    try {
      if (check) {
        const current = await client.get(kind, id);
        if (active.current !== task) return;
        if (!check(current)) return setView({kind, id, error: {stale: true}});
      }
      if (change) {
        sent = true;
        id = await change(client);
        if (active.current !== task) return;
        task.writing = false;
        setView({kind, id, saved: true, pending: true});
      }
      if (!id) {
        const rows = await client.list(kind);
        if (active.current === task) setView({kind, rows, saved: sent});
        return;
      }
      const row = await client.get(kind, id);
      if (active.current !== task) return;
      const choices = {};
      for (const to of connections[kind] ?? []) {
        if (row[linkFields[to]]) continue;
        choices[to] = await client.list(to);
        if (active.current !== task) return;
      }
      setView({kind, id, row, choices, saved: sent});
    } catch (cause) {
      if (active.current === task) setView({kind, id, saved: sent && !task.writing,
        error: {status: cause?.status, ruleEdit, writing: sent && task.writing}});
    } finally {
      if (active.current === task) active.current = null;
    }
  }, [request, endpoint]);

  useLayoutEffect(() => {
    load({kind: 'switch', focus: false});
    return () => {
      active.current?.controller.abort();
      active.current = null;
    };
  }, [load]);
  useLayoutEffect(() => shell?.registerList(() => load({kind})), [shell, load, kind]);

  function open(panel) {
    setView({kind, id, rows, row, choices, panel});
    if (!panel) heading.current?.focus();
  }
  const cancel = () => open(null);
  function save(fields) {
    load({kind, id, ruleEdit: !!id && kind === 'packetfilter', change: async client => {
      const result = id ? await client.update(kind, id, fields, row.ExpressionHash) : await client.create(kind, fields);
      return result.ID;
    }});
  }
  function link(to, target) {
    // DELETE addresses the connection by kind, so recheck its target first.
    const key = linkFields[to];
    load({kind, id, check: target ? null : current => current[key]?.ID === row[key].ID,
      change: async client => {
        if (target) await client.connect(kind, id, to, target);
        else await client.disconnect(kind, id, to);
        return id;
      }});
  }
  const [en, ja] = types[kind];
  const createLabel = t('Create ' + en.toLowerCase(), ja + 'を作成');
  const deleteLabel = t('Delete ' + en.toLowerCase(), ja + 'を削除');
  return <section className="sakura-disks sakura-network" aria-busy={!!pending}>
    <div className="sakura-title">
      <div><p className="sakura-breadcrumb">Sakura Cloud / IaaS</p>
        <h1 ref={heading} tabIndex={-1}>{t('Network', 'ネットワーク')}</h1></div>
      <span className="sakura-local-badge">{t('Configuration only', '設定のみ')}</span>
    </div>
    <p className="sakura-boundary">{t('Settings are saved locally. No packets are sent, servers started or filter rules applied.', '設定をローカルに保存します。パケットの送受信、サーバの起動、フィルタールールの適用は行いません。')}</p>
    <div className="sakura-toolbar">
      <label>{t('Resource type', 'リソースの種類')}<select value={kind} disabled={!!panel || writing}
        onChange={event => load({kind: event.target.value, focus: false})}>
        {Object.entries(types).map(([key, [en, ja]]) => <option key={key} value={key}>{t(en, ja)}</option>)}
      </select></label>
      {!panel && id && <button disabled={writing} onClick={() => load({kind})}>{t('Back to list', '一覧に戻る')}</button>}
      {!panel && <button disabled={pending} onClick={() => load({kind, id})}>{t('Refresh', '更新')}</button>}
    </div>
    {saved && <p className="sakura-notice" role="status">{t('Changes saved.', '変更を保存しました。')}</p>}
    {pending && <p role="status">{writing ? t('Saving…', '保存中…') : t('Loading…', '読み込み中…')}</p>}
    {error && <Failure error={error}/>}
    {!panel && rows && <Resources kind={kind} rows={rows} show={id => load({kind, id})}
      create={() => open('create')} createLabel={createLabel}/>}
    {!panel && row && <Details kind={kind} row={row} choices={choices} change={link} edit={() => open('edit')}
      remove={() => open('delete')} deleteLabel={deleteLabel}/>}
    {panel && <h2>{panel === 'delete' ? deleteLabel : panel === 'create' ? createLabel : t('Edit ' + en.toLowerCase(), ja + 'を編集')}</h2>}
    {(panel === 'create' || panel === 'edit') && <Settings kind={kind} row={row} save={save} cancel={cancel}/>}
    {panel === 'delete' && <ConfirmDelete kind={kind} row={row} cancel={cancel}
      remove={() => load({kind, id, change: client => client.remove(kind, id)})}/>}
  </section>;
}
