import React, {useCallback, useEffect, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import ColumnLayout from '@cloudscape-design/components/column-layout';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import KeyValuePairs from '@cloudscape-design/components/key-value-pairs';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import Tabs from '@cloudscape-design/components/tabs';
import {useLocale} from './i18n.jsx';
import {describeDefaultDocument, getDocumentVersion, listDocumentVersions, listOwnedDocuments} from './ssm-document-client.mjs';
import './ssm-documents.css';

function useRead(load) {
  const [revision, setRevision] = useState(0);
  const [result, setResult] = useState(null);
  useEffect(() => {
    if (!load) return;
    const controller = new AbortController();
    const finish = result => {
      if (!controller.signal.aborted) setResult({load, revision, ...result});
    };
    load(controller.signal).then(data => finish({data}), failure => finish({failure}));
    return () => controller.abort();
  }, [load, revision]);
  const visible = result?.load === load && result.revision === revision ? result : null;
  return {...visible, loading: Boolean(load && !visible), retry: () => setRevision(n => n + 1)};
}

function Result({result, children}) {
  const {t} = useLocale();
  if (result.loading) return <StatusIndicator type="loading">{t('Loading documents','ドキュメントを読み込み中')}</StatusIndicator>;
  if (result.failure) return <Alert type="error" header={t('Systems Manager could not read this request','Systems Manager の読み取りに失敗しました')}
    action={<Button onClick={result.retry}>{t('Retry','再試行')}</Button>}>{result.failure.message}</Alert>;
  return result.data !== undefined ? children(result.data) : null;
}

function StoredContent({item}) {
  const {t} = useLocale();
  return <Container header={<Header variant="h3">{t('Version ','バージョン ')}{item.id}</Header>}>
    <pre className="ssm-definition-content">{item.content}</pre>
  </Container>;
}

function ComparisonChoices({versions, get, choose}) {
  const {t, locale} = useLocale();
  const makeOption = item => ({
    value: item.id,
    label: 'v' + item.id + (item.isDefault ? t(' (default)','（デフォルト）') : ''),
    description: new Date(item.created * 1000).toLocaleString(locale === 'ja' ? 'ja-JP' : 'en-US'),
  });
  const options = versions.map(makeOption);
  const defaultId = versions.find(item => item.isDefault).id;
  const [leftId, setLeftId] = useState(defaultId);
  const [rightId, setRightId] = useState(versions.findLast(item => item.id !== defaultId)?.id);
  const left = options.find(option => option.value === leftId);
  const right = options.find(option => option.value === rightId);
  const open = ids => choose(ids.map(id => versions.find(item => item.id === id)));
  return <SpaceBetween size="s">
    <ColumnLayout columns={2}>
      <FormField label={t('Base version','比較元バージョン')}><Select options={options} selectedOption={left || null}
        onChange={({detail}) => {choose(null); setLeftId(detail.selectedOption.value);}} /></FormField>
      <FormField label={t('Compare with','比較対象')}><Select options={options} selectedOption={right || null}
        onChange={({detail}) => {choose(null); setRightId(detail.selectedOption.value);}} /></FormField>
    </ColumnLayout>
    {versions.length < 2 && <Box>{t('Only one version is stored.','保存されているバージョンは1つだけです。')}</Box>}
    <Button onClick={() => open([leftId,rightId])} disabled={!left || !right || leftId === rightId}>{t('Compare selected versions','選択したバージョンを比較')}</Button>
    <Button onClick={() => open([defaultId])}>{t('View default content','デフォルトの内容を表示')}</Button>
    {get.loading || get.failure || get.data ? <Result result={get}>{items =>
      <ColumnLayout columns={items.length}>{items.map(item => <StoredContent key={item.id} item={item}/>)}</ColumnLayout>
    }</Result> : null}
  </SpaceBetween>;
}

function DefaultDocumentMetadata({name, request, region}) {
  const {t, locale} = useLocale();
  const load = useCallback(signal => describeDefaultDocument(request, region, signal, name), [request, region, name]);
  const result = useRead(load);
  return <Result result={result}>{doc => {
    const created = new Date(doc.created * 1000);
    const fields = [
      [t('Default version','デフォルトバージョン'), doc.defaultVersion],
      [t('Latest version','最新バージョン'), doc.latestVersion],
      [t('Created','作成日時'), <time dateTime={created.toISOString()}>{created.toLocaleString(locale === 'ja' ? 'ja-JP' : 'en-US')}</time>],
      [t('Owner','所有者'), doc.owner],
      [t('Document type','ドキュメントタイプ'), doc.type],
      [t('Document format','ドキュメント形式'), doc.format],
      [t('Schema version','スキーマバージョン'), doc.schema],
      [t('Status','ステータス'), doc.status],
    ];
    return <Container header={<Header variant="h2">{t('Default version metadata','デフォルトバージョンの情報')}</Header>}>
      <SpaceBetween size="m">
        <KeyValuePairs columns={2} items={fields.map(([label, value]) => ({label, value}))}/>
        <KeyValuePairs columns={1} items={[{label:'SHA-256', value:<code className="ssm-metadata-hash">{doc.sha256}</code>}]}/>
        <Box color="text-body-secondary">{t('Active means the definition is saved. This view does not run it.',
          'Active は定義が保存済みであることを示します。この画面では実行されません。')}</Box>
      </SpaceBetween>
    </Container>;
  }}</Result>;
}

function DocumentDetails({name, request, region, onClose}) {
  const {t} = useLocale();
  const [tab, setTab] = useState('content');
  const [showHistory, setShowHistory] = useState(false);
  const [opened, setOpened] = useState(null);
  const loadVersions = useCallback(signal => listDocumentVersions(request, region, signal, name), [request, region, name]);
  const loadContent = useCallback(signal => Promise.all(opened.map(item => getDocumentVersion(request, region, signal, name, item.id, item.created))),
    [request, region, name, opened]);
  const versions = useRead(showHistory ? loadVersions : null);
  const get = useRead(opened ? loadContent : null);
  return <SpaceBetween size="m">
    <Header variant="h1" actions={<Button onClick={onClose}>{t('Back to documents','ドキュメント一覧へ戻る')}</Button>}>{name}</Header>
    <Tabs ariaLabel={t('Document views','ドキュメントの表示')} activeTabId={tab}
      onChange={({detail}) => setTab(detail.activeTabId)} tabs={[
        {id:'details', label:t('Details','詳細'), content:
          tab === 'details' ? <DefaultDocumentMetadata name={name} request={request} region={region}/> : null},
        // Keep the selected comparison paired with its already loaded content
        // while the separate Details tab is open.
        {id:'content', label:t('Content','コンテンツ'), contentRenderStrategy:'lazy', content:
          <SpaceBetween size="m">
            <Alert type="info">{t('These are stored document definitions. Opening them does not run their commands.','保存済みのドキュメント定義です。表示してもコマンドは実行されません。')}</Alert>
            <Button variant="primary" disabled={versions.loading} onClick={() => {setOpened(null); if (showHistory) versions.retry(); else setShowHistory(true);}}>
              {t('Compare versions','バージョンを比較')}
            </Button>
            <Result result={versions}>{items => <ComparisonChoices versions={items} get={get} choose={setOpened} />}</Result>
          </SpaceBetween>
        },
      ]} />
  </SpaceBetween>;
}

// The parent must remount on principal, region, or navigation changes.
export default function SSMDocuments({request, region}) {
  const {t} = useLocale();
  const [name, setName] = useState(null);
  const browse = useCallback(signal => listOwnedDocuments(request, region, signal), [request, region]);
  const result = useRead(name === null ? browse : null);
  if (name !== null)
    return <DocumentDetails key={name} name={name} request={request} region={region} onClose={() => {setName(null); result.retry();}} />;
  return <SpaceBetween size="m">
    <Header variant="h1" actions={<Button disabled={result.loading} onClick={result.retry}>{t('Refresh documents','ドキュメントを更新')}</Button>}>{t('Documents','ドキュメント')}</Header>
    <Tabs activeTabId="owned" tabs={[{id:'owned', label:t('Owned by me','自分が所有'), content:
      <Result result={result}>{items => <Table items={items} trackBy="id" wrapLines
        ariaLabels={{tableLabel:t('Owned documents','自分が所有するドキュメント')}}
        columnDefinitions={[{id:'name', header:t('Name','名前'), cell:item => <Button variant="inline-link" onClick={() => setName(item.id)}>{item.id}</Button>}]}
        empty={<Box>{t('No owned documents in this Region.','このリージョンに自分が所有するドキュメントはありません。')}</Box>}
      />}</Result>
    }]} />
  </SpaceBetween>;
}
