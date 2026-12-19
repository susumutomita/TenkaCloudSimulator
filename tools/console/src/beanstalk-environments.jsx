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
import {busyStatuses, call, describeSettings, eventsOf, healthType, isProperty, listEnvironments, listTemplates, sameTemplate, selectionLoader, severityType} from './beanstalk-environments.mjs';

const optionColumns = t => [
  {id: 'namespace', header: t('Namespace', '名前空間'), minWidth: 220, cell: item => item.namespace},
  {id: 'name', header: t('Option', 'オプション'), minWidth: 160, cell: item => item.name},
  {id: 'value', header: t('Value', '値'), minWidth: 140, cell: item => item.value === '' ? '-' : item.value},
];


export default function BeanstalkEnvironments({request, region, t, busy, write}) {
  const [environments, setEnvironments] = useState([]);
  const [events, setEvents] = useState([]);
  const [truncated, setTruncated] = useState(false);
  const [selected, setSelected] = useState(null);
  const [includeDeleted, setIncludeDeleted] = useState(false);
  const [revision, setRevision] = useState(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [form, setForm] = useState({application: '', name: '', stack: '', template: '', version: ''});
  const [description, setDescription] = useState('');
  const [versionLabel, setVersionLabel] = useState('');
  const [confirm, setConfirm] = useState(false);
  const [configuration, setConfiguration] = useState(null);
  const [configurationError, setConfigurationError] = useState('');
  const pending = useRef(null);
  const configurationLoader = useRef(null);
  if (!configurationLoader.current) configurationLoader.current = selectionLoader((target, signal) => describeSettings(request, region, target, signal));
  useEffect(() => () => {pending.current?.abort(); configurationLoader.current.cancel();}, []);
  // The configuration of the selected environment; a terminated one has none.
  const configurationKey = selected && selected.status !== 'Terminated' ? `${selected.id}/${revision}` : '';
  useEffect(() => {
    setConfigurationError('');
    configurationLoader.current.select(configurationKey && {application: selected.application, name: selected.name}, setConfiguration, e => setConfigurationError(e.message));
  }, [configurationKey]);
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
    eventsOf(request, region, selected, controller.signal)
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
  // Exactly one of a solution stack and a configuration template.
  const createValid = form.application.trim() && form.name.trim() && !form.stack.trim() !== !form.template.trim();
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
        {configurationError && <Alert type="error">{configurationError}</Alert>}
        {selected.status !== 'Terminated' && <Table items={configuration?.options || []} loading={!configuration && !configurationError} loadingText={t('Loading configuration', '構成を読み込んでいます')}
          trackBy={item => item.namespace + '/' + item.name} variant="embedded"
          header={<Header variant="h3" description={t('Stored when the environment was created. Configuration updates are deployed and fail like every deployment, so these values do not change.', '環境作成時に保存された構成です。構成の更新はほかのデプロイと同様に失敗するため、この値は変わりません。')}>
            {t('Configuration', '構成')}</Header>}
          empty={<Box textAlign="center" color="inherit">{t('No configuration', '構成はありません')}</Box>} columnDefinitions={optionColumns(t)}/>}
      </SpaceBetween>}
      <form onSubmit={event => {event.preventDefault(); if (createValid) act('CreateEnvironment', {ApplicationName: form.application.trim(), EnvironmentName: form.name.trim(), SolutionStackName: form.stack.trim() || undefined, TemplateName: form.template.trim() || undefined, VersionLabel: form.version.trim() || undefined}, () => setForm({application: '', name: '', stack: '', template: '', version: ''}));}}>
        <SpaceBetween size="s">
          <Header variant="h3">{t('Create environment', '環境を作成')}</Header>
          {[['application', 'Application name', 'アプリケーション名'], ['name', 'Environment name', '環境名'], ['stack', 'Solution stack name', 'ソリューションスタック名'], ['template', 'Configuration template (instead of a solution stack)', '構成テンプレート (ソリューションスタックの代わり)'], ['version', 'Version label (optional)', 'バージョンラベル (任意)']].map(([key, en, ja]) =>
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

// Configuration templates of the Region's applications and their option settings.
export function BeanstalkTemplates({request, region, t, busy, write}) {
  const [templates, setTemplates] = useState([]);
  const [listError, setListError] = useState('');
  const [loading, setLoading] = useState(true);
  const [revision, setRevision] = useState(0);
  const [selected, setSelected] = useState(null);
  const [detail, setDetail] = useState(null);
  const [detailError, setDetailError] = useState('');
  const [actionError, setActionError] = useState('');
  const [option, setOption] = useState({namespace: '', name: '', value: ''});
  const [form, setForm] = useState({application: '', name: '', stack: '', source: ''});
  const [confirm, setConfirm] = useState(false);
  const pending = useRef(null);
  const loader = useRef(null);
  if (!loader.current) loader.current = selectionLoader((target, signal) => describeSettings(request, region, target, signal));
  useEffect(() => () => {pending.current?.abort(); loader.current.cancel();}, []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setListError('');
    listTemplates(request, region, controller.signal)
      .then(items => {
        if (controller.signal.aborted) return;
        setTemplates(items);
        setSelected(current => items.find(item => item.key === current?.key) || null);
      })
      .catch(e => {if (!controller.signal.aborted) {setTemplates([]); setListError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, revision]);
  const detailKey = selected ? `${selected.key}#${revision}` : '';
  useEffect(() => {
    setDetailError('');
    loader.current.select(detailKey && {application: selected.application, template: selected.template}, setDetail, e => setDetailError(e.message));
  }, [detailKey]);

  async function act(action, input, after) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setActionError('');
    try {
      await call(request, region, action, input, controller.signal);
      if (!controller.signal.aborted) {after?.(); setRevision(value => value + 1);}
    } catch (e) {
      if (!controller.signal.aborted) setActionError(e.message);
    } finally {
      pending.current = null; release();
    }
  }
  const disabled = loading || busy;
  // Writes use only settings loaded for the template that is selected now.
  const current = sameTemplate(detail, selected) ? detail : null;
  const target = current && {ApplicationName: current.application, TemplateName: current.template};
  const optionValid = option.namespace.trim() && option.name.trim();
  const createValid = form.application.trim() && form.name.trim() && (form.stack.trim() ? !form.source.trim() : form.source.trim());
  return <Container header={<Header variant="h2" description={t('Templates hold option settings for new environments. The simulator serves a fixed set of general options and environment properties; nothing is applied to a running instance.', 'テンプレートは新しい環境のオプション設定を保持します。シミュレーターは一般オプションと環境プロパティの固定セットのみを扱い、実行中のインスタンスには何も適用しません。')}
      actions={<Button iconName="refresh" disabled={disabled} onClick={() => setRevision(value => value + 1)}>{t('Refresh', '更新')}</Button>}>
      {t('Configuration templates', '構成テンプレート')} ({templates.length})</Header>}>
    <SpaceBetween size="m">
      {listError && <Alert type="error">{listError}</Alert>}
      {actionError && <Alert type="error">{actionError}</Alert>}
      <Table loading={loading} loadingText={t('Loading templates', 'テンプレートを読み込んでいます')} items={templates} trackBy="key" selectionType="single"
        selectedItems={selected ? [selected] : []} onSelectionChange={({detail: change}) => {setSelected(change.selectedItems[0] || null); setConfirm(false);}}
        ariaLabels={{selectionGroupLabel: t('Configuration templates', '構成テンプレート'), itemSelectionLabel: (_, item) => item.key}}
        empty={<Box textAlign="center" color="inherit">{t('No configuration templates', '構成テンプレートはありません')}</Box>}
        columnDefinitions={[
          {id: 'template', header: t('Template', 'テンプレート'), minWidth: 160, cell: item => item.template},
          {id: 'application', header: t('Application', 'アプリケーション'), minWidth: 160, cell: item => item.application},
        ]}/>
      {selected && <SpaceBetween size="s">
        <Header variant="h3" description={current ? current.stack : ''}>{selected.key}</Header>
        {detailError && <Alert type="error">{detailError}</Alert>}
        <Table items={current?.options || []} loading={!current && !detailError} loadingText={t('Loading settings', '設定を読み込んでいます')} variant="embedded"
          trackBy={item => item.namespace + '/' + item.name} header={<Header variant="h3">{t('Option settings', 'オプション設定')}</Header>}
          empty={<Box textAlign="center" color="inherit">{t('No settings', '設定はありません')}</Box>}
          columnDefinitions={[...optionColumns(t), {id: 'remove', header: t('Remove', '削除'), minWidth: 120, cell: item =>
            <Button variant="inline-link" disabled={disabled || !target} onClick={() => act('UpdateConfigurationTemplate', {...target, OptionsToRemove: [{Namespace: item.namespace, OptionName: item.name}]})}>
              {isProperty(item) ? t('Remove', '削除') : t('Reset', '既定値に戻す')}</Button>}]}/>
        <SpaceBetween direction="horizontal" size="s">
          {[['namespace', 'Namespace', '名前空間'], ['name', 'Option name', 'オプション名'], ['value', 'Value', '値']].map(([key, en, ja]) =>
            <FormField key={key} label={t(en, ja)}><Input value={option[key]} disabled={disabled || !target} onChange={({detail: change}) => setOption(value => ({...value, [key]: change.value}))}/></FormField>)}
        </SpaceBetween>
        <SpaceBetween direction="horizontal" size="s">
          <Button disabled={disabled || !target || !optionValid}
            onClick={() => act('UpdateConfigurationTemplate', {...target, OptionSettings: [{Namespace: option.namespace.trim(), OptionName: option.name.trim(), Value: option.value}]}, () => setOption({namespace: '', name: '', value: ''}))}>
            {t('Set option', 'オプションを設定')}</Button>
          <Button disabled={disabled || !target} onClick={() => setConfirm(true)}>{t('Delete template', 'テンプレートを削除')}</Button>
        </SpaceBetween>
      </SpaceBetween>}
      <form onSubmit={event => {event.preventDefault(); if (createValid) act('CreateConfigurationTemplate', {ApplicationName: form.application.trim(), TemplateName: form.name.trim(),
        SolutionStackName: form.stack.trim() || undefined, SourceConfiguration: form.source.trim() ? {TemplateName: form.source.trim()} : undefined}, () => setForm({application: '', name: '', stack: '', source: ''}));}}>
        <SpaceBetween size="s">
          <Header variant="h3" description={t('Give a solution stack name or the name of a template of the same application to copy.', 'ソリューションスタック名か、コピー元となる同じアプリケーションのテンプレート名のどちらかを指定します。')}>{t('Create configuration template', '構成テンプレートを作成')}</Header>
          {[['application', 'Application name', 'アプリケーション名'], ['name', 'Template name', 'テンプレート名'], ['stack', 'Solution stack name', 'ソリューションスタック名'], ['source', 'Copy from template', 'コピー元テンプレート']].map(([key, en, ja]) =>
            <FormField key={key} label={t(en, ja)}><Input value={form[key]} disabled={disabled} onChange={({detail: change}) => setForm(value => ({...value, [key]: change.value}))}/></FormField>)}
          <Button variant="primary" formAction="submit" disabled={disabled || !createValid}>{t('Create template', 'テンプレートを作成')}</Button>
        </SpaceBetween>
      </form>
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={() => setConfirm(false)} header={t('Delete template', 'テンプレートを削除')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" disabled={!target} onClick={() => {setConfirm(false); act('DeleteConfigurationTemplate', target, () => setSelected(null));}}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {t('Delete the configuration template ', '次の構成テンプレートを削除します：') + (selected?.key || '')}
    </Modal>
  </Container>;
}
