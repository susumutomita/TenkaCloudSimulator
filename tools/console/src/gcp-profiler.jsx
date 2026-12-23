import React, {useContext, useEffect, useMemo, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ContentLayout from '@cloudscape-design/components/content-layout';
import Header from '@cloudscape-design/components/header';
import Link from '@cloudscape-design/components/link';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {GCPConsoleContext} from './gcp-console-shell.jsx';
import {cloudProfiler} from './gcp-profiler.mjs';

const firstPage = {tokens: ['']};

export default function GCPProfilerView({request, capability}) {
  const {t} = useLocale();
  const shell = useContext(GCPConsoleContext);
  const api = useMemo(() => cloudProfiler(request, capability), [request, capability]);
  // The tokens of the pages up to the shown one. A new object reads the page again.
  const [page, setPage] = useState(firstPage);
  const [result, setResult] = useState(null), [error, setError] = useState('');
  const token = page.tokens[page.tokens.length - 1], loading = !result && !error;

  useEffect(() => {
    const handle = new AbortController();
    setResult(null); setError('');
    api.list(token, handle.signal).then(
      value => { if (!handle.signal.aborted) setResult(value); },
      cause => { if (!handle.signal.aborted) setError(cause.message); });
    return () => handle.abort();
  }, [api, page]);
  useEffect(() => { shell?.setProject(capability.project); }, [shell, capability.project]);
  useEffect(() => shell?.registerNavigation(() => setPage({...firstPage})), [shell]);

  const next = result?.nextPageToken;
  const columns = [
    {id: 'type', header: t('Profile type', 'プロファイルの種類'), cell: row => row.type},
    {id: 'target', header: t('Service', 'サービス'), minWidth: 180, cell: row => <span style={{overflowWrap: 'anywhere'}}>{row.target}</span>},
    {id: 'startTime', header: t('Start time', '開始時刻'), minWidth: 230, cell: row => row.startTime},
    {id: 'size', header: t('Size (gzip bytes)', 'サイズ（gzip、バイト）'), cell: row => row.size.toLocaleString('en')},
    {id: 'labels', header: t('Deployment labels', 'デプロイのラベル'), cell: row => <span style={{overflowWrap: 'anywhere'}}>
      {Object.entries(row.labels).map(([name, value]) => name + '=' + value).join(', ') || '—'}</span>},
    {id: 'id', header: t('Profile ID', 'プロファイル ID'), cell: row => <code style={{overflowWrap: 'anywhere'}}>{row.id}</code>},
  ];
  return <ContentLayout header={<Header variant="h1"
    description={t('Profiles collected by agents or uploaded offline. Read the profile bytes through the SDK or API reference.', 'エージェントが収集した、またはオフラインで登録されたプロファイルです。中身は SDK または API リファレンスで取得してください。')}
    actions={<Link href={capability.reference}>{t('API reference', 'API リファレンス')}</Link>}>{t('Profiles', 'プロファイル')}</Header>}>
    <SpaceBetween size="l">
      {error && <Alert type="error" header={t('Could not load profiles', 'プロファイルを取得できませんでした')}>{error}</Alert>}
      <Table items={result?.profiles ?? []} trackBy="name" columnDefinitions={columns} wrapLines
        loading={loading} loadingText={t('Loading profiles', 'プロファイルを読み込み中')}
        header={<Header variant="h2" counter={result ? '(' + result.profiles.length + (next ? '+' : '') + ')' : undefined}
          description={t('Newest start time first', '開始時刻の新しい順')}
          actions={<Button iconName="refresh" disabled={loading} onClick={() => setPage({...page})}>{t('Refresh profiles', 'プロファイルを更新')}</Button>}>
          {t('Collected profiles', '収集済みのプロファイル')}
        </Header>}
        empty={<Box textAlign="center">{error ? t('No profiles loaded.', 'プロファイルは読み込まれていません。') : t('No collected profiles.', '収集済みのプロファイルはありません。')}</Box>}
        footer={<SpaceBetween direction="horizontal" size="s">
          <Button disabled={loading || page.tokens.length === 1} onClick={() => setPage({tokens: page.tokens.slice(0, -1)})}>{t('Previous page', '前のページ')}</Button>
          <Box>{t('Page', 'ページ')} {page.tokens.length}</Box>
          <Button disabled={loading || !next} onClick={() => setPage({tokens: [...page.tokens, next]})}>{t('Next page', '次のページ')}</Button>
        </SpaceBetween>}/>
    </SpaceBetween>
  </ContentLayout>;
}
