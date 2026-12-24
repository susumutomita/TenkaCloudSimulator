import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import {importRows, importSource, mgnCall, mgnList, runAction, serverActions, serverRows} from './mgn.mjs';

// useList loads one list and drops an answer that a newer load replaced.
function useList(load) {
  const [items, setItems] = useState(null);
  const [error, setError] = useState('');
  const active = useRef(null);
  const reload = useCallback(async () => {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    try {
      const next = await load(controller.signal);
      if (active.current === controller) {setItems(next); setError('');}
    } catch (e) {
      if (active.current === controller && e.name !== 'AbortError') {setItems(current => current || []); setError(e.message);}
    }
  }, [load]);
  useEffect(() => {reload(); return () => active.current?.abort();}, [reload]);
  return {items, error, reload};
}

const actionLabels = {DisconnectFromService: ['Disconnect from service', 'サービスから切断'], MarkAsArchived: ['Mark as archived', 'アーカイブ'], DeleteSourceServer: ['Delete from service', 'サービスから削除']};

// Source servers and inventory imports of one Region. Each section keeps its
// own list error and action error; an action error stays until the next
// action of that section starts.
export default function MGNServers({region, request, onPending, t}) {
  const servers = useList(useCallback(signal => mgnList(request, region, 'DescribeSourceServers', {filters: {}}, signal), [request, region]));
  const imports = useList(useCallback(signal => mgnList(request, region, 'ListImports', {}, signal), [request, region]));
  const [selected, setSelected] = useState('');
  const [serverError, setServerError] = useState('');
  const [serverBusy, setServerBusy] = useState(false);
  const [bucket, setBucket] = useState('');
  const [key, setKey] = useState('');
  const [importError, setImportError] = useState('');
  const [importBusy, setImportBusy] = useState(false);
  const [chosenImport, setChosenImport] = useState('');
  const [errors, setErrors] = useState(null);
  const [errorsError, setErrorsError] = useState('');
  const errorsLoad = useRef(null);
  useEffect(() => () => errorsLoad.current?.abort(), []);
  const rows = serverRows(servers.items || []);
  const server = rows.find(r => r.id === selected);
  const busy = value => {onPending?.(value);};

  function act(operation) {
    return runAction({setError: setServerError, setBusy: value => {setServerBusy(value); busy(value);},
      perform: () => mgnCall(request, region, operation, {sourceServerID: server.id}), reload: servers.reload});
  }
  function startImport() {
    return runAction({setError: setImportError, setBusy: value => {setImportBusy(value); busy(value);},
      perform: () => mgnCall(request, region, 'StartImport', {s3BucketSource: importSource(bucket, key)}),
      reload: async () => {await imports.reload(); await servers.reload();}});
  }
  async function showErrors(id) {
    setChosenImport(id); setErrors(null); setErrorsError('');
    errorsLoad.current?.abort();
    const controller = new AbortController();
    errorsLoad.current = controller;
    try {
      const items = await mgnList(request, region, 'ListImportErrors', {importID: id}, controller.signal);
      if (errorsLoad.current === controller) setErrors(items);
    } catch (e) {
      if (errorsLoad.current === controller && e.name !== 'AbortError') {setErrors([]); setErrorsError(e.message);}
    }
  }

  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t(
      'Source servers come only from inventory imports. No replication agent runs, so servers stay pending installation until the team operator supplies their disk contents. Test and cutover jobs create EBS volumes but launch no instance.',
      'ソースサーバーはインベントリのインポートでのみ作成されます。レプリケーションエージェントは動作しないため、チームの運営者がディスクの内容を渡すまで、サーバーはインストール待ちのままです。テストとカットオーバーのジョブは EBS ボリュームを作りますが、インスタンスは起動しません。')}
      actions={<SpaceBetween direction="horizontal" size="xs">
        {serverActions(server?.raw).map(op => <Button key={op} disabled={serverBusy} loading={serverBusy} onClick={() => act(op)}>{t(...actionLabels[op])}</Button>)}
      </SpaceBetween>}>{t('Source servers', 'ソースサーバー')}</Header>}>
      <SpaceBetween size="s">
        {servers.error && <Alert type="error" header={t('Source servers could not be listed', 'ソースサーバーを一覧できませんでした')}>{servers.error}</Alert>}
        {serverError && <Alert type="error" header={t('The action was refused', '操作は拒否されました')}>{serverError}</Alert>}
        <SelectableTable label={t('Source servers', 'ソースサーバー')} rowName={r => r.id}
          loading={servers.items === null} loadingText={t('Loading source servers', 'ソースサーバーを読み込み中')} items={rows} trackBy="id" variant="embedded"
          selectedItems={server ? [server] : []} onSelectionChange={({detail}) => setSelected(detail.selectedItems[0]?.id || '')}
          empty={<Box textAlign="center" color="inherit">{t('No source servers. Import an inventory file to add some.', 'ソースサーバーはありません。インベントリファイルをインポートしてください。')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('User-provided ID', 'ユーザー指定 ID'), cell: r => r.name},
            {id: 'id', header: t('Source server ID', 'ソースサーバー ID'), cell: r => r.id},
            {id: 'state', header: t('Lifecycle state', 'ライフサイクル状態'), cell: r => r.state},
            {id: 'app', header: t('Application', 'アプリケーション'), cell: r => r.application},
            {id: 'archived', header: t('Archived', 'アーカイブ済み'), cell: r => r.archived ? t('Yes', 'はい') : t('No', 'いいえ')}]}/>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('Imports read a CSV file from S3 in this Region.', 'インポートはこのリージョンの S3 から CSV ファイルを読み込みます。')}>{t('Inventory imports', 'インベントリのインポート')}</Header>}>
      <SpaceBetween size="s">
        {importError && <Alert type="error" header={t('The import was refused', 'インポートは拒否されました')}>{importError}</Alert>}
        {imports.error && <Alert type="error" header={t('Imports could not be listed', 'インポートを一覧できませんでした')}>{imports.error}</Alert>}
        <SpaceBetween direction="horizontal" size="xs">
          <FormField label={t('S3 bucket', 'S3 バケット')}><Input value={bucket} onChange={({detail}) => setBucket(detail.value)}/></FormField>
          <FormField label={t('Object key (.csv)', 'オブジェクトキー (.csv)')}><Input value={key} onChange={({detail}) => setKey(detail.value)}/></FormField>
          <FormField label=" "><Button variant="primary" loading={importBusy} disabled={importBusy} onClick={startImport}>{t('Import', 'インポート')}</Button></FormField>
        </SpaceBetween>
        <SelectableTable label={t('Inventory imports', 'インベントリのインポート')} rowName={r => r.id}
          loading={imports.items === null} loadingText={t('Loading imports', 'インポートを読み込み中')} items={importRows(imports.items || [])} trackBy="id" variant="embedded"
          selectedItems={chosenImport ? [{id: chosenImport}] : []} onSelectionChange={({detail}) => detail.selectedItems[0] && showErrors(detail.selectedItems[0].id)}
          empty={<Box textAlign="center" color="inherit">{t('No imports.', 'インポートはありません。')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Import ID', 'インポート ID'), cell: r => r.id},
            {id: 'status', header: t('Status', 'ステータス'), cell: r => r.status},
            {id: 'source', header: t('Source', 'ソース'), cell: r => r.source},
            {id: 'created', header: t('Servers created', '作成したサーバー'), cell: r => r.created},
            {id: 'modified', header: t('Servers modified', '変更したサーバー'), cell: r => r.modified}]}/>
        {chosenImport && <SpaceBetween size="xs">
          {errorsError && <Alert type="error" header={t('Import errors could not be listed', 'インポートエラーを一覧できませんでした')}>{errorsError}</Alert>}
          <Table loading={errors === null} loadingText={t('Loading import errors', 'インポートエラーを読み込み中')} items={errors || []} variant="embedded"
            header={<Header variant="h3">{t('Rows that were not imported', 'インポートされなかった行')}</Header>}
            empty={<Box textAlign="center" color="inherit">{t('Every row was imported.', 'すべての行をインポートしました。')}</Box>}
            columnDefinitions={[
              {id: 'row', header: t('Row', '行'), cell: e => e.errorData?.rowNumber ?? '-'},
              {id: 'type', header: t('Type', '種類'), cell: e => e.errorType || '-'},
              {id: 'reason', header: t('Reason', '理由'), cell: e => e.errorData?.rawError || '-'}]}/>
        </SpaceBetween>}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
