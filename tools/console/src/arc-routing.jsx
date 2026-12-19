import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {arcCall, arcListAll, arcUpdateInput} from './arc-routing.mjs';

export default function ArcRoutingControls({region, request, onPending}) {
  const {t} = useLocale();
  const [panel, setPanel] = useState('');
  const [override, setOverride] = useState('');
  const [rows, setRows] = useState([]);
  const [truncated, setTruncated] = useState(false);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  async function run(work) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null);
    try {await work(controller.signal);}
    catch (error) {if (active.current === controller) setFeedback({type: 'error', message: error.message});}
    finally {if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}}
  }
  const load = signal => arcListAll(request, region, panel.trim() ? {ControlPanelArn: panel.trim()} : {}, signal)
    .then(result => {setRows(result.rows); setTruncated(result.truncated);});
  const change = (arn, state) => run(async signal => {
    await arcCall(request, region, 'UpdateRoutingControlState', arcUpdateInput(arn, state, override), signal);
    await load(signal);
    setOverride('');
    setFeedback({type: 'success', message: t('Routing control set to ', 'ルーティングコントロールを次の状態にしました：') + state});
  });
  return <Container header={<Header variant="h2" description={t('Reads and changes routing control states under their safety rules.',
      'セーフティルールの下でルーティングコントロールの状態を読み取り、変更します。')}>{t('Routing controls', 'ルーティングコントロール')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Control panel ARN', 'コントロールパネル ARN')} constraintText={t('Optional; empty lists every routing control.', '任意。空の場合はすべてのルーティングコントロールを表示します。')}>
        <Input value={panel} disabled={busy} onChange={({detail}) => setPanel(detail.value)}/></FormField>
      <FormField label={t('Safety rule ARNs to override', '上書きするセーフティルール ARN')} constraintText={t('Optional; separate with commas. Applies to the next state change.', '任意。カンマで区切ります。次の状態変更に適用されます。')}>
        <Input value={override} disabled={busy} onChange={({detail}) => setOverride(detail.value)}/></FormField>
      <Button disabled={busy} onClick={() => run(load)}>{t('List routing controls', 'ルーティングコントロールを一覧表示')}</Button>
      <Table items={rows} trackBy="arn" empty={t('No routing controls loaded', 'ルーティングコントロールは読み込まれていません')}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), cell: row => row.name},
          {id: 'panel', header: t('Control panel', 'コントロールパネル'), cell: row => row.panel},
          {id: 'state', header: t('State', '状態'), cell: row => row.state},
          {id: 'actions', header: t('Actions', 'アクション'), cell: row => <SpaceBetween direction="horizontal" size="xs">
            <Button disabled={busy || row.state === 'On'} onClick={() => change(row.arn, 'On')}>{t('Set On', 'On にする')}</Button>
            <Button disabled={busy || row.state === 'Off'} onClick={() => change(row.arn, 'Off')}>{t('Set Off', 'Off にする')}</Button></SpaceBetween>}]}/>
      {truncated && <Alert type="warning">{t('Only the first pages of routing controls are shown.', 'ルーティングコントロールの先頭のページのみ表示しています。')}</Alert>}
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
  </Container>;
}
