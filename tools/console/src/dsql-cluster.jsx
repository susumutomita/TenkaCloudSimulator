import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {dsqlPanelCall, readClusterPolicy} from './dsql-cluster.mjs';

// One Aurora DSQL cluster: the state GetCluster returns and its resource-based
// policy. Every value shown was read from the service; a policy change sends
// the version that was read and is followed by a fresh read.
export default function DSQLCluster({region, request, identifier, busy, write, onCluster}) {
  const {t} = useLocale();
  const [facts, setFacts] = useState(null);
  const [policy, setPolicy] = useState(null);
  const [draft, setDraft] = useState('');
  const [bypass, setBypass] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const [revision, setRevision] = useState(0);
  const [loading, setLoading] = useState(true);
  const [feedback, setFeedback] = useState(null);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    // Nothing from an earlier read stays on screen as if it were current.
    setLoading(true); setConfirm(false); setFacts(null); setPolicy(null); setDraft(''); setBypass(false);
    async function load() {
      const cluster = await dsqlPanelCall(request, region, 'GetCluster', identifier, {}, controller.signal);
      if (controller.signal.aborted) return;
      setFacts(cluster.facts); onCluster?.(cluster.output);
      const attached = await readClusterPolicy(request, region, identifier, controller.signal);
      if (controller.signal.aborted) return;
      setPolicy(attached); setDraft(attached.policy);
    }
    load().catch(error => {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    }).finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, identifier, revision]);

  async function change(operation) {
    if (pending.current || !policy) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setFeedback(null); setConfirm(false);
    try {
      const result = await dsqlPanelCall(request, region, operation, identifier,
        {policy: draft, version: policy.version, bypass}, controller.signal);
      if (controller.signal.aborted) return;
      setFeedback({type: 'success', message: operation === 'PutClusterPolicy'
        ? t('Policy saved as version ', 'ポリシーを保存しました。バージョン: ') + result.version
        : t('Policy deleted. The deleted version was ', 'ポリシーを削除しました。削除したバージョン: ') + result.version});
      setRevision(value => value + 1);
    } catch (error) {
      if (controller.signal.aborted) return;
      setFeedback({type: 'error', message: error.message, stale: error.code === 'ConflictException'});
    } finally {
      pending.current = null; release();
    }
  }

  const disabled = loading || busy || !policy;
  const dash = value => value || '-';
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={loading || busy}
      ariaLabel={t('Read the cluster again', 'クラスターを再読み込み')} onClick={() => {setFeedback(null); setRevision(value => value + 1);}}/>}
      description={t('Read with GetCluster. Status changes are applied when the cluster is read.',
        'GetCluster で読み取った内容です。ステータスの変化はクラスターを読み取ったときに反映されます。')}>
      {t('Cluster state', 'クラスターの状態')}</Header>}>
      <SpaceBetween size="m">
        {loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator> : facts ? <KeyValuePairs columns={3} items={[
          {label: t('Status', 'ステータス'), value: facts.status},
          {label: t('Deletion protection', '削除保護'), value: facts.deletionProtection ? t('Enabled', '有効') : t('Disabled', '無効')},
          {label: t('Encryption', '暗号化'), value: <SpaceBetween size="xxxs">
            <span>{dash(facts.encryptionType)}</span>
            <span>{t('Encryption status: ', '暗号化ステータス: ') + dash(facts.encryptionStatus)}</span>
            {facts.kmsKeyArn && <span className="catalog-key">{facts.kmsKeyArn}</span>}</SpaceBetween>},
          {label: t('Witness Region', 'ウィットネスリージョン'), value: dash(facts.witnessRegion)},
          {label: t('Peer clusters', 'ピアクラスター'), value: facts.peers.length ? <SpaceBetween size="xxxs">
            {facts.peers.map(peer => <span key={peer.arn} className="catalog-key">{peer.region + ': ' + peer.arn}</span>)}</SpaceBetween>
            : t('None. This is a single-Region cluster or its peer is not named yet.', 'なし。単一リージョンのクラスターか、ピアがまだ指定されていません。')},
          {label: t('SQL endpoint', 'SQL エンドポイント'), value: t('None in the simulator', 'シミュレーターにはありません')},
        ]}/> : <Box>{t('The cluster could not be read.', 'クラスターを読み取れませんでした。')}</Box>}
        <Alert type="info">{t('This cluster has no SQL endpoint in the simulator. The simulator keeps the control-plane record only: GetCluster returns no endpoint, and no PostgreSQL client can connect or run SQL.',
          'このクラスターには、シミュレーター上の SQL エンドポイントがありません。シミュレーターが保持するのはコントロールプレーンのレコードだけです。GetCluster は endpoint を返さず、PostgreSQL クライアントから接続して SQL を実行することはできません。')}</Alert>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('The policy is stored and versioned. The simulator does not evaluate it when it authorizes requests.',
      'ポリシーは保存され、バージョンが付きます。シミュレーターはリクエストの認可でこのポリシーを評価しません。')}>
      {t('Resource-based policy', 'リソースベースのポリシー')}</Header>}>
      <SpaceBetween size="m">
        {loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator> : <Box>{!policy
          ? t('The policy could not be read, so it cannot be changed here.', 'ポリシーを読み取れなかったため、ここでは変更できません。')
          : policy.attached ? t('Policy version read: ', '読み取ったポリシーのバージョン: ') + policy.version
          : t('No policy is attached. The service answered: ', 'ポリシーはアタッチされていません。サービスの応答: ') + policy.message}</Box>}
        <FormField label={t('Policy document (JSON)', 'ポリシードキュメント (JSON)')} controlId="dsql-policy-document"
          constraintText={policy?.attached
            ? t('Saving sends the version read above as expectedPolicyVersion. If the policy changed in the meantime, the service refuses the save.',
              '保存時に、上記の読み取ったバージョンを expectedPolicyVersion として送信します。その間にポリシーが変更されていた場合、サービスは保存を拒否します。')
            : t('No version was read, so saving sends no expectedPolicyVersion.', 'バージョンを読み取っていないため、保存時に expectedPolicyVersion は送信しません。')}>
          <Textarea controlId="dsql-policy-document" rows={12} spellcheck={false} value={draft} disabled={disabled}
            onChange={event => setDraft(event.detail.value)}/>
        </FormField>
        <Checkbox checked={bypass} disabled={disabled} onChange={event => setBypass(event.detail.checked)}
          description={t('Sends bypassPolicyLockoutSafetyCheck. Without it, the service refuses a policy that would stop you from changing or deleting the policy later.',
            'bypassPolicyLockoutSafetyCheck を送信します。指定しない場合、あとで自分がポリシーを変更または削除できなくなるポリシーをサービスは拒否します。')}>
          {t('Skip the lockout safety check', 'ロックアウト安全性チェックをスキップ')}</Checkbox>
        <SpaceBetween direction="horizontal" size="s">
          <Button variant="primary" disabled={disabled || !draft.trim()} onClick={() => change('PutClusterPolicy')}>{t('Save policy', 'ポリシーを保存')}</Button>
          {policy?.attached && (confirm ? <>
            <Button disabled={disabled} onClick={() => change('DeleteClusterPolicy')}>{t('Confirm deletion', '削除を確定')}</Button>
            <Button disabled={disabled} onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
          </> : <Button disabled={disabled} onClick={() => setConfirm(true)}>{t('Delete policy', 'ポリシーを削除')}</Button>)}
        </SpaceBetween>
        {feedback && <Alert type={feedback.type}>{feedback.message}{feedback.stale &&
          <Box>{t('Nothing was changed. Read the cluster again to see the current policy and version before you retry.',
            '何も変更されていません。再試行する前に、クラスターを再読み込みして現在のポリシーとバージョンを確認してください。')}</Box>}</Alert>}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
