import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {busyStatuses, call, healthType, listEnvironments, listEvents, severityType} from './beanstalk-environments.mjs';

export default function BeanstalkEnvironments({request, region, t, busy, write}) {
  const [environments, setEnvironments] = useState([]);
  const [events, setEvents] = useState([]);
  const [truncated, setTruncated] = useState(false);
  const [selected, setSelected] = useState(null);
  const [includeDeleted, setIncludeDeleted] = useState(false);
  const [revision, setRevision] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [form, setForm] = useState({application: '', name: '', stack: '', version: ''});
  const [description, setDescription] = useState('');
  const [versionLabel, setVersionLabel] = useState('');
  const [confirm, setConfirm] = useState(false);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    listEnvironments(request, region, includeDeleted, controller.signal)
      .then(({items, truncated: cut}) => {
        if (controller.signal.aborted) return;
        setEnvironments(items); setTruncated(cut);
        setSelected(current => items.find(item => item.id === current?.id) || null);
      })
      .catch(e => {if (!controller.signal.aborted) {setEnvironments([]); setError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, includeDeleted, revision]);
  useEffect(() => {
    if (!selected) {setEvents([]); return undefined;}
    const controller = new AbortController();
    listEvents(request, region, selected.name, controller.signal)
      .then(({items}) => {if (!controller.signal.aborted) setEvents(items);})
      .catch(e => {if (!controller.signal.aborted) setError(e.message);});
    return () => controller.abort();
  }, [request, region, selected?.id, selected?.status, revision]);

  async function act(action, input, after) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setError('');
    try {
      await call(request, region, action, input, controller.signal);
      if (!controller.signal.aborted) {after?.(); setRevision(value => value + 1);}
    } catch (e) {
      if (!controller.signal.aborted) setError(e.message);
    } finally {
      pending.current = null; release();
    }
  }
  const disabled = loading || busy;
  const ready = selected?.status === 'Ready';
  const createValid = form.application.trim() && form.name.trim() && form.stack.trim();
  return <Container header={<Header variant="h2" description={t('Launches and updates never succeed here: the simulator runs no instance.', 'ここでは起動も更新も成功しません。シミュレーターはインスタンスを実行しません。')}
      actions={<Button iconName="refresh" disabled={disabled} onClick={() => setRevision(value => value + 1)}>{t('Refresh', '更新')}</Button>}>
      {t('Environments', '環境')} ({environments.length})</Header>}>
    <SpaceBetween size="m">
      <Alert type="info">{t('Every environment launch or update is recorded as failed after 10 seconds: the environment becomes Ready with Health Red and an ERROR event explains why.',
        '環境の起動・更新は 10 秒後に失敗として記録されます。環境は Ready かつ Health Red になり、ERROR イベントに理由が記録されます。')}</Alert>
      {error && <Alert type="error">{error}</Alert>}
      {truncated && <Alert type="warning">{t('Only the first environments are shown.', '先頭の環境のみ表示しています。')}</Alert>}
      <Checkbox checked={includeDeleted} disabled={disabled} onChange={({detail}) => setIncludeDeleted(detail.checked)}>{t('Include terminated environments', '終了済みの環境を含める')}</Checkbox>
      <Table loading={loading} loadingText={t('Loading environments', '環境を読み込んでいます')} items={environments} trackBy="id" selectionType="single"
        selectedItems={selected ? [selected] : []} onSelectionChange={({detail}) => {setSelected(detail.selectedItems[0] || null); setConfirm(false);}}
        ariaLabels={{selectionGroupLabel: t('Environments', '環境'), itemSelectionLabel: (_, item) => item.name}}
        empty={<Box textAlign="center" color="inherit">{t('No environments', '環境はありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: item => item.name},
          {id: 'application', header: t('Application', 'アプリケーション'), minWidth: 140, cell: item => item.application},
          {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: item => item.status},
          {id: 'health', header: t('Health', 'ヘルス'), minWidth: 110, cell: item => <StatusIndicator type={healthType(item.health)}>{item.health}</StatusIndicator>},
          {id: 'version', header: t('Version', 'バージョン'), minWidth: 100, cell: item => item.version || '-'},
        ]}/>
      {selected && <SpaceBetween size="s">
        <Header variant="h3">{selected.name}</Header>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Description', '説明')}><Input value={description} disabled={disabled || !ready} onChange={({detail}) => setDescription(detail.value)}/></FormField>
          <FormField label={t('Version to deploy', 'デプロイするバージョン')}><Input value={versionLabel} disabled={disabled || !ready} onChange={({detail}) => setVersionLabel(detail.value)}/></FormField>
        </SpaceBetween>
        <SpaceBetween direction="horizontal" size="s">
          <Button disabled={disabled || !ready || (!description && !versionLabel)}
            onClick={() => act('UpdateEnvironment', {EnvironmentId: selected.id, Description: description || undefined, VersionLabel: versionLabel || undefined}, () => {setDescription(''); setVersionLabel('');})}>
            {t('Update environment', '環境を更新')}</Button>
          <Button disabled={disabled || !ready} onClick={() => setConfirm(true)}>{t('Terminate environment', '環境を終了')}</Button>
        </SpaceBetween>
        {!ready && busyStatuses.includes(selected.status) && <Alert type="info">{t('Wait until the environment is Ready to update or terminate it.', '更新や終了は環境が Ready になってから行えます。')}</Alert>}
        <Table items={events} trackBy={item => item.date + item.message} variant="embedded" header={<Header variant="h3">{t('Events', 'イベント')} ({events.length})</Header>}
          empty={<Box textAlign="center" color="inherit">{t('No events', 'イベントはありません')}</Box>}
          columnDefinitions={[
            {id: 'date', header: t('Time', '時刻'), minWidth: 190, cell: item => <time dateTime={item.date}>{item.date}</time>},
            {id: 'severity', header: t('Severity', '重大度'), minWidth: 100, cell: item => <StatusIndicator type={severityType(item.severity)}>{item.severity}</StatusIndicator>},
            {id: 'message', header: t('Message', 'メッセージ'), minWidth: 320, cell: item => item.message},
          ]}/>
      </SpaceBetween>}
      <form onSubmit={event => {event.preventDefault(); if (createValid) act('CreateEnvironment', {ApplicationName: form.application.trim(), EnvironmentName: form.name.trim(), SolutionStackName: form.stack.trim(), VersionLabel: form.version.trim() || undefined}, () => setForm({application: '', name: '', stack: '', version: ''}));}}>
        <SpaceBetween size="s">
          <Header variant="h3">{t('Create environment', '環境を作成')}</Header>
          {[['application', 'Application name', 'アプリケーション名'], ['name', 'Environment name', '環境名'], ['stack', 'Solution stack name', 'ソリューションスタック名'], ['version', 'Version label (optional)', 'バージョンラベル (任意)']].map(([key, en, ja]) =>
            <FormField key={key} label={t(en, ja)}><Input value={form[key]} disabled={disabled} onChange={({detail}) => setForm(current => ({...current, [key]: detail.value}))}/></FormField>)}
          <Button variant="primary" formAction="submit" disabled={disabled || !createValid}>{t('Create environment', '環境を作成')}</Button>
        </SpaceBetween>
      </form>
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={() => setConfirm(false)} header={t('Terminate environment', '環境を終了')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={() => {setConfirm(false); act('TerminateEnvironment', {EnvironmentId: selected.id});}}>{t('Terminate', '終了')}</Button></SpaceBetween>}>
      {t('Terminate the environment ', '次の環境を終了します：') + (selected?.name || '')}
    </Modal>
  </Container>;
}
