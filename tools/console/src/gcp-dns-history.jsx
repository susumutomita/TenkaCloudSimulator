import React, {useEffect, useId, useRef, useState} from 'react';
import {useLocale} from './i18n.jsx';
import {readDNSHistory, DNSHistoryError} from './gcp-dns-history.mjs';

export default function GCPDNSHistory({request, project, zone}) {
  const {t} = useLocale(), id = useId();
  const [open, setOpen] = useState(false);
  return <>
    <button type="button" aria-expanded={open} aria-controls={id} onClick={() => setOpen(value => !value)}>
      {open ? t('Hide change history', '変更履歴を閉じる') : t('Show change history', '変更履歴を表示')}
    </button>
    <section id={id} hidden={!open} aria-labelledby={id + '-title'}>
      {open && <History key={JSON.stringify([project, zone.id, zone.dnsName])}
        request={request} project={project} zone={zone} titleID={id + '-title'}/>}
    </section>
  </>;
}

function History({request, project, zone, titleID}) {
  const {t} = useLocale();
  const [state, setState] = useState({status: 'loading'});
  const active = useRef(null);
  const seen = useRef(new Set());

  async function load(cursor = '') {
    if (active.current) return;
    const read = new AbortController();
    active.current = read;
    if (!cursor) seen.current.clear();
    setState({status: 'loading'});
    try {
      const {changes, next} = await readDNSHistory(request, project, zone, cursor, read.signal);
      if (active.current !== read || read.signal.aborted) return;
      if (next && seen.current.has(next)) throw new DNSHistoryError('page');
      if (next) seen.current.add(next);
      setState({status: 'ready', changes, next});
    } catch (cause) {
      if (active.current === read && !read.signal.aborted) {
        setState({status: cause instanceof DNSHistoryError && cause.code === 'denied' ? 'denied' : 'error'});
      }
    } finally {
      if (active.current === read) active.current = null;
    }
  }
  useEffect(() => {
    void load();
    return () => { active.current?.abort(); active.current = null; };
  }, [request]); // Project and immutable zone identity are keyed by the parent.

  const busy = state.status === 'loading';
  return <>
    <div className="gcp-storage-toolbar">
      <h3 id={titleID}>{t('Change history', '変更履歴')}</h3>
      <button type="button" disabled={busy} onClick={() => load()}>{t('Refresh history', '履歴を更新')}</button>
    </div>
    <p>{t('Saved changes only. This simulator does not serve or propagate DNS.',
      '保存済みの変更です。このシミュレーターは DNS の応答や伝播を行いません。')}</p>
    {busy && <p role="status">{t('Loading change history', '変更履歴を読み込み中')}</p>}
    {state.status === 'denied' && <p role="alert" className="gcp-storage-error">
      {t('This exercise identity cannot read the zone’s change history.', 'この演習 ID にはゾーンの変更履歴を読む権限がありません。')}
    </p>}
    {state.status === 'error' && <p role="alert" className="gcp-storage-error">
      {t('Could not read change history. Refresh history to try again.', '変更履歴を取得できませんでした。履歴を更新して再試行してください。')}
    </p>}
    {state.status === 'ready' && (state.changes.length ? <div className="gcp-storage-table-scroll" role="region" aria-labelledby={titleID} tabIndex={0}>
      <table>
        <thead><tr><th scope="col">{t('Change ID', '変更 ID')}</th><th scope="col">{t('Started (UTC)', '開始時刻（UTC）')}</th>
          <th scope="col">{t('Added', '追加')}</th><th scope="col">{t('Removed', '削除')}</th></tr></thead>
        <tbody>{state.changes.map(change => <tr key={change.id}>
          <th scope="row">{change.id}</th><td><time dateTime={change.startTime}>{change.startTime}</time></td>
          <td><Records records={change.additions}/></td><td><Records records={change.deletions}/></td>
        </tr>)}</tbody>
      </table>
    </div> : <p role="status">{t('No changes recorded.', '変更の記録はありません。')}</p>)}
    <button type="button" disabled={state.status !== 'ready' || !state.next} onClick={() => load(state.next)}>
      {t('Next history page', '履歴の次のページ')}
    </button>
  </>;
}

function Records({records}) {
  const {t} = useLocale();
  return records.length ? <details>
    <summary>{t(`${records.length} record sets`, `${records.length} 件のレコードセット`)}</summary>
    <ul>{records.map(record => <li key={record.name + '/' + record.type}>
      <strong>{record.name}</strong> {record.type} · TTL {record.ttl}<br/>{record.rrdatas.join(', ')}
    </li>)}</ul>
  </details> : '—';
}
