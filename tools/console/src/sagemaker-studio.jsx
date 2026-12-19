import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {collectPages, domainRows, projectRows} from './sagemaker-studio.mjs';

// Read-only overview of stored SageMaker projects and domain connection
// metadata. Creating and editing stay in the generic resource tabs below.
export default function SageMakerStudio({region, call, projects, domains}) {
  const {t} = useLocale();
  const [view, setView] = useState(null);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const epoch = useRef(0);
  useEffect(() => () => {epoch.current++;}, []);
  async function refresh() {
    const mine = ++epoch.current;
    setBusy(true); setError('');
    try {
      const listedProjects = await collectPages(input => call(projects.list, input), projects.list);
      const listedDomains = await collectPages(input => call(domains.list, input), domains.list);
      const described = {}, failures = {};
      for (const item of listedDomains.rows) {
        try {described[item.DomainId] = await call(domains.read, {[domains.read.lookup]: item.DomainId});} catch (err) {failures[item.DomainId] = err.message;}
      }
      if (epoch.current === mine) setView({projects: listedProjects, domains: listedDomains, rows: domainRows(listedDomains.rows, described, failures)});
    } catch (err) {
      if (epoch.current === mine) {setView(null); setError(err.message);}
    } finally {
      if (epoch.current === mine) setBusy(false);
    }
  }
  useEffect(() => {refresh();}, [region]);
  const incomplete = view && (!view.projects.complete || !view.domains.complete);
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" ariaLabel={t('Refresh', '更新')} loading={busy} onClick={refresh}/>}
    description={t('Stored metadata only: no Studio application, user profile, file system or provisioned product exists, and nothing runs.', '保存されたメタデータのみです。Studio アプリケーション、ユーザープロファイル、ファイルシステム、プロビジョニング済み製品は存在せず、何も実行されません。')}>{t('Projects and domains', 'プロジェクトとドメイン')}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error">{error}</Alert>}
      {incomplete && <Alert type="warning">{t('The list stopped before its last page; use the resource tabs to continue.', '最後のページの前で一覧が止まりました。リソースタブで続きを確認してください。')}</Alert>}
      <Table variant="embedded" loading={busy && !view} items={view ? projectRows(view.projects.rows) : []} trackBy="name"
        header={<Header variant="h3" counter={view ? '(' + view.projects.rows.length + ')' : undefined}>{t('Projects', 'プロジェクト')}</Header>}
        empty={<Box textAlign="center">{t('No projects', 'プロジェクトなし')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: r => r.name, minWidth: 160},
          {id: 'id', header: t('Project ID', 'プロジェクト ID'), cell: r => r.id, minWidth: 160},
          {id: 'status', header: t('Status', 'ステータス'), cell: r => r.status, minWidth: 160},
          {id: 'description', header: t('Description', '説明'), cell: r => r.description || '-', minWidth: 200},
        ]}/>
      <Table variant="embedded" loading={busy && !view} items={view ? view.rows : []} trackBy="id"
        header={<Header variant="h3" counter={view ? '(' + view.domains.rows.length + ')' : undefined}>{t('Domains and connection metadata', 'ドメインと接続メタデータ')}</Header>}
        empty={<Box textAlign="center">{t('No domains', 'ドメインなし')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: r => r.name, minWidth: 140},
          {id: 'id', header: t('Domain ID', 'ドメイン ID'), cell: r => r.id, minWidth: 160},
          {id: 'status', header: t('Status', 'ステータス'), cell: r => r.status, minWidth: 110},
          {id: 'vpc', header: t('VPC', 'VPC'), cell: r => r.unavailable ? t('Unavailable', '取得不可') + (r.error ? ': ' + r.error : '') : r.vpc || '-', minWidth: 140},
          {id: 'subnets', header: t('Subnets', 'サブネット'), cell: r => r.subnets || '-', minWidth: 160},
          {id: 'access', header: t('App network access', 'アプリのネットワークアクセス'), cell: r => r.access || '-', minWidth: 180},
        ]}/>
    </SpaceBetween>
  </Container>;
}
