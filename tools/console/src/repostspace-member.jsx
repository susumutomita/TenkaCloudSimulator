import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import ContentLayout from '@cloudscape-design/components/content-layout';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Link from '@cloudscape-design/components/link';
import Modal from '@cloudscape-design/components/modal';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Textarea from '@cloudscape-design/components/textarea';
import {useLocale} from './i18n.jsx';
import {memberBoard, rePostMemberClient, validBody, validTitle} from './repostspace-member.mjs';

function MemberError({error}) {
  const {t} = useLocale();
  const message = {
    400: t('Check your question and the selected channel.', '質問と選択したチャンネルを確認してください。'),
    403: t('You do not have access to this action.', 'この操作を行う権限がありません。'),
    404: t('The question is no longer available.', 'この質問は現在表示できません。'),
    409: t('This channel has reached its limit of 50 questions.', 'このチャンネルの質問数が上限の50件に達しました。'),
  };
  return <Alert type="error" header={message[error.status] ?? t('The request could not be confirmed.', 'リクエストの結果を確認できませんでした。')}>
    {t('Refresh to check your current channels and questions.', '更新すると、現在のチャンネルと質問を確認できます。')}
  </Alert>;
}

function QuestionDialog({board, question, onSaving, cancel, finish}) {
  const {t} = useLocale();
  const [title, setTitle] = useState('');
  const [body, setBody] = useState('');
  const [busy, setBusy] = useState(false);
  const pending = useRef(null);
  useEffect(() => () => {
    if (pending.current) {
      pending.current.abort();
      onSaving(false);
    }
  }, [onSaving]);

  const disabled = !question && (!validTitle(title) || !validBody(body));
  async function submit() {
    if (pending.current || disabled) return;
    const controller = new AbortController();
    const {signal} = controller;
    pending.current = controller;
    setBusy(true);
    onSaving(true);
    try {
      if (question) await board.api.remove(question.questionId, signal);
      else await board.api.ask(title, body, signal);
      if (!signal.aborted) finish({deleted:!!question});
    } catch (error) {
      if (!signal.aborted) finish({error});
    } finally {
      if (!signal.aborted) {
        pending.current = null;
        onSaving(false);
      }
    }
  }

  return <Modal visible header={question ? t('Delete question','質問を削除') : t('Ask question','質問する')}
    closeAriaLabel={t('Close','閉じる')} onDismiss={() => { if (!pending.current) cancel(); }}
    footer={<Box float="right"><SpaceBetween size="xs" direction="horizontal">
      <Button disabled={busy} variant="link" onClick={cancel}>{t('Cancel','キャンセル')}</Button>
      <Button loading={busy} variant="primary" disabled={disabled} onClick={submit}>
        {question ? t('Delete','削除') : t('Post question','質問を投稿')}
      </Button>
    </SpaceBetween></Box>}>
    <SpaceBetween size="m">
      <Box variant="strong">{board.space.name} / {board.channel.channelName}</Box>
      {question ? <Alert type="warning">
        {t('This question will be permanently deleted.', 'この質問は完全に削除されます。')}
        <Box variant="strong" display="block">{question.title}</Box>
      </Alert> : <SpaceBetween size="m">
        <FormField label={t('Title','タイトル')} constraintText={t('Up to 160 characters.', '160文字以内で入力してください。')}
          errorText={title && !validTitle(title) ? t('Enter a short title on one line.', 'タイトルを1行で入力してください。') : undefined}>
          <Input disabled={busy} value={title} onChange={({detail}) => setTitle(detail.value)}/>
        </FormField>
        <FormField label={t('Details','詳細')} constraintText={t('Up to 4,000 characters. Members of this channel can read your question.',
          '4,000文字以内で入力してください。このチャンネルのメンバーが質問を読めます。')}
          errorText={body && !validBody(body) ? t('Enter up to 4,000 characters of plain text.', '4,000文字以内のテキストを入力してください。') : undefined}>
          <Textarea rows={6} disabled={busy} value={body} onChange={({detail}) => setBody(detail.value)}/>
        </FormField>
      </SpaceBetween>}
    </SpaceBetween>
  </Modal>;
}

function Questions({board, onSaving, finish}) {
  const {t, locale} = useLocale();
  const [dialog, open] = useState(null);
  return <Container header={<Header variant="h2" counter={'(' + board.questions.length + ')'}
    description={board.canAsk ? t('You can post questions in this channel.', 'このチャンネルで質問を投稿できます。')
      : t('You need the ASKER role to post questions in this channel.', 'このチャンネルで質問を投稿するには ASKER ロールが必要です。')}
    actions={board.canAsk && <Button variant="primary" onClick={() => open({})}>{t('Ask question','質問する')}</Button>}>
    {t('Questions','質問')}
  </Header>}>
    {!board.questions.length ? <Box padding="m" textAlign="center">{t('No questions yet','まだ質問はありません')}</Box>
      : <SpaceBetween size="l">{board.questions.map(row => <article key={row.questionId} style={{overflowWrap:'anywhere'}}>
        <Header variant="h3" description={<time dateTime={row.createdAt}>{new Date(row.createdAt).toLocaleString(locale)}</time>}
          actions={row.canDelete && <Button onClick={() => open({question:row})}>{t('Delete','削除')}</Button>}>
          {row.title}
        </Header>
        <div style={{whiteSpace:'pre-wrap'}}>{row.body}</div>
      </article>)}</SpaceBetween>}
    {dialog && <QuestionDialog board={board} question={dialog.question} onSaving={onSaving}
      cancel={() => open(null)} finish={finish}/>}
  </Container>;
}

function Memberships({board, select}) {
  const {t} = useLocale();
  const {spaces, space, channel} = board;
  const spaceOption = item => ({value:item.spaceId, label:item.name});
  const channelOption = item => ({value:item.channelId, label:item.channelName});
  return <Container><ColumnLayout columns={2}>
    <FormField label={t('Space','スペース')}>
      <Select options={spaces.map(spaceOption)} selectedOption={spaceOption(space)}
        onChange={({detail}) => select({spaceId:detail.selectedOption.value})}/>
    </FormField>
    <FormField label={t('Channel','チャンネル')}>
      <Select options={space.channels.map(channelOption)} selectedOption={channel ? channelOption(channel) : null}
        disabled={!channel} placeholder={t('No channels available','利用できるチャンネルがありません')}
        onChange={({detail}) => select({spaceId:space.spaceId, channelId:detail.selectedOption.value})}/>
    </FormField>
  </ColumnLayout></Container>;
}

export function RePostMember({request, region, onSaving}) {
  const {t} = useLocale();
  const client = useMemo(() => rePostMemberClient(request, region), [request, region]);
  const [selection, setSelection] = useState({});
  const [result, setResult] = useState(null);
  const [notice, setNotice] = useState(null);
  useEffect(() => {
    const controller = new AbortController();
    const {signal} = controller;
    memberBoard(client, selection, signal).then(board => {
      if (!signal.aborted) setResult({client, selection, board});
    }, error => {
      if (!signal.aborted) setResult({client, selection, error});
    });
    return () => controller.abort();
  }, [client, selection]);

  // Never keep the previous reader's questions visible during a reload,
  // after a denied mutation, or when a channel or membership disappears.
  const current = result?.client === client && result.selection === selection ? result : null;
  const board = current?.board;
  const choice = {spaceId:board?.space?.spaceId, channelId:board?.channel?.channelId};
  function select(next) {
    setNotice(null);
    setSelection(next);
  }
  function finish(outcome) {
    if (outcome.error) {
      setResult({client, selection, error:outcome.error});
      setNotice(null);
    } else {
      setNotice(outcome);
      setSelection(choice);
    }
  }

  return <ContentLayout header={<Header variant="h1"
    description={t('Read and ask questions in your local re:Post Private channels.',
      'ローカルの re:Post Private チャンネルで質問を閲覧、投稿できます。')}
    actions={<SpaceBetween direction="horizontal" size="s" alignItems="center">
      <Link href="/_simulator/docs/repostspace-member.html">{t('Member API reference','メンバー API リファレンス')}</Link>
      <Button iconName="refresh" ariaLabel={t('Refresh','更新')} loading={!current} onClick={() => select(choice)}/>
    </SpaceBetween>}>
    {t('Channel questions','チャンネルの質問')}
  </Header>}>
    <SpaceBetween size="l">
      {notice && <Alert type="success" dismissible dismissAriaLabel={t('Dismiss','閉じる')} onDismiss={() => setNotice(null)}>
        {notice.deleted ? t('Question deleted.', '質問を削除しました。') : t('Question posted.', '質問を投稿しました。')}
      </Alert>}
      {!current ? <StatusIndicator type="loading">{t('Loading','読み込み中')}</StatusIndicator>
        : current.error ? <MemberError error={current.error}/>
        : !board.space ? <Alert header={t('No spaces available','利用できるスペースがありません')}>
          {t('You have no space memberships in this Region.', 'このリージョンで参加しているスペースはありません。')}
        </Alert>
        : <Memberships board={board} select={select}/>}
      {board?.channel && <Questions board={board} onSaving={onSaving} finish={finish}/>}
    </SpaceBetween>
  </ContentLayout>;
}
