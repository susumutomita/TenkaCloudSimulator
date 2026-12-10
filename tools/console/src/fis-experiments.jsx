import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {actionRows, experimentRows, fisCall, formatTime, latestSelection, listExperiments, listTemplates, loadDetail, startBody, statusType, stoppable, targetRows, templateOptions} from './fis-experiments.mjs';

// Experiments of AWS Fault Injection Service: list, start from a template,
// inspect actions and resolved targets, stop. Each section keeps its own
// error, so a later success never hides an earlier failure elsewhere.
export default function FISExperiments({region, request, onPending}) {
  const {t} = useLocale();
  const [experiments, setExperiments] = useState([]);
  const [truncated, setTruncated] = useState(false);
  const [listError, setListError] = useState('');
  const [loading, setLoading] = useState(false);
  const [templates, setTemplates] = useState([]);
  const [templateError, setTemplateError] = useState('');
  const [template, setTemplate] = useState(null);
  const [preview, setPreview] = useState(false);
  const [selected, setSelected] = useState('');
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState('');
  const [detailLoading, setDetailLoading] = useState(false);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const live = useRef(true);
  const selection = useRef(latestSelection());
  const lists = useRef(null);
  const call = useCallback((method, path, body, signal) => fisCall(request, region, method, path, body, signal), [region, request]);
  useEffect(() => () => {live.current = false; selection.current.cancel(); lists.current?.abort();}, []);

  const refresh = useCallback(async () => {
    lists.current?.abort();
    const controller = new AbortController();
    lists.current = controller;
    setLoading(true);
    try {
      const page = await listExperiments(call, controller.signal);
      if (controller.signal.aborted) return;
      setExperiments(experimentRows(page.items)); setTruncated(page.truncated); setListError('');
    } catch (error) {
      if (!controller.signal.aborted) setListError(error.message);
    }
    try {
      const page = await listTemplates(call, controller.signal);
      if (controller.signal.aborted) return;
      const options = templateOptions(page.items);
      setTemplates(options); setTemplateError('');
      setTemplate(current => options.find(o => o.value === current?.value) || null);
    } catch (error) {
      if (!controller.signal.aborted) setTemplateError(error.message);
    } finally {
      if (!controller.signal.aborted) setLoading(false);
    }
  }, [call]);
  useEffect(() => {refresh();}, [refresh]);

  const open = useCallback(async id => {
    setSelected(id); setDetail(null); setDetailError('');
    if (!id) {selection.current.cancel(); setDetailLoading(false); return;}
    const ticket = selection.current.begin(id);
    setDetailLoading(true);
    try {
      const loaded = await loadDetail(call, id, ticket.signal);
      if (ticket.current() && live.current) setDetail(loaded);
    } catch (error) {
      if (ticket.current() && live.current) setDetailError(error.message);
    } finally {
      if (ticket.current() && live.current) setDetailLoading(false);
    }
  }, [call]);

  async function run(done, action) {
    if (busy) return;
    setBusy(true); onPending(true); setFeedback(null);
    try {
      const id = await action();
      if (live.current) setFeedback({type: 'success', message: done});
      await refresh();
      if (live.current && id) await open(id);
    } catch (error) {
      if (live.current) setFeedback({type: 'error', message: error.message});
    } finally {
      if (live.current) setBusy(false);
      onPending(false);
    }
  }
  const start = () => run(preview ? t('Target preview completed', 'ターゲットのプレビューが完了しました') : t('Experiment started', '実験を開始しました'), async () => {
    const result = await call('POST', '/experiments', startBody(template.value, preview, crypto.randomUUID()));
    return result.experiment.id;
  });
  const stop = () => {
    const id = selected;
    return run(t('Experiment stopped', '実験を停止しました'), async () => {
      await call('DELETE', '/experiments/' + encodeURIComponent(id));
      return id;
    });
  };
  const shown = detail && detail.id === selected ? detail : null;
  const status = text => <StatusIndicator type={statusType(text)}>{text}</StatusIndicator>;
  return <Container header={<Header variant="h2" description={t('Runs aws:fis:wait and the Kinesis throttling action against local streams. Other actions are refused.', 'aws:fis:wait と Kinesis のスロットリングアクションをローカルのストリームに対して実行します。その他のアクションは拒否されます。')}>{t('Experiments', '実験')}</Header>}>
    <SpaceBetween size="m">
      {listError && <Alert type="error" header={t('Experiments could not be listed', '実験を一覧表示できませんでした')}>{listError}</Alert>}
      {truncated && <Alert type="warning">{t('More experiments exist than this list shows.', 'この一覧に表示されていない実験があります。')}</Alert>}
      <Table variant="embedded" loading={loading} loadingText={t('Loading', '読み込み中')} items={experiments} trackBy="id"
        selectionType="single" selectedItems={experiments.filter(e => e.id === selected)} onSelectionChange={({detail: change}) => open(change.selectedItems[0]?.id || '')}
        ariaLabels={{selectionGroupLabel: t('Select an experiment', '実験を選択'), itemSelectionLabel: (_, item) => item.id}}
        header={<Header counter={'(' + experiments.length + (truncated ? '+' : '') + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Button iconName="refresh" disabled={busy || loading} onClick={() => {refresh(); if (selected) open(selected);}}>{t('Refresh', '更新')}</Button>
          <Button disabled={busy || !stoppable(selected, shown)} onClick={stop}>{t('Stop experiment', '実験を停止')}</Button></SpaceBetween>}>ListExperiments</Header>}
        empty={<Box textAlign="center">{t('No experiments', '実験がありません')}</Box>}
        columnDefinitions={[{id: 'id', header: t('Experiment ID', '実験 ID'), cell: e => e.id, minWidth: 190},
          {id: 'status', header: t('Status', 'ステータス'), cell: e => status(e.status), minWidth: 140},
          {id: 'template', header: t('Template', 'テンプレート'), cell: e => e.template, minWidth: 190},
          {id: 'mode', header: t('Actions mode', 'アクションモード'), cell: e => e.mode, minWidth: 130},
          {id: 'created', header: t('Created', '作成日時'), cell: e => formatTime(e.created), minWidth: 210}]}/>
      {templateError && <Alert type="error" header={t('Templates could not be listed', 'テンプレートを一覧表示できませんでした')}>{templateError}</Alert>}
      <SpaceBetween direction="horizontal" size="s" alignItems="end">
        <FormField label={t('Experiment template', '実験テンプレート')}>
          <Select selectedOption={template} options={templates} disabled={busy} placeholder={t('Choose a template', 'テンプレートを選択')}
            empty={t('No templates', 'テンプレートがありません')} onChange={({detail: change}) => setTemplate(change.selectedOption)}/>
        </FormField>
        <Checkbox checked={preview} disabled={busy} onChange={({detail: change}) => setPreview(change.checked)}>{t('Preview targets only (skip-all)', 'ターゲットのプレビューのみ（skip-all）')}</Checkbox>
        <Button variant="primary" disabled={busy || !template} onClick={start}>{t('Start experiment', '実験を開始')}</Button>
      </SpaceBetween>
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      {selected && detailError && <Alert type="error" header={t('The experiment could not be loaded', '実験を読み込めませんでした')}>{detailError}</Alert>}
      {selected && detailLoading && <StatusIndicator type="loading">{t('Loading experiment', '実験を読み込み中')}</StatusIndicator>}
      {shown && <SpaceBetween size="s">
        <Box>{shown.experiment.id} {status(shown.experiment.state?.status)} {shown.experiment.state?.reason}{shown.experiment.state?.error ? ' (' + shown.experiment.state.error.code + ': ' + shown.experiment.state.error.location + ')' : ''}</Box>
        <Table variant="embedded" items={actionRows(shown.experiment)} trackBy="name" header={<Header counter={'(' + actionRows(shown.experiment).length + ')'}>{t('Actions', 'アクション')}</Header>}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), cell: a => a.name, minWidth: 120}, {id: 'action', header: t('Action ID', 'アクション ID'), cell: a => a.actionId, minWidth: 260},
            {id: 'status', header: t('Status', 'ステータス'), cell: a => status(a.status), minWidth: 140}, {id: 'duration', header: t('Duration', '期間'), cell: a => a.duration, minWidth: 100},
            {id: 'after', header: t('Starts after', '開始条件'), cell: a => a.after, minWidth: 120},
            {id: 'started', header: t('Started', '開始'), cell: a => formatTime(a.started), minWidth: 210}, {id: 'ended', header: t('Ended', '終了'), cell: a => formatTime(a.ended), minWidth: 210}]}/>
        {shown.truncated && <Alert type="warning">{t('More resolved targets exist than this list shows.', 'この一覧に表示されていない解決済みターゲットがあります。')}</Alert>}
        <Table variant="embedded" items={targetRows(shown.targets)} trackBy="key" header={<Header counter={'(' + shown.targets.length + (shown.truncated ? '+' : '') + ')'}>ListExperimentResolvedTargets</Header>}
          empty={<Box textAlign="center">{t('No resolved targets', '解決済みターゲットがありません')}</Box>}
          columnDefinitions={[{id: 'name', header: t('Target', 'ターゲット'), cell: r => r.name, minWidth: 120}, {id: 'type', header: t('Resource type', 'リソースタイプ'), cell: r => r.type, minWidth: 170},
            {id: 'arn', header: 'ARN', cell: r => r.arn, minWidth: 320}]}/>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
