import React, {useContext, useEffect, useId, useMemo, useRef, useState} from 'react';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {useLocale} from './i18n.jsx';
import {fileBytes, maxFileBytes, telcoClient, validBlueprintId} from './gcp-telco-automation.mjs';

const notices = {
  create:['Blueprint created.', 'ブループリントを作成しました。'],
  save:['File saved.', 'ファイルを保存しました。'],
  propose:['Blueprint proposed.', 'ブループリントを提案しました。'],
  reject:['Returned to draft.', '下書きに戻しました。'],
  approve:['Revision approved.', 'リビジョンを承認しました。'],
  delete:['Blueprint and its revisions deleted.', 'ブループリントとすべてのリビジョンを削除しました。'],
};

function failure(t, code) {
  switch (code) {
    case 'unknown': return t('The result is unknown. Refresh the list before trying again.', '処理結果が不明です。再試行する前に一覧を更新してください。');
    case 400: return t('Check the blueprint ID and file contents.', 'ブループリント ID とファイルの内容を確認してください。');
    case 403: return t('Access denied for this project.', 'このプロジェクトへのアクセス権がありません。');
    case 404: return t('Blueprint or revision not found. Refresh the list.', 'ブループリントまたはリビジョンが見つかりません。一覧を更新してください。');
    case 409: return t('The ID is in use or the blueprint has changed. Check the current state.', 'この ID は使用中か、ブループリントが変更されています。現在の状態を確認してください。');
    case 429: return t('This location has reached a local limit.', 'このロケーションのローカル上限に達しました。');
    default: return t('Could not load the blueprint data.', 'ブループリントのデータを読み込めませんでした。');
  }
}

export default function TelcoAutomation({scope, request}) {
  const {t} = useLocale();
  const ids = useId();
  const shell = useContext(GCPConsoleContext);
  const [region, setRegion] = useState(scope.regions[0]);
  const api = useMemo(() => telcoClient(request, scope, region), [request, scope, region]);
  const [view, setView] = useState({page:'list'});
  const [name, setName] = useState('');
  const [display, setDisplay] = useState('');
  const [draft, setDraft] = useState('');
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState(null);
  const [notice, setNotice] = useState('');
  const heading = useRef(null);
  const active = useRef(null);
  const {page, item} = view;
  const dirty = page === 'detail' && draft !== item.content;
  const locked = busy || error === 'unknown';
  const size = fileBytes(draft);

  function show(next, message = '') {
    setView(next);
    setDraft(next.item?.content ?? '');
    setName('');
    setDisplay('');
    setError(null);
    setNotice(message);
  }

  // One request chain owns the view. A failed read after a successful write
  // cannot justify a retry, so require a fresh list in that case.
  async function load(id, action, version) {
    if (active.current) return;
    const controller = new AbortController();
    const {signal} = controller;
    active.current = controller;
    if (error === 'unknown') show({page:'list'});
    setBusy(true);
    setNotice('');
    setError(null);
    let accepted = false;
    try {
      if (action === 'import') {
        const source = await api.source(signal);
        if (!signal.aborted) show({page:'create', source});
        return;
      }
      let expected;
      if (action) {
        expected = await api.change(action, id, signal, {content:draft, displayName:display});
        accepted = true;
      }
      if (!id || action === 'delete') {
        const rows = await api.list(signal);
        if (rows.some(row => row.id === id)) throw Error('Deletion not confirmed.');
        if (!signal.aborted) show({page:'list', rows}, action);
      } else if (version) {
        const snapshot = await api.get(id, signal, version);
        if (!signal.aborted) show({page:'revision', item:snapshot});
      } else {
        const current = await api.get(id, signal);
        const history = await api.list(signal, id);
        if ((action && current.state !== expected) || (action === 'save' && current.content !== draft)
            || (action === 'create' && display && current.displayName !== display)
            || (current.state === 'APPROVED' && !history.some(row => row.id === current.revision))) {
          throw Error('Blueprint change not confirmed.');
        }
        if (!signal.aborted) show({page:'detail', item:current, history}, action);
      }
    } catch (e) {
      const rejected = e.status >= 400 && e.status < 500;
      if (!signal.aborted) setError(action && action !== 'import' && (accepted || !rejected) ? 'unknown' : e.status || 'read');
    } finally {
      if (active.current === controller) {
        active.current = null;
        setBusy(false);
      }
    }
  }

  useEffect(() => { shell?.setProject(scope.project); }, [shell, scope.project]);
  useEffect(() => {
    show({page:'list'});
    load();
    return () => { active.current?.abort(); active.current = null; };
  }, [api]);
  useEffect(() => shell?.registerNavigation(() => {
    if (!dirty) load();
    else heading.current?.focus();
  }));
  useEffect(() => { heading.current?.focus(); }, [page, item?.state]);

  const state = value => <span className="gcp-storage-badge">{value}</span>;
  const title = page === 'list' ? t('Blueprints','ブループリント')
    : page === 'create' ? t('Import from library','ライブラリからインポート')
    : page === 'delete' ? t('Delete blueprint','ブループリントを削除') : item.id;
  const revision = number => t('Revision ', 'リビジョン ') + number;
  const readOnly = page === 'revision' || item?.state === 'PROPOSED';
  const validName = validBlueprintId(name);
  return <section className="gcp-storage gcp-telco" aria-labelledby={ids + 'title'}>
    <header className="gcp-storage-title">
      <h1 id={ids + 'title'}>Telecom Network Automation</h1>
      <a href={scope.reference} className="gcp-storage-link">{t('API reference','API リファレンス')}</a>
    </header>
    <div className="gcp-storage-summary">
      <label>{t('Location','ロケーション')} <select aria-label={t('Location','ロケーション')}
        disabled={busy || dirty} value={region} onChange={e => { show({page:'list'}); setRegion(e.target.value); }}>
        {scope.regions.map(r => <option key={r}>{r}</option>)}
      </select></label>
      <span>{t('Orchestration cluster', 'オーケストレーション クラスタ')} <strong>{scope.cluster}</strong></span>
      <span>{t('Local exercise only. Approval saves a revision without deploying it.', 'ローカル演習用です。承認するとリビジョンを保存し、デプロイは行いません。')}</span>
    </div>
    <div className="gcp-storage-toolbar">
      <h2 className="gcp-storage-name" ref={heading} tabIndex={-1}>{title}</h2>
      {page === 'list' && <>
        <button className="gcp-storage-primary" disabled={locked || !view.rows} onClick={() => load(undefined, 'import')}>
          {t('Import from library','ライブラリからインポート')}</button>
        <button disabled={busy} onClick={() => load()}>{t('Refresh','更新')}</button>
      </>}
      {page === 'detail' && <>{state(item.state)}
        <button disabled={busy || dirty} onClick={() => load()}>{t('Back to blueprints','一覧に戻る')}</button></>}
      {page === 'revision' && <>{state(revision(item.revision))}
        <button disabled={busy} onClick={() => load(item.id)}>{t('Back to blueprint','ブループリントに戻る')}</button></>}
    </div>
    {busy && <p role="status">{t('Loading…','読み込み中…')}</p>}
    {error && <div className="gcp-storage-error" role="alert">
      <p>{failure(t, error)}</p>
      {error === 'unknown' && <button onClick={() => load()}>{t('Refresh list','一覧を更新')}</button>}
    </div>}
    {notice && <p role="status" className="gcp-storage-notice">{t(...notices[notice])}</p>}
    {page === 'list' && !error && view.rows && (view.rows.length ?
      <table className="gcp-catalog-table">
        <thead><tr><th>{t('Blueprint ID','ブループリント ID')}</th><th>{t('Approval state','承認状態')}</th></tr></thead>
        <tbody>{view.rows.map(row => <tr key={row.id}>
          <th scope="row"><button className="gcp-storage-link gcp-storage-name" disabled={busy} onClick={() => load(row.id)}>{row.id}</button>
            {row.displayName && <div>{row.displayName}</div>}</th>
          <td>{state(row.state)}</td>
        </tr>)}</tbody>
      </table> : !busy && <p>{t('No blueprints in this location.', 'このロケーションにブループリントはありません。')}</p>)}
    {page === 'create' && <form className="gcp-storage-form" onSubmit={event => {
      event.preventDefault();
      if (!locked && validName) load(name, 'create');
    }}>
      <p>{t('Source blueprint', 'インポート元')} <strong>{view.source}</strong> ({scope.source}) · config.yaml</p>
      <label htmlFor={ids + 'id'}>{t('Blueprint ID','ブループリント ID')}</label>
      <input id={ids + 'id'} disabled={locked} value={name} onChange={e => setName(e.target.value)} required
        aria-describedby={ids + 'rules'} aria-invalid={!!name && !validName} autoComplete="off"/>
      <p id={ids + 'rules'}>{t('Use 1–63 lowercase letters, digits or hyphens. Start with a letter and end with a letter or digit.',
        '半角の英小文字、数字、ハイフンで1〜63文字。先頭は英小文字、末尾は英小文字または数字にしてください。')}</p>
      <label htmlFor={ids + 'display'}>{t('Display name (optional)','表示名（任意）')}</label>
      <input id={ids + 'display'} disabled={locked} value={display} onChange={e => setDisplay(e.target.value)} maxLength={128}/>
      <div className="gcp-storage-actions">
        <button type="submit" className="gcp-storage-primary" disabled={locked || !validName}>{t('Create','作成')}</button>
        <button type="button" disabled={busy} onClick={() => load()}>{t('Cancel','キャンセル')}</button>
      </div>
    </form>}
    {page === 'delete' && <>
      <strong className="gcp-storage-name">{item.id}</strong>
      <p>{t('This permanently deletes the blueprint and all its revisions.', 'このブループリントとすべてのリビジョンが完全に削除されます。')}</p>
      <div className="gcp-storage-actions">
        <button disabled={locked} className="gcp-storage-danger" onClick={() => load(item.id, 'delete')}>{t('Confirm deletion','削除を確認')}</button>
        <button disabled={locked} onClick={() => load(item.id)}>{t('Cancel','キャンセル')}</button>
      </div>
    </>}
    {(page === 'detail' || page === 'revision') && <div className="gcp-storage-form">
      {item.displayName && <strong className="gcp-storage-name">{item.displayName}</strong>}
      <label htmlFor={ids + 'file'}>config.yaml</label>
      <textarea id={ids + 'file'} rows={10} readOnly={readOnly || locked} spellCheck={false} aria-describedby={ids + 'size'}
        value={draft} onChange={e => setDraft(e.target.value)} aria-invalid={size > maxFileBytes}/>
      <p id={ids + 'size'}>{readOnly ? t('Read only','読み取り専用') :
        t('Saving a file creates a draft.', 'ファイルを保存すると下書きになります。')} · {size} / {maxFileBytes} {t('bytes','バイト')}</p>
      {size > maxFileBytes && <p role="alert">{t('Reduce the file to 16 KiB or less.', 'ファイルは16 KiB以内にしてください。')}</p>}
      {page === 'detail' && <>
        <div className="gcp-storage-actions">
          {!readOnly && <button className="gcp-storage-primary" disabled={locked || !dirty || size > maxFileBytes}
            onClick={() => load(item.id,'save')}>{t('Save file','ファイルを保存')}</button>}
          {dirty && <button disabled={locked} onClick={() => setDraft(item.content)}>{t('Discard edits','編集を取り消す')}</button>}
          {item.state === 'DRAFT' && <button disabled={locked || dirty} onClick={() => load(item.id,'propose')}>{t('Propose','提案')}</button>}
          {item.state === 'PROPOSED' && <>
            <button className="gcp-storage-primary" disabled={locked} onClick={() => load(item.id,'approve')}>{t('Approve','承認')}</button>
            <button disabled={locked} onClick={() => load(item.id,'reject')}>{t('Reject','却下')}</button>
          </>}
          <button disabled={locked || dirty} onClick={() => show({page:'delete', item})}>{t('Delete blueprint','ブループリントを削除')}</button>
        </div>
        <h3>{t('Approved revisions','承認済みリビジョン')}</h3>
        {view.history.length ? <div className="gcp-storage-row-actions">
          {view.history.map(row => <button className="gcp-storage-link" key={row.id} disabled={locked || dirty}
            onClick={() => load(item.id, undefined, row.id)}>{revision(row.id)}</button>)}
        </div> : <p>{t('No approved revisions yet.', '承認済みのリビジョンはありません。')}</p>}
      </>}
    </div>}
  </section>;
}
