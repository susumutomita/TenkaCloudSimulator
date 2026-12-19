import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {dfCall, dfErrorMessages, dfErrorState, dfKeep, dfLoadList, dfPoolInput, dfPoolsFor, dfRuleOperators} from './devicefarm-pools.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;
const attributes = Object.keys(dfRuleOperators);

// Device pools of one Device Farm project, read and changed through the
// native API. No device fleet exists: rules are stored, never evaluated.
// Every request goes to us-west-2, the only Region of the Device Farm API.
export default function DeviceFarmPools({request, onPending}) {
  const {t} = useLocale();
  const [projects, setProjects] = useState(null), [project, setProject] = useState('');
  const [pools, setPools] = useState(null);
  const [name, setName] = useState(''), [attribute, setAttribute] = useState('PLATFORM'), [operator, setOperator] = useState('EQUALS');
  const [value, setValue] = useState('"ANDROID"'), [maxDevices, setMaxDevices] = useState('');
  const [errors, setErrors] = useState({}), [busy, setBusy] = useState(false), [revision, setRevision] = useState(0);
  const report = (source, message) => setErrors(current => dfErrorState(current, source, message));
  const pending = useRef(null);
  useEffect(() => () => { if (pending.current) { pending.current.abort(); onPending(false); } }, []);

  useEffect(() => {
    const controller = new AbortController();
    dfLoadList(request, 'projects', '', controller.signal, {report, publish: found => {
      setProjects(found); setProject(current => dfKeep(found.rows, current));
    }});
    return () => controller.abort();
  }, [request, revision]);

  useEffect(() => {
    setPools(null);
    const controller = new AbortController();
    dfLoadList(request, 'pools', project, controller.signal, {report, publish: setPools});
    return () => controller.abort();
  }, [request, project, revision]);

  async function change(operation, input) {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller; setBusy(true); onPending(true); report('change', '');
    try {
      await dfCall(request, operation, input(), controller.signal);
      if (!controller.signal.aborted) setRevision(v => v + 1);
    } catch (cause) {
      if (!controller.signal.aborted) report('change', cause.message);
    } finally {
      if (pending.current === controller) { pending.current = null; setBusy(false); onPending(false); }
    }
  }

  const shown = dfPoolsFor(pools, project);
  const truncated = list => list?.truncated &&
    <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>;
  const options = (projects?.rows || []).map(row => ({value: row.arn, label: row.name || row.arn, description: row.arn}));
  const choose = values => values.map(v => ({value: v, label: v}));
  return <Container header={<Header variant="h2" description={t('No device fleet exists: pool rules are stored and never evaluated, and no test runs.',
    'デバイスフリートはありません。プールのルールは保存されるだけで評価されず、テストは実行されません。')}
    actions={<Button onClick={() => setRevision(v => v + 1)} disabled={busy}>{t('Refresh', '更新')}</Button>}>
    {t('Device pools', 'デバイスプール')}</Header>}>
    <SpaceBetween size="m">
      {dfErrorMessages(errors).map(item => <Alert key={item.source} type="error" header={t(...item.label)}>{item.message}</Alert>)}
      {!projects && !errors.projects && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
      {truncated(projects)}
      {projects && <FormField label={t('Project', 'プロジェクト')}>
        <Select disabled={busy || options.length === 0} selectedOption={options.find(o => o.value === project) || null}
          placeholder={t('No projects', 'プロジェクトはありません')} options={options}
          onChange={({detail}) => setProject(detail.selectedOption.value)}/></FormField>}
      {project && !shown && !errors.pools && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
      {shown && <>{truncated(shown)}<Table variant="embedded" wrapLines items={shown.rows} trackBy="arn"
        header={<Header counter={'(' + shown.rows.length + ')'}>{t('Device pools', 'デバイスプール')}</Header>}
        empty={<Box textAlign="center" color="inherit">{t('No device pools', 'デバイスプールはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 140, cell: row => row.name || '-'},
          {id: 'type', header: t('Type', 'タイプ'), minWidth: 100, cell: row => row.type},
          {id: 'rules', header: t('Rules', 'ルール'), minWidth: 260, cell: row => row.rules.length === 0 ? '-' :
            <SpaceBetween size="xxs">{row.rules.map((rule, i) => <span key={i}>{exact(rule)}</span>)}</SpaceBetween>},
          {id: 'max', header: t('Maximum devices', '最大デバイス数'), minWidth: 140, cell: row => row.maxDevices ?? '-'},
          {id: 'arn', header: 'ARN', minWidth: 260, cell: row => exact(row.arn)},
          {id: 'delete', header: t('Actions', '操作'), width: 130, minWidth: 130, cell: row => <Button disabled={busy}
            ariaLabel={t('Delete device pool ', '次のデバイスプールを削除: ') + row.name}
            onClick={() => change('DeleteDevicePool', () => ({arn: row.arn}))}>{t('Delete', '削除')}</Button>}]}/>
        <ColumnLayout columns={3}>
          <FormField label={t('Name', '名前')}><Input value={name} disabled={busy} onChange={({detail}) => setName(detail.value)}/></FormField>
          <FormField label={t('Rule attribute', 'ルールの属性')}><Select disabled={busy} selectedOption={{value: attribute, label: attribute}} options={choose(attributes)}
            onChange={({detail}) => { const next = detail.selectedOption.value; setAttribute(next); setOperator(dfRuleOperators[next][0]); }}/></FormField>
          <FormField label={t('Operator', '演算子')}><Select disabled={busy} selectedOption={{value: operator, label: operator}} options={choose(dfRuleOperators[attribute])}
            onChange={({detail}) => setOperator(detail.selectedOption.value)}/></FormField>
          <FormField label={t('Value', '値')} constraintText={t('A stringified JSON value, for example "ANDROID"', '文字列化した JSON 値。例: "ANDROID"')}>
            <Input value={value} disabled={busy} onChange={({detail}) => setValue(detail.value)}/></FormField>
          <FormField label={t('Maximum devices', '最大デバイス数')} constraintText={t('Optional', '任意')}>
            <Input value={maxDevices} disabled={busy} onChange={({detail}) => setMaxDevices(detail.value)}/></FormField>
          <FormField label=" "><Button variant="primary" disabled={busy || !project}
            onClick={() => change('CreateDevicePool', () => dfPoolInput(project, name, attribute, operator, value, maxDevices))}>
            {t('Create device pool', 'デバイスプールを作成')}</Button></FormField>
        </ColumnLayout></>}
    </SpaceBetween>
  </Container>;
}
