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
import {groupRows, listAll, matchRequest, parseAttributes, readBody, validMatch} from './entity-resolution.mjs';

const headers = region => ({'X-Simulator-Service': 'entityresolution', 'X-Simulator-Region': region});

export default function EntityResolution({region, request}) {
  const {t} = useLocale();
  const [workflows, setWorkflows] = useState([]);
  const [workflow, setWorkflow] = useState('');
  const [sources, setSources] = useState([]);
  const [source, setSource] = useState('');
  const [uniqueId, setUniqueId] = useState('');
  const [text, setText] = useState('');
  const [result, setResult] = useState(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => {
    const controller = new AbortController();
    listAll((path, options) => request(path, {headers: headers(region), signal: controller.signal, ...options}), '/matchingworkflows?maxResults=25', 'workflowSummaries')
      .then(items => {if (!controller.signal.aborted) setWorkflows(items.map(item => item.workflowName));})
      .catch(err => {if (!controller.signal.aborted) setError(err.message);});
    return () => {controller.abort(); active.current?.abort();};
  }, [region]);
  async function choose(name) {
    setWorkflow(name); setSource(''); setSources([]); setResult(null); setError('');
    try {
      const response = await request('/matchingworkflows/' + encodeURIComponent(name), {headers: headers(region)});
      const body = await readBody(response);
      if (!response.ok) throw Error(body.message || 'HTTP ' + response.status);
      setSources((body.inputSourceConfig || []).map(item => item.inputSourceARN));
    } catch (err) {setError(err.message);}
  }
  const parsed = parseAttributes(text);
  async function match() {
    if (active.current || parsed.error || !validMatch(workflow, source, uniqueId, parsed.attributes)) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); setError('');
    const {path, body} = matchRequest(workflow, source, uniqueId, parsed.attributes);
    try {
      const response = await request(path, {method: 'POST', signal: controller.signal, body: JSON.stringify(body),
        headers: {...headers(region), 'Content-Type': 'application/json'}});
      const data = await readBody(response);
      if (!response.ok) throw Error(data.message || 'HTTP ' + response.status);
      if (active.current === controller) setResult(data);
    } catch (err) {
      if (active.current === controller) {setResult(null); setError(err.message);}
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false);}
    }
  }
  const lineError = parsed.error === 'duplicate' ? t('Field repeated on line ', '行で項目が重複しています: ') + parsed.line
    : parsed.error ? t('Use field=value on line ', 'field=value 形式にしてください: 行 ') + parsed.line : '';
  return <Container header={<Header variant="h2" description={t('Matches one record against the records this workflow already received, by exact comparison of the matching keys. The record is stored in the local database. No Glue table is read and no output is written.', 'このワークフローが既に受け取ったレコードと、マッチングキーの完全一致で 1 件のレコードを照合します。レコードはローカルデータベースに保存されます。Glue テーブルは読み込まれず、出力も書き込まれません。')}>{t('Match a record', 'レコードを照合')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Matching workflow', 'マッチングワークフロー')}>
        <Select selectedOption={workflow ? {value: workflow, label: workflow} : null} disabled={busy}
          placeholder={t('Choose a workflow', 'ワークフローを選択')} empty={t('No matching workflows', 'マッチングワークフローなし')}
          options={workflows.map(name => ({value: name, label: name}))} onChange={e => choose(e.detail.selectedOption.value)}/>
      </FormField>
      <FormField label={t('Input source', '入力ソース')}>
        <Select selectedOption={source ? {value: source, label: source} : null} disabled={busy || !sources.length}
          placeholder={t('Choose an input source', '入力ソースを選択')} options={sources.map(arn => ({value: arn, label: arn}))}
          onChange={e => setSource(e.detail.selectedOption.value)}/>
      </FormField>
      <FormField label={t('Unique ID', '一意の ID')} constraintText={t('Up to 38 letters, digits, underscores or hyphens', '38 文字までの英数字、アンダースコア、ハイフン')}>
        <Input value={uniqueId} disabled={busy} onChange={e => setUniqueId(e.detail.value)}/>
      </FormField>
      <FormField label={t('Record attributes', 'レコードの属性')} constraintText={t('One field=value per line', '1 行に 1 つ field=value')} errorText={lineError || undefined}>
        <Textarea value={text} disabled={busy} rows={4} onChange={e => setText(e.detail.value)}/>
      </FormField>
      <Button variant="primary" loading={busy} disabled={!validMatch(workflow, source, uniqueId, parsed.attributes) || Boolean(parsed.error)} onClick={match}>{t('Match record', 'レコードを照合')}</Button>
      {error && <Alert type="error">{error}</Alert>}
      {result && <Table variant="embedded" items={groupRows(result)} trackBy="key"
        empty={<Box textAlign="center">{t('No match group', '一致グループなし')}</Box>}
        columnDefinitions={[
          {id: 'matchId', header: t('Match ID', 'マッチ ID'), cell: r => r.matchId, minWidth: 260},
          {id: 'rule', header: t('Rule', 'ルール'), cell: r => r.rule || t('None (new group)', 'なし (新規グループ)'), minWidth: 160},
          {id: 'recordId', header: t('Record', 'レコード'), cell: r => r.recordId, minWidth: 120},
          {id: 'source', header: t('Input source', '入力ソース'), cell: r => r.source, minWidth: 300},
        ]}/>}
    </SpaceBetween>
  </Container>;
}
