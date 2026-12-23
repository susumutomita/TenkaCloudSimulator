import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {AuroraView, validSecretArn, validSnapshotName} from './aurora.mjs';

// Aurora DB clusters of the Region, the snapshots of the selected cluster and
// a statement runner for the RDS Data API's local SQL subset.
export default function Aurora({region, request, t}) {
  const view = useRef(null);
  const [state, setState] = useState(null);
  const [secret, setSecret] = useState('');
  const [sql, setSql] = useState('');
  const [snapshot, setSnapshot] = useState('');
  useEffect(() => {
    const current = new AuroraView(request, region, setState);
    view.current = current;
    setState(current.state);
    current.load();
    return () => current.dispose();
  }, [request, region]);
  if (!state) return null;
  const cluster = state.clusters?.find(row => row.id === state.selected);
  return <SpaceBetween size="l">
    <Alert type="info">{t('ExecuteStatement runs one statement of the simulator\'s local SQL subset (CREATE TABLE, DROP TABLE, INSERT, SELECT, UPDATE, DELETE), not MySQL or PostgreSQL. The cluster must be available, have the Data API enabled and an available writer, and the secret must name its master user. Snapshots hold the cluster configuration, not its tables.',
      'ExecuteStatement はシミュレーター独自の SQL サブセット（CREATE TABLE、DROP TABLE、INSERT、SELECT、UPDATE、DELETE）の文を 1 つ実行します。MySQL や PostgreSQL ではありません。クラスターが利用可能で Data API が有効、ライターが利用可能であり、シークレットがマスターユーザーを指している必要があります。スナップショットはクラスターの設定を保持し、テーブルは保持しません。')}</Alert>
    <Container header={<Header variant="h2" counter={state.clusters ? '(' + state.clusters.length + ')' : undefined}
      actions={<Button iconName="refresh" disabled={state.running || state.snapshotting} onClick={() => view.current.load()}>{t('Refresh', '更新')}</Button>}>{t('Aurora DB clusters', 'Aurora DB クラスター')}</Header>}>
      <SpaceBetween size="m">
        {state.listError && <Alert type="error">{state.listError}</Alert>}
        <SelectableTable label={t('Aurora DB clusters', 'Aurora DB クラスター')} rowName={row => row.id}
          items={state.clusters || []} loading={state.clusters === null} trackBy="id" variant="embedded"
          selectedItems={cluster ? [cluster] : []}
          onSelectionChange={e => {if (!state.running && !state.snapshotting) view.current.select(e.detail.selectedItems[0].id);}}
          empty={t('No Aurora DB clusters', 'Aurora DB クラスターはありません')}
          columnDefinitions={[{id: 'id', header: t('Identifier', '識別子'), minWidth: 180, cell: row => row.id},
            {id: 'engine', header: t('Engine', 'エンジン'), minWidth: 150, cell: row => row.engine + (row.version ? ' ' + row.version : '')},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: row => row.status},
            {id: 'data', header: t('Data API', 'Data API'), minWidth: 100, cell: row => row.dataApi ? t('Enabled', '有効') : t('Disabled', '無効')},
            {id: 'members', header: t('Instances', 'インスタンス'), minWidth: 200, cell: row => row.members.map(m => m.id + (m.writer ? ' (' + t('writer', 'ライター') + ')' : '')).join(', ') || '-'}]}/>
      </SpaceBetween>
    </Container>
    {cluster && <Container header={<Header variant="h2" counter={state.snapshots ? '(' + state.snapshots.length + ')' : undefined}>{t('Snapshots of ', 'スナップショット: ')}{cluster.id}</Header>}>
      <SpaceBetween size="m">
        {state.snapshotError && <Alert type="error">{state.snapshotError}</Alert>}
        <Table items={state.snapshots || []} loading={state.snapshots === null} trackBy="id" variant="embedded" empty={t('No snapshots', 'スナップショットはありません')}
          columnDefinitions={[{id: 'id', header: t('Identifier', '識別子'), minWidth: 180, cell: row => row.id},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 110, cell: row => row.status + ' (' + row.progress + '%)'},
            {id: 'created', header: t('Created', '作成日時'), minWidth: 220, cell: row => row.created}]}/>
        <form onSubmit={e => {e.preventDefault(); view.current.snapshot(snapshot);}}>
          <SpaceBetween size="s" direction="horizontal">
            <FormField label={t('Snapshot identifier', 'スナップショット識別子')} errorText={snapshot && !validSnapshotName(snapshot) ? t('1 to 63 letters, digits or hyphens, first a letter.', '英字で始まる 1〜63 文字の英数字またはハイフンにしてください。') : undefined}>
              <Input value={snapshot} disabled={state.snapshotting} onChange={e => setSnapshot(e.detail.value)}/></FormField>
            <Button formAction="submit" disabled={state.snapshotting || state.running || !validSnapshotName(snapshot)}>{t('Take snapshot', 'スナップショットを作成')}</Button>
          </SpaceBetween>
        </form>
        {state.snapshotRequestError && <Alert type="error">{state.snapshotRequestError}</Alert>}
        {state.snapshotMessage && <Alert type="success">{t('Snapshot started: ', 'スナップショットを開始しました: ')}{state.snapshotMessage}</Alert>}
      </SpaceBetween>
    </Container>}
    {cluster && <Container header={<Header variant="h2">{t('Run a statement on ', '文を実行: ')}{cluster.id}</Header>}>
      <form onSubmit={e => {e.preventDefault(); view.current.run(secret, sql);}}>
        <SpaceBetween size="m">
          <FormField label={t('Secret ARN', 'シークレット ARN')} errorText={secret && !validSecretArn(secret) ? t('Enter a Secrets Manager secret ARN.', 'Secrets Manager のシークレット ARN を入力してください。') : undefined}>
            <Input value={secret} disabled={state.running} onChange={e => setSecret(e.detail.value)}/></FormField>
          <FormField label="SQL"><Textarea value={sql} rows={4} disabled={state.running} onChange={e => setSql(e.detail.value)}/></FormField>
          {state.sqlError && <Alert type="error">{state.sqlError}</Alert>}
          <Button formAction="submit" variant="primary" disabled={state.running || state.snapshotting || !validSecretArn(secret) || !sql.trim()}>{t('Run', '実行')}</Button>
          {state.result && (state.result.columns.length ?
            <Table items={state.result.rows.map((cells, index) => ({index, cells}))} trackBy="index" variant="embedded" empty={t('No rows', '行はありません')}
              columnDefinitions={state.result.columns.map((name, i) => ({id: String(i), header: name, minWidth: 100, cell: row => row.cells[i]}))}/> :
            <Alert type="success">{t('Rows changed: ', '変更された行数: ')}{state.result.updated}</Alert>)}
        </SpaceBetween>
      </form>
    </Container>}
  </SpaceBetween>;
}
