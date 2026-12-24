import React,{useEffect,useRef,useState} from 'react';
import FormField from '@cloudscape-design/components/form-field';
import Select from '@cloudscape-design/components/select';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {acmCertificateAction,acmCertificateRead,acmRevocationReasons,certificateValidity} from './acm-certificate.mjs';

const indicators = {ISSUED:'success', PENDING_VALIDATION:'pending', EXPIRED:'error', REVOKED:'error', FAILED:'error', VALIDATION_TIMED_OUT:'error'};

// The panel shows one certificate and saves its public PEM files. The private
// key is never shown: ExportCertificate needs a passphrase and is left to SDKs.
export default function AcmCertificate({request, service, region, detail, t, onCertificate}) {
  const [reason,setReason] = useState(null);
  const [busy,setBusy] = useState('');
  const [feedback,setFeedback] = useState(null);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  const validity = certificateValidity(detail, Date.now());
  const time = value => <time dateTime={new Date(value).toISOString()}>{new Date(value).toISOString()}</time>;
  const issued = detail.Status === 'ISSUED' || detail.Status === 'REVOKED';
  const revocable = detail.Type !== 'IMPORTED' && detail.Status === 'ISSUED';

  async function act(action) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(action); setFeedback(null);
    try {
      const next = await acmCertificateAction(request, service, region, detail.CertificateArn, action, reason, controller.signal);
      if (controller.signal.aborted) return;
      setReason(null); onCertificate?.(next);
      setFeedback({type:'success', message: action==='renew' ? t('Certificate renewed','証明書を更新しました') : t('Certificate revoked','証明書を失効させました')});
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type:'error', message:error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy('');}
    }
  }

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
    {label:t('Issuing authority','発行元の認証局'), value:detail.CertificateAuthorityArn||(detail.Type==='IMPORTED'?t('Imported','インポート済み'):detail.Issuer||'-')},
    {label:t('Valid from','有効期間の開始'), value:validity.issued ? time(validity.notBefore) : '-'},
    {label:t('Valid until','有効期間の終了'), value:validity.issued ? time(validity.notAfter) : '-'},
    {label:t('Days remaining','残り日数'), value:validity.issued ? String(validity.remainingDays) : '-'},
    {label:t('Serial number','シリアル番号'), value:detail.Serial||'-'},
    {label:t('Renewal eligibility','更新の可否'), value:detail.RenewalEligibility||'-'},
    ...(detail.Status==='REVOKED'?[{label:t('Revocation reason','失効の理由'), value:detail.RevocationReason||'-'}]:[]),
  ];
  return <Container header={<Header variant="h2"
    description={t('Local simulator certificate. The private key stays in the simulator database; this page never shows it.',
      'シミュレーターのローカル証明書です。秘密鍵はシミュレーターのデータベースに保存され、この画面には表示されません。')}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="download" disabled={!!busy||!issued} loading={busy==='certificate'} onClick={() => save('certificate')}>
        {t('Download certificate','証明書をダウンロード')}</Button>
      <Button iconName="download" disabled={!!busy||!issued} loading={busy==='chain'} onClick={() => save('chain')}>
        {t('Download certificate chain','証明書チェーンをダウンロード')}</Button>
      <Button disabled={!!busy||detail.RenewalEligibility!=='ELIGIBLE'} loading={busy==='renew'} onClick={() => act('renew')}>
        {t('Renew','更新')}</Button>
    </SpaceBetween>}>{t('Certificate','証明書')}</Header>}>
    <SpaceBetween size="m">
      <KeyValuePairs columns={4} items={items}/>
      {revocable&&<SpaceBetween direction="horizontal" size="xs" alignItems="end">
        <FormField label={t('Revocation reason','失効の理由')} description={t('Only an exported certificate can be revoked. Revocation is permanent.','エクスポート済みの証明書だけを失効できます。失効は取り消せません。')}>
          <Select selectedOption={reason?{value:reason,label:reason}:null} placeholder={t('Choose a reason','理由を選択')} disabled={!!busy}
            options={acmRevocationReasons.map(value=>({value,label:value}))} onChange={e=>setReason(e.detail.selectedOption.value)}/></FormField>
        <Button disabled={!!busy||!reason} loading={busy==='revoke'} onClick={() => act('revoke')}>{t('Revoke','失効')}</Button>
      </SpaceBetween>}
      {feedback&&<Alert type={feedback.type}>{feedback.saved ? t('Saved ','保存しました: ')+feedback.saved : feedback.message}</Alert>}
      {(detail.Status==='PENDING_VALIDATION'||detail.Status==='VALIDATION_TIMED_OUT')&&<Alert type="info">{t(
        'This request has no certificate yet and reads VALIDATION_TIMED_OUT 72 hours after it was made. With DNS validation, create the CNAME record of every domain in DomainValidationOptions in a public hosted zone of the simulator\'s Route 53, then refresh: the local simulator test CA, which is not publicly trusted, issues the certificate. Email validation stays pending, because the simulator sends no email.',
        'このリクエストにはまだ証明書がなく、リクエストから 72 時間後に VALIDATION_TIMED_OUT になります。DNS 検証では、DomainValidationOptions にある各ドメインの CNAME レコードを、シミュレーターの Route 53 のパブリックホストゾーンに作成してから再読み込みしてください。シミュレーターのローカルのテスト用認証局が証明書を発行します。この認証局は公的には信頼されていません。メール検証は、シミュレーターがメールを送信しないため保留のままです。')}</Alert>}
      <Box color="text-body-secondary">{t(
        'ExportCertificate encrypts the private key with a passphrase and is available through the SDK only. Only an exported private certificate can be renewed; ACM does not renew it by itself here, and use by other services is not simulated.',
        'ExportCertificate は秘密鍵をパスフレーズで暗号化して返します。SDK からのみ利用できます。更新できるのはエクスポート済みのプライベート証明書だけで、ここでは ACM による自動更新は行われず、他サービスでの使用もシミュレートされません。')}</Box>
    </SpaceBetween>
  </Container>;
}
