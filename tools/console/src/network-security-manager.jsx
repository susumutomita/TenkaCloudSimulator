import React, {useEffect, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {listResources, listStatuses, listVersions} from './network-security-manager.mjs';

// Reads again when a dependency changes. An answer to an earlier read is dropped,
// so rows are never shown under another selection.
function useRead(read, dependencies) {
  const [state, setState] = useState({rows: [], error: '', loading: false});
  useEffect(() => {
    if (!read) {setState({rows: [], error: '', loading: false}); return;}
    const controller = new AbortController();
    setState({rows: [], error: '', loading: true});
    read(controller.signal).then(rows => ({rows, error: '', loading: false}), error => ({rows: [], error: error.message, loading: false}))
      .then(next => {if (!controller.signal.aborted) setState(next);});
    return () => controller.abort();
  }, dependencies);
  return state;
}

// What the published policies do to each stage, and the versions of a resource.
export default function NetworkSecurityManager({region, request, t}) {
  const [turn, setTurn] = useState(0);
  const [kind, setKind] = useState('policy');
  const [arn, setArn] = useState('');
  const statuses = useRead(signal => listStatuses(request, region, signal), [request, region, turn]);
  const resources = useRead(signal => listResources(request, region, kind, signal), [request, region, kind, turn]);
  const versions = useRead(arn && (signal => listVersions(request, region, kind, arn, signal)), [request, region, kind, arn, turn]);
  const kinds = [{value: 'policy', label: t('Policy', 'ポリシー')}, {value: 'deployment', label: t('Deployment', 'デプロイ')}, {value: 'scope', label: t('Scope', 'スコープ')},
    {value: 'template', label: t('Template', 'テンプレート')}, {value: 'rule', label: t('Rule', 'ルール')}];
  const lines = values => values.map(value => <div key={value} style={{overflowWrap: 'anywhere'}}>{value}</div>);
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" counter={'(' + statuses.rows.length + ')'} actions={<Button iconName="refresh" onClick={() => setTurn(turn + 1)}>{t('Refresh', '更新')}</Button>}
      description={t('The web ACL of each API Gateway stage in a published deployment, compared with the merged policies.', '公開したデプロイの対象にある API Gateway ステージの web ACL と、統合したポリシーの比較です。')}>
      {t('Synchronization status', '同期の状態')}</Header>}>
      <SpaceBetween size="m">
        {statuses.error && <Alert type="error">{statuses.error}</Alert>}
        <Table variant="embedded" items={statuses.rows} trackBy="resource" wrapLines loading={statuses.loading} loadingText={t('Loading', '読み込み中')}
          empty={t('No stage is in a published deployment.', '公開したデプロイの対象にステージはありません。')}
          columnDefinitions={[{id: 'resource', header: t('Resource', 'リソース'), minWidth: 260, cell: row => lines([row.resource]), isRowHeader: true},
            {id: 'status', header: t('Status', 'ステータス'), minWidth: 130, cell: row => row.status},
            {id: 'reasons', header: t('Difference', '差分'), minWidth: 260, cell: row => row.reasons.length ? lines(row.reasons) : '-'},
            {id: 'issue', header: t('Remediation issue', '修復の問題'), minWidth: 260, cell: row => row.issue || '-'}]}/>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('A version never changes. A policy or a deployment can refer to it by its ARN.', 'バージョンの内容は変わりません。ポリシーやデプロイから ARN で参照できます。')}>{t('Versions', 'バージョン')}</Header>}>
      <SpaceBetween size="m">
        <ColumnLayout columns={2}>
          <FormField label={t('Resource type', 'リソースタイプ')}><Select selectedOption={kinds.find(option => option.value === kind)} options={kinds}
            onChange={e => {setKind(e.detail.selectedOption.value); setArn('');}}/></FormField>
          <FormField label={t('Resource', 'リソース')}><Select selectedOption={resources.rows.find(option => option.value === arn) || null} options={resources.rows}
            placeholder={t('Choose a resource', 'リソースを選択')} empty={t('No resources', 'リソースはありません')} statusType={resources.loading ? 'loading' : 'finished'}
            onChange={e => setArn(e.detail.selectedOption.value)}/></FormField>
        </ColumnLayout>
        {(resources.error || versions.error) && <Alert type="error">{resources.error || versions.error}</Alert>}
        <Table variant="embedded" items={versions.rows} trackBy="arn" wrapLines loading={versions.loading} loadingText={t('Loading', '読み込み中')} empty={t('No versions', 'バージョンはありません')}
          columnDefinitions={[{id: 'version', header: t('Version', 'バージョン'), minWidth: 110, cell: row => row.version, isRowHeader: true},
            {id: 'created', header: t('Created', '作成日時'), minWidth: 200, cell: row => row.created},
            {id: 'arn', header: 'ARN', minWidth: 320, cell: row => lines([row.arn])}]}/>
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
