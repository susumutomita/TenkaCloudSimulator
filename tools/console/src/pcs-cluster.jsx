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
import {useLocale} from './i18n.jsx';
import {loadCluster, saveScaleDown} from './pcs-cluster.mjs';

// One PCS cluster: its status, scheduling limits and Slurm configuration, and
// the names and statuses of its compute node groups and queues. Every value was
// read from the service. The panel shows no node and no job of the Slurm REST
// API.
export default function PCSCluster({region, request, identifier, busy, write, onCluster}) {
  const {t} = useLocale();
  const [state, setState] = useState(null);
  const [seconds, setSeconds] = useState('');
  const [revision, setRevision] = useState(0);
  const [loading, setLoading] = useState(true);
  const [feedback, setFeedback] = useState(null);
  const pending = useRef(null);
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true); setState(null);
    loadCluster(request, region, identifier, controller.signal).then(result => {
      if (controller.signal.aborted) return;
      setState(result); setSeconds(result.facts.scaleDown == null ? '' : String(result.facts.scaleDown));
    }).catch(error => {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    }).finally(() => {if (!controller.signal.aborted) setLoading(false);});
    return () => controller.abort();
  }, [request, region, identifier, revision]);

  async function save() {
    if (pending.current || !state) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setFeedback(null);
    try {
      await saveScaleDown(request, region, identifier, Number(seconds), controller.signal);
      if (controller.signal.aborted) return;
      setFeedback({type: 'success', message: t('Scale-down time saved.', 'スケールダウン時間を保存しました。')});
      setRevision(value => value + 1);
    } catch (error) {
      if (!controller.signal.aborted) setFeedback({type: 'error', message: error.message});
    } finally {
      pending.current = null; release();
    }
  }

  const facts = state?.facts;
  const disabled = loading || busy || !state;
  const names = list => list.items.length ? list.items.map(item => item.name + ' (' + item.status + ')').join(', ') : t('None', 'なし');
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={loading || busy}
      ariaLabel={t('Read the cluster again', 'クラスターを再読み込み')} onClick={() => {setFeedback(null); setRevision(value => value + 1);}}/>}
      description={t('Read with GetCluster, ListComputeNodeGroups, ListQueues and GetComputeNodeGroup. Status is evaluated when it is read.',
        'GetCluster、ListComputeNodeGroups、ListQueues、GetComputeNodeGroup で読み取った内容です。ステータスは読み取り時に評価されます。')}>
      {t('Scheduling limits and configuration', 'スケジューリング上限と設定')}</Header>}>
      <SpaceBetween size="m">
        {loading ? <StatusIndicator type="loading">{t('Loading', '読み込み中')}</StatusIndicator> : facts ? <KeyValuePairs columns={3} items={[
          {label: t('Status', 'ステータス'), value: facts.status},
          {label: t('Scheduler', 'スケジューラー'), value: facts.scheduler},
          {label: t('Size', 'サイズ'), value: facts.size},
          {label: t('Documented node limit', '公開されているノード上限'), value: String(facts.limits.nodes)},
          {label: t('Documented job limit', '公開されているジョブ上限'), value: String(facts.limits.jobs)},
          {label: t('Sum of maximum instance counts', '最大インスタンス数の合計'), value: state.total == null
            ? t('Not shown: the compute node group list is truncated', '表示なし: コンピュートノードグループの一覧が途中で切れています')
            : state.total + ' / ' + facts.limits.nodes},
          {label: t('Scale-down idle time (seconds)', 'アイドルスケールダウン時間 (秒)'), value: facts.scaleDown == null ? '-' : String(facts.scaleDown)},
          {label: t('Accounting / Slurm REST', 'アカウンティング / Slurm REST'), value: (facts.accounting || '-') + ' / ' + (facts.slurmRest || '-')},
          {label: t('Custom Slurm settings', 'カスタム Slurm 設定'), value: facts.settings.length ? facts.settings.map(s => s.parameterName + '=' + s.parameterValue).join(', ') : t('None', 'なし')},
          {label: t('Compute node groups', 'コンピュートノードグループ'), value: names(state.groups) + (state.groups.truncated ? t(' (list truncated)', ' (一覧は途中で切れています)') : '')},
          {label: t('Queues', 'キュー'), value: names(state.queues) + (state.queues.truncated ? t(' (list truncated)', ' (一覧は途中で切れています)') : '')},
          {label: t('Scheduler endpoint', 'スケジューラーエンドポイント'), value: facts.endpoints.join(', ') || t('None', 'なし')},
        ]}/> : <Box>{t('The cluster could not be read.', 'クラスターを読み取れませんでした。')}</Box>}
        <Alert type="info">{t('This is not Slurm, and no instance is launched. With the Slurm REST mode STANDARD (Slurm 25.05 or higher), a small scheduler of the simulator takes Python jobs through a subset of the Slurm REST API. ACTIVE means the configuration was accepted.',
          'これは Slurm ではなく、インスタンスも起動しません。Slurm REST のモードが STANDARD (Slurm 25.05 以上) のときは、シミュレーターの小さなスケジューラーが Slurm REST API の一部で Python のジョブを受け付けます。ACTIVE は設定が受け付けられたことを意味します。')}</Alert>
      </SpaceBetween>
    </Container>
    <Container header={<Header variant="h2" description={t('UpdateCluster merges this member into the stored Slurm configuration and leaves the other members as they are.',
      'UpdateCluster はこのメンバーを保存済みの Slurm 設定にマージし、ほかのメンバーは変更しません。')}>{t('Update Slurm configuration', 'Slurm 設定を更新')}</Header>}>
      <SpaceBetween size="m">
        <FormField label={t('Scale-down idle time (seconds)', 'アイドルスケールダウン時間 (秒)')} controlId="pcs-scale-down"
          constraintText={t('1 to 10000000. The cluster and all its compute node groups and queues must be ACTIVE.', '1 から 10000000。クラスターと、そのすべてのコンピュートノードグループとキューが ACTIVE である必要があります。')}>
          <Input controlId="pcs-scale-down" type="number" inputMode="numeric" value={seconds} disabled={disabled}
            onChange={event => setSeconds(event.detail.value)}/>
        </FormField>
        <Button variant="primary" disabled={disabled || !seconds} onClick={save}>{t('Save', '保存')}</Button>
        {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
      </SpaceBetween>
    </Container>
  </SpaceBetween>;
}
