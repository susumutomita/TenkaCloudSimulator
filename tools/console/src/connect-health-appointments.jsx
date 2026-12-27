import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Link from '@cloudscape-design/components/link';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import ToggleButton from '@cloudscape-design/components/toggle-button';
import {useLocale} from './i18n.jsx';
import {appointmentFor, healthAppointmentsClient, practiceRegion, slots, visitors} from './connect-health-appointments.mjs';

function visitorLabel(t, visitor) {
  return visitor === 'Visitor1' ? t('Visitor 1','来訪者 1') : t('Visitor 2','来訪者 2');
}

function outcomeLabel(t, outcome) {
  return {
    Found:t('Found','予約あり'), NotBooked:t('Not booked','予約なし'), Booked:t('Booked','予約済み'),
    Rescheduled:t('Rescheduled','変更済み'), Cancelled:t('Cancelled','キャンセル済み'),
    NeedsStaff:t('Needs staff','スタッフの対応が必要'),
  }[outcome];
}

function History({rows}) {
  const {t} = useLocale();
  const title = t('Recent interactions','最近のやり取り');
  const actions = {
    Lookup:t('Appointment lookup','予約照会'), Book:t('Booking','予約'), Reschedule:t('Reschedule','日時変更'),
    Cancel:t('Cancellation','キャンセル'), RequestInterpreter:t('Interpreter request','通訳依頼'),
  };
  const time = slot => slot === 'none' ? t('No appointment','予約なし') : slot;
  return <section aria-label={title}>
    <Container header={<Header variant="h2" description={t('The last 20 interactions, newest first.',
      '直近 20 件を新しい順に表示します。')}>{title}</Header>}>
      {!rows.length ? <Box color="text-body-secondary">{t('No interactions yet.','まだ記録はありません。')}</Box>
        : <ol style={{margin:0, paddingInlineStart:'1.5em'}}>
          {rows.map((row, index) => <li key={index}>
            <Box padding={{vertical:'xs'}}>
              <SpaceBetween direction="horizontal" size="s">
                <Box variant="strong">{visitorLabel(t, row.visitor)}</Box>
                <span>{actions[row.action]}</span>
                <span>{time(row.previousSlot)}{row.previousSlot !== row.slot && ' → ' + time(row.slot)}</span>
                <StatusIndicator type={row.outcome === 'NeedsStaff' ? 'warning' : row.outcome === 'NotBooked' ? 'info' : 'success'}>
                  {outcomeLabel(t, row.outcome)}
                </StatusIndicator>
              </SpaceBetween>
            </Box>
          </li>)}
        </ol>}
    </Container>
  </section>;
}

function Practice({board, save, busy, visitor, setVisitor}) {
  const {t} = useLocale();
  const [confirm, setConfirm] = useState(false);
  const {data} = board;
  const latest = data.interactions[0];
  const selectedButton = useRef(null);
  const revision = useRef(data.revision);
  useEffect(() => {
    // Booking or cancelling removes the activated button. Keep keyboard focus on this visitor.
    if (revision.current !== data.revision && document.activeElement === document.body) selectedButton.current?.focus();
    revision.current = data.revision;
  }, [data.revision]);
  const booked = appointmentFor(data.appointments, visitor) !== 'none';
  const record = (action, slot = 'none') => save(signal => board.record(data, visitor, action, slot, signal));
  const end = t('End practice','練習を終了');
  return <SpaceBetween size="m">
    <Container header={<Header variant="h2" actions={<Button disabled={busy} ariaHaspopup="dialog"
      onClick={() => setConfirm(true)}>{end}</Button>}
      description={t('Choose a visitor, then select an available time or record a request.',
        '来訪者を選んでから、空き枠を選択するか依頼を記録してください。')}>
      {t('Training day','練習日の予約枠')}
    </Header>}>
      <SpaceBetween size="l">
        <div role="group" aria-label={t('Visitor','来訪者')}>
          <SpaceBetween direction="horizontal" size="xs">
            {visitors.map(id => <ToggleButton key={id} ref={id === visitor ? selectedButton : undefined}
              pressed={id === visitor} disabled={busy} onChange={() => setVisitor(id)}>
              {visitorLabel(t, id)}
            </ToggleButton>)}
          </SpaceBetween>
        </div>
        <ColumnLayout columns={3} variant="text-grid">
          {slots.map(slot => {
            const occupant = data.appointments.find(row => row.slot === slot)?.visitor;
            return <SpaceBetween key={slot} size="xs">
              <Box variant="awsui-value-large">{slot}</Box>
              {occupant
                ? <StatusIndicator type={occupant === visitor ? 'success' : 'stopped'}>
                  {visitorLabel(t, occupant)}
                </StatusIndicator>
                : <Button disabled={busy} onClick={() => record(booked ? 'Reschedule' : 'Book', slot)}>
                  {booked ? t('Move to ' + slot, slot + ' に変更') : t('Book ' + slot, slot + ' を予約')}
                </Button>}
            </SpaceBetween>;
          })}
        </ColumnLayout>
        <SpaceBetween size="xs">
          <SpaceBetween direction="horizontal" size="s">
            <Button disabled={busy} onClick={() => record('Lookup')}>{t('Look up appointment','予約を照会')}</Button>
            <Button disabled={busy} onClick={() => record('RequestInterpreter')}>{t('Request interpreter','通訳を依頼')}</Button>
            {booked && <Button disabled={busy} onClick={() => record('Cancel')}>{t('Cancel appointment','予約をキャンセル')}</Button>}
          </SpaceBetween>
          <Box color="text-body-secondary">{t('Interpreter requests flag a need for staff. No one is contacted.',
            '通訳を依頼すると、スタッフの対応が必要と記録されます。実際の連絡は行いません。')}</Box>
        </SpaceBetween>
        <div role="status" aria-atomic="true">
          {latest && <Box key={data.revision} variant="strong">
            {t('Latest result','直近の結果') + ' · ' + visitorLabel(t, latest.visitor) + ' · ' +
              outcomeLabel(t, latest.outcome) + (latest.slot === 'none' ? '' : ' · ' + latest.slot)}
          </Box>}
        </div>
      </SpaceBetween>
    </Container>
    <History rows={data.interactions}/>
    <Modal visible={confirm} header={end} closeAriaLabel={t('Close','閉じる')} onDismiss={() => setConfirm(false)}
      footer={<Box float="right"><SpaceBetween size="xs" direction="horizontal">
        <Button variant="link" onClick={() => setConfirm(false)}>{t('Keep practice','練習を続ける')}</Button>
        <Button variant="primary" disabled={busy} onClick={() => {
          setConfirm(false);
          save(signal => board.end(data, signal));
        }}>{t('Delete practice','練習データを削除')}</Button>
      </SpaceBetween></Box>}>
      {t('This permanently deletes the practice appointments and interaction history. The domain remains available.',
        '練習用の予約とやり取りの履歴をすべて削除します。元に戻すことはできません。ドメインは引き続き利用できます。')}
    </Modal>
  </SpaceBetween>;
}

function Problem({error}) {
  const {t} = useLocale();
  const message = error.status === 401 || error.status === 403
    ? t('Sign in as the operator and select simulator-admin.','運営者としてログインし、simulator-admin を選択してください。')
    : error.status === 409
    ? t('The schedule changed. Your action was not applied. Check the latest appointments before trying again.',
      '予約状況が変わったため、操作を反映できませんでした。最新の予約状況を確認してから再試行してください。')
    : error.status === 404
    ? t('This practice or domain no longer exists. Check the selected domain.',
      '練習データまたはドメインが削除されています。選択中のドメインを確認してください。')
    : t('Could not confirm the request. Refresh and check the schedule before trying again.',
      '処理結果を確認できませんでした。画面を更新し、予約状況を確認してから再試行してください。');
  return <Alert type="error">{message}</Alert>;
}

function Domain({board, select, busy, save, visitor, setVisitor}) {
  const {t} = useLocale();
  const {domains, selected, data, error} = board;
  const option = row => ({label:row.name || row.domainId, value:row.domainId, description:row.domainId});
  if (!selected) return <Container header={<Header variant="h2">{t('No domains','ドメインがありません')}</Header>}>
    {t('Use the local SDK to create an Amazon Connect Health domain in this Region, then refresh.',
      'ローカル SDK でこのリージョンに Amazon Connect Health ドメインを作成し、画面を更新してください。')}
  </Container>;
  return <SpaceBetween size="m">
    <Container>
      <FormField label={t('Domain','ドメイン')}>
        <Select disabled={busy} options={domains.map(option)} selectedOption={option(selected)}
          onChange={({detail}) => select(detail.selectedOption.value)}/>
      </FormField>
    </Container>
    {error ? <Problem error={error}/> : data ? <Practice board={board} busy={busy} save={save} visitor={visitor} setVisitor={setVisitor}/>
      : <Container header={<Header variant="h2">{t('Set up a training day','練習日の準備')}</Header>}>
        <SpaceBetween size="m">
          <div>{t('Start with two fictional visitors and three open times. Appointments and history are saved in this domain until you end practice.',
            '架空の来訪者 2 人と 3 つの空き枠から開始します。練習を終了するまで、このドメインに予約と履歴が保存されます。')}</div>
          <Button variant="primary" disabled={busy} onClick={() => save(board.start)}>{t('Start practice','練習を開始')}</Button>
        </SpaceBetween>
      </Container>}
  </SpaceBetween>;
}

export function HealthAppointments({request, region, onSaving}) {
  const {t} = useLocale();
  const supported = practiceRegion(region);
  const client = useMemo(() => healthAppointmentsClient(request, region), [request, region]);
  const [selection, setSelection] = useState({});
  const [choice, setChoice] = useState(null);
  const [result, setResult] = useState(null);
  const [saving, setSaving] = useState(null);
  const busy = saving === client;
  const write = useRef(null);
  const current = result?.client === client && result.selection === selection ? result : null;
  const board = current?.board;
  const selectedId = board?.selected?.domainId;
  useEffect(() => {
    if (!supported) return;
    const controller = new AbortController();
    const {signal} = controller;
    client.load(selection.id, signal).then(board => {
      if (!signal.aborted) setResult({client, selection, board, failure:selection.failure});
    }, error => {
      if (!signal.aborted) setResult({client, selection, error});
    });
    return () => controller.abort();
  }, [client, selection, supported]);
  useEffect(() => () => {
    if (write.current) {
      write.current.abort();
      write.current = null;
      onSaving(false);
    }
  }, [client, onSaving]);

  async function save(operation) {
    if (write.current) return;
    const controller = new AbortController();
    write.current = controller;
    setSaving(client);
    onSaving(true);
    try {
      const data = await operation(controller.signal);
      if (!controller.signal.aborted) {
        if (!data || !board.data) setChoice(null);
        setResult({client, selection, board:{...board, data}});
      }
    } catch (failure) {
      // Never replay a write. A stale or lost response requires a new domain and revision read.
      if (!controller.signal.aborted) setSelection({id:selectedId, failure});
    } finally {
      if (!controller.signal.aborted) {
        write.current = null;
        setSaving(null);
        onSaving(false);
      }
    }
  }

  return <ContentLayout header={<Header variant="h1"
    description={t('Practice scheduling for fictional visitors in Amazon Connect Health. No real appointments or clinical services are provided.',
      'Amazon Connect Health で架空の来訪者の予約対応を練習します。実際の予約や医療サービスの提供は行いません。')}
    actions={<SpaceBetween direction="horizontal" size="s" alignItems="center">
      <Link href="/_simulator/docs/connect-health-appointments.html">{t('Appointments API reference','予約 API リファレンス')}</Link>
      {supported && <Button iconName="refresh" ariaLabel={t('Refresh','更新')} loading={!current} disabled={busy}
        onClick={() => setSelection({id:selectedId ?? selection.id})}/>}
    </SpaceBetween>}>
    {t('Appointment practice','予約の練習')}
  </Header>}>
    <SpaceBetween size="m">
      {!supported && <Alert>{t('Select us-east-1 or us-west-2 to practice scheduling.',
        '予約を練習するには us-east-1 または us-west-2 を選択してください。')}</Alert>}
      {current?.failure && !board.error && <Problem error={current.failure}/>}
      {supported && !current && <StatusIndicator type="loading">{t('Loading domains','ドメインを読み込み中')}</StatusIndicator>}
      {current?.error && <Problem error={current.error}/>}
      {busy && <StatusIndicator type="loading">{t('Saving','保存中')}</StatusIndicator>}
      {board && <Domain key={selectedId ?? 'empty'} board={board} busy={busy} save={save}
        visitor={selectedId && choice?.id === selectedId ? choice.visitor : visitors[0]}
        setVisitor={visitor => setChoice({id:selectedId, visitor})}
        select={id => { setChoice(null); setSelection({id}); }}/>}
    </SpaceBetween>
  </ContentLayout>;
}
