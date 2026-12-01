import React, {useEffect, useId, useRef, useState} from 'react';
import {useLocale} from './i18n.jsx';
import {eligibleSplitVersions, readServiceSplit, shardMethods, splitDraft, splitMatches, splitPlan, writeServiceSplit} from './gcp-appengine-traffic-split.mjs';

export default function AppEngineTrafficSplit({request, scope, onClose}) {
  const {t} = useLocale(), ids = useId();
  const [state, setState] = useState({kind: 'loading'});
  const [draft, setDraft] = useState(null);
  const flight = useRef(null), heading = useRef(null);
  const plan = splitPlan(draft, scope);
  const changed = !!plan && !!state.saved && !splitMatches(plan, state.saved);

  function run(work) {
    if (flight.current) return;
    const controller = new AbortController();
    flight.current = controller;
    const {signal} = controller;
    const update = next => { if (flight.current === controller && !signal.aborted) setState(next); };
    void work(signal, update).finally(() => { if (flight.current === controller) flight.current = null; });
  }

  function load() {
    run(async (signal, update) => {
      update({kind: 'loading'});
      setDraft(null);
      try {
        const saved = await readServiceSplit(request, scope, signal);
        if (signal.aborted) return;
        setDraft(splitDraft(saved, scope));
        update({kind: 'editing', saved});
      } catch { update({kind: 'load-error'}); }
    });
  }

  useEffect(() => {
    heading.current?.focus();
    load();
    return () => { flight.current?.abort(); flight.current = null; };
  }, [request, scope]);

  async function verify(target, accepted, signal, update) {
    update({kind: 'checking', target, accepted});
    try {
      const saved = await readServiceSplit(request, scope, signal);
      if (splitMatches(saved, target)) {
        update({kind: accepted ? 'verified' : 'observed', saved});
        return;
      }
    } catch { /* Absence of verification never repeats the write. */ }
    update({kind: 'unconfirmed', target, accepted});
  }

  function apply(event) {
    event.preventDefault();
    if (state.kind !== 'editing' || !changed) return;
    run(async (signal, update) => {
      update({kind: 'preflight'});
      try {
        const current = await readServiceSplit(request, scope, signal);
        if (!splitMatches(state.saved, current)) { update({kind: 'stale'}); return; }
        if (!await eligibleSplitVersions(request, scope, plan, signal)) { update({kind: 'version-changed'}); return; }
      } catch { update({kind: 'load-error'}); return; }
      if (signal.aborted) return;
      update({kind: 'saving'});
      let accepted = false;
      try { await writeServiceSplit(request, scope, plan, signal); accepted = true; }
      catch { /* The result might have been lost after a write. Read only. */ }
      if (!signal.aborted) await verify(plan, accepted, signal, update);
    });
  }

  const messages = {
    loading: [t('Reading saved allocations…', '保存済みの割り当てを読み込み中…')],
    preflight: [t('Checking for a changed saved split…', '保存済みの分割に変更がないか確認中…')],
    saving: [t('Sending the local configuration change…', 'ローカル構成の変更を送信中…')],
    checking: [state.accepted ? t('Change accepted. Checking the saved split…', '変更を受け付けました。保存内容を確認中…')
      : t('The write could not be confirmed. Checking the saved split…', '書き込みを確認できなかったため、保存内容を確認中…')],
    verified: [t('Saved traffic split verified.', '保存されたトラフィック分割を確認しました。')],
    observed: [t('The saved split matches the request, but the write acknowledgement could not be confirmed.',
      '保存内容は要求と一致しましたが、書き込みの受理は確認できませんでした。')],
    'load-error': [t('The saved split is unavailable. Check your access or refresh the service and try again.',
      '保存済みの分割を取得できません。権限を確認するか、サービスを更新して再試行してください。'), true],
    stale: [t('The saved split changed before submission. Nothing was sent. Reload before editing again.',
      '送信前に保存済みの分割が変更されました。変更は送信していません。再編集する前に読み込み直してください。'), true],
    'version-changed': [t('A selected version is no longer serving. Nothing was sent. Refresh the versions list before editing again.',
      '選択したバージョンが提供状態ではなくなりました。変更は送信していません。バージョン一覧を更新してから再編集してください。'), true],
    unconfirmed: [state.accepted ? t('Change accepted, but the requested split could not be verified in the current saved state.',
      '変更を受け付けましたが、現在の保存内容が要求と一致することを確認できませんでした。')
      : t('The write was not confirmed, and the current saved split could not be verified. Checking again does not send another change.',
        '書き込みの受理も現在の保存内容も確認できませんでした。再確認しても変更は再送しません。'), true],
  };
  const [message, alert] = messages[state.kind] || [];
  return <section aria-labelledby={ids + 'title'}>
    <h2 id={ids + 'title'} ref={heading} tabIndex={-1}>{t('Split traffic', 'トラフィックを分割')}: {scope.service}</h2>
    <p className="gcp-storage-limits">{t('Changes configure the local service immediately. This does not check which version serves a request.',
      '変更はローカルサービスの構成に即時反映されます。実際に応答したバージョンを確認する機能ではありません。')}</p>
    {message && <p role={alert ? 'alert' : 'status'} className={alert ? 'gcp-storage-error' : 'gcp-storage-notice'}>{message}</p>}
    {(state.kind === 'verified' || state.kind === 'observed') && <dl className="gcp-storage-metadata">
      <dt>{t('Saved method', '保存済みの分割方法')}</dt><dd>{state.saved.shardBy}</dd>
      {scope.versions.map(([id]) => <React.Fragment key={id}>
        <dt>{id}</dt><dd>{(state.saved.shares.get(id) ?? 0) / 10}%</dd>
      </React.Fragment>)}
    </dl>}
    {state.kind === 'editing' && draft && <form className="gcp-storage-form" onSubmit={apply}>
      <label htmlFor={ids + 'method'}>{t('Split method', '分割方法')}</label>
      <select id={ids + 'method'} value={draft.shardBy}
        onChange={e => setDraft(current => ({...current, shardBy: e.target.value}))}>
        {shardMethods.map(method => <option key={method} value={method}>{method}</option>)}
      </select>
      <p id={ids + 'help'}>{t('Enter percentages totaling 100%. IP uses whole percentages; COOKIE and RANDOM accept one decimal. Use 0% for stopped or excluded versions.',
        '合計を 100% にしてください。IP は整数、COOKIE と RANDOM は小数第1位まで指定できます。停止中または対象外のバージョンは 0% にします。')}</p>
      {scope.versions.map(([id, serving]) => {
        const inputId = ids + 'allocation-' + id;
        return <React.Fragment key={id}>
          <label htmlFor={inputId}>{id} (%) {serving ? '' : t('(stopped)', '（停止中）')}</label>
          <input id={inputId} value={draft.percents[id]} inputMode="decimal" maxLength={5} aria-describedby={ids + 'help'}
            onChange={e => setDraft(current => ({...current, percents: {...current.percents, [id]: e.target.value}}))}/>
        </React.Fragment>;
      })}
      <div className="gcp-storage-actions">
        <button type="submit" className="gcp-storage-primary" disabled={!changed}>{t('Save split', '分割を保存')}</button>
      </div>
    </form>}
    <div className="gcp-storage-actions">
      {(state.kind === 'load-error' || state.kind === 'stale') && <button type="button" onClick={load}>{t('Reload saved split', '保存済みの分割を再読み込み')}</button>}
      {state.kind === 'unconfirmed' && <button type="button" onClick={() => run((signal, update) => verify(state.target, state.accepted, signal, update))}>{t('Check saved split', '保存された分割を再確認')}</button>}
      <button type="button" onClick={onClose}>{t('Back to versions', 'バージョンに戻る')}</button>
    </div>
  </section>;
}
