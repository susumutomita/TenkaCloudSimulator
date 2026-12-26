import React, {useEffect, useId, useRef, useState} from 'react';
import {useLocale} from './i18n.jsx';
import {cell, fill, formBody, formFields, rowsOf} from './vmware-cloud.mjs';
import './vmware-cloud.css';

const JA = {
  SDDCs: 'SDDC', Clusters: 'クラスター', Tasks: 'タスク', 'Connected AWS accounts': '接続済み AWS アカウント', 'Compatible subnets': '互換サブネット', 'SDDC connections': 'SDDC の接続',
  Name: '名前', State: '状態', Region: 'リージョン', 'Management CIDR': '管理 CIDR', 'Account link': 'アカウントリンク', 'Host type': 'ホストの種類', Hosts: 'ホスト数', Type: '種類', Status: 'ステータス', Reason: '理由',
  Created: '作成日時', Account: 'アカウント', Subnet: 'サブネット', 'Availability Zone': 'アベイラビリティーゾーン', Compatible: '互換', Note: '注記',
  'Create SDDC': 'SDDC を作成', Rename: '名前を変更', Delete: '削除', 'Add cluster': 'クラスターを追加', 'Add hosts': 'ホストを追加', 'Remove hosts': 'ホストを削除', 'Delete cluster': 'クラスターを削除',
};

export default function VMwareCloudView({request, scope, controls}) {
  const {locale, t} = useLocale();
  const ids = useId(), dialog = useRef(null), epoch = useRef(0);
  const [resourceID, setResourceID] = useState(scope.resources[0].id), [reload, setReload] = useState(0);
  const [rows, setRows] = useState([]), [selected, setSelected] = useState(null), [loading, setLoading] = useState(false);
  const [sddcs, setSDDCs] = useState([]), [sddc, setSDDC] = useState(''), [query, setQuery] = useState({}), [asked, setAsked] = useState({});
  const [action, setAction] = useState(null), [form, setForm] = useState({}), [busy, setBusy] = useState(false);
  const [error, setError] = useState(''), [notice, setNotice] = useState('');
  const resource = scope.resources.find(item => item.id === resourceID);
  const parent = scope.resources.find(item => item.id === resource.parent);
  const label = text => locale === 'ja' ? JA[text] || text : text;
  const url = (path, values) => scope.endpoint + fill(path, {org: scope.organization, ...values});
  const read = async (path, values) => (await request(url(path, values))).json();
  const valuesOf = row => ({sddc: parent ? sddc : row?.[resource.key], cluster: row?.cluster_id});
  const waiting = resource.query.some(field => field.required && !asked[field.name]);

  useEffect(() => {
    const current = ++epoch.current, valid = () => current === epoch.current;
    setRows([]); setSelected(null);
    (async () => {
      let chosen = sddc;
      if (parent) {
        const found = await read(parent.path);
        if (!valid()) return;
        if (!found.some(item => item.id === chosen)) chosen = found[0]?.id || '';
        setSDDCs(found); setSDDC(chosen);
        if (!chosen) return;
      }
      if (waiting) return;
      const search = new URLSearchParams(Object.entries(asked).filter(([, value]) => value)).toString();
      const found = rowsOf(await read(resource.path + (search && '?' + search), {sddc: chosen}), resource.items);
      if (valid()) setRows(found);
    })().catch(failure => { if (valid()) setError(failure.message); }).finally(() => { if (valid()) setLoading(false); });
    setLoading(true);
    return () => { epoch.current++; };
  }, [resourceID, sddc, asked, reload]);
  useEffect(() => {
    if (action && !dialog.current.open) dialog.current.showModal();
    if (!action && dialog.current.open) dialog.current.close();
  }, [action]);

  function show(id) { setResourceID(id); setQuery({}); setAsked({}); setError(''); setNotice(''); }
  function open(next) { setForm({}); setError(''); setNotice(''); setAction(next); }
  async function submit(event) {
    event.preventDefault();
    if (busy) return;
    setBusy(true); setError('');
    try {
      const values = valuesOf(selected), fixed = Object.fromEntries(Object.entries(action.fixed || {}).map(([name, value]) => [name, decodeURIComponent(fill(value, values))]));
      const body = action.fields.length ? {body: JSON.stringify({...formBody(action.fields, form), ...fixed}), headers: {'Content-Type': 'application/json'}} : {};
      const answer = await (await request(url(action.path, values), {method: action.method, ...body})).json();
      setNotice(answer.task_type ? `${answer.task_type}: ${answer.status}. ${answer.error_message || ''}` : t('Saved.', '保存しました。'));
      setAction(null); setReload(count => count + 1);
    } catch (failure) { setError(failure.message); } finally { setBusy(false); }
  }
  function input(field, values, change) {
    const id = ids + field.name + (field.key || ''), set = value => change({...values, [field.key || field.name]: value}), value = values[field.key || field.name];
    return <div className="vmware-field" key={id}><label htmlFor={id}>{field.key || field.name}{field.required && ' *'}</label>
      {field.type === 'boolean' ? <input id={id} type="checkbox" checked={value === true} onChange={e => set(e.target.checked)}/>
        : field.enum ? <select id={id} required={field.required} value={value ?? ''} onChange={e => set(e.target.value)}><option value="">{t('Choose', '選択')}</option>{field.enum.map(item => <option key={item}>{item}</option>)}</select>
          : <input id={id} required={field.required} inputMode={field.type === 'integer' ? 'numeric' : undefined} value={value ?? ''} onChange={e => set(e.target.value)}/>}
      {field.list && <small>{t('Separate values with commas.', '値はカンマで区切ります。')}</small>}</div>;
  }

  return <div className="vmware-cloud">
    <header><strong>VMware Cloud on AWS</strong><span>{t('Independent local simulator', '独立したローカルシミュレーター')}</span><div>{controls}</div></header>
    <p className="vmware-boundary">{t('Configuration only. No ESXi host, vCenter Server or NSX runs here, so an SDDC never becomes READY.', '構成だけを扱います。ESXi ホスト、vCenter Server、NSX は動かないため、SDDC が READY になることはありません。')}</p>
    <div className="vmware-workspace">
      <nav aria-label={t('VMware Cloud resources', 'VMware Cloud のリソース')}>{scope.resources.map(item =>
        <button type="button" key={item.id} aria-current={item.id === resourceID ? 'page' : undefined} disabled={busy} onClick={() => show(item.id)}>{label(item.label)}</button>)}</nav>
      <main>
        <h1>{label(resource.label)}</h1>
        <p>{t('Organization', '組織')}: <code>{scope.organization}</code></p>
        {error && !action && <p className="vmware-error" role="alert">{error}</p>}
        {notice && <p className="vmware-notice" role="status">{notice}</p>}
        {parent && <div className="vmware-field"><label htmlFor={ids + 'sddc'}>SDDC</label><select id={ids + 'sddc'} value={sddc} disabled={busy || !sddcs.length} onChange={e => setSDDC(e.target.value)}>
          {sddcs.map(item => <option key={item.id} value={item.id}>{item.name}</option>)}</select></div>}
        {resource.query.length > 0 && <form className="vmware-query" onSubmit={e => { e.preventDefault(); setError(''); setAsked({...query}); }}>
          {resource.query.map(field => input(field, query, setQuery))}<button type="submit">{t('Show', '表示')}</button></form>}
        <div className="vmware-actions">
          {resource.actions.map(item => <button type="button" key={item.id} disabled={busy || loading || (item.row ? !selected : parent && !sddc)} onClick={() => open(item)}>{label(item.label)}</button>)}
          <button type="button" disabled={busy || loading} onClick={() => { setError(''); setReload(count => count + 1); }}>{t('Refresh', '更新')}</button>
          <a href={scope.reference} target="_blank" rel="noreferrer">{t('API reference', 'API リファレンス')}</a>
        </div>
        <div className="vmware-table"><table aria-label={label(resource.label)} aria-busy={loading}>
          <thead><tr><th scope="col">{t('Select', '選択')}</th>{resource.columns.map(column => <th scope="col" key={column.field}>{label(column.label)}</th>)}</tr></thead>
          <tbody>{rows.map(row => <tr key={row[resource.key]}>
            <td><input type="radio" name={ids + 'row'} aria-label={t('Select ', '選択: ') + row[resource.key]} checked={selected === row} disabled={busy} onChange={() => setSelected(row)}/></td>
            {resource.columns.map(column => <td key={column.field}>{cell(row, column.field)}</td>)}</tr>)}</tbody></table></div>
        <p role="status">{loading ? t('Loading…', '読み込み中…') : t(`Items: ${rows.length}`, `${rows.length} 件`)}</p>
        {selected && <pre tabIndex={0} aria-label={t('Selected resource as JSON', '選択したリソースの JSON')}>{JSON.stringify(selected, null, 2)}</pre>}
        <details><summary>{t('Local support and limits', 'ローカルでの対応範囲と制限')}</summary>{scope.bounds.map(bound => <p key={bound} lang="en">{bound}</p>)}</details>
        <dialog ref={dialog} aria-labelledby={ids + 'action'} onCancel={e => { e.preventDefault(); if (!busy) setAction(null); }}>
          {action && <form onSubmit={submit}><h2 id={ids + 'action'}>{label(action.label)}{action.row && selected ? ': ' + cell(selected, resource.columns[0].field) : ''}</h2>
            {error && <p className="vmware-error" role="alert">{error}</p>}
            {action.method === 'DELETE' && <p>{t('This cannot be undone.', 'この操作は元に戻せません。')}</p>}
            {formFields(action.fields).map(field => input(field, form, setForm))}
            <footer><button type="submit" disabled={busy}>{label(action.label)}</button><button type="button" disabled={busy} onClick={() => setAction(null)}>{t('Cancel', 'キャンセル')}</button></footer></form>}
        </dialog>
      </main>
    </div>
  </div>;
}
