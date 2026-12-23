import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {selectWhenIdle} from './idle-selection.mjs';
import {batches, collectPages, definitionText, errorText, operationRequest, parseBody, parseDefinition, pipelineRows, runRows, stateType, validationLines} from './datapipeline.mjs';

export default function DataPipelinePanel({region, request, onPending}) {
  const {t} = useLocale();
  const [rows, setRows] = useState([]);
  const [chosen, setChosen] = useState([]);
  const [runs, setRuns] = useState([]);
  const [text, setText] = useState('');
  const [name, setName] = useState('');
  const [uniqueId, setUniqueId] = useState('');
  const [feedback, setFeedback] = useState(null);
  const [lines, setLines] = useState([]);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  const call = useCallback(async (operation, input, signal) => {
    const {path, options} = operationRequest(operation, region, input);
    const response = await request(path, {...options, signal});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  }, [request, region]);
  async function run(work) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null); setConfirm(false);
    try {
      await work(controller.signal);
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  async function loadRows(signal) {
    const {pages, truncated} = await collectPages(marker => call('ListPipelines', marker ? {marker} : {}, signal));
    const ids = pages.flatMap(page => (page.pipelineIdList || []).map(p => p.id));
    const described = [];
    for (const group of batches(ids)) described.push(await call('DescribePipelines', {pipelineIds: group}, signal));
    setRows(pipelineRows(pages, described));
    if (truncated) setFeedback({type: 'warning', message: t('More pipelines exist than are shown.', '表示しきれない数のパイプラインがあります。')});
  }
  async function loadDetail(id, signal) {
    const definition = await call('GetPipelineDefinition', {pipelineId: id}, signal);
    setText(definitionText(definition.pipelineObjects));
    const {pages} = await collectPages(marker => call('QueryObjects', {pipelineId: id, sphere: 'INSTANCE', ...(marker ? {marker} : {})}, signal));
    const ids = pages.flatMap(page => page.ids || []);
    const described = [];
    for (const group of batches(ids)) described.push(await call('DescribeObjects', {pipelineId: id, objectIds: group}, signal));
    const attemptPages = (await collectPages(marker => call('QueryObjects', {pipelineId: id, sphere: 'ATTEMPT', ...(marker ? {marker} : {})}, signal))).pages;
    const attemptDescribed = [];
    for (const group of batches(attemptPages.flatMap(page => page.ids || []))) attemptDescribed.push(await call('DescribeObjects', {pipelineId: id, objectIds: group}, signal));
    setRuns(runRows(described, attemptDescribed));
  }
  const refresh = () => run(async signal => {
    await loadRows(signal);
    if (chosen[0]) await loadDetail(chosen[0].id, signal);
  });
  useEffect(() => {run(signal => loadRows(signal));}, [region]);
  const pipeline = chosen[0];
  const select = items => selectWhenIdle(active, items,
    next => {setChosen(next); setRuns([]); setText(''); setLines([]);},
    item => run(signal => loadDetail(item.id, signal)));
  const act = (operation, extra, message, reload = true) => run(async signal => {
    const result = await call(operation, {pipelineId: pipeline.id, ...extra}, signal);
    setLines(validationLines(result));
    setFeedback({type: result.errored ? 'error' : 'success', message: result.errored ? t('The definition has validation errors.', '定義に検証エラーがあります。') : message});
    if (reload) {await loadRows(signal); await loadDetail(pipeline.id, signal);}
  });
  const definition = () => parseDefinition(text);
  const withDefinition = (operation, message) => {
    let objects;
    try {objects = definition();} catch (error) {setFeedback({type: 'error', message: error.message}); return;}
    act(operation, {pipelineObjects: objects}, message, operation !== 'ValidatePipelineDefinition');
  };
  const create = () => run(async signal => {
    const result = await call('CreatePipeline', {name, uniqueId}, signal);
    setName(''); setUniqueId('');
    setFeedback({type: 'success', message: t('Created pipeline ', 'パイプラインを作成しました: ') + result.pipelineId});
    await loadRows(signal);
  });
  const remove = () => run(async signal => {
    await call('DeletePipeline', {pipelineId: pipeline.id}, signal);
    setChosen([]); setRuns([]); setText(''); setLines([]);
    setFeedback({type: 'success', message: t('Deleted', '削除しました')});
    await loadRows(signal);
  });
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} onClick={refresh}>{t('Refresh', '更新')}</Button>}>{t('Data Pipelines', 'Data Pipeline')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Pipeline name', 'パイプライン名')}><Input value={name} disabled={busy} onChange={({detail}) => setName(detail.value)}/></FormField>
        <FormField label={t('Unique ID', '一意の ID')}><Input value={uniqueId} disabled={busy} onChange={({detail}) => setUniqueId(detail.value)}/></FormField>
        <Box margin={{top: 'l'}}><Button variant="primary" disabled={busy || !name || !uniqueId} onClick={create}>{t('Create pipeline', 'パイプラインを作成')}</Button></Box>
      </SpaceBetween>
      <SelectableTable label={t('Data Pipelines', 'Data Pipeline')} rowName={item => item.name + ' ' + item.id}
        items={rows} selectedItems={chosen} onSelectionChange={({detail}) => select(detail.selectedItems)} isItemDisabled={() => busy} trackBy="id"
        empty={<Box textAlign="center">{t('No pipelines', 'パイプラインはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: item => item.name, minWidth: 160},
          {id: 'id', header: t('Pipeline ID', 'パイプライン ID'), cell: item => item.id, minWidth: 200},
          {id: 'state', header: t('State', '状態'), cell: item => <StatusIndicator type={stateType(item.state)}>{item.state}</StatusIndicator>, minWidth: 140}]}/>
      {pipeline && <SpaceBetween size="s">
        <FormField label={t('Definition (pipeline objects as JSON)', '定義（JSON のパイプラインオブジェクト）')}>
          <Textarea value={text} rows={14} disabled={busy} onChange={({detail}) => setText(detail.value)}/></FormField>
        <SpaceBetween direction="horizontal" size="s">
          <Button disabled={busy} onClick={() => withDefinition('ValidatePipelineDefinition', t('The definition is valid.', '定義は有効です。'))}>{t('Validate', '検証')}</Button>
          <Button disabled={busy} onClick={() => withDefinition('PutPipelineDefinition', t('Definition saved.', '定義を保存しました。'))}>{t('Save definition', '定義を保存')}</Button>
          <Button variant="primary" disabled={busy} onClick={() => act('ActivatePipeline', {}, t('Activated; the copy runs shortly.', '有効化しました。まもなくコピーが実行されます。'))}>{t('Activate', '有効化')}</Button>
          <Button disabled={busy} onClick={() => act('DeactivatePipeline', {}, t('Deactivated', '無効化しました'))}>{t('Deactivate', '無効化')}</Button>
          <Button disabled={busy} onClick={() => setConfirm(true)}>{t('Delete', '削除')}</Button>
        </SpaceBetween>
        {lines.length > 0 && <Alert type="warning"><ul>{lines.map(line => <li key={line}>{line}</li>)}</ul></Alert>}
        <Table items={runs} trackBy="id" header={<Header variant="h3">{t('Runs', '実行')}</Header>}
          empty={<Box textAlign="center">{t('No runs', '実行はありません')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Instance', 'インスタンス'), cell: item => item.id, minWidth: 200},
            {id: 'status', header: t('Status', 'ステータス'), cell: item => <StatusIndicator type={stateType(item.status)}>{item.status}</StatusIndicator>, minWidth: 140},
            {id: 'scheduled', header: t('Scheduled start', '開始予定'), cell: item => item.scheduled, minWidth: 180},
            {id: 'ended', header: t('Ended', '終了'), cell: item => item.ended || '-', minWidth: 180},
            {id: 'error', header: t('Failure', '失敗の理由'), cell: item => item.error || '-', minWidth: 240}]}/>
      </SpaceBetween>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={() => setConfirm(false)} header={t('Delete pipeline', 'パイプラインを削除')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={remove}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {t('Delete the pipeline, its definition and its run history. S3 objects stay. ', 'パイプライン、定義、実行履歴を削除します。S3 オブジェクトは残ります。 ') + (pipeline ? pipeline.id : '')}
    </Modal>
  </Container>;
}
