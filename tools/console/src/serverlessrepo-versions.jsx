import React, {useEffect, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {listVersions} from './serverlessrepo-versions.mjs';

// Versions of one application from ListApplicationVersions, in creation order.
export default function ServerlessRepoVersions({request, region, application, t}) {
  const [versions, setVersions] = useState([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    listVersions(request, region, application, controller.signal)
      .then(rows => {if (!controller.signal.aborted) setVersions(rows);})
      .catch(e => {if (!controller.signal.aborted) {setVersions([]); setError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, application, revision]);
  return <SpaceBetween size="s">
    {error && <Alert type="error">{error}</Alert>}
    <Table items={versions} trackBy="version" wrapLines loading={loading} loadingText={t('Loading versions', 'バージョンを読み込み中')}
      ariaLabels={{tableLabel: t('Application versions', 'アプリケーションのバージョン')}}
      empty={<Box textAlign="center" color="inherit">{t('This application has no versions.', 'このアプリケーションにバージョンはありません。')}</Box>}
      header={<Header variant="h2" counter={'(' + versions.length + ')'}
        description={t('From ListApplicationVersions, oldest first. A version is stored metadata; nothing is deployed.',
          'ListApplicationVersions の結果（古い順）です。バージョンは保存されたメタデータで、デプロイはされません。')}
        actions={<Button iconName="refresh" disabled={loading} ariaLabel={t('Refresh versions', 'バージョンを更新')}
          onClick={() => setRevision(value => value + 1)}/>}>{t('Versions', 'バージョン')}</Header>}
      columnDefinitions={[
        {id: 'version', header: t('Version', 'バージョン'), minWidth: 160, cell: v => <span className="catalog-key">{v.version}</span>, isRowHeader: true},
        {id: 'created', header: t('Created', '作成日時'), minWidth: 240, cell: v => v.created},
        {id: 'source', header: t('Source code', 'ソースコード'), minWidth: 240, cell: v => v.source ? <span className="catalog-key">{v.source}</span> : '-'},
      ]}/>
  </SpaceBetween>;
}
