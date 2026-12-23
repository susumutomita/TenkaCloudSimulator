import React, {useCallback, useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import SelectableTable from './selectable-table.jsx';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {MESSAGE_TYPES, SENDER_COUNTRIES, collectPages, failureText, historyText, operationRequest, originOptions, parseBody, sectionErrors, selectionLoader, sendRequest, senderRequest, sinkPath, sinkRows, statusType} from './sms-messaging.mjs';

export default function SMSMessaging({region, request, onPending}) {
  const {t} = useLocale();
  const [senders, setSenders] = useState([]), [pools, setPools] = useState([]), [messages, setMessages] = useState([]);
  const [chosenSender, setChosenSender] = useState([]), [chosenPool, setChosenPool] = useState([]), [chosenMessage, setChosenMessage] = useState([]);
  const [members, setMembers] = useState({id: null, detail: null, error: ''});
  const [errors, setErrors] = useState({}), [notice, setNotice] = useState(''), [truncated, setTruncated] = useState(false);
  const [busy, setBusy] = useState(false);
  const [sender, setSender] = useState({id: '', country: 'AT', types: ['TRANSACTIONAL']});
  const [poolType, setPoolType] = useState('TRANSACTIONAL');
  const [send, setSend] = useState({destination: '', origin: '', body: '', feedback: false});
  const mounted = useRef(true), writing = useRef(null), reads = useRef({});
  const report = useCallback((section, error) => {if (mounted.current) setErrors(state => sectionErrors(state, section, error));}, []);
  const call = useCallback(async (operation, input, signal) => {
    const {path, options} = operationRequest(operation, region, input);
    return parseBody(await (await request(path, {...options, signal})).text());
  }, [request, region]);
  // Each list keeps its own request and its own error; a newer read of a list replaces the older one.
  const read = useCallback(async (section, load, apply) => {
    reads.current[section]?.abort();
    const controller = reads.current[section] = new AbortController();
    try {
      const value = await load(controller.signal);
      if (mounted.current && reads.current[section] === controller) {apply(value); report(section, '');}
    } catch (error) {
      if (mounted.current && reads.current[section] === controller) report(section, failureText(error));
    }
  }, [report]);
  const loadSenders = useCallback(() => read('senders', signal => collectPages(token => call('DescribeSenderIds', token ? {NextToken: token} : {}, signal), 'SenderIds'),
    result => {setSenders(result.items); setTruncated(value => value || result.truncated);}), [read, call]);
  const loadPools = useCallback(() => read('pools', signal => collectPages(token => call('DescribePools', token ? {NextToken: token} : {}, signal), 'Pools'),
    result => {setPools(result.items); setTruncated(value => value || result.truncated);}), [read, call]);
  const loadMessages = useCallback(() => read('messages', async signal => sinkRows(parseBody(await (await request(sinkPath(region), {signal})).text())), setMessages), [read, request, region]);
  const loader = useMemo(() => selectionLoader(
    async (id, signal) => (await collectPages(token => call('ListPoolOriginationIdentities', {PoolId: id, ...(token ? {NextToken: token} : {})}, signal), 'OriginationIdentities')).items,
    state => {if (mounted.current) setMembers(state);}), [call]);
  useEffect(() => {
    mounted.current = true;
    loadSenders(); loadPools(); loadMessages();
    return () => {
      mounted.current = false;
      Object.values(reads.current).forEach(controller => controller.abort());
      loader.select('');
      if (writing.current) {writing.current.abort(); writing.current = null; onPending(false);}
    };
  }, [region]);
  const selectPool = items => {setChosenPool(items); loader.select(items[0]?.PoolId || '');};
  // One write at a time. Its result is reported in the action section only.
  async function write(work, done) {
    if (writing.current) return;
    const controller = writing.current = new AbortController();
    setBusy(true); onPending(true); setNotice(''); report('action', '');
    try {
      const message = await work(controller.signal);
      if (mounted.current && writing.current === controller) setNotice(message);
    } catch (error) {
      if (writing.current === controller) report('action', failureText(error));
    } finally {
      if (writing.current === controller) {
        writing.current = null; onPending(false);
        if (mounted.current) {setBusy(false); done?.();}
      }
    }
  }
  const requestSender = () => {
    let input;
    try {input = senderRequest(sender);} catch (error) {report('action', error.message); return;}
    write(async signal => {const out = await call('RequestSenderId', input, signal); setSender(form => ({...form, id: ''})); return t('Requested sender ID ', '送信者 ID をリクエストしました: ') + out.SenderId;}, loadSenders);
  };
  const releaseSender = () => {
    const target = chosenSender[0];
    write(async signal => {await call('ReleaseSenderId', {SenderId: target.SenderIdArn, IsoCountryCode: target.IsoCountryCode}, signal); setChosenSender([]); return t('Released sender ID ', '送信者 ID を解放しました: ') + target.SenderId;}, loadSenders);
  };
  const createPool = () => {
    const target = chosenSender[0];
    write(async signal => {const out = await call('CreatePool', {OriginationIdentity: target.SenderIdArn, IsoCountryCode: target.IsoCountryCode, MessageType: poolType}, signal); return t('Created pool ', 'プールを作成しました: ') + out.PoolId;}, loadPools);
  };
  const deletePool = () => {
    const target = chosenPool[0];
    write(async signal => {await call('DeletePool', {PoolId: target.PoolId}, signal); selectPool([]); return t('Deleted pool ', 'プールを削除しました: ') + target.PoolId;}, loadPools);
  };
  // The pool and the sender ID are read from the current selections when the button is chosen.
  const changeMember = operation => {
    const pool = chosenPool[0], target = chosenSender[0];
    write(async signal => {
      await call(operation, {PoolId: pool.PoolId, OriginationIdentity: target.SenderIdArn, IsoCountryCode: target.IsoCountryCode}, signal);
      return (operation === 'AssociateOriginationIdentity' ? t('Associated ', '関連付けました: ') : t('Disassociated ', '関連付けを解除しました: ')) + target.SenderId;
    }, () => {if (loader.selected() === pool.PoolId) loader.select(pool.PoolId);});
  };
  const sendMessage = () => {
    let input;
    try {input = sendRequest(send);} catch (error) {report('action', error.message); return;}
    write(async signal => {const out = await call('SendTextMessage', input, signal); return t('Stored message ', 'メッセージを保存しました: ') + out.MessageId;}, loadMessages);
  };
  const putFeedback = status => {
    const target = chosenMessage[0];
    write(async signal => {await call('PutMessageFeedback', {MessageId: target.messageId, MessageFeedbackStatus: status}, signal); return t('Feedback set to ', 'フィードバックを設定しました: ') + status;}, loadMessages);
  };
  const removeMessage = () => {
    const target = chosenMessage[0];
    write(async signal => {
      const response = await request(sinkPath(region, target.messageId), {method: 'DELETE', signal});
      // The endpoint answers 204 with an empty body.
      if (response.status !== 204) throw Error('HTTP ' + response.status);
      setChosenMessage([]);
      return t('Deleted message ', 'メッセージを削除しました: ') + target.messageId;
    }, loadMessages);
  };
  const failed = section => errors[section] && <Alert type="error">{errors[section]}</Alert>;
  const origins = originOptions(senders, pools);
  const option = (value, options) => options.find(item => item.value === value) || null;
  const typeOptions = MESSAGE_TYPES.map(value => ({value, label: value}));
  const indicator = value => <StatusIndicator type={statusType(value)}>{value}</StatusIndicator>;
  return <Container header={<Header variant="h2" description={t('Messages are stored in the local sink of this Region. Nothing is sent to a carrier.', 'メッセージはこのリージョンのローカルシンクに保存されます。通信事業者には送信されません。')}
    actions={<Button iconName="refresh" disabled={busy} onClick={() => {setTruncated(false); loadSenders(); loadPools(); loadMessages(); loader.select(loader.selected() || '');}}>{t('Refresh', '更新')}</Button>}>{t('SMS sender IDs, pools and local messages', 'SMS 送信者 ID、プール、ローカルメッセージ')}</Header>}>
    <SpaceBetween size="m">
      {failed('action')}
      {notice && <Alert type="success">{notice}</Alert>}
      {truncated && <Alert type="warning">{t('More resources exist than are shown.', '表示しきれない数のリソースがあります。')}</Alert>}
      <SpaceBetween direction="horizontal" size="s">
        <FormField label={t('Sender ID', '送信者 ID')}><Input value={sender.id} disabled={busy} onChange={({detail}) => setSender(form => ({...form, id: detail.value}))}/></FormField>
        <FormField label={t('Country', '国')}><Select selectedOption={{value: sender.country, label: sender.country}} disabled={busy} options={SENDER_COUNTRIES.map(value => ({value, label: value}))}
          onChange={({detail}) => setSender(form => ({...form, country: detail.selectedOption.value}))}/></FormField>
        {MESSAGE_TYPES.map(type => <Box key={type} margin={{top: 'l'}}><Checkbox checked={sender.types.includes(type)} disabled={busy}
          onChange={({detail}) => setSender(form => ({...form, types: detail.checked ? [...form.types, type] : form.types.filter(value => value !== type)}))}>{type}</Checkbox></Box>)}
        <Box margin={{top: 'l'}}><Button variant="primary" disabled={busy || !sender.id} onClick={requestSender}>{t('Request sender ID', '送信者 ID をリクエスト')}</Button></Box>
      </SpaceBetween>
      {failed('senders')}
      <SelectableTable label={t('Sender IDs', '送信者 ID')} rowName={item => item.SenderId + ' ' + item.IsoCountryCode}
        items={senders} trackBy="SenderIdArn" selectedItems={chosenSender} onSelectionChange={({detail}) => setChosenSender(detail.selectedItems)}
        header={<Header variant="h3" counter={'(' + senders.length + ')'} actions={<SpaceBetween direction="horizontal" size="xs">
          <Select selectedOption={option(poolType, typeOptions)} disabled={busy} options={typeOptions} ariaLabel={t('Pool message type', 'プールのメッセージタイプ')} onChange={({detail}) => setPoolType(detail.selectedOption.value)}/>
          <Button disabled={busy || !chosenSender[0]} onClick={createPool}>{t('Create pool from sender ID', '送信者 ID からプールを作成')}</Button>
          <Button disabled={busy || !chosenSender[0]} onClick={releaseSender}>{t('Release', '解放')}</Button></SpaceBetween>}>{t('Sender IDs', '送信者 ID')}</Header>}
        empty={<Box textAlign="center">{t('No sender IDs', '送信者 ID はありません')}</Box>}
        columnDefinitions={[
          {id: 'id', header: t('Sender ID', '送信者 ID'), cell: item => item.SenderId, minWidth: 140},
          {id: 'country', header: t('Country', '国'), cell: item => item.IsoCountryCode, minWidth: 100},
          {id: 'types', header: t('Message types', 'メッセージタイプ'), cell: item => (item.MessageTypes || []).join(', ') || '-', minWidth: 220},
          {id: 'arn', header: 'ARN', cell: item => item.SenderIdArn, minWidth: 360}]}/>
      {failed('pools')}
      <SelectableTable label={t('Pools', 'プール')} rowName={item => item.PoolId}
        items={pools} trackBy="PoolId" selectedItems={chosenPool} onSelectionChange={({detail}) => selectPool(detail.selectedItems)}
        header={<Header variant="h3" counter={'(' + pools.length + ')'} actions={<Button disabled={busy || !chosenPool[0]} onClick={deletePool}>{t('Delete pool', 'プールを削除')}</Button>}>{t('Pools', 'プール')}</Header>}
        empty={<Box textAlign="center">{t('No pools', 'プールはありません')}</Box>}
        columnDefinitions={[
          {id: 'id', header: t('Pool ID', 'プール ID'), cell: item => item.PoolId, minWidth: 340},
          {id: 'status', header: t('Status', 'ステータス'), cell: item => indicator(item.Status), minWidth: 130},
          {id: 'type', header: t('Message type', 'メッセージタイプ'), cell: item => item.MessageType, minWidth: 170},
          {id: 'optout', header: t('Opt-out list', 'オプトアウトリスト'), cell: item => item.OptOutListName, minWidth: 150}]}/>
      {members.id && <SpaceBetween size="s">
        {members.error && <Alert type="error">{members.error}</Alert>}
        <Table items={members.detail || []} loading={!members.detail && !members.error} loadingText={t('Loading', '読み込み中')} trackBy="OriginationIdentityArn"
          header={<Header variant="h3" description={members.id} actions={<SpaceBetween direction="horizontal" size="xs">
            <Button disabled={busy || !chosenSender[0]} onClick={() => changeMember('AssociateOriginationIdentity')}>{t('Associate selected sender ID', '選択した送信者 ID を関連付け')}</Button>
            <Button disabled={busy || !chosenSender[0]} onClick={() => changeMember('DisassociateOriginationIdentity')}>{t('Disassociate selected sender ID', '選択した送信者 ID の関連付けを解除')}</Button></SpaceBetween>}>{t('Origination identities of the pool', 'プールの発信元 ID')}</Header>}
          empty={<Box textAlign="center">{t('No origination identities', '発信元 ID はありません')}</Box>}
          columnDefinitions={[
            {id: 'id', header: t('Sender ID', '送信者 ID'), cell: item => item.OriginationIdentity, minWidth: 140},
            {id: 'country', header: t('Country', '国'), cell: item => item.IsoCountryCode, minWidth: 100},
            {id: 'arn', header: 'ARN', cell: item => item.OriginationIdentityArn, minWidth: 360}]}/>
      </SpaceBetween>}
      <SpaceBetween size="s">
        <Header variant="h3" description={t('The destination must be a destination simulator phone number that AWS documents, for example +43676800442031 (success) or +43676800442032 (failure).', '宛先は AWS が公開している宛先シミュレーター電話番号である必要があります。例: +43676800442031（成功）、+43676800442032（失敗）。')}>{t('Send a text message', 'テキストメッセージを送信')}</Header>
        <SpaceBetween direction="horizontal" size="s">
          <FormField label={t('Origination identity', '発信元 ID')}><Select selectedOption={option(send.origin, origins)} disabled={busy} options={origins} placeholder={t('Choose a sender ID or pool', '送信者 ID またはプールを選択')}
            onChange={({detail}) => setSend(form => ({...form, origin: detail.selectedOption.value}))}/></FormField>
          <FormField label={t('Destination phone number', '宛先電話番号')}><Input value={send.destination} disabled={busy} onChange={({detail}) => setSend(form => ({...form, destination: detail.value}))}/></FormField>
          <Box margin={{top: 'l'}}><Checkbox checked={send.feedback} disabled={busy} onChange={({detail}) => setSend(form => ({...form, feedback: detail.checked}))}>{t('Message feedback', 'メッセージフィードバック')}</Checkbox></Box>
        </SpaceBetween>
        <FormField label={t('Message body', 'メッセージ本文')}><Textarea value={send.body} rows={3} disabled={busy} onChange={({detail}) => setSend(form => ({...form, body: detail.value}))}/></FormField>
        <Button variant="primary" disabled={busy} onClick={sendMessage}>{t('Send to the local sink', 'ローカルシンクに送信')}</Button>
      </SpaceBetween>
      {failed('messages')}
      <SelectableTable label={t('Local sink messages', 'ローカルシンクのメッセージ')} rowName={item => item.destination + ' ' + item.acceptedAt}
        items={messages} trackBy="messageId" selectedItems={chosenMessage} onSelectionChange={({detail}) => setChosenMessage(detail.selectedItems)}
        header={<Header variant="h3" counter={'(' + messages.length + ')'} description={t('Read by the team operator only. The service has no operation that returns a message.', 'チームのオペレーターだけが読み取れます。このサービスにはメッセージを返す操作がありません。')}
          actions={<SpaceBetween direction="horizontal" size="xs">
            <Button disabled={busy || chosenMessage[0]?.feedback === 'NOT_REQUESTED' || !chosenMessage[0]} onClick={() => putFeedback('RECEIVED')}>{t('Set feedback RECEIVED', 'フィードバックを RECEIVED に設定')}</Button>
            <Button disabled={busy || chosenMessage[0]?.feedback === 'NOT_REQUESTED' || !chosenMessage[0]} onClick={() => putFeedback('FAILED')}>{t('Set feedback FAILED', 'フィードバックを FAILED に設定')}</Button>
            <Button disabled={busy || !chosenMessage[0]} onClick={removeMessage}>{t('Delete message', 'メッセージを削除')}</Button></SpaceBetween>}>{t('Local sink messages', 'ローカルシンクのメッセージ')}</Header>}
        empty={<Box textAlign="center">{t('No messages', 'メッセージはありません')}</Box>}
        columnDefinitions={[
          {id: 'accepted', header: t('Accepted', '受付日時'), cell: item => item.acceptedAt, minWidth: 220},
          {id: 'destination', header: t('Destination', '宛先'), cell: item => item.destination, minWidth: 170},
          {id: 'status', header: t('Status', 'ステータス'), cell: item => indicator(item.status), minWidth: 150},
          {id: 'history', header: t('Simulated delivery', '模擬した配信の経過'), cell: item => historyText(item), minWidth: 280},
          {id: 'feedback', header: t('Feedback', 'フィードバック'), cell: item => indicator(item.feedback), minWidth: 170},
          {id: 'origin', header: t('Origination identity', '発信元 ID'), cell: item => item.originationIdentity, minWidth: 360},
          {id: 'body', header: t('Body', '本文'), cell: item => item.body, minWidth: 240},
          {id: 'id', header: t('Message ID', 'メッセージ ID'), cell: item => item.messageId, minWidth: 320}]}/>
    </SpaceBetween>
  </Container>;
}
