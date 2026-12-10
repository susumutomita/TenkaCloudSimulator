import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Checkbox from '@cloudscape-design/components/checkbox';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {actionBody, domainSummary, failureMessage, indexFieldRows, indexedFieldNames, validDomainName, validFieldName} from './cloudsearch-domain.mjs';

export default function CloudSearchIndex({region, request}) {
  const {t} = useLocale();
  const [domain, setDomain] = useState('');
  const [view, setView] = useState(null);
  const [field, setField] = useState('');
  const [returnable, setReturnable] = useState(true);
  const [message, setMessage] = useState(null);
  const [busy, setBusy] = useState(false);
  const active = useRef(null);
  useEffect(() => () => active.current?.abort(), []);
  const call = async (action, params, signal) => {
    const response = await request('/', {method: 'POST', signal,
      headers: {'Content-Type': 'application/x-www-form-urlencoded', 'X-Simulator-Service': 'cloudsearch', 'X-Simulator-Region': region},
      body: actionBody(action, params)});
    const body = await response.text();
    if (!response.ok) throw Error(failureMessage(response.status, body));
    return body;
  };
  async function load(name, notice) {
    const signal = active.current.signal;
    const fields = indexFieldRows(await call('DescribeIndexFields', {DomainName: name}, signal));
    const summary = domainSummary(await call('DescribeDomains', {'DomainNames.member.1': name}, signal), name);
    if (!summary) throw Error(t('The domain does not exist.', 'ドメインが存在しません。'));
    if (active.current?.signal === signal) setView({name, fields, ...summary, notice});
  }
  async function run(work) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller; setBusy(true); setMessage(null);
    try { await work(controller.signal); }
    catch (error) { if (active.current === controller) {setView(null); setMessage(error.message);} }
    finally { if (active.current === controller) {active.current = null; setBusy(false);} }
  }
  // Changes and the reload after them go to the loaded domain, not to whatever
  // the name field holds now.
  const act = (action, params, notice) => {
    const name = view.name;
    return run(async signal => {
      const body = await call(action, {DomainName: name, ...params}, signal);
      await load(name, notice(body));
    });
  };
  const columns = [
    {id: 'name', header: t('Field', 'フィールド'), cell: r => r.name, minWidth: 140},
    {id: 'type', header: t('Type', '種別'), cell: r => r.type, minWidth: 80},
    {id: 'return', header: t('Returned in results', '結果に返す'), cell: r => r.returnEnabled ? t('Yes', 'はい') : t('No', 'いいえ'), minWidth: 130},
    {id: 'state', header: t('State', '状態'), cell: r => r.state + (r.pendingDeletion ? ' (' + t('pending deletion', '削除待ち') + ')' : ''), minWidth: 200},
    {id: 'remove', header: '', minWidth: 110, cell: r => <Button disabled={busy || r.pendingDeletion}
      onClick={() => act('DeleteIndexField', {IndexFieldName: r.name}, () => t('Field removal is pending.', 'フィールドの削除は保留中です。'))}>{t('Delete', '削除')}</Button>},
  ];
  return <Container header={<Header variant="h2" description={t('Text index fields of a search domain. A change is pending until you run IndexDocuments; documents are uploaded and searched through the endpoints shown after that.', '検索ドメインのテキスト索引フィールドです。変更は IndexDocuments を実行するまで保留され、その後に表示されるエンドポイントで文書をアップロードして検索します。')}>{t('Index fields', '索引フィールド')}</Header>}>
    <SpaceBetween size="m">
      <FormField label={t('Domain name', 'ドメイン名')}>
        <Input value={domain} disabled={busy} onChange={e => setDomain(e.detail.value)}/>
      </FormField>
      <Button disabled={busy || !validDomainName(domain)} onClick={() => run(signal => load(domain, null))}>{t('Load domain', 'ドメインを読み込む')}</Button>
      {message && <Alert type="error">{message}</Alert>}
      {view && <SpaceBetween size="m">
        <Box>{t('Loaded domain', '読み込んだドメイン')}: <span className="catalog-key">{view.name}</span></Box>
        {view.notice && <Alert type="success">{view.notice}</Alert>}
        {view.requiresIndexDocuments && <Alert type="warning">{t('The index configuration changed. Run IndexDocuments to deploy it.', '索引設定が変更されています。IndexDocuments を実行して反映してください。')}</Alert>}
        <Box>{view.docEndpoint ? <SpaceBetween size="xxs">
          <div>{t('Document endpoint', '文書エンドポイント')}: <span className="catalog-key">{view.docEndpoint}</span></div>
          <div>{t('Search endpoint', '検索エンドポイント')}: <span className="catalog-key">{view.searchEndpoint}</span></div></SpaceBetween>
          : t('No endpoints yet: run IndexDocuments once.', 'エンドポイントはまだありません。IndexDocuments を一度実行してください。')}</Box>
        <Table variant="embedded" items={view.fields} trackBy="name" columnDefinitions={columns}
          empty={<Box textAlign="center">{t('No index fields', '索引フィールドなし')}</Box>}/>
        <FormField label={t('New text field', '新しいテキストフィールド')} constraintText={t('3 to 64 characters: a-z, 0-9 and _, starting with a letter', '3〜64 文字（a-z、0-9、_。先頭は英字）')}>
          <Input value={field} disabled={busy} onChange={e => setField(e.detail.value)}/>
        </FormField>
        <Checkbox checked={returnable} disabled={busy} onChange={e => setReturnable(e.detail.checked)}>{t('Return the field in search results', '検索結果にフィールドを返す')}</Checkbox>
        <SpaceBetween direction="horizontal" size="s">
          <Button variant="primary" disabled={busy || !validFieldName(field)}
            onClick={() => act('DefineIndexField', {'IndexField.IndexFieldName': field, 'IndexField.IndexFieldType': 'text', 'IndexField.TextOptions.ReturnEnabled': String(returnable)},
              () => t('Field saved; it is pending.', 'フィールドを保存しました（保留中）。'))}>{t('Save field', 'フィールドを保存')}</Button>
          <Button disabled={busy} onClick={() => act('IndexDocuments', {},
            body => t('Deployed fields: ', '反映したフィールド: ') + (indexedFieldNames(body).join(', ') || t('none', 'なし')))}>{t('Run IndexDocuments', 'IndexDocuments を実行')}</Button>
        </SpaceBetween>
      </SpaceBetween>}
    </SpaceBetween>
  </Container>;
}
