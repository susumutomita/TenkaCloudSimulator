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
import {fraudCall, latestOnly, listModels, listRules, listVersions, predictionInput, predictionRows} from './fraud-detector.mjs';

// One list with its own request, error and refresh, so a failure of one
// section is never hidden by another.
function useList(load, deps) {
  const [rows, setRows] = useState([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    load(controller.signal)
      .then(next => {if (!controller.signal.aborted) setRows(next);})
      .catch(e => {if (!controller.signal.aborted) {setRows([]); setError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [...deps, revision]);
  return {rows, loading, error, refresh: () => setRevision(value => value + 1)};
}

function Section({list, title, description, empty, label, refreshLabel, loadingText, trackBy, columns}) {
  return <SpaceBetween size="s">
    {list.error && <Alert type="error">{list.error}</Alert>}
    <Table items={list.rows} trackBy={trackBy} wrapLines loading={list.loading} loadingText={loadingText} ariaLabels={{tableLabel: label}}
      empty={<Box textAlign="center" color="inherit">{empty}</Box>}
      header={<Header variant="h2" counter={'(' + list.rows.length + ')'} description={description}
        actions={<Button iconName="refresh" disabled={list.loading} ariaLabel={refreshLabel} onClick={list.refresh}/>}>{title}</Header>}
      columnDefinitions={columns}/>
  </SpaceBetween>;
}

const emptyForm = {version: '', entityType: '', entityId: 'UNKNOWN', variables: '{}'};

// Detector versions and rule versions of one detector from DescribeDetector
// and GetRules, and a GetEventPrediction form. The simulator evaluates rules
// only: there are no model scores and no event is stored.
export function FraudDetectorLogic({request, region, detector, t}) {
  const versions = useList(signal => listVersions(request, region, detector, signal), [request, region, detector.id]);
  const rules = useList(signal => listRules(request, region, detector, signal), [request, region, detector.id]);
  const [form, setForm] = useState(emptyForm);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const [failure, setFailure] = useState('');
  const [matched, setMatched] = useState(null);
  const guard = useRef(null);
  if (!guard.current) guard.current = latestOnly();
  const abort = useRef(null);
  useEffect(() => () => {guard.current.cancel(); abort.current?.abort();}, []);
  // A changed field withdraws the answer and any request made for the old values.
  const change = patch => {
    guard.current.cancel(); abort.current?.abort();
    setBusy(false); setProblem(''); setFailure(''); setMatched(null); setForm(current => ({...current, ...patch}));
  };
  const predict = async () => {
    const built = predictionInput(detector, form, new Date());
    setFailure(''); setMatched(null); setProblem(built.problem || '');
    if (built.problem) return;
    abort.current?.abort();
    const controller = abort.current = new AbortController();
    const current = guard.current.begin();
    setBusy(true);
    try {
      const rows = predictionRows(await fraudCall(request, region, 'GetEventPrediction', built.input, controller.signal));
      if (current()) setMatched(rows);
    } catch (e) {
      if (current()) setFailure(e.message);
    } finally {
      if (current()) setBusy(false);
    }
  };
  const active = {label: t('ACTIVE version', 'ACTIVE バージョン'), value: ''};
  const options = [active, ...versions.rows.map(row => ({label: row.id + ' (' + row.status + ')', value: row.id}))];
  const problems = {
    version: t('Choose a listed version.', '一覧のバージョンを選択してください。'),
    entityType: t('Enter an entity type of the event type.', 'イベントタイプのエンティティタイプを入力してください。'),
    entityId: t('Use letters, digits and _ . @ + -, or UNKNOWN.', '英数字と _ . @ + - または UNKNOWN を使用してください。'),
    variables: t('Enter a JSON object of variable names and string values with at least one variable.', '変数名と文字列値の JSON オブジェクトを、1 つ以上の変数で入力してください。'),
  };
  return <SpaceBetween size="l">
    <Section list={versions} trackBy="id" title={t('Detector versions', 'ディテクターバージョン')} label={t('Detector versions', 'ディテクターバージョン')}
      description={t('Only one version is ACTIVE at a time.', 'ACTIVE にできるバージョンは 1 つだけです。')}
      empty={t('This detector has no versions.', 'このディテクターにバージョンはありません。')}
      refreshLabel={t('Refresh detector versions', 'ディテクターバージョンを更新')} loadingText={t('Loading detector versions', 'ディテクターバージョンを読み込み中')}
      columns={[
        {id: 'id', header: t('Version', 'バージョン'), minWidth: 110, cell: row => row.id, isRowHeader: true},
        {id: 'status', header: t('Status', 'ステータス'), minWidth: 130, cell: row => row.status},
        {id: 'description', header: t('Description', '説明'), minWidth: 200, cell: row => row.description},
        {id: 'updated', header: t('Last updated', '最終更新'), minWidth: 230, cell: row => row.updated},
      ]}/>
    <Section list={rules} trackBy="key" title={t('Rule versions', 'ルールバージョン')} label={t('Rule versions', 'ルールバージョン')}
      description={t('Expressions are evaluated locally by GetEventPrediction.', '式は GetEventPrediction によりローカルで評価されます。')}
      empty={t('This detector has no rules.', 'このディテクターにルールはありません。')}
      refreshLabel={t('Refresh rule versions', 'ルールバージョンを更新')} loadingText={t('Loading rule versions', 'ルールバージョンを読み込み中')}
      columns={[
        {id: 'id', header: t('Rule', 'ルール'), minWidth: 160, cell: row => <span className="catalog-key">{row.id}</span>, isRowHeader: true},
        {id: 'version', header: t('Version', 'バージョン'), minWidth: 110, cell: row => row.version},
        {id: 'expression', header: t('Expression', '式'), minWidth: 320, cell: row => <span className="catalog-key">{row.expression}</span>},
        {id: 'outcomes', header: t('Outcomes', '結果'), minWidth: 160, cell: row => row.outcomes},
        {id: 'description', header: t('Description', '説明'), minWidth: 180, cell: row => row.description},
      ]}/>
    <Container header={<Header variant="h2" description={t('Rules only: the simulator trains no model, returns no model score and stores no event.',
      'ルールのみを評価します。シミュレーターはモデルを学習せず、モデルスコアを返さず、イベントも保存しません。')}>{t('Evaluate an event', 'イベントを評価')}</Header>}>
      <form onSubmit={event => {event.preventDefault(); predict();}}>
        <SpaceBetween size="m">
          {failure && <Alert type="error">{failure}</Alert>}
          <FormField label={t('Detector version', 'ディテクターバージョン')} errorText={problem === 'version' ? problems.version : ''}>
            <Select selectedOption={options.find(option => option.value === form.version) || active} options={options}
              onChange={({detail}) => change({version: detail.selectedOption.value})}/>
          </FormField>
          <FormField label={t('Entity type', 'エンティティタイプ')} errorText={problem === 'entityType' ? problems.entityType : ''}>
            <Input value={form.entityType} onChange={({detail}) => change({entityType: detail.value})}/>
          </FormField>
          <FormField label={t('Entity ID', 'エンティティ ID')} errorText={problem === 'entityId' ? problems.entityId : ''}>
            <Input value={form.entityId} onChange={({detail}) => change({entityId: detail.value})}/>
          </FormField>
          <FormField label={t('Event variables (JSON)', 'イベント変数 (JSON)')} errorText={problem === 'variables' ? problems.variables : ''}
            description={t('For example {"amount": "150.5"}. A variable that is left out takes its default value.', '例: {"amount": "150.5"}。省略した変数にはデフォルト値が使われます。')}>
            <Textarea value={form.variables} rows={4} onChange={({detail}) => change({variables: detail.value})}/>
          </FormField>
          <Button variant="primary" formAction="submit" loading={busy}>{t('Get prediction', '予測を取得')}</Button>
          {matched && <Table items={matched} trackBy="id" wrapLines ariaLabels={{tableLabel: t('Matched rules', '一致したルール')}}
            header={<Header variant="h3" counter={'(' + matched.length + ')'}>{t('Matched rules', '一致したルール')}</Header>}
            empty={<Box textAlign="center" color="inherit">{t('No rule matched this event.', 'このイベントに一致するルールはありません。')}</Box>}
            columnDefinitions={[
              {id: 'id', header: t('Rule', 'ルール'), minWidth: 180, cell: row => <span className="catalog-key">{row.id}</span>, isRowHeader: true},
              {id: 'outcomes', header: t('Outcomes', '結果'), minWidth: 200, cell: row => row.outcomes},
            ]}/>}
        </SpaceBetween>
      </form>
    </Container>
  </SpaceBetween>;
}

// Models of one event type from GetModels. A model is stored metadata: the
// simulator trains no model version.
export function FraudModels({request, region, eventType, t}) {
  const models = useList(signal => listModels(request, region, eventType, signal), [request, region, eventType]);
  return <Section list={models} trackBy="key" title={t('Models', 'モデル')} label={t('Models of this event type', 'このイベントタイプのモデル')}
    description={t('Stored metadata only. The simulator trains no model version.', '保存されたメタデータのみです。シミュレーターはモデルバージョンを学習しません。')}
    empty={t('No model uses this event type.', 'このイベントタイプを使うモデルはありません。')}
    refreshLabel={t('Refresh models', 'モデルを更新')} loadingText={t('Loading models', 'モデルを読み込み中')}
    columns={[
      {id: 'id', header: t('Model', 'モデル'), minWidth: 180, cell: row => <span className="catalog-key">{row.id}</span>, isRowHeader: true},
      {id: 'type', header: t('Model type', 'モデルタイプ'), minWidth: 250, cell: row => row.type},
      {id: 'description', header: t('Description', '説明'), minWidth: 200, cell: row => row.description},
      {id: 'updated', header: t('Last updated', '最終更新'), minWidth: 230, cell: row => row.updated},
    ]}/>;
}
