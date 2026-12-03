import React, {useContext, useEffect, useMemo, useRef, useState} from 'react';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {useLocale} from './i18n.jsx';
import {errorReportingClient} from './gcp-error-reporting.mjs';
import './gcp-error-reporting.css';

export default function ErrorReportingView({request, scope}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const api = useMemo(() => errorReportingClient(request, scope), [request, scope]);
  const [id, setID] = useState(''), [period, setPeriod] = useState('PERIOD_1_DAY');
  const [history, setHistory] = useState(['']), [version, refresh] = useState(0);
  const [view, setView] = useState(null), [error, setError] = useState('');
  const [status, setStatus] = useState('OPEN'), [saving, setSaving] = useState(false);
  const write = useRef(null);
  function select(value) {
    write.current?.abort();
    setSaving(false); setID(value); setHistory(['']); setView(null); setError('');
  }
  useEffect(() => {
    shell.setProject(scope.project);
    return shell.registerNavigation(() => select(''));
  }, [shell, scope.project]);
  useEffect(() => () => write.current?.abort(), []);
  useEffect(() => {
    const ctl = new AbortController();
    const token = history[history.length - 1];
    setView(null); setError('');
    const get = id ? Promise.all([api.get(id, ctl.signal), api.events(id, period, token, ctl.signal)]) :
      Promise.all([null, api.groups(period, token, ctl.signal)]);
    get.then(([group, page]) => {
      if (ctl.signal.aborted) return;
      setView({group, ...page}); setStatus(group?.resolutionStatus || 'OPEN');
    }).catch(err => { if (!ctl.signal.aborted) setError(err.message); });
    return () => ctl.abort();
  }, [api, id, history, period, version]);
  async function save(event) {
    event.preventDefault();
    if (!view?.group || saving) return;
    const ctl = new AbortController(); write.current = ctl; setSaving(true); setError('');
    try {
      await api.update(view.group, status, ctl.signal);
      if (!ctl.signal.aborted) { setHistory(['']); refresh(v => v + 1); }
    } catch (err) { if (!ctl.signal.aborted) setError(err.message); }
    finally { if (!ctl.signal.aborted) setSaving(false); }
  }
  const timeLabel = t('Time range', '期間');
  return <section className="gcp-error-reporting" aria-label="Error Reporting">
    {id && <button type="button" disabled={saving} onClick={() => select('')}>{t('Back to error groups', 'エラーグループに戻る')}</button>}
    <h1>{id ? t('Error group details', 'エラーグループの詳細') : t('Error groups', 'エラーグループ')}</h1>
    <div className="gcp-error-tools">
      <label>{timeLabel} <select disabled={saving} value={period} onChange={e => {setHistory(['']); setPeriod(e.target.value);}}>
        <option value="PERIOD_1_HOUR">{t('Last hour', '過去 1 時間')}</option>
        <option value="PERIOD_1_DAY">{t('Last 24 hours', '過去 24 時間')}</option>
        <option value="PERIOD_1_WEEK">{t('Last 7 days', '過去 7 日間')}</option>
        <option value="PERIOD_30_DAYS">{t('Last 30 days', '過去 30 日間')}</option>
      </select></label>
      <button type="button" disabled={saving} onClick={() => {setHistory(['']); refresh(v => v + 1);}}>{t('Refresh', '再読み込み')}</button>
      <a href={scope.reference}>{t('API reference', 'API リファレンス')}</a>
    </div>
    {error && <p role="alert">{error}</p>}
    {!view && !error && <p role="status">{t('Loading…', '読み込み中…')}</p>}
    {view?.group && <form onSubmit={save}>
      <p>{view.group.name}</p>
      <label>{t('Resolution status', '解決ステータス')} <select value={status} disabled={saving} onChange={e => setStatus(e.target.value)}>
        {['OPEN','ACKNOWLEDGED','RESOLVED','MUTED'].map(s => <option key={s}>{s}</option>)}
      </select></label>{' '}
      <button disabled={saving || view.group.resolutionStatus === status}>{t('Save status', 'ステータスを保存')}</button>
    </form>}
    {view && <div aria-busy={saving}>
      <h2>{id ? t('Error events', 'エラーイベント') : t('Groups in this time range', '期間内のグループ')}</h2>
      {view.items.length === 0 && <p>{t('No errors in this time range.', 'この期間のエラーはありません。')}</p>}
      <ul>{view.items.map((item, index) => id ?
        <li key={index}><strong>{item.message}</strong><p>{item.eventTime} · {item.serviceContext.service} · {item.context.reportLocation.functionName}</p></li> :
        <li key={item.group.groupId}><button type="button" onClick={() => select(item.group.groupId)}>{item.representative.message}</button>
          <p>{t('Occurrences', '発生件数')} {item.count} · {item.group.resolutionStatus} · {item.lastSeenTime}</p></li>)}</ul>
      {(history.length > 1 || view.next) && <nav aria-label={t('Results pages', '結果のページ')}>
        <button type="button" disabled={saving || history.length === 1} onClick={() => setHistory(list => list.slice(0,-1))}>{t('Previous', '前へ')}</button>{' '}
        <button type="button" disabled={saving || !view.next} onClick={() => setHistory(list => [...list, view.next])}>{t('Next', '次へ')}</button>
      </nav>}
    </div>}
  </section>;
}
