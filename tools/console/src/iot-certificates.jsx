import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {certificateDetail, certificateRows, iotAll, iotCall, latestSelection, policyRows, statusActions, thingRows} from './iot-certificates.mjs';

const exact = value => <code style={{overflowWrap: 'anywhere'}}>{value}</code>;
const statusType = status => ({ACTIVE: 'success', INACTIVE: 'stopped', REVOKED: 'error'}[status] || 'info');

// AWS IoT Core certificates of the Region, the policies attached to each and
// the things it is attached to, all read from the native API. Nothing here
// connects a device: no MQTT connection is opened with a certificate.
export default function IoTCertificates({region, request}) {
  const {t} = useLocale();
  const [list, setList] = useState(null), [listError, setListError] = useState(''), [listLoading, setListLoading] = useState(true);
  const [revision, setRevision] = useState(0), [selected, setSelected] = useState('');
  const [detail, setDetail] = useState(null), [policies, setPolicies] = useState(null), [things, setThings] = useState(null);
  const [detailError, setDetailError] = useState(''), [detailLoading, setDetailLoading] = useState(false), [detailRevision, setDetailRevision] = useState(0);
  const [busy, setBusy] = useState(false), [writeError, setWriteError] = useState(''), [created, setCreated] = useState(null);
  const [policyName, setPolicyName] = useState('');
  const selection = useRef(latestSelection());
  const current = useRef('');
  current.current = selected;

  useEffect(() => () => selection.current.clear(), []);
  useEffect(() => {
    const controller = new AbortController();
    setListLoading(true); setListError('');
    iotAll(request, region, 'ListCertificates', 'certificates', 'marker', 'nextMarker', {}, controller.signal)
      .then(found => { if (!controller.signal.aborted) setList({rows: certificateRows(found.items), truncated: found.truncated}); })
      .catch(cause => { if (!controller.signal.aborted) { setList(null); setListError(cause.message); } })
      .finally(() => { if (!controller.signal.aborted) setListLoading(false); });
    return () => controller.abort();
  }, [request, region, revision]);

  useEffect(() => {
    setDetail(null); setPolicies(null); setThings(null); setDetailError('');
    if (!selected) { selection.current.clear(); setDetailLoading(false); return; }
    const ticket = selection.current.begin(selected);
    const signal = ticket.controller.signal;
    setDetailLoading(true);
    async function load() {
      const described = certificateDetail(await iotCall(request, region, 'DescribeCertificate', {certificateId: selected}, signal));
      const attached = await iotAll(request, region, 'ListAttachedPolicies', 'policies', 'marker', 'nextMarker', {target: described.arn}, signal);
      const bound = await iotAll(request, region, 'ListPrincipalThings', 'things', 'nextToken', 'nextToken', {principal: described.arn}, signal);
      if (!selection.current.current(ticket)) return;
      setDetail(described);
      setPolicies({rows: policyRows(attached.items), truncated: attached.truncated});
      setThings({rows: thingRows(bound.items), truncated: bound.truncated});
    }
    load().catch(cause => { if (selection.current.current(ticket)) setDetailError(cause.message); })
      .finally(() => { if (selection.current.current(ticket)) setDetailLoading(false); });
  }, [request, region, selected, detailRevision]);

  // write runs one change for the certificate it names and refreshes only
  // while that certificate is still the selected one.
  async function write(id, change) {
    if (busy) return;
    setBusy(true); setWriteError('');
    try {
      await change();
      setRevision(value => value + 1);
      if (id && current.current === id) setDetailRevision(value => value + 1);
    } catch (cause) {
      setWriteError(cause.message);
    } finally { setBusy(false); }
  }

  const create = () => write('', async () => {
    const output = await iotCall(request, region, 'CreateKeysAndCertificate', {setAsActive: false});
    setCreated({id: output.certificateId, key: output.keyPair?.PrivateKey || ''});
  });
  const truncated = found => found?.truncated &&
    <Alert type="warning">{t('More entries exist than this page follows. The list is truncated.', 'このページが辿る件数を超えるため、一覧は途中で切り詰められています。')}</Alert>;
  const id = detail?.id === selected ? selected : '';
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" description={t('Certificates are stored locally. No device connects with one: MQTT clients sign in with IAM credentials.',
      '証明書はローカルに保存されます。証明書で接続するデバイスはありません。MQTT クライアントは IAM の認証情報で接続します。')}
      actions={<SpaceBetween direction="horizontal" size="xs">
        <Button onClick={() => setRevision(value => value + 1)} disabled={listLoading}>{t('Refresh', '更新')}</Button>
        <Button variant="primary" onClick={create} disabled={busy}>{t('Create certificate', '証明書を作成')}</Button></SpaceBetween>}>
      {t('IoT certificates', 'IoT 証明書')}</Header>}>
      <SpaceBetween size="m">
        {listError && <Alert type="error" header={t('The certificate list failed', '証明書一覧の取得に失敗しました')}>{listError}</Alert>}
        {writeError && <Alert type="error" header={t('The change failed', '変更に失敗しました')}>{writeError}</Alert>}
        {created && <Alert type="success" dismissible onDismiss={() => setCreated(null)}
          header={t('Certificate created. The private key is shown only now.', '証明書を作成しました。秘密鍵は今回だけ表示されます。')}>
          <SpaceBetween size="xs">{exact(created.id)}
            <Textarea readOnly value={created.key} rows={4} ariaLabel={t('Private key', '秘密鍵')}/></SpaceBetween></Alert>}
        {listLoading && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
        {truncated(list)}
        {list && <SelectableTable label={t('Certificates', '証明書')} rowName={item => item.id} variant="embedded" items={list.rows} trackBy="id"
          selectedItems={list.rows.filter(row => row.id === selected)}
          onSelectionChange={({detail: change}) => setSelected(change.selectedItems[0]?.id || '')}
          empty={<Box textAlign="center">{t('No certificates', '証明書はありません')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Certificate ID', '証明書 ID'), minWidth: 200, cell: item => exact(item.id.slice(0, 12) + '...')},
            {id: 'status', header: t('Status', '状態'), minWidth: 120, cell: item => <StatusIndicator type={statusType(item.status)}>{item.status}</StatusIndicator>},
            {id: 'mode', header: t('Mode', 'モード'), minWidth: 110, cell: item => item.mode},
            {id: 'created', header: t('Created (UTC)', '作成日時 (UTC)'), minWidth: 200, cell: item => item.created}]}/>}
      </SpaceBetween>
    </Container>
    {selected && <Container header={<Header variant="h2" actions={<SpaceBetween direction="horizontal" size="xs">
      {statusActions(detail?.status).map(status => <Button key={status} disabled={busy || !id}
        onClick={() => write(id, () => iotCall(request, region, 'UpdateCertificate', {certificateId: id, newStatus: status}))}>
        {{ACTIVE: t('Activate', '有効化'), INACTIVE: t('Deactivate', '無効化'), REVOKED: t('Revoke', '失効')}[status]}</Button>)}
      <Button disabled={busy || !id || detail?.status === 'ACTIVE'}
        onClick={() => write(id, async () => { await iotCall(request, region, 'DeleteCertificate', {certificateId: id}); setSelected(''); })}>
        {t('Delete', '削除')}</Button></SpaceBetween>}>{t('Certificate details', '証明書の詳細')}</Header>}>
      <SpaceBetween size="m">
        {detailError && <Alert type="error" header={t('The certificate details failed', '証明書の詳細の取得に失敗しました')}>{detailError}</Alert>}
        {detailLoading && <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator>}
        {detail && <KeyValuePairs columns={3} items={[
          {label: t('Status', '状態'), value: <StatusIndicator type={statusType(detail.status)}>{detail.status}</StatusIndicator>},
          {label: t('Mode', 'モード'), value: detail.mode},
          {label: t('Last modified (UTC)', '最終更新 (UTC)'), value: detail.modified},
          {label: t('Valid from (UTC)', '有効期間の開始 (UTC)'), value: detail.notBefore},
          {label: t('Valid until (UTC)', '有効期間の終了 (UTC)'), value: detail.notAfter},
          {label: t('Certificate ARN', '証明書 ARN'), value: exact(detail.arn)}]}/>}
        {truncated(policies)}
        {policies && <Table variant="embedded" items={policies.rows} trackBy="name"
          header={<Header variant="h3">{t('Attached policies', 'アタッチされたポリシー')}</Header>}
          empty={<Box textAlign="center">{t('No attached policies', 'アタッチされたポリシーはありません')}</Box>}
          columnDefinitions={[
            {id: 'name', header: t('Policy name', 'ポリシー名'), minWidth: 160, cell: item => item.name},
            {id: 'detach', header: t('Actions', '操作'), minWidth: 120, cell: item => <Button variant="inline-link" disabled={busy || !id}
              onClick={() => write(id, () => iotCall(request, region, 'DetachPolicy', {policyName: item.name, target: detail.arn}))}>{t('Detach', 'デタッチ')}</Button>}]}/>}
        {detail && <SpaceBetween direction="horizontal" size="xs" alignItems="end">
          <FormField label={t('Policy name', 'ポリシー名')}><Input value={policyName} onChange={({detail: change}) => setPolicyName(change.value)}/></FormField>
          <Button disabled={busy || !id || !policyName}
            onClick={() => write(id, () => iotCall(request, region, 'AttachPolicy', {policyName, target: detail.arn}))}>{t('Attach policy', 'ポリシーをアタッチ')}</Button>
        </SpaceBetween>}
        {truncated(things)}
        {things && <Table variant="embedded" items={things.rows} trackBy="name"
          header={<Header variant="h3">{t('Attached things', 'アタッチされたモノ')}</Header>}
          empty={<Box textAlign="center">{t('No attached things', 'アタッチされたモノはありません')}</Box>}
          columnDefinitions={[{id: 'name', header: t('Thing name', 'モノの名前'), minWidth: 160, cell: item => item.name}]}/>}
      </SpaceBetween>
    </Container>}
  </SpaceBetween>;
}
