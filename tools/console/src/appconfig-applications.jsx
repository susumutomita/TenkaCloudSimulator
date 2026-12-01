import React, {useCallback, useLayoutEffect, useMemo, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Tabs from '@cloudscape-design/components/tabs';
import {useLocale} from './i18n.jsx';
import {appConfigApplicationLabel, appConfigApplicationsAvailable, appConfigApplicationsClient, appConfigReadSequence, appendAppConfigPage} from './appconfig-applications.mjs';

export default function AppConfigApplications({request, capabilities, authenticationRequired, region, principal, origin = globalThis.location?.origin}) {
  const {t} = useLocale();
  if (!appConfigApplicationsAvailable(capabilities, authenticationRequired, region, principal, origin)) return (
    <Alert type="warning" header={t('AppConfig applications unavailable', 'AppConfig アプリケーションを表示できません')}>
      {t('Use a normal signed-in local operator session in a supported Region.', '対応するリージョンで、通常のローカル運営者セッションにサインインしてください。')}
    </Alert>
  );
  // A different authenticated selection or Region does not render even one
  // frame of the preceding scope's inventory while an effect retires reads.
  return <ApplicationsPane key={JSON.stringify([origin, principal, region])}
    request={request} capabilities={capabilities} authenticationRequired={authenticationRequired}
    region={region} principal={principal} origin={origin}/>;
}

function ApplicationsPane({request, capabilities, authenticationRequired, region, principal, origin}) {
  const {t} = useLocale();
  const [sequence] = useState(appConfigReadSequence);
  const [view, setView] = useState({applications:null, selected:'', detail:null, tab:'environments', busy:true, error:''});
  const api = useMemo(() => appConfigApplicationsClient({request, capabilities, authenticationRequired, region, principal, origin}),
    [request, capabilities, authenticationRequired, region, principal, origin]);

  const run = useCallback(async (initial, read) => {
    const current = sequence.begin();
    setView(old => ({...old, ...initial, busy:true, error:''}));
    try {
      const update = await read(current.signal);
      if (current.active()) setView(old => ({...old, ...update, busy:false}));
    } catch (cause) {
      if (current.active()) setView(old => ({...old, busy:false, error:cause.message}));
    }
  }, [sequence]);

  const browse = useCallback(previous => run(
    {applications:previous, selected:'', detail:null, tab:'environments'}, async signal => ({
      applications:appendAppConfigPage(previous, await api.applications(previous?.next ?? '', signal)),
    })), [api, run]);

  useLayoutEffect(() => {
    browse(null);
    return sequence.cancel;
  }, [browse, sequence]);

  function back() {
    sequence.cancel();
    setView(old => ({...old, selected:'', detail:null, tab:'environments', busy:false, error:''}));
  }

  function open(row) {
    run({selected:row.id, detail:null, tab:'environments'}, async signal => {
      const {application, environments, profiles} = await api.open(row, signal);
      return {detail:{application, environments:appendAppConfigPage(null, environments), profiles:appendAppConfigPage(null, profiles)}};
    });
  }

  function moreChildren(kind) {
    const detail = view.detail, previous = detail?.[kind];
    if (!previous?.next || view.busy) return;
    run({}, async signal => ({detail:{...detail,
      [kind]:appendAppConfigPage(previous, await api.childPage(detail.application, kind, previous.next, signal)),
    }}));
  }

  const names = t('Name', '名前'), description = t('Description', '説明');
  const id = {id:'id', header:'ID', cell:row => <code className="resource-identifier">{row.id}</code>};
  const title = t('AppConfig applications', 'AppConfig アプリケーション');
  const environments = t('Environments', '環境'), profiles = t('Configuration profiles', '設定プロファイル');
  const applications = view.applications;
  const detail = view.detail;

  function detailsTable(kind, label, columns, empty, more) {
    const children = detail[kind];
    return <SpaceBetween size="s">
      <Table ariaLabels={{tableLabel:label}} trackBy="id" items={children.items} columnDefinitions={[
        {id:'name', header:names, cell:row => row.name}, id, ...columns,
      ]} empty={<Box textAlign="center">{empty}</Box>}/>
      {!!children.next && <Button disabled={view.busy} onClick={() => moreChildren(kind)}>{more}</Button>}
    </SpaceBetween>;
  }

  return <ContentLayout header={<Header variant="h1" description={region} actions={view.selected ?
    <Button onClick={back}>{t('Back to applications', 'アプリケーション一覧に戻る')}</Button> :
    <Button disabled={view.busy} onClick={() => browse(null)}>{t('Refresh applications', 'アプリケーション一覧を更新')}</Button>
  }>{title}</Header>}>
    <SpaceBetween size="l">
      <Alert type="info">{t('Read-only local definitions. Configuration contents are not read or deployed.', 'ローカルに保存された定義を参照します。設定内容の読み取りやデプロイには対応していません。')}</Alert>
      {!!view.error && <Alert type="error" header={t('Could not load AppConfig data', 'AppConfig データを取得できませんでした')}>{view.error}</Alert>}
      {view.busy && <Box role="status">{t('Loading AppConfig data…', 'AppConfig データを読み込み中…')}</Box>}
      {!view.selected && applications && <>
        <Table ariaLabels={{tableLabel:title}} trackBy="id" items={applications.items} columnDefinitions={[
          {id:'name', header:names, cell:row => {
            const label = appConfigApplicationLabel(row);
            return <Button variant="inline-link" onClick={() => open(row)}
              ariaLabel={t('View application', 'アプリケーションを表示') + ' ' + label.identity}>{label.text}</Button>;
          }},
          id, {id:'description', header:description, cell:row => row.description || '—'},
        ]} empty={<Box textAlign="center">{t('No applications in this Region', 'このリージョンにアプリケーションはありません')}</Box>}/>
        {!!applications.next && <Button disabled={view.busy} onClick={() => browse(applications)}>
          {t('Load more applications', 'さらにアプリケーションを読み込む')}
        </Button>}
      </>}
      {detail && <Container header={<Header variant="h2">{appConfigApplicationLabel(detail.application).text}</Header>}>
        <SpaceBetween size="m">
          <KeyValuePairs columns={2} items={[
            {label:t('Application ID', 'アプリケーション ID'), value:<code className="resource-identifier">{detail.application.id}</code>},
            {label:description, value:detail.application.description || '—'},
          ]}/>
          <Tabs activeTabId={view.tab} onChange={({detail:{activeTabId}}) => setView(old => ({...old, tab:activeTabId}))} tabs={[
            {id:'environments', label:environments, content:detailsTable('environments', environments,
              [{id:'state', header:t('State', '状態'), cell:row => row.state}], t('No environments', '環境はありません'),
              t('Load more environments', 'さらに環境を読み込む'))},
            {id:'profiles', label:profiles, content:detailsTable('profiles', profiles,
              [{id:'type', header:t('Type', 'タイプ'), cell:row => row.type || '—'},
                {id:'location', header:t('Location URI', 'ロケーション URI'), cell:row => <code className="resource-identifier">{row.location}</code>}],
              t('No configuration profiles', '設定プロファイルはありません'), t('Load more configuration profiles', 'さらに設定プロファイルを読み込む'))},
          ]}/>
        </SpaceBetween>
      </Container>}
    </SpaceBetween>
  </ContentLayout>;
}
