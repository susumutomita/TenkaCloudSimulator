import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {SERVICE, alertsResult, canDelete, canSave, describeResult, failureAnswer, listWorkspaces, regionSession, encodeDefinition, errorText, parseBody, queryPath, queryResult, selectWorkspace} from './amp-workspace.mjs';

// Alert manager definition, instant queries and evaluated alerts of one
// workspace. Workspaces and rule groups namespaces stay in the catalog view.
export default function ManagedPrometheus({region, request, onPending}) {
  const {t} = useLocale();
  const [workspaces, setWorkspaces] = useState([]);
  const [listError, setListError] = useState(null);
  const [view, setView] = useState(selectWorkspace(''));
  const [query, setQuery] = useState('up');
  const [notice, setNotice] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => { if (active.current) { active.current.abort(); active.current = null; onPending?.(false); } }, []);

  async function call(path, init, controller) {
    let response;
    try {
      response = await request(path, {...init, signal: controller.signal,
        headers: {...(init.headers || {}), 'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region}});
    } catch (error) {
      return failureAnswer(error);
    }
    return {status: response.status, ok: response.ok, body: parseBody(await response.text())};
  }

  // run serializes requests; a failure is reported by the section that ran it.
  async function run(task, onError) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setNotice(null);
    try {
      await task(controller);
    } catch (error) {
      if (active.current === controller && error.name !== 'AbortError') onError(error.message);
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); }
    }
  }

  const describe = (id, controller) => call('/workspaces/' + encodeURIComponent(id) + '/alertmanager/definition', {method: 'GET'}, controller)
    .then(r => setView(state => describeResult(state, id, r.status, r.body)));

  // A Region change aborts whatever is in flight and starts a fresh list;
  // only the latest list may update the panel.
  const regions = useRef(null);
  if (!regions.current) regions.current = regionSession();
  const [listing, setListing] = useState(false);
  async function loadWorkspaces(reset) {
    if (active.current) { active.current.abort(); active.current = null; setBusy(false); onPending?.(false); }
    const session = regions.current.begin(region);
    if (reset) { setWorkspaces([]); setListError(null); setView(selectWorkspace('')); }
    setListing(true);
    try {
      const items = await listWorkspaces(request, region, session.controller.signal);
      if (!regions.current.isCurrent(session)) return;
      setListError(null);
      setWorkspaces(items);
      setView(state => items.some(w => w.workspaceId === state.workspace) ? state : selectWorkspace(''));
    } catch (error) {
      if (!regions.current.isCurrent(session)) return;
      setListError(error.message); setWorkspaces([]); setView(selectWorkspace(''));
    } finally {
      if (regions.current.isCurrent(session)) setListing(false);
    }
  }

  useEffect(() => { loadWorkspaces(true); }, [region]);
  useEffect(() => () => regions.current.end(), []);

  const choose = id => {
    setView(selectWorkspace(id));
    if (id) run(controller => describe(id, controller), message => setView(state => describeResult(state, id, 0, {message})));
  };

  const id = view.workspace;
  const saveDefinition = () => run(async controller => {
    const r = await call('/workspaces/' + encodeURIComponent(id) + '/alertmanager/definition',
      {method: view.definitionStatus === 'loaded' ? 'PUT' : 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({data: encodeDefinition(view.draft)})}, controller);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    await describe(id, controller);
    setNotice({type: 'success', message: t('Alert manager definition saved', 'アラートマネージャー定義を保存しました')});
  }, message => setNotice({type: 'error', message}));

  const deleteDefinition = () => run(async controller => {
    const r = await call('/workspaces/' + encodeURIComponent(id) + '/alertmanager/definition', {method: 'DELETE'}, controller);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    setView(state => describeResult(state, id, 404, {}));
    setNotice({type: 'success', message: t('Alert manager definition deleted', 'アラートマネージャー定義を削除しました')});
  }, message => setNotice({type: 'error', message}));

  const runQuery = () => run(async controller => {
    const r = await call(queryPath(id, query), {method: 'GET'}, controller);
    setView(state => queryResult(state, id, r.status, r.body));
  }, message => setView(state => queryResult(state, id, 0, {message})));

  const loadAlerts = () => run(async controller => {
    const r = await call('/workspaces/' + encodeURIComponent(id) + '/api/v1/alerts', {method: 'GET'}, controller);
    setView(state => alertsResult(state, id, r.status, r.body));
  }, message => setView(state => alertsResult(state, id, 0, {message})));

  const options = workspaces.map(w => ({value: w.workspaceId, label: (w.alias ? w.alias + ' ' : '') + '(' + w.workspaceId + ')'}));
  const selected = options.find(o => o.value === id) || null;
  const definitionHelp = {
    loading: t('Loading the definition', '定義を読み込み中'),
    absent: t('This workspace has no definition.', 'このワークスペースには定義がありません。'),
    error: t('The definition could not be read; it cannot be saved or deleted here.', '定義を読み取れないため、ここでは保存も削除もできません。'),
  }[view.definitionStatus];
  return <Container header={<Header variant="h2" description={t('Alert manager definition, instant queries and alerts evaluated on read. No notification is sent.', 'アラートマネージャー定義、インスタントクエリ、読み取り時に評価したアラート。通知は送信しません。')}
    actions={<Button disabled={busy || listing} onClick={() => loadWorkspaces(false)}>{t('Refresh workspaces', 'ワークスペースを更新')}</Button>}>{t('Prometheus workspace', 'Prometheus ワークスペース')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Workspace', 'ワークスペース')} errorText={listError}>
        <Select selectedOption={selected} disabled={busy || listing || !options.length} options={options}
          placeholder={options.length ? t('Choose a workspace', 'ワークスペースを選択') : t('No workspaces in this Region', 'このリージョンにワークスペースはありません')}
          onChange={({detail}) => choose(detail.selectedOption.value)}/>
      </FormField>
      {id && <>
        <FormField label={t('Alert manager definition (YAML)', 'アラートマネージャー定義 (YAML)')} errorText={view.definitionError}
          description={view.definition ? t('Last modified ', '最終更新 ') + new Date(Number(view.definition.modifiedAt) * 1000).toISOString() : definitionHelp}>
          <Textarea value={view.draft} rows={8} disabled={busy || view.definitionStatus === 'error' || view.definitionStatus === 'loading'}
            onChange={({detail}) => setView(state => ({...state, draft: detail.value}))}/>
        </FormField>
        <SpaceBetween direction="horizontal" size="s">
          <Button variant="primary" disabled={busy || !canSave(view)} onClick={saveDefinition}>{view.definitionStatus === 'loaded' ? t('Update definition', '定義を更新') : t('Create definition', '定義を作成')}</Button>
          <Button disabled={busy || !canDelete(view)} onClick={deleteDefinition}>{t('Delete definition', '定義を削除')}</Button>
        </SpaceBetween>
        {notice && <Alert type={notice.type}>{notice.message}</Alert>}
        <FormField label={t('Instant query (PromQL subset)', 'インスタントクエリ (PromQL のサブセット)')} errorText={view.queryError}
          secondaryControl={<Button disabled={busy || !query.trim()} onClick={runQuery}>{t('Run query', 'クエリを実行')}</Button>}>
          <Input value={query} disabled={busy} onChange={({detail}) => setQuery(detail.value)}/>
        </FormField>
        <Table items={view.rows} trackBy="key" variant="embedded" empty={<Box>{t('No samples', 'サンプルはありません')}</Box>}
          header={<Header variant="h3" counter={'(' + view.rows.length + ')'}>{t('Query result', 'クエリ結果')}</Header>}
          columnDefinitions={[{id: 'series', header: t('Series', '系列'), cell: r => r.series, minWidth: 240},
            {id: 'value', header: t('Value', '値'), cell: r => r.value, minWidth: 100}]}/>
        {view.alertsError && <Alert type="error">{view.alertsError}</Alert>}
        <Table items={view.alerts} trackBy="key" variant="embedded" empty={<Box>{t('No active alerts', 'アクティブなアラートはありません')}</Box>}
          header={<Header variant="h3" counter={'(' + view.alerts.length + ')'} actions={<Button disabled={busy} onClick={loadAlerts}>{t('Load alerts', 'アラートを読み込む')}</Button>}>{t('Alerts', 'アラート')}</Header>}
          columnDefinitions={[{id: 'name', header: t('Alert', 'アラート'), cell: r => r.name, minWidth: 140},
            {id: 'labels', header: t('Labels', 'ラベル'), cell: r => r.labels, minWidth: 200},
            {id: 'state', header: t('State', '状態'), cell: r => r.state, minWidth: 100},
            {id: 'activeAt', header: t('Active since', '開始時刻'), cell: r => r.activeAt, minWidth: 200},
            {id: 'value', header: t('Value', '値'), cell: r => r.value, minWidth: 100}]}/>
      </>}
    </SpaceBetween>
  </Container>;
}
