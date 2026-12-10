import React,{useEffect,useRef,useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {acmCertificateRead,certificateValidity} from './acm-certificate.mjs';

const indicators = {ISSUED:'success', PENDING_VALIDATION:'pending', EXPIRED:'error', REVOKED:'error', FAILED:'error'};

// The panel shows one certificate and saves its public PEM files. The private
// key is never shown: ExportCertificate needs a passphrase and is left to SDKs.
export default function AcmCertificate({request, service, region, detail, t}) {
  const [busy,setBusy] = useState('');
  const [feedback,setFeedback] = useState(null);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  const validity = certificateValidity(detail, Date.now());
  const time = value => <time dateTime={new Date(value).toISOString()}>{new Date(value).toISOString()}</time>;
  const issued = detail.Status === 'ISSUED';

  async function save(kind) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(kind); setFeedback(null);
    try {
      const file = await acmCertificateRead(request, service, region, detail.CertificateArn, kind, controller.signal);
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
    {label:t('Key algorithm','キーアルゴリズム'), value:detail.KeyAlgorithm||'-'},
    {label:t('Issuing authority','発行元の認証局'), value:detail.CertificateAuthorityArn||(detail.Type==='IMPORTED'?t('Imported','インポート済み'):'-')},
    {label:t('Valid from','有効期間の開始'), value:validity.issued ? time(validity.notBefore) : '-'},
    {label:t('Valid until','有効期間の終了'), value:validity.issued ? time(validity.notAfter) : '-'},
    {label:t('Days remaining','残り日数'), value:validity.issued ? String(validity.remainingDays) : '-'},
    {label:t('Serial number','シリアル番号'), value:detail.Serial||'-'},
  ];
  return <Container header={<Header variant="h2"
    description={t('Local simulator certificate. The private key stays in the simulator database; this page never shows it.',
      'シミュレーターのローカル証明書です。秘密鍵はシミュレーターのデータベースに保存され、この画面には表示されません。')}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="download" disabled={!!busy||!issued} loading={busy==='certificate'} onClick={() => save('certificate')}>
        {t('Download certificate','証明書をダウンロード')}</Button>
      <Button iconName="download" disabled={!!busy||!issued} loading={busy==='chain'} onClick={() => save('chain')}>
        {t('Download certificate chain','証明書チェーンをダウンロード')}</Button>
    </SpaceBetween>}>{t('Certificate','証明書')}</Header>}>
    <SpaceBetween size="m">
      <KeyValuePairs columns={4} items={items}/>
      {feedback&&<Alert type={feedback.type}>{feedback.saved ? t('Saved ','保存しました: ')+feedback.saved : feedback.message}</Alert>}
      {detail.Status==='PENDING_VALIDATION'&&<Alert type="info">{t(
        'The simulator never validates a public certificate, so this request stays PENDING_VALIDATION and has no certificate to download. Request a private certificate with a CertificateAuthorityArn, or import one.',
        'シミュレーターはパブリック証明書の検証を行わないため、このリクエストは PENDING_VALIDATION のままで、ダウンロードできる証明書はありません。CertificateAuthorityArn を指定してプライベート証明書をリクエストするか、証明書をインポートしてください。')}</Alert>}
      <Box color="text-body-secondary">{t(
        'ExportCertificate encrypts the private key with a passphrase and is available through the SDK only. Renewal and use by other services are not simulated.',
        'ExportCertificate は秘密鍵をパスフレーズで暗号化して返します。SDK からのみ利用できます。更新と他サービスでの使用はシミュレートされません。')}</Box>
    </SpaceBetween>
  </Container>;
}
