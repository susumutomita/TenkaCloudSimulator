import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import {useLocale} from './i18n.jsx';
import {campaignActions, moveCampaign, readCampaign} from './fleetwise-campaigns.mjs';

// One IoT FleetWise campaign: the state GetCampaign returns and the status
// moves UpdateCampaign accepts from it. Every action is followed by a fresh
// read, so nothing shown was not returned by the service.
export default function FleetWiseCampaign({region, request, name, busy, write, onCampaign}) {
  const {t} = useLocale();
  const [facts, setFacts] = useState(null);
  const [loading, setLoading] = useState(true);
  const [revision, setRevision] = useState(0);
  const [feedback, setFeedback] = useState(null);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setFacts(null);
    readCampaign(request, region, name, controller.signal).then(result => {
      if (controller.signal.aborted) return;
      setFacts(result.facts); onCampaign?.(result.campaign);
    }).catch(error => {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    }).finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, name, revision]);

  async function move(action) {
    if (pending.current || !facts) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setFeedback(null);
    try {
      const status = await moveCampaign(request, region, name, action, controller.signal);
      if (controller.signal.aborted) return;
      setFeedback({type: 'success', message: t('The campaign is now ', 'キャンペーンの状態: ') + status});
      setRevision(value => value + 1);
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    } finally {
      pending.current = null; release();
    }
  }

  const labels = {APPROVE: t('Approve', '承認'), SUSPEND: t('Suspend', '一時停止'), RESUME: t('Resume', '再開')};
  const actions = facts ? campaignActions(facts.status) : [];
  return <Container header={<Header variant="h2" description={t('No vehicle connects to the simulator. A running campaign collects only from telemetry that the local administrator supplies.',
    'シミュレーターに接続する車両はありません。実行中のキャンペーンは、ローカルの管理者が渡したテレメトリーだけを収集します。')}
    actions={<SpaceBetween direction="horizontal" size="xs">
      <Button iconName="refresh" disabled={loading || busy} ariaLabel={t('Read the campaign again', 'キャンペーンを再読み込み')}
        onClick={() => {setFeedback(null); setRevision(value => value + 1);}}/>
      {actions.map(action => <Button key={action} disabled={loading || busy} onClick={() => move(action)}>{labels[action]}</Button>)}
    </SpaceBetween>}>{t('Campaign state', 'キャンペーンの状態')}</Header>}>
    <SpaceBetween size="m">
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      {loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator> : facts && <KeyValuePairs columns={3} items={[
        {label: t('Status', 'ステータス'), value: facts.status},
        {label: t('Target', 'ターゲット'), value: <code style={{overflowWrap: 'anywhere'}}>{facts.target || '-'}</code>},
        {label: t('Signals to collect', '収集するシグナル'), value: facts.signals.length ? facts.signals.join(', ') : '-'},
        {label: t('Start time', '開始時刻'), value: facts.start},
        {label: t('Expiry time', '有効期限'), value: facts.expiry}]}/>}
    </SpaceBetween>
  </Container>;
}
