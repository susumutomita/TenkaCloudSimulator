import React, {useContext, useEffect, useId, useRef, useState} from 'react';
import {useLocale} from './i18n.jsx';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {changeLink, readBuckets} from './gcp-firebase-storage.mjs';

export default function FirebaseStorageView({scope, request}) {
  const {t} = useLocale();
  const id = useId();
  const shell = useContext(GCPConsoleContext);
  const [buckets, setBuckets] = useState(null); // null: not known, before or after a failed read
  const [choice, setChoice] = useState('');
  const [removing, setRemoving] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState(null);
  const active = useRef(null);
  const linked = (buckets || []).filter(bucket => bucket.linked);
  const available = (buckets || []).filter(bucket => !bucket.linked);

  // Every action ends with a read, so the page shows only what is stored.
  async function perform(change) {
    if (active.current) return;
    const controller = active.current = new AbortController();
    setBusy(true); setError(''); setNotice(null); setRemoving('');
    let reading = !change;
    try {
      if (change) await changeLink(request, scope, change.name, change.linked, controller.signal);
      reading = true;
      const rows = await readBuckets(request, scope, controller.signal);
      if (active.current !== controller) return;
      setBuckets(rows); setNotice(change || null);
      setChoice(rows.find(bucket => !bucket.linked)?.name || '');
    } catch (failure) {
      if (active.current !== controller) return;
      setError(failure.message);
      if (reading) setBuckets(null);
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); }
    }
  }
  useEffect(() => { shell?.setProject(scope.project); }, [shell, scope.project]);
  useEffect(() => {
    perform();
    return () => { active.current?.abort(); active.current = null; };
  }, [request, scope.project]);

  return <section className="gcp-storage" aria-labelledby={id + '-title'} aria-busy={busy}>
    <header className="gcp-storage-title"><h1 id={id + '-title'}>Cloud Storage for Firebase</h1>
      <a className="gcp-storage-link" href={scope.reference}>{t('API reference', 'API リファレンス')}</a></header>
    <p className="gcp-storage-limits">{t('Links Cloud Storage buckets of this project to its Firebase project. No Security Rules are evaluated and the Firebase client SDKs cannot reach the objects here.', 'このプロジェクトの Cloud Storage バケットを Firebase プロジェクトにリンクします。Security Rules は評価せず、Firebase のクライアント SDK からオブジェクトを読み書きすることはできません。')}</p>
    {error && <p className="gcp-storage-error" role="alert">{error}</p>}
    {notice && <p className="gcp-storage-notice" role="status">{notice.linked ? t(`Bucket ${notice.name} linked.`, `バケット ${notice.name} をリンクしました。`) : t(`Bucket ${notice.name} unlinked. The bucket and its objects are unchanged.`, `バケット ${notice.name} のリンクを解除しました。バケットとオブジェクトは変わりません。`)}</p>}
    <h2 id={id + '-link'}>{t('Link an existing bucket', '既存のバケットをリンク')}</h2>
    <form className="gcp-storage-toolbar" aria-labelledby={id + '-link'} onSubmit={event => { event.preventDefault(); perform({name: choice, linked: true}); }}>
      <label htmlFor={id + '-bucket'}>{t('Cloud Storage bucket', 'Cloud Storage バケット')}</label>
      <select id={id + '-bucket'} value={choice} disabled={busy || available.length === 0} onChange={event => setChoice(event.target.value)}>
        {available.map(bucket => <option key={bucket.name}>{bucket.name}</option>)}</select>
      <button type="submit" className="gcp-storage-primary" disabled={busy || !choice}>{t('Link bucket', 'バケットをリンク')}</button>
      <button type="button" disabled={busy} onClick={() => perform()}>{t('Refresh', '更新')}</button>
    </form>
    {!busy && buckets && available.length === 0 && <p>{t('This project has no other Cloud Storage bucket. Create one in Cloud Storage first.', 'リンクできる Cloud Storage バケットがほかにありません。先に Cloud Storage で作成してください。')}</p>}
    <div className="gcp-storage-table-scroll" role="region" aria-label={t('Linked buckets', 'リンク済みのバケット')} tabIndex={0}>
      <table><caption>{t('Linked buckets', 'リンク済みのバケット')}</caption>
        <thead><tr><th scope="col">{t('Name', '名前')}</th><th scope="col">{t('Location', 'ロケーション')}</th><th scope="col">{t('Actions', '操作')}</th></tr></thead>
        <tbody>{linked.map(({name, location}) => <tr key={name}><th scope="row">{name}</th><td>{location}</td>
          <td><div className="gcp-storage-row-actions">{removing === name
            ? <><button type="button" className="gcp-storage-danger" disabled={busy} onClick={() => perform({name, linked: false})}>{t('Confirm unlink ', 'リンクの解除を確定: ') + name}</button>
              <button type="button" disabled={busy} onClick={() => setRemoving('')}>{t('Cancel', 'キャンセル')}</button></>
            : <button type="button" disabled={busy} aria-label={t('Unlink ', 'リンクを解除: ') + name} onClick={() => setRemoving(name)}>{t('Unlink', 'リンクを解除')}</button>}</div></td></tr>)}</tbody></table>
    </div>
    {!busy && buckets && linked.length === 0 && <p>{t('No bucket is linked.', 'リンク済みのバケットはありません。')}</p>}
  </section>;
}
