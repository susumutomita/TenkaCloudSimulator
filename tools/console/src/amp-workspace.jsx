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
import {SERVICE, alertRows, collectPages, decodeDefinition, encodeDefinition, errorText, parseBody, queryPath, queryRows, workspacesPath} from './amp-workspace.mjs';

// Alert manager definitions, instant queries and evaluated alerts of one
// workspace. Workspaces and rule groups namespaces stay in the catalog view.
export default function ManagedPrometheus({region, request, onPending}) {
  const {t} = useLocale();
  const [workspaces, setWorkspaces] = useState([]);
  const [workspace, setWorkspace] = useState('');
  const [definition, setDefinition] = useState(null);
  const [draft, setDraft] = useState('');
  const [query, setQuery] = useState('up');
  const [rows, setRows] = useState([]);
  const [alerts, setAlerts] = useState([]);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => { if (active.current) { active.current.abort(); active.current = null; onPending?.(false); } }, []);

  async function call(path, init = {}, controller) {
    const response = await request(path, {...init, signal: controller.signal,
      headers: {...(init.headers || {}), 'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region}});
    const body = parseBody(await response.text());
    return {status: response.status, ok: response.ok, body};
  }

  async function run(task) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending?.(true); setFeedback(null);
    try {
      await task(controller);
    } catch (error) {
      if (active.current === controller && error.name !== 'AbortError') setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) { active.current = null; setBusy(false); onPending?.(false); }
    }
  }

  const loadWorkspaces = () => run(async controller => {
    const items = await collectPages(async token => {
      const r = await call(workspacesPath(token), {method: 'GET'}, controller);
      if (!r.ok) throw Error(errorText(r.status, r.body));
      return r.body;
    });
    setWorkspaces(items);
    if (!items.some(w => w.workspaceId === workspace)) { setWorkspace(''); setDefinition(null); setRows([]); setAlerts([]); }
  });

  useEffect(() => { loadWorkspaces(); }, [region]);

  async function readDefinition(id, controller) {
    const r = await call('/workspaces/' + encodeURIComponent(id) + '/alertmanager/definition', {method: 'GET'}, controller);
    if (r.status === 404) { setDefinition(null); setDraft(''); return; }
    if (!r.ok) throw Error(errorText(r.status, r.body));
    const text = decodeDefinition(r.body.alertManagerDefinition.data);
    setDefinition({text, modifiedAt: r.body.alertManagerDefinition.modifiedAt});
    setDraft(text);
  }

  const choose = id => { setWorkspace(id); setRows([]); setAlerts([]); if (id) run(controller => readDefinition(id, controller)); };

  const saveDefinition = () => run(async controller => {
    const r = await call('/workspaces/' + encodeURIComponent(workspace) + '/alertmanager/definition',
      {method: definition ? 'PUT' : 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({data: encodeDefinition(draft)})}, controller);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    await readDefinition(workspace, controller);
    setFeedback({type: 'success', message: t('Alert manager definition saved', 'アラートマネージャー定義を保存しました')});
  });

  const deleteDefinition = () => run(async controller => {
    const r = await call('/workspaces/' + encodeURIComponent(workspace) + '/alertmanager/definition', {method: 'DELETE'}, controller);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    setDefinition(null); setDraft('');
    setFeedback({type: 'success', message: t('Alert manager definition deleted', 'アラートマネージャー定義を削除しました')});
  });

  const runQuery = () => run(async controller => {
    const r = await call(queryPath(workspace, query), {method: 'GET'}, controller);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    setRows(queryRows(r.body));
  });

  const loadAlerts = () => run(async controller => {
    const r = await call('/workspaces/' + encodeURIComponent(workspace) + '/api/v1/alerts', {method: 'GET'}, controller);
    if (!r.ok) throw Error(errorText(r.status, r.body));
    setAlerts(alertRows(r.body));
  });

  const options = workspaces.map(w => ({value: w.workspaceId, label: (w.alias ? w.alias + ' ' : '') + '(' + w.workspaceId + ')'}));
  const selected = options.find(o => o.value === workspace) || null;
  return <Container header={<Header variant="h2" description={t('Alert manager definition, instant queries and alerts evaluated on read. No notification is sent.', 'アラートマネージャー定義、インスタントクエリ、読み取り時に評価したアラート。通知は送信しません。')}
    actions={<Button disabled={busy} onClick={loadWorkspaces}>{t('Refresh workspaces', 'ワークスペースを更新')}</Button>}>{t('Prometheus workspace', 'Prometheus ワークスペース')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Workspace', 'ワークスペース')}>
        <Select selectedOption={selected} disabled={busy || !options.length} options={options}
          placeholder={options.length ? t('Choose a workspace', 'ワークスペースを選択') : t('No workspaces in this Region', 'このリージョンにワークスペースはありません')}
          onChange={({detail}) => choose(detail.selectedOption.value)}/>
      </FormField>
      {workspace && <>
        <FormField label={t('Alert manager definition (YAML)', 'アラートマネージャー定義 (YAML)')}
          description={definition ? t('Last modified ', '最終更新 ') + new Date(Number(definition.modifiedAt) * 1000).toISOString() : t('This workspace has no definition.', 'このワークスペースには定義がありません。')}>
          <Textarea value={draft} rows={8} disabled={busy} onChange={({detail}) => setDraft(detail.value)}/>
        </FormField>
        <SpaceBetween direction="horizontal" size="s">
          <Button variant="primary" disabled={busy || !draft.trim()} onClick={saveDefinition}>{definition ? t('Update definition', '定義を更新') : t('Create definition', '定義を作成')}</Button>
          <Button disabled={busy || !definition} onClick={deleteDefinition}>{t('Delete definition', '定義を削除')}</Button>
        </SpaceBetween>
        <FormField label={t('Instant query (PromQL subset)', 'インスタントクエリ (PromQL のサブセット)')}
          secondaryControl={<Button disabled={busy || !query.trim()} onClick={runQuery}>{t('Run query', 'クエリを実行')}</Button>}>
          <Input value={query} disabled={busy} onChange={({detail}) => setQuery(detail.value)}/>
        </FormField>
        <Table items={rows} trackBy="key" variant="embedded" empty={<Box>{t('No samples', 'サンプルはありません')}</Box>}
          header={<Header variant="h3" counter={'(' + rows.length + ')'}>{t('Query result', 'クエリ結果')}</Header>}
          columnDefinitions={[{id: 'series', header: t('Series', '系列'), cell: r => r.series, minWidth: 240},
            {id: 'value', header: t('Value', '値'), cell: r => r.value, minWidth: 100}]}/>
        <Table items={alerts} trackBy="key" variant="embedded" empty={<Box>{t('No active alerts', 'アクティブなアラートはありません')}</Box>}
          header={<Header variant="h3" counter={'(' + alerts.length + ')'} actions={<Button disabled={busy} onClick={loadAlerts}>{t('Load alerts', 'アラートを読み込む')}</Button>}>{t('Alerts', 'アラート')}</Header>}
          columnDefinitions={[{id: 'name', header: t('Alert', 'アラート'), cell: r => r.name, minWidth: 140},
            {id: 'labels', header: t('Labels', 'ラベル'), cell: r => r.labels, minWidth: 200},
            {id: 'state', header: t('State', '状態'), cell: r => r.state, minWidth: 100},
            {id: 'activeAt', header: t('Active since', '開始時刻'), cell: r => r.activeAt, minWidth: 200},
            {id: 'value', header: t('Value', '値'), cell: r => r.value, minWidth: 100}]}/>
      </>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
