import React, {useEffect, useMemo, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {marketplaceClient, validProduct, validRequest} from './marketplace-agreements.mjs';

const utc = seconds => new Date(seconds * 1000).toISOString().slice(0, 19).replace('T', ' ');
const wrap = value => <span className="resource-identifier">{value}</span>;
const pair = (label, value) => ({label, value:wrap(value)});

function problem(t, error) {
  if (error.status === 403) return t('Check your Marketplace permissions.', 'Marketplace の権限を確認してください。');
  if (error.status === 404) return t('Check the ID or code. A request draft expires after 24 hours.',
    'ID またはコードを確認してください。依頼の下書きは 24 時間で失効します。');
  if (error.status === 409) return t('Check for an existing request or agreement. Each product has one trial.',
    '既存の依頼または契約を確認してください。各製品のトライアルは 1 回限りです。');
  return t('Could not verify the result. Check the details and retry with the same input.',
    '結果を確認できませんでした。内容を確認し、同じ入力でもう一度お試しください。');
}

function History({t, client, busy, open, selected}) {
  const [tokens, setTokens] = useState([]);
  const [page, setPage] = useState({});
  useEffect(() => {
    const controller = new AbortController();
    const {signal} = controller;
    setPage({});
    client.list(signal, tokens.at(-1)).then(
      data => { if (!signal.aborted) setPage(data); },
      error => { if (!signal.aborted) setPage({error}); });
    return () => controller.abort();
  }, [client, tokens]);

  const rows = page.agreementViewSummaries;
  const title = t('Agreements','契約一覧');
  function refresh() {
    setTokens([]);
    if (selected) open(selected);
  }
  const previous = () => setTokens(tokens.slice(0, -1));
  const next = () => setTokens([...tokens, page.nextToken]);
  return <SpaceBetween size="s">
    <Header variant="h3" actions={<Button iconName="refresh" disabled={busy} onClick={refresh}>
      {t('Refresh agreements','契約を更新')}</Button>}>{title}</Header>
    {page.error ? <Alert type="error">{problem(t, page.error)}</Alert> :
      <Table variant="embedded" items={rows || []} trackBy="agreementId" wrapLines ariaLabels={{tableLabel:title}}
        loading={!rows} loadingText={t('Loading agreements','契約を読み込み中')}
        empty={<Box textAlign="center">{t('No agreements','契約がありません')}</Box>}
        columnDefinitions={[
          {id:'id', minWidth:225, header:t('Agreement ID','契約 ID'), cell:r =>
            <Button variant="inline-link" disabled={busy} onClick={() => open(r.agreementId)}>{r.agreementId}</Button>},
          {id:'status', minWidth:120, header:t('Status','ステータス'), cell:r => r.status},
          {id:'product', minWidth:180, header:t('Product','製品'), cell:r => r.proposalSummary.resources[0].id},
          {id:'end', minWidth:175, header:t('End (UTC)','終了 (UTC)'), cell:r => utc(r.endTime)},
        ]}/>}
    {(tokens.length > 0 || page.nextToken) && <SpaceBetween direction="horizontal" size="s">
      <Button disabled={busy || !tokens.length} onClick={previous}>{t('Previous page','前のページ')}</Button>
      <Button disabled={busy || !page.nextToken} onClick={next}>{t('Next page','次のページ')}</Button>
    </SpaceBetween>}
  </SpaceBetween>;
}

function Trial({t, result, accept, cancel}) {
  const [confirm, setConfirm] = useState(false);
  const draft = result.status === 'DRAFT';
  const label = draft ? t('Request details','依頼の詳細') : t('Agreement details','契約の詳細');
  const days = result.term.duration.slice(1, -1);
  const users = result.term.grants[0].maxQuantity;
  const section = useRef(null);
  useEffect(() => { section.current.focus(); }, []);
  return <section ref={section} tabIndex={-1} aria-label={label}>
    <SpaceBetween size="m">
      <Header variant="h3">{label}</Header>
      <KeyValuePairs columns={3} minColumnWidth={200} items={[
        draft ? pair(t('Request ID','依頼 ID'), result.agreementRequestId) : pair(t('Agreement ID','契約 ID'), result.agreementId),
        pair(t('Product','製品'), result.proposalSummary.resources[0].id),
        {label:t('Status','ステータス'), value:<StatusIndicator type={result.status === 'ACTIVE' ? 'success' : 'info'}>{result.status}</StatusIndicator>},
        pair(t('Trial terms','トライアル条件'), t(days + ' days, ' + users + ' user', days + ' 日間、' + users + ' ユーザー')),
        ...(draft ? [pair(t('Created (UTC)','作成 (UTC)'), utc(result.createdAt))] : [
          pair(t('End (UTC)','終了 (UTC)'), utc(result.endTime)),
          pair(t('Entitlement','利用権'), result.entitlement.status),
        ]),
      ]}/>
      {draft && <Button variant="primary" onClick={accept}>{t('Accept trial','トライアルを承諾')}</Button>}
      {result.status === 'ACTIVE' && <Button onClick={() => setConfirm(true)}>{t('Cancel trial','トライアルを解約')}</Button>}
      <Modal visible={confirm} onDismiss={() => setConfirm(false)} closeAriaLabel={t('Close','閉じる')}
        header={t('Cancel this trial?', 'このトライアルを解約しますか？')}
        footer={<Box float="right"><SpaceBetween direction="horizontal" size="s">
          <Button variant="link" onClick={() => setConfirm(false)}>{t('Keep trial','トライアルを継続')}</Button>
          <Button variant="primary" onClick={cancel}>{t('Confirm cancellation','解約を確定')}</Button>
        </SpaceBetween></Box>}>
        <SpaceBetween size="s">
          {wrap(result.agreementId)}
          <Box>{t('Access ends immediately. This product cannot start another trial.',
            '利用権が直ちに失効します。この製品のトライアルは再開できません。')}</Box>
        </SpaceBetween>
      </Modal>
    </SpaceBetween>
  </section>;
}

function SellerResult({t, result}) {
  const item = result.entitlement;
  return item ? <KeyValuePairs columns={3} minColumnWidth={200} items={[
    pair(t('Product code','製品コード'), result.ProductCode),
    pair(t('Buyer account','購入者アカウント'), item.CustomerAWSAccountId),
    pair(t('Dimension','ディメンション'), item.Dimension),
    pair(t('Quantity','数量'), item.Value.IntegerValue),
    pair(t('Expires (UTC)','有効期限 (UTC)'), utc(item.ExpirationDate)),
  ]}/> : <StatusIndicator type="info">{t('No active entitlements','有効な利用権がありません')}</StatusIndicator>;
}

export function MarketplaceAgreementsPanel({model, request, onPending, t}) {
  const seller = model === 'marketplace-entitlement';
  const client = useMemo(() => marketplaceClient(request), [request]);
  const [product, setProduct] = useState('');
  const [id, setId] = useState('');
  const [revision, setRevision] = useState(0);
  const [view, setView] = useState({});
  const busy = !!view.action;
  const current = useRef(null);
  useEffect(() => () => current.current?.abort(), [client]);

  async function run(action, agreementId) {
    if (current.current) return;
    const controller = new AbortController();
    const {signal} = controller;
    current.current = controller;
    setView({action});
    const writing = ['create','accept','cancel'].includes(action);
    if (writing) onPending(true);
    let receipt;
    try {
      if (action === 'create') {
        receipt = await client.create(signal, product.trim());
        setId(receipt);
      } else if (action === 'accept') {
        agreementId = await client.accept(signal, view.result.agreementRequestId);
        receipt = agreementId;
      } else if (action === 'cancel') {
        await client.cancel(signal, agreementId);
        receipt = agreementId;
      }
      const result = seller ? await client.seller(signal, product.trim())
        : agreementId ? await client.details(signal, agreementId)
        : await client.review(signal, receipt || id.trim());
      if (!signal.aborted) setView({result});
    } catch (error) {
      if (!signal.aborted) setView({error, receipt});
    } finally {
      current.current = null;
      if (writing) onPending(false);
      if (!signal.aborted && (action === 'accept' || action === 'cancel')) setRevision(n => n + 1);
    }
  }

  const title = seller ? t('Seller entitlements','販売者の利用権一覧') : t('Trial agreements','トライアル契約');
  const productLabel = t('Product code or entity ID','製品コードまたはエンティティ ID');
  const requestLabel = t('Request ID','依頼 ID');
  return <section aria-label={title}>
    <Container header={<Header variant="h2" description={seller
      ? t('Check the local buyer’s current access in us-east-1.', 'us-east-1 のローカル購入者の現在の利用権を確認します。')
      : t('One local trial per SaaS draft in us-east-1. Nothing is published or billed.',
        'us-east-1 の SaaS 製品の下書きごとに 1 回だけ試せます。製品の公開や課金はありません。')}>{title}</Header>}>
      <SpaceBetween size="l">
        <ColumnLayout columns={seller ? 1 : 2} minColumnWidth={280}>
          <SpaceBetween size="s">
            <FormField label={productLabel} description={t('Use a draft from Marketplace catalog.', 'Marketplace カタログの製品の下書きを指定します。')}
              errorText={product.trim() && !validProduct(product.trim()) ? t('Enter a 25-character code or a prod- ID.', '25 文字のコードまたは prod- で始まる ID を入力してください。') : undefined}>
              <Input value={product} ariaLabel={productLabel} disabled={busy} onChange={({detail}) => {setProduct(detail.value); setView({});}}/>
            </FormField>
            <Button disabled={busy || !validProduct(product.trim())} onClick={() => run(seller ? 'seller' : 'create')}>
              {seller ? t('View entitlements','利用権を表示') : t('Create request','依頼を作成')}</Button>
          </SpaceBetween>
          {!seller && <SpaceBetween size="s">
            <FormField label={requestLabel} description={t('Save this ID to reopen the draft within 24 hours.', 'この ID を控えると、24 時間以内に下書きを再表示できます。')}
              errorText={id.trim() && !validRequest(id.trim()) ? t('Enter an ar- ID.', 'ar- で始まる ID を入力してください。') : undefined}>
              <Input value={id} ariaLabel={requestLabel} disabled={busy} onChange={({detail}) => {setId(detail.value); setView({});}}/>
            </FormField>
            <Button disabled={busy || !validRequest(id.trim())} onClick={() => run('review')}>{t('View request','依頼を表示')}</Button>
          </SpaceBetween>}
        </ColumnLayout>
        {busy && <StatusIndicator type="loading">{t('Checking Marketplace','Marketplace を確認中')}</StatusIndicator>}
        {view.error && <Alert type="error" header={view.receipt && t('Change saved, details unavailable','変更を保存しましたが、詳細を取得できませんでした')}>
          {view.receipt ? wrap(view.receipt) : problem(t, view.error)}
        </Alert>}
        {view.result && (seller ? <SellerResult t={t} result={view.result}/> :
          <Trial t={t} result={view.result} accept={() => run('accept')} cancel={() => run('cancel', view.result.agreementId)}/>)}
        {!seller && <History key={revision} t={t} client={client} busy={busy} selected={view.result?.agreementId} open={agreementId => run('open', agreementId)}/>}
      </SpaceBetween>
    </Container>
  </section>;
}
