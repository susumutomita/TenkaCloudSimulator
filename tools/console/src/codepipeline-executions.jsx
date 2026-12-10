import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {createView} from './codepipeline-executions.mjs';

const empty = {executions: {loading: true, error: '', rows: [], page: 0, hasNext: false}, state: {loading: true, error: '', stages: []},
  action: {pending: false, error: '', notice: ''}};

// Executions of one pipeline: start, stop, approve or reject, the state of
// every stage and action, and the execution history a page at a time.
export default function CodePipelineExecutions({request, region, name}) {
  const {t} = useLocale();
  const [view, setView] = useState(empty);
  const [summary, setSummary] = useState('');
  const controller = useRef(null);
  useEffect(() => {
    setView(empty);
    const created = createView({request, region, name, onChange: setView});
    controller.current = created;
    created.load();
    return () => created.dispose();
  }, [request, region, name]);
  const busy = view.action.pending;
  const stoppable = status => status === 'InProgress' || status === 'Stopping';
  const actions = view.state.stages.flatMap(stage => stage.actions.map(action => ({...action, key: stage.name + '/' + action.name, stage: stage.name,
    stageStatus: stage.status, execution: stage.execution, inbound: stage.inbound.join(', ')})));
  return <section aria-label={t('Pipeline executions', 'パイプラインの実行')}>
    <SpaceBetween size="l">
      <Container header={<Header variant="h2" description={t(
        'StartPipelineExecution runs Amazon S3 source, Amazon S3 deploy (Extract false) and manual approval actions with the local S3 and IAM stores. Other pipelines are refused.',
        'StartPipelineExecution は Amazon S3 ソース、Amazon S3 デプロイ(Extract false)、手動承認のアクションをローカルの S3 と IAM で実行します。それ以外のパイプラインは拒否されます。')}
        actions={<Button variant="primary" disabled={busy} onClick={() => controller.current?.start()}>{t('Start execution', '実行を開始')}</Button>}>
        {t('Run this pipeline', 'このパイプラインを実行')}</Header>}>
        <SpaceBetween size="s">
          {view.action.error && <Alert type="error" header={t('The request was refused', 'リクエストは拒否されました')}>{view.action.error}</Alert>}
          {view.action.notice && <Alert type="success">{view.action.notice}</Alert>}
          <FormField label={t('Approval summary', '承認の概要')} constraintText={t('Sent with Approve or Reject. At most 512 characters.', '承認または却下と一緒に送信します。512 文字まで。')}>
            <Input value={summary} disabled={busy} onChange={({detail}) => setSummary(detail.value.slice(0, 512))}/></FormField>
        </SpaceBetween>
      </Container>
      {view.state.error && <Alert type="error" header={t('The pipeline state could not be read', 'パイプラインの状態を読み込めませんでした')}>{view.state.error}</Alert>}
      <Table items={actions} trackBy="key" wrapLines loading={view.state.loading} loadingText={t('Loading state', '状態を読み込み中')}
        ariaLabels={{tableLabel: t('Stage and action state', 'ステージとアクションの状態')}}
        empty={<Box textAlign="center" color="inherit">{t('No stage state was returned.', 'ステージの状態はありません。')}</Box>}
        header={<Header variant="h2" description={t('From GetPipelineState.', 'GetPipelineState の結果です。')}
          actions={<Button iconName="refresh" disabled={view.state.loading} ariaLabel={t('Refresh state', '状態を更新')} onClick={() => controller.current?.refreshState()}/>}>
          {t('Stage and action state', 'ステージとアクションの状態')}</Header>}
        columnDefinitions={[
          {id: 'stage', header: t('Stage', 'ステージ'), minWidth: 140, cell: row => row.stage, isRowHeader: true},
          {id: 'stage-status', header: t('Stage status', 'ステージの状態'), minWidth: 140, cell: row => row.stageStatus || '-'},
          {id: 'waiting', header: t('Waiting executions', '待機中の実行'), minWidth: 200, cell: row => row.inbound ? <span className="catalog-key">{row.inbound}</span> : '-'},
          {id: 'action', header: t('Action', 'アクション'), minWidth: 140, cell: row => row.name},
          {id: 'status', header: t('Action status', 'アクションの状態'), minWidth: 140, cell: row => row.status || t('Not run', '未実行')},
          {id: 'detail', header: t('Summary or error', '概要またはエラー'), minWidth: 220, cell: row => row.error || row.summary || '-'},
          {id: 'answer', header: t('Approval', '承認'), minWidth: 220, cell: row => row.token
            ? <SpaceBetween direction="horizontal" size="xs">
              <Button disabled={busy} ariaLabel={t('Approve ', '承認: ') + row.key} onClick={() => controller.current?.answer(row.stage, row.name, row.token, 'Approved', summary)}>{t('Approve', '承認')}</Button>
              <Button disabled={busy} ariaLabel={t('Reject ', '却下: ') + row.key} onClick={() => controller.current?.answer(row.stage, row.name, row.token, 'Rejected', summary)}>{t('Reject', '却下')}</Button>
            </SpaceBetween> : '-'},
        ]}/>
      {view.executions.error && <Alert type="error" header={t('The execution history could not be read', '実行履歴を読み込めませんでした')}>{view.executions.error}</Alert>}
      <Table items={view.executions.rows} trackBy="id" wrapLines loading={view.executions.loading} loadingText={t('Loading executions', '実行を読み込み中')}
        ariaLabels={{tableLabel: t('Execution history', '実行履歴')}}
        empty={<Box textAlign="center" color="inherit">{t('This page has no executions.', 'このページに実行はありません。')}</Box>}
        header={<Header variant="h2" description={t('From ListPipelineExecutions, newest first. Page ', 'ListPipelineExecutions の結果(新しい順)。ページ ') + (view.executions.page + 1)}
          actions={<SpaceBetween direction="horizontal" size="xs">
            <Button iconName="refresh" disabled={view.executions.loading} ariaLabel={t('Refresh executions', '実行を更新')} onClick={() => controller.current?.refreshExecutions()}/>
            <Button disabled={view.executions.loading || view.executions.page === 0} onClick={() => controller.current?.previous()}>{t('Previous', '前へ')}</Button>
            <Button disabled={view.executions.loading || !view.executions.hasNext} onClick={() => controller.current?.next()}>{t('Next', '次へ')}</Button>
          </SpaceBetween>}>{t('Execution history', '実行履歴')}</Header>}
        columnDefinitions={[
          {id: 'id', header: t('Execution ID', '実行 ID'), minWidth: 300, cell: row => <span className="catalog-key">{row.id}</span>, isRowHeader: true},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 130, cell: row => row.status},
          {id: 'started', header: t('Started', '開始'), minWidth: 210, cell: row => row.started},
          {id: 'updated', header: t('Last update', '最終更新'), minWidth: 210, cell: row => row.updated},
          {id: 'revision', header: t('Source revision', 'ソースリビジョン'), minWidth: 180, cell: row => row.revisions || '-'},
          {id: 'stop', header: t('Stop', '停止'), minWidth: 260, cell: row => stoppable(row.status)
            ? <SpaceBetween direction="horizontal" size="xs">
              {row.status === 'InProgress' && <Button disabled={busy} ariaLabel={t('Stop and wait ', '停止して待機: ') + row.id} onClick={() => controller.current?.stop(row.id, false)}>{t('Stop and wait', '停止して待機')}</Button>}
              <Button disabled={busy} ariaLabel={t('Stop and abandon ', '停止して中断: ') + row.id} onClick={() => controller.current?.stop(row.id, true)}>{t('Stop and abandon', '停止して中断')}</Button>
            </SpaceBetween> : row.stopReason || '-'},
        ]}/>
    </SpaceBetween>
  </section>;
}
