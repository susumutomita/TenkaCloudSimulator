import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';
import {selectWhenIdle} from './idle-selection.mjs';
import {brokerRows, brokerUpdate, canChange, errorText, parseBody, pendingSummary, stateType} from './mq-brokers.mjs';

export default function MQBrokers({region, request, onPending}) {
  const {t} = useLocale();
  const [rows, setRows] = useState([]);
  const [selectedId, setSelectedId] = useState(null);
  const broker = rows.find(row => row.id === selectedId);
  const [editor, setEditor] = useState(null);
  const detail = editor?.detail;
  const [feedback, setFeedback] = useState(null);
  const [busy, setBusy] = useState(false);
  const [confirm, setConfirm] = useState(false);
  const active = useRef(null), latest = useRef(null);
  function show(next) {
    latest.current = next;
    setEditor(next);
  }
  const call = useCallback(async (path, method, signal, input) => {
    const options = {method, signal, headers: {'X-Simulator-Service': 'mq', 'X-Simulator-Region': region}};
    if (input) {
      options.headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify(input);
    }
    const response = await request(path, options);
    const body = parseBody(await response.text());
    signal.throwIfAborted();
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
  async function read(item, signal) {
    const result = await call('/v1/brokers/' + encodeURIComponent(item.id), 'GET', signal);
    if (result.brokerId !== item.id || typeof result.brokerArn !== 'string' || !result.brokerArn.startsWith('arn:aws:mq:' + region + ':') ||
        (item.arn && result.brokerArn !== item.arn) || (result.brokerName && result.brokerName !== item.name)) {
      throw Error(t('The broker details do not match the selected broker.', '取得した情報が選択したブローカーと一致しません。'));
    }
    return result;
  }
  function display(item, result) {
    // Reboot can change the state and apply a pending instance type.
    setRows(list => list.map(row => row.id === item.id ? {...row,
      state: result.brokerState ?? row.state, instance: result.hostInstanceType ?? row.instance} : row));
    show({detail: result, target: '', automatic: result.autoMinorVersionUpgrade});
  }
  async function list(signal, keepId) {
    setSelectedId(null); show(null);
    const pages = []; let token = '';
    do {
      const page = await call('/v1/brokers?maxResults=100' + (token ? '&nextToken=' + encodeURIComponent(token) : ''), 'GET', signal);
      pages.push(page); token = page.nextToken || '';
    } while (token && pages.length < 5);
    const updated = brokerRows(pages);
    setRows(updated);
    const item = updated.find(row => row.id === keepId);
    if (item) {setSelectedId(item.id); display(item, await read(item, signal));}
  }
  useEffect(() => {
    setRows([]);
    run(signal => list(signal));
    return () => {
      latest.current = null;
      if (active.current) {active.current.abort(); active.current = null; onPending(false);}
    };
  }, [region, request]);
  const refresh = () => run(signal => list(signal, selectedId));
  const select = items => selectWhenIdle(active, items, next => {
    setSelectedId(next[0]?.id); show(null); setFeedback(null); setConfirm(false);
  }, item => run(async signal => display(item, await read(item, signal))));
  const writable = !!broker && !!detail && detail.brokerId === broker.id && canChange(detail.brokerState);
  const editable = writable && typeof detail.autoMinorVersionUpgrade === 'boolean' && ['ACTIVEMQ', 'RABBITMQ'].includes(detail.engineType);
  const {input, problem} = editable ? brokerUpdate(detail, editor.target, editor.automatic) : {};
  const dirty = editable && problem !== 'unchanged';
  function edit(fields) {
    if (active.current || latest.current !== editor) return;
    setFeedback(null);
    show({...editor, ...fields});
  }
  function change(method, done) {
    // A delayed event from an older selection or draft cannot write.
    if (!writable || latest.current !== editor || (method === 'PUT' && !input) || (method === 'POST' && dirty)) return;
    return run(async signal => {
      const path = '/v1/brokers/' + encodeURIComponent(broker.id) + (method === 'POST' ? '/reboot' : '');
      if (method === 'PUT') {
        // UpdateBroker has no revision token. Recheck the values the
        // operator edited before replacing another client's pending change.
        const current = await read(broker, signal);
        if (['brokerState', 'engineType', 'engineVersion', 'pendingEngineVersion', 'autoMinorVersionUpgrade'].some(key => current[key] !== detail[key])) {
          display(broker, current);
          throw Error(t('Broker settings changed. Review the latest values before saving.',
            'ブローカーの設定が変更されました。最新の値を確認してから保存してください。'));
        }
      }
      await call(path, method, signal, method === 'PUT' ? input : undefined);
      show(null);
      // UpdateBroker echoes the input. DescribeBroker distinguishes a
      // pending version from the version in effect.
      try {
        if (method === 'DELETE') await list(signal);
        else display(broker, await read(broker, signal));
      } catch (error) {
        throw Error(done + t('. Refresh failed. ', '。再読み込みに失敗しました。') + error.message);
      }
      setFeedback({type: 'success', message: done});
    });
  }
  const pending = detail ? pendingSummary(detail, t) : '';
  return <Container header={<Header variant="h2" actions={<Button iconName="refresh" disabled={busy} onClick={refresh}>{t('Refresh', '更新')}</Button>}>
      {t('Amazon MQ brokers', 'Amazon MQ ブローカー')}</Header>}>
    <SpaceBetween size="m">
      <Box>{t('The simulator stores broker configuration and lifecycle only. It serves no broker endpoint or message transport.',
        'シミュレーターが保持するのはブローカーの設定とライフサイクルのみです。ブローカーのエンドポイントやメッセージ転送は提供しません。')}</Box>
      <SelectableTable label={t('Amazon MQ brokers', 'Amazon MQ ブローカー')} rowName={r => r.name}
        items={rows} trackBy="id" selectedItems={broker ? [broker] : []} onSelectionChange={e => select(e.detail.selectedItems)} isItemDisabled={() => busy}
        loading={busy && rows.length === 0} loadingText={t('Loading brokers', 'ブローカーを読み込み中')}
        empty={<Box textAlign="center">{t('No brokers in this Region', 'このリージョンにブローカーはありません')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name', '名前'), minWidth: 160, cell: r => r.name},
          {id: 'state', header: t('State', '状態'), minWidth: 200, cell: r => <StatusIndicator type={stateType(r.state)}>{r.state}</StatusIndicator>},
          {id: 'engine', header: t('Engine', 'エンジン'), minWidth: 120, cell: r => r.engine},
          {id: 'mode', header: t('Deployment mode', 'デプロイモード'), minWidth: 220, cell: r => r.mode},
          {id: 'instance', header: t('Instance type', 'インスタンスタイプ'), minWidth: 140, cell: r => r.instance}]}/>
      {detail && <SpaceBetween size="xs">
        <Box>{detail.brokerArn}</Box>
        <Box>{t('Current engine version: ', '現在のエンジンバージョン: ')}{detail.engineVersion || t('Unspecified', '未指定')}</Box>
        {pending && <Box>{t('Pending until reboot: ', '再起動まで保留中: ') + pending}</Box>}
        {typeof detail.autoMinorVersionUpgrade === 'boolean' && <Box>{t('Automatic minor version upgrades: ', 'マイナーバージョンの自動アップグレード: ')}
          {detail.autoMinorVersionUpgrade ? t('Enabled', '有効') : t('Disabled', '無効')}</Box>}
      </SpaceBetween>}
      {editable && <form onSubmit={event => {event.preventDefault(); change('PUT', t('Broker update accepted', 'ブローカーの更新を受け付けました'));}}>
        <SpaceBetween size="s">
          <FormField label={t('Target engine version', '変更先のエンジンバージョン')} controlId="mq-engine-version"
            description={t('Leave blank to keep the current or pending version. A new version takes effect on reboot.',
              '空欄にすると現在または保留中のバージョンを維持します。新しいバージョンは再起動時に反映されます。')}
            errorText={problem === 'version' ? t('Enter major.minor or major.minor.patch using up to 32 characters and no leading zeros.',
              '先頭の余分な 0 を除き、メジャー.マイナー または メジャー.マイナー.パッチ の形式で 32 文字以内で入力してください。') :
              problem === 'downgrade' ? t('Choose a version at least as high as the current version.', '現在と同じか、それより新しいバージョンを指定してください。') : undefined}>
            <Input value={editor.target} disabled={busy} placeholder={detail.pendingEngineVersion || detail.engineVersion}
              onChange={event => edit({target: event.detail.value})}/>
          </FormField>
          <FormField errorText={problem === 'automatic' ? t('Keep automatic upgrades enabled when the current version is unknown or either version is ActiveMQ 5.18 or later or RabbitMQ 3.13 or later.',
            '現在のバージョンが不明な場合や、現在または変更先が ActiveMQ 5.18 以上、RabbitMQ 3.13 以上の場合は自動アップグレードを有効にしてください。') : undefined}>
            <Checkbox checked={editor.automatic} disabled={busy} onChange={event => edit({automatic: event.detail.checked})}
              description={t('This setting takes effect immediately when saved.', 'この設定は保存後すぐに反映されます。')}>
              {t('Enable automatic minor version upgrades', 'マイナーバージョンの自動アップグレードを有効にする')}
            </Checkbox>
          </FormField>
          <SpaceBetween direction="horizontal" size="s">
            <Button variant="primary" formAction="submit" disabled={busy || !input}>{t('Save changes', '変更を保存')}</Button>
            <Button formAction="none" disabled={busy || !dirty} onClick={() => edit({target: '', automatic: detail.autoMinorVersionUpgrade})}>{t('Discard changes', '変更を破棄')}</Button>
          </SpaceBetween>
        </SpaceBetween>
      </form>}
      <SpaceBetween direction="horizontal" size="s">
        <Button disabled={busy || !writable || dirty} onClick={() => change('POST', t('Reboot accepted', '再起動を受け付けました'))}>{t('Reboot broker', 'ブローカーを再起動')}</Button>
        <Button disabled={busy || !writable} onClick={() => setConfirm(true)}>{t('Delete broker', 'ブローカーを削除')}</Button>
      </SpaceBetween>
      {feedback && <Alert type={feedback.type}>{feedback.message}</Alert>}
    </SpaceBetween>
    <Modal visible={confirm} onDismiss={() => setConfirm(false)} header={t('Delete broker', 'ブローカーを削除')} closeAriaLabel={t('Close', '閉じる')}
      footer={<SpaceBetween direction="horizontal" size="s"><Button onClick={() => setConfirm(false)}>{t('Cancel', 'キャンセル')}</Button>
        <Button variant="primary" onClick={() => change('DELETE', t('Deletion started', '削除を開始しました'))}>{t('Delete', '削除')}</Button></SpaceBetween>}>
      {t('Delete broker ', 'ブローカーを削除します：') + (broker ? broker.name : '')}
    </Modal>
  </Container>;
}
