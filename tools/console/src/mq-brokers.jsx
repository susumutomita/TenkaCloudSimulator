import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {selectWhenIdle} from './idle-selection.mjs';
import {brokerRows, canChange, errorText, parseBody, pendingSummary, stateType} from './mq-brokers.mjs';

export default function MQBrokers({region, request, onPending}) {
  const {t} = useLocale();
  const [rows, setRows] = useState([]);
  const [chosen, setChosen] = useState([]);
  const [detail, setDetail] = useState(null);
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const active = useRef(null);
  useEffect(() => () => {if (active.current) {active.current.abort(); active.current = null; onPending(false);}}, []);
  const call = useCallback(async (path, method, signal) => {
    const response = await request(path, {method, signal, headers: {'X-Simulator-Service': 'mq', 'X-Simulator-Region': region}});
    const body = parseBody(await response.text());
    if (!response.ok) throw Error(errorText(response.status, body));
    return body;
  }, [request, region]);
  async function run(work) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); onPending(true); setFeedback(null); setConfirm(false);
    try {
      await work(controller.signal);
    } catch (error) {
      if (active.current === controller) setFeedback({type: 'error', message: error.message});
    } finally {
      if (active.current === controller) {active.current = null; setBusy(false); onPending(false);}
    }
  }
  const refresh = () => run(async signal => {
    const pages = []; let token = '';
    do {
      const page = await call('/v1/brokers?maxResults=100' + (token ? '&nextToken=' + encodeURIComponent(token) : ''), 'GET', signal);
      pages.push(page); token = page.nextToken || '';
    } while (token && pages.length < 5);
    setRows(brokerRows(pages)); setChosen([]); setDetail(null);
  });
  useEffect(() => {refresh();}, [region]);
  const broker = chosen[0];
  const select = items => selectWhenIdle(active, items,
    next => {setChosen(next); setDetail(null);},
    item => run(async signal => setDetail(await call('/v1/brokers/' + encodeURIComponent(item.id), 'GET', signal))));
  const change = (suffix, method, done) => run(async signal => {
    await call('/v1/brokers/' + encodeURIComponent(broker.id) + suffix, method, signal);
    setFeedback({type: 'success', message: done});
    const page = await call('/v1/brokers?maxResults=100', 'GET', signal);
    setRows(brokerRows([page])); setChosen([]); setDetail(null);
  });
  const pending = detail ? pendingSummary(detail) : '';
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} onClick={refresh}>{t('Refresh', '更新')}</Button>}>
      {t('Amazon MQ brokers', 'Amazon MQ ブローカー')}</Header>}>
    <SpaceBetween size="m">
      <Box>{t('The simulator stores broker configuration and lifecycle only. It serves no broker endpoint or message transport.',
        'シミュレーターが保持するのはブローカーの設定とライフサイクルのみです。ブローカーのエンドポイントやメッセージ転送は提供しません。')}</Box>
      <SelectableTable label={t('Amazon MQ brokers', 'Amazon MQ ブローカー')} rowName={r => r.name}
        items={rows} trackBy="id" selectedItems={chosen} onSelectionChange={e => select(e.detail.selectedItems)} isItemDisabled={() => busy}
        loading={busy && rows.length === 0} loadingText={t('Loading brokers', 'ブローカーを読み込み中')}
        empty={<Box textAlign="center">{t('No brokers in this Region', 'このリージョンにブローカーはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: r => r.name},
          {id: 'state', header: t('State', '状態'), minWidth: 200, cell: r => <StatusIndicator type={stateType(r.state)}>{r.state}</StatusIndicator>},
          {id: 'engine', header: t('Engine', 'エンジン'), minWidth: 120, cell: r => r.engine},
          {id: 'mode', header: t('Deployment mode', 'デプロイモード'), minWidth: 220, cell: r => r.mode},
          {id: 'instance', header: t('Instance type', 'インスタンスタイプ'), minWidth: 140, cell: r => r.instance}]}/>
      {detail && <Box>{detail.brokerArn}{pending && <div>{t('Pending until reboot: ', '再起動まで保留中: ') + pending}</div>}</Box>}
      <SpaceBetween direction="horizontal" size="s">
        <Button disabled={busy || !broker || !canChange(broker.state)} onClick={() => change('/reboot', 'POST', t('Reboot accepted', '再起動を受け付けました'))}>{t('Reboot broker', 'ブローカーを再起動')}</Button>
        <Button disabled={busy || !broker || !canChange(broker.state)} onClick={() => setConfirm(true)}>{t('Delete broker', 'ブローカーを削除')}</Button>
      </SpaceBetween>
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={() => setConfirm(false)} header={t('Delete broker', 'ブローカーを削除')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={() => change('', 'DELETE', t('Deletion started', '削除を開始しました'))}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {t('Delete broker ', 'ブローカーを削除します：') + (broker ? broker.name : '')}
    </Modal>
  </Container>;
}
