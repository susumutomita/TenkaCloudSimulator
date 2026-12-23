import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {buildRows, maxPages, nextToken, pipelineOptions, readAnswer, versionArns} from './imagebuilder-builds.mjs';

export default function ImageBuilderBuilds({region, request, onPending}) {
  const {t} = useLocale();
  const [rows, setRows] = useState(null);
  const [pipelines, setPipelines] = useState([]);
  const [pipeline, setPipeline] = useState(null);
  const [selected, setSelected] = useState([]);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  async function call(method, path, input, controller) {
    const response = await request('/' + path, {method, signal: controller.signal, redirect: 'error',
      headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'imagebuilder', 'X-Simulator-Region': region},
      body: method === 'GET' || method === 'DELETE' ? undefined : JSON.stringify(input)});
    return readAnswer(response);
  }
  async function pages(path, input, member, controller) {
    const items = [], seen = new Set();
    let token = '';
    for (let page = 0; ; page++) {
      if (page === maxPages) throw Error(t('Image Builder returned more pages than a Region can hold.', 'リージョンに保存できる件数を超えるページが返されました。'));
      const output = await call('POST', path, token ? {...input, nextToken: token} : input, controller);
      if (!Array.isArray(output[member])) throw Error('Invalid Image Builder list.');
      items.push(output);
      token = nextToken(output, seen);
      if (!token) return items;
    }
  }
  async function load(controller) {
    const listed = await pages('ListImages', {}, 'imageVersionList', controller);
    const summaries = [];
    for (const version of listed.flatMap(output => versionArns(output, region))) {
      for (const output of await pages('ListImageBuildVersions', {imageVersionArn: version}, 'imageSummaryList', controller)) summaries.push(...output.imageSummaryList);
    }
    const options = (await pages('ListImagePipelines', {}, 'imagePipelineList', controller)).flatMap(output => pipelineOptions(output, region));
    return {rows: buildRows(summaries, region), options};
  }
  async function run(work, success) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null);
    try {
      await work(controller);
      const view = await load(controller);
      if (active.current !== controller) return;
      setRows(view.rows); setPipelines(view.options); setSelected([]);
      setPipeline(current => view.options.find(option => option.value === current?.value) || null);
      if (success) setFeedback({type: 'success', message: success});
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  const token = () => crypto.randomUUID();
  const row = selected[0];
  return <Container header={<Header variant="h2" description={t('A local lifecycle: nothing is built and no AMI exists. The status is computed from the simulator clock when the list is loaded.', 'ローカルのライフサイクルです。ビルドは実行されず、AMI は作成されません。ステータスは一覧の読み込み時にシミュレーターの時計から計算されます。')}>{t('Image builds', 'イメージビルド')}</Header>}>
    <SpaceBetween size="m">
      <SpaceBetween direction="horizontal" size="s">
        <Button disabled={busy} onClick={() => run(async () => {})}>{t('Load builds', 'ビルドを読み込む')}</Button>
        <FormField label={t('Image pipeline', 'イメージパイプライン')}>
          <Select selectedOption={pipeline} options={pipelines} disabled={busy || !pipelines.length}
            placeholder={t('Load builds first', '先にビルドを読み込んでください')} onChange={({detail}) => setPipeline(detail.selectedOption)}/>
        </FormField>
        <Button variant="primary" disabled={busy || !pipeline} onClick={() => run(controller => call('PUT', 'StartImagePipelineExecution', {imagePipelineArn: pipeline.value, clientToken: token()}, controller), t('Build started', 'ビルドを開始しました'))}>{t('Start build', 'ビルドを開始')}</Button>
      </SpaceBetween>
      {rows && <SelectableTable label={t('Image builds', 'イメージビルド')} rowName={r => r.name + ' ' + r.version + '/' + r.build}
        variant="embedded" items={rows} trackBy="key" selectedItems={selected}
        onSelectionChange={({detail}) => setSelected(detail.selectedItems)}
        empty={<Box textAlign="center">{t('No image builds', 'イメージビルドなし')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Image', 'イメージ'), cell: r => r.name, minWidth: 140},
          {id: 'version', header: t('Version', 'バージョン'), cell: r => r.version + '/' + r.build, minWidth: 110},
          {id: 'status', header: t('Status', 'ステータス'), cell: r => r.status, minWidth: 140},
          {id: 'reason', header: t('Reason', '理由'), cell: r => r.reason || '-', minWidth: 260},
          {id: 'source', header: t('Pipeline', 'パイプライン'), cell: r => r.source || '-', minWidth: 140},
        ]}/>}
      {rows && <SpaceBetween direction="horizontal" size="s">
        <Button disabled={busy || !row || row.terminal} onClick={() => run(controller => call('PUT', 'CancelImageCreation', {imageBuildVersionArn: row.arn, clientToken: token()}, controller), t('Cancelled', '取り消しました'))}>{t('Cancel build', 'ビルドを取り消す')}</Button>
        <Button disabled={busy || !row || !row.terminal} onClick={() => run(controller => call('DELETE', 'DeleteImage?imageBuildVersionArn=' + encodeURIComponent(row.arn), null, controller), t('Deleted', '削除しました'))}>{t('Delete image', 'イメージを削除')}</Button>
      </SpaceBetween>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
