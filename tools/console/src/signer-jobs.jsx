import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';
import {listJobs, revokeJob, revokeProfile, signPayload} from './signer-jobs.mjs';

// Signing jobs of one Notation profile: sign a payload, list the jobs of the
// profile, revoke a signature and revoke the profile version.
export default function SignerJobs({request, region, profile, busy, write, onProfile, t}) {
  const [jobs, setJobs] = useState([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [signed, setSigned] = useState(null);
  const [payload, setPayload] = useState('');
  const [reason, setReason] = useState('');
  const [revision, setRevision] = useState(0);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setError('');
    listJobs(request, region, profile, controller.signal)
      .then(rows => {if (!controller.signal.aborted) setJobs(rows);})
      .catch(e => {if (!controller.signal.aborted) {setJobs([]); setError(e.message);}})
      .finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, profile.name, profile.arn, revision]);

  async function run(action, done) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setError(''); setSigned(null);
    try {
      const result = await action(controller.signal);
      if (!controller.signal.aborted) done?.(result);
    } catch (e) {
      if (!controller.signal.aborted) setError(e.message);
    } finally {
      if (pending.current === controller) pending.current = null;
      release();
      if (!controller.signal.aborted) setRevision(value => value + 1);
    }
  }
  const sign = () => run(signal => signPayload(request, region, profile, payload, signal), result => setSigned(result));
  const revokeOne = id => run(signal => revokeJob(request, region, id, reason, signal));
  const revokeThis = () => run(signal => revokeProfile(request, region, profile, reason, Math.floor(Date.now() / 1000) - 60, signal),
    () => onProfile({...profile, status: 'Revoked'}));

  const disabled = loading || busy;
  const canSign = profile.status === 'Active' && payload.length > 0;
  return <SpaceBetween size="s">
    {error && <Alert type="error">{error}</Alert>}
    {signed && <Alert type="success" dismissible onDismiss={() => setSigned(null)} dismissAriaLabel={t('Dismiss', '閉じる')}>
      {t('Signed. Job ', '署名しました。ジョブ ')}<span className="catalog-key">{signed.id}</span>{'. '}
      {t('The signature is a JWS envelope that carries the certificate to verify it with: ', '署名は検証用の証明書を含む JWS エンベロープです: ')}
      <span className="catalog-key">{signed.signature}</span></Alert>}
    <Header variant="h2" description={t('The local key is created by the first signature and is not trusted outside the simulator.',
      '署名用のローカル鍵は最初の署名時に作成され、シミュレーター外では信頼されません。')}>{t('Sign a payload', 'ペイロードに署名')}</Header>
    <FormField label={t('Payload', 'ペイロード')} constraintText={t('1 to 4096 bytes, signed as typed.', '1〜4096 バイト。入力したまま署名します。')}>
      <Textarea value={payload} disabled={disabled} onChange={({detail}) => setPayload(detail.value)} rows={3}/></FormField>
    <Button variant="primary" disabled={disabled || !canSign} onClick={sign}>{t('Sign payload', 'ペイロードに署名')}</Button>
    <FormField label={t('Revocation reason', '取り消しの理由')} constraintText={t('1 to 500 characters.', '1〜500 文字。')}>
      <Input value={reason} disabled={disabled} onChange={({detail}) => setReason(detail.value)}/></FormField>
    <Table items={jobs} trackBy="id" wrapLines loading={loading} loadingText={t('Loading jobs', 'ジョブを読み込み中')}
      ariaLabels={{tableLabel: t('Signing jobs', '署名ジョブ')}}
      empty={<Box textAlign="center" color="inherit">{t('This profile has no signing jobs.', 'このプロファイルに署名ジョブはありません。')}</Box>}
      header={<Header variant="h2" counter={'(' + jobs.length + ')'}
        description={t('From ListSigningJobs. A job stays visible until six months after its signature expires.', 'ListSigningJobs の結果です。ジョブは署名の有効期限から 6 か月後まで表示されます。')}
        actions={<SpaceBetween direction="horizontal" size="xs">
          <Button iconName="refresh" disabled={disabled} ariaLabel={t('Refresh jobs', 'ジョブを更新')} onClick={() => setRevision(value => value + 1)}/>
          <Button disabled={disabled || profile.status !== 'Active' || !reason} onClick={revokeThis}>{t('Revoke profile', 'プロファイルを取り消す')}</Button>
        </SpaceBetween>}>{t('Signing jobs', '署名ジョブ')}</Header>}
      columnDefinitions={[
        {id: 'id', header: t('Job ID', 'ジョブ ID'), minWidth: 280, cell: job => <span className="catalog-key">{job.id}</span>, isRowHeader: true},
        {id: 'created', header: t('Signed', '署名日時'), minWidth: 200, cell: job => job.created},
        {id: 'expires', header: t('Signature expires', '署名の有効期限'), minWidth: 200, cell: job => job.expires},
        {id: 'status', header: t('Status', 'ステータス'), minWidth: 120, cell: job => job.revoked
          ? <StatusIndicator type="error">{t('Revoked', '取り消し済み')}</StatusIndicator>
          : <StatusIndicator type="success">{t('Succeeded', '成功')}</StatusIndicator>},
        {id: 'revoke', header: t('Revoke', '取り消し'), minWidth: 120, cell: job => job.revoked ? '-'
          : <Button disabled={disabled || !reason} ariaLabel={t('Revoke signature of job ', '次のジョブの署名を取り消す: ') + job.id}
            onClick={() => revokeOne(job.id)}>{t('Revoke', '取り消す')}</Button>},
      ]}/>
  </SpaceBetween>;
}
