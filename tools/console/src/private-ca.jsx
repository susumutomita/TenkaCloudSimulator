import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {authorityValidity,privateCARead} from './private-ca.mjs';

const indicators = {ACTIVE:'success', PENDING_CERTIFICATE:'pending', DISABLED:'stopped', EXPIRED:'error'};

// The panel shows one certificate authority and saves its public PEM files.
// AWS Private CA has no operation that lists issued certificates or reads a
// revocation, so neither appears here.
export default function PrivateCAAuthority({request, service, region, detail, t}) {
  const [busy,setBusy] = useState('');
  const [feedback,setFeedback] = useState(null);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  const validity = authorityValidity(detail, Date.now());
  const time = value => <time dateTime={new Date(value).toISOString()}>{new Date(value).toISOString()}</time>;

  async function save(kind) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(kind); setFeedback(null);
    try {
      const file = await privateCARead(request, service, region, detail.Arn, kind, controller.signal);
      if (controller.signal.aborted) return;
      const url = URL.createObjectURL(new Blob([file.text], {type:'application/x-pem-file'}));
      const link = document.createElement('a');
      link.href = url; link.download = file.name; link.hidden = true;
      document.body.appendChild(link); link.click(); link.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
      setFeedback({type:'success', saved:file.name});
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type:'error', message:error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy('');}
    }
  }

  const items = [
    {label:t('Status','ステータス'), value:<StatusIndicator type={indicators[validity.status]||'info'}>{validity.status||'-'}</StatusIndicator>},
    {label:t('Type','タイプ'), value:detail.Type||'-'},
    {label:t('Key algorithm','キーアルゴリズム'), value:detail.CertificateAuthorityConfiguration?.KeyAlgorithm||'-'},
    {label:t('CA certificate','CA 証明書'), value:validity.installed
      ? (validity.expired ? t('Expired','期限切れ') : t('Installed','インストール済み'))
      : t('Not installed','未インストール')},
    {label:t('Valid from','有効期間の開始'), value:validity.installed ? time(validity.notBefore) : '-'},
    {label:t('Valid until','有効期間の終了'), value:validity.installed ? time(validity.notAfter) : '-'},
    {label:t('Days remaining','残り日数'), value:validity.installed ? String(validity.remainingDays) : '-'},
    {label:t('Certificate serial number','証明書のシリアル番号'), value:detail.Serial||'-'},
  ];
  return <Container header={<Header variant="h2"
    description={t('Local simulator PKI. The private key stays in the simulator database and no operation returns it.',
      'シミュレーターのローカル PKI です。秘密鍵はシミュレーターのデータベースに保存され、どのオペレーションからも返されません。')}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="download" disabled={!!busy} loading={busy==='csr'} onClick={() => save('csr')}>{t('Download CSR','CSR をダウンロード')}</Button>
      <Button iconName="download" disabled={!!busy||!validity.installed} loading={busy==='certificate'} onClick={() => save('certificate')}>
        {t('Download CA certificate','CA 証明書をダウンロード')}</Button>
      {detail.Type==='SUBORDINATE'&&<Button iconName="download" disabled={!!busy||!validity.installed} loading={busy==='chain'} onClick={() => save('chain')}>
        {t('Download certificate chain','証明書チェーンをダウンロード')}</Button>}
    </SpaceBetween>}>{t('Certificate authority','認証局')}</Header>}>
    <SpaceBetween size="m">
      <KeyValuePairs columns={4} items={items}/>
      {feedback&&<Alert type={feedback.type}>{feedback.saved ? t('Saved ','保存しました: ')+feedback.saved : feedback.message}</Alert>}
      <Box color="text-body-secondary">{t(
        'Issued certificates and revocations are not listed: no AWS Private CA operation returns them. AWS reports them through audit reports, CRLs and OCSP, and the simulator produces none of these. Read a certificate with GetCertificate and its ARN. A revocation is a local mark.',
        '発行済み証明書と失効は一覧表示されません。AWS Private CA にはそれらを返すオペレーションがなく、AWS では監査レポート、CRL、OCSP で確認しますが、シミュレーターはいずれも生成しません。証明書は ARN を指定して GetCertificate で取得してください。失効はローカルの記録のみです。')}</Box>
    </SpaceBetween>
  </Container>;
}
