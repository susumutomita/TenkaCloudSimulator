import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {applicationVersions, createInput, deleteApplication, flinkCall, flinkPages, flinkRuntimes, lastStart, takesCode, updateRole, updateRuntime, upgradeTargets, validApplicationName, validRole} from './flink-applications.mjs';

// Applications, their versions, and the execution role and last start of one.
// The list follows every NextToken the API returns.
export default function FlinkApplications({region, request, t}) {
  const [applications, setApplications] = useState(null);
  const [versions, setVersions] = useState([]);
  const [start, setStart] = useState('');
  const [selected, setSelected] = useState(null);
  const [name, setName] = useState('');
  const [runtime, setRuntime] = useState(flinkRuntimes[0]);
  const [role, setRole] = useState('');
  const [bucket, setBucket] = useState('');
  const [codeKey, setCodeKey] = useState('');
  const [newRole, setNewRole] = useState('');
  const [target, setTarget] = useState(null);
  const [busy, setBusy] = useState(false);
  const [feedback, setFeedback] = useState(null);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  const run = useCallback(async work => {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); setFeedback(null);
    try {
      const message = await work(controller.signal);
      if (active.current === controller && message) setFeedback({type: 'success', message});
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false);}
    }
  }, []);
  const refresh = useCallback(async (signal, keep) => {
    const items = await flinkPages(request, region, 'ListApplications', {}, 'ApplicationSummaries', signal);
    setApplications(items);
    const current = keep && items.find(item => item.ApplicationName === keep);
    setSelected(current ? current.ApplicationName : null);
    setVersions(current ? await applicationVersions(request, region, current, signal) : []);
    setStart(current ? await lastStart(request, region, current, signal) : '');
  }, [request, region]);
  useEffect(() => {run(signal => refresh(signal, null));}, [run, refresh]);
  const choose = item => run(async signal => {
    setSelected(item.ApplicationName); setTarget(null); setStart('');
    setVersions(await applicationVersions(request, region, item, signal));
    setStart(await lastStart(request, region, item, signal));
  });
  const current = applications?.find(item => item.ApplicationName === selected);
  const targets = upgradeTargets(current?.RuntimeEnvironment);
  const chosenTarget = targets.includes(target) ? target : null;
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" counter={applications ? '(' + applications.length + ')' : undefined}
      description={t('The simulator has no Apache Flink engine: a start is checked and then fails with its reason, the application stays READY, and there is nothing to stop or to take a snapshot of. A READY Flink application can be upgraded to another Flink runtime in place.', 'シミュレーターには Apache Flink エンジンがありません。開始は検査のあと理由つきで失敗し、アプリケーションは READY のままで、停止やスナップショットの対象はありません。READY の Flink アプリケーションは別の Flink ランタイムへインプレースでアップグレードできます。')}>
      {t('Flink applications', 'Flink アプリケーション')}</Header>}>
      <SpaceBetween size="m">
        <SelectableTable label={t('Flink applications', 'Flink アプリケーション')} rowName={item => item.ApplicationName}
          items={applications || []} loading={applications === null} trackBy="ApplicationName" variant="embedded"
          selectedItems={current ? [current] : []} isItemDisabled={item => busy && item.ApplicationName !== selected} onSelectionChange={e => choose(e.detail.selectedItems[0])}
          empty={t('No applications', 'アプリケーションはありません')}
          columnDefinitions={[{id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.ApplicationName},
            {id: 'runtime', header: t('Runtime', 'ランタイム'), minWidth: 160, cell: item => item.RuntimeEnvironment},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 100, cell: item => item.ApplicationStatus},
            {id: 'version', header: t('Version', 'バージョン'), minWidth: 90, cell: item => item.ApplicationVersionId}]}/>
        {current && <SpaceBetween size="s">
          <div>{t('Versions of ', 'バージョン: ')}{current.ApplicationName}: {versions.map(v => v.ApplicationVersionId).join(', ') || '-'}</div>
          <div style={{overflowWrap: 'anywhere'}}>{t('Last start: ', '最後の開始: ')}{start || '-'}</div>
          <FormField label={t('New execution role ARN (creates a new version)', '新しい実行ロール ARN（新しいバージョンを作成）')}
            errorText={newRole && !validRole(newRole) ? t('Enter an ARN.', 'ARN を入力してください。') : undefined}>
            <Input value={newRole} disabled={busy} onChange={e => setNewRole(e.detail.value)}/></FormField>
          <FormField label={t('Upgrade runtime to (creates a new version)', 'アップグレード先のランタイム（新しいバージョンを作成）')}
            description={targets.length ? undefined : t('Studio and SQL applications cannot be upgraded in place.', 'Studio と SQL のアプリケーションはインプレースでアップグレードできません。')}>
            <Select selectedOption={chosenTarget ? {value: chosenTarget, label: chosenTarget} : null} disabled={busy || !targets.length}
              placeholder={t('Choose a runtime', 'ランタイムを選択')} options={targets.map(value => ({value, label: value}))}
              onChange={e => setTarget(e.detail.selectedOption.value)}/></FormField>
          <SpaceBetween direction="horizontal" size="xs">
            <Button disabled={busy} onClick={() => run(async signal => {
              await flinkCall(request, region, 'StartApplication', {ApplicationName: current.ApplicationName}, signal);
              await refresh(signal, current.ApplicationName);})}>{t('Start application', 'アプリケーションを開始')}</Button>
            <Button disabled={busy || !validRole(newRole)} onClick={() => run(async signal => {
              await updateRole(request, region, current.ApplicationName, newRole, signal); setNewRole('');
              await refresh(signal, current.ApplicationName); return t('Version created', 'バージョンを作成しました');})}>{t('Update role', 'ロールを更新')}</Button>
            <Button disabled={busy || !chosenTarget} onClick={() => run(async signal => {
              await updateRuntime(request, region, current.ApplicationName, chosenTarget, signal); setTarget(null);
              await refresh(signal, current.ApplicationName); return t('Runtime upgraded as a new version', 'ランタイムを新しいバージョンとしてアップグレードしました');})}>{t('Upgrade runtime', 'ランタイムをアップグレード')}</Button>
            <Button disabled={busy} onClick={() => run(async signal => {
              await deleteApplication(request, region, current.ApplicationName, signal);
              await refresh(signal, null); return t('Application deleted', 'アプリケーションを削除しました');})}>{t('Delete application', 'アプリケーションを削除')}</Button>
          </SpaceBetween>
        </SpaceBetween>}
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2">{t('Create application', 'アプリケーションを作成')}</Header>}>
      <form onSubmit={e => {e.preventDefault(); run(async signal => {
        await flinkCall(request, region, 'CreateApplication', createInput(name, runtime, role, bucket, codeKey), signal);
        setName(''); setRole(''); setBucket(''); setCodeKey(''); await refresh(signal, null); return t('Application created', 'アプリケーションを作成しました');});}}>
        <SpaceBetween size="m">
          <FormField label={t('Application name', 'アプリケーション名')} errorText={name && !validApplicationName(name) ? t('Use 1 to 128 letters, digits, underscores, periods or hyphens.', '英数字、アンダースコア、ピリオド、ハイフンで 1〜128 文字にしてください。') : undefined}>
            <Input value={name} disabled={busy} onChange={e => setName(e.detail.value)}/></FormField>
          <FormField label={t('Runtime', 'ランタイム')}><Select selectedOption={{value: runtime, label: runtime}} disabled={busy}
            options={flinkRuntimes.map(value => ({value, label: value}))} onChange={e => setRuntime(e.detail.selectedOption.value)}/></FormField>
          <FormField label={t('Service execution role ARN', 'サービス実行ロール ARN')} errorText={role && !validRole(role) ? t('Enter an ARN.', 'ARN を入力してください。') : undefined}>
            <Input value={role} disabled={busy} onChange={e => setRole(e.detail.value)}/></FormField>
          {takesCode(runtime) && <SpaceBetween size="m">
            <FormField label={t('Code bucket - optional', 'コードのバケット - 省略可能')} description={t('The execution role must allow s3:GetObject on the object.', '実行ロールに、オブジェクトの s3:GetObject の許可が必要です。')}>
              <Input value={bucket} disabled={busy} onChange={e => setBucket(e.detail.value)}/></FormField>
            <FormField label={t('Code object key (ZIP or JAR) - optional', 'コードのオブジェクトキー（ZIP または JAR） - 省略可能')}>
              <Input value={codeKey} disabled={busy} onChange={e => setCodeKey(e.detail.value)}/></FormField>
          </SpaceBetween>}
          <Button formAction="submit" variant="primary" disabled={busy || !validApplicationName(name) || !validRole(role) || takesCode(runtime) && !bucket !== !codeKey}>{t('Create application', 'アプリケーションを作成')}</Button>
        </SpaceBetween>
      </form>
    </Container>
    {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
  </SpaceBetween>;
}
