import React, {useEffect, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {listDestinations} from './appfabric-destinations.mjs';

// Ingestion destinations of one ingestion from ListIngestionDestinations and
// GetIngestionDestination, with the outcome of the last delivery to each.
export default function AppFabricDestinations({request, region, ingestion, t}) {
  const [rows, setRows] = useState([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    listDestinations(request, region, ingestion, controller.signal)
      .then(next => {if (!controller.signal.aborted) setRows(next);})
      .catch(e => {if (!controller.signal.aborted) {setRows([]); setError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, ingestion, revision]);
  return <SpaceBetween size="s">
    {error && <Alert type="error">{error}</Alert>}
    <Table items={rows} trackBy="arn" wrapLines loading={loading} loadingText={t('Loading destinations', '送信先を読み込み中')}
      ariaLabels={{tableLabel: t('Ingestion destinations', 'インジェスチョンの送信先')}}
      empty={<Box textAlign="center" color="inherit">{t('This ingestion has no destinations.', 'このインジェスチョンに送信先はありません。')}</Box>}
      header={<Header variant="h2" counter={'(' + rows.length + ')'}
        description={t('Starting the ingestion delivers the audit records supplied by the simulator operator to Amazon S3 as raw JSON. A destination has no status until then.',
          'インジェスチョンを開始すると、シミュレーターのオペレーターが渡した監査レコードを raw の JSON で Amazon S3 に配信します。それまで送信先にステータスはありません。')}
        actions={<Button iconName="refresh" disabled={loading} ariaLabel={t('Refresh destinations', '送信先を更新')}
          onClick={() => setRevision(value => value + 1)}/>}>{t('Destinations', '送信先')}</Header>}
      columnDefinitions={[
        {id: 'id', header: t('Destination', '送信先'), minWidth: 280, cell: d => <span className="catalog-key">{d.id}</span>, isRowHeader: true},
        {id: 'target', header: t('Target', 'ターゲット'), minWidth: 180, cell: d => d.target},
        {id: 'name', header: t('Bucket or stream', 'バケットまたはストリーム'), minWidth: 200, cell: d => <span className="catalog-key">{d.name}</span>},
        {id: 'schema', header: t('Schema', 'スキーマ'), minWidth: 100, cell: d => d.schema},
        {id: 'format', header: t('Format', '形式'), minWidth: 100, cell: d => d.format},
        {id: 'status', header: t('Status', 'ステータス'), minWidth: 200, cell: d => d.reason ? d.status + ': ' + d.reason : d.status || '-'},
      ]}/>
  </SpaceBetween>;
}
