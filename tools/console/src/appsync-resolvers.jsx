import React, {useCallback, useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import SpaceBetween from '@cloudscape-design/components/space-between';
import StatusIndicator from '@cloudscape-design/components/status-indicator';
import Table from '@cloudscape-design/components/table';
import {deleteResolver, listResolvers, readSchema, sequence, validTypeName} from './appsync-resolvers.mjs';

// The schema and the resolvers of one GraphQL API. The schema section and
// the resolver section load, fail and recover on their own: an error of one
// is never cleared by the other or by a success message.
export default function AppSyncResolvers({request, region, id, arn, busy, write, t}) {
  const [schema, setSchema] = useState(null);
  const [schemaLoading, setSchemaLoading] = useState(true);
  const [schemaError, setSchemaError] = useState('');
  const [typeInput, setTypeInput] = useState('Query');
  const [typeName, setTypeName] = useState('Query');
  const [resolvers, setResolvers] = useState([]);
  const [listLoading, setListLoading] = useState(true);
  const [listError, setListError] = useState('');
  const [deleteError, setDeleteError] = useState('');
  const [deleted, setDeleted] = useState('');
  const [deleting, setDeleting] = useState('');
  const schemaLoads = useRef(null), listLoads = useRef(null), pending = useRef(null), selectedType = useRef(typeName);
  selectedType.current = typeName;
  if (!schemaLoads.current) { schemaLoads.current = sequence(); listLoads.current = sequence(); }
  useEffect(() => () => { schemaLoads.current.stop(); listLoads.current.stop(); pending.current?.abort(); }, []);

  const loadSchema = useCallback(() => {
    setSchemaLoading(true); setSchemaError('');
    schemaLoads.current.run(signal => readSchema(request, region, {id, arn}, signal), outcome => {
      if (outcome.error) { setSchema(null); setSchemaError(outcome.error.message); } else setSchema(outcome.value);
      setSchemaLoading(false);
    });
  }, [request, region, id, arn]);
  const loadResolvers = useCallback(name => {
    // The rows of the previous type are removed before the new type is read.
    setResolvers([]); setListLoading(true); setListError('');
    listLoads.current.run(signal => listResolvers(request, region, {id, arn}, name, signal), outcome => {
      if (outcome.error) setListError(outcome.error.message); else setResolvers(outcome.value);
      setListLoading(false);
    });
  }, [request, region, id, arn]);
  useEffect(() => { loadSchema(); }, [loadSchema]);
  useEffect(() => { loadResolvers(typeName); }, [loadResolvers, typeName]);

  async function remove(row) {
    if (pending.current) return;
    const release = write();
    if (!release) return;
    const controller = new AbortController();
    pending.current = controller; setDeleteError(''); setDeleted(''); setDeleting(row.arn);
    try {
      await deleteResolver(request, region, {id, arn}, row, controller.signal);
      if (!controller.signal.aborted) setDeleted(row.typeName + '.' + row.fieldName);
    } catch (e) {
      if (!controller.signal.aborted) setDeleteError(e.message);
    } finally {
      if (pending.current === controller) pending.current = null;
      release();
      if (!controller.signal.aborted) {
        setDeleting('');
        // List the type that is selected now; the deleted row may belong to an earlier one.
        loadResolvers(selectedType.current);
      }
    }
  }

  const typeValid = validTypeName(typeInput);
  const working = busy || !!deleting;
  const status = !schema ? null
    : schema.status === 'SUCCESS' ? <StatusIndicator type="success">SUCCESS</StatusIndicator>
    : schema.status === 'FAILED' ? <StatusIndicator type="error">FAILED</StatusIndicator>
    : <StatusIndicator type="stopped">NOT_APPLICABLE</StatusIndicator>;
  return <SpaceBetween size="l">
    <Container header={<Header variant="h2"
      description={t('From GetSchemaCreationStatus and GetIntrospectionSchema. The simulator stores the schema; it serves no GraphQL endpoint and runs no query.',
        'GetSchemaCreationStatus と GetIntrospectionSchema の結果です。シミュレーターはスキーマを保存するだけで、GraphQL エンドポイントは提供せず、クエリも実行しません。')}
      actions={<Button iconName="refresh" disabled={schemaLoading} ariaLabel={t('Refresh schema', 'スキーマを更新')} onClick={loadSchema}/>}>
      {t('Schema', 'スキーマ')}</Header>}>
      <SpaceBetween size="s">
        {schemaError && <Alert type="error" header={t('The schema could not be read', 'スキーマを読み込めませんでした')}>{schemaError}</Alert>}
        {schemaLoading && <StatusIndicator type="loading">{t('Loading schema', 'スキーマを読み込み中')}</StatusIndicator>}
        {!schemaLoading && schema && <>
          <div><Box variant="awsui-key-label">{t('Last schema creation', '最後のスキーマ作成')}</Box>{status}</div>
          {schema.details && <div><Box variant="awsui-key-label">{t('Details', '詳細')}</Box>{schema.details}</div>}
          <div><Box variant="awsui-key-label">{t('Accepted definition', '受理された定義')}</Box>
            {schema.definition === null ? t('This API has no accepted schema.', 'この API には受理されたスキーマがありません。')
              : <pre className="catalog-json" tabIndex={0} aria-label={t('Schema definition', 'スキーマ定義')}>{schema.definition}</pre>}</div>
        </>}
      </SpaceBetween>
    </Container>
    <SpaceBetween size="s">
      {listError && <Alert type="error" header={t('The resolvers could not be listed', 'リゾルバーを一覧できませんでした')}>{listError}</Alert>}
      {deleteError && <Alert type="error" header={t('The resolver was not deleted', 'リゾルバーを削除できませんでした')}>{deleteError}</Alert>}
      {deleted && <Alert type="success" dismissible onDismiss={() => setDeleted('')} dismissAriaLabel={t('Dismiss', '閉じる')}>
        {t('Deleted resolver ', 'リゾルバーを削除しました: ')}<span className="catalog-key">{deleted}</span></Alert>}
      <form onSubmit={event => { event.preventDefault(); if (typeValid && !working) { if (typeInput === typeName) loadResolvers(typeName); else setTypeName(typeInput); } }}>
        <SpaceBetween direction="horizontal" size="xs" alignItems="end">
          <FormField label={t('Type name', '型名')} errorText={typeValid ? '' : t('Use letters, digits and underscores, not starting with a digit.', '英字・数字・アンダースコアを使い、数字で始めないでください。')}>
            <Input value={typeInput} disabled={working} onChange={({detail}) => setTypeInput(detail.value)} ariaLabel={t('Type name', '型名')}/>
          </FormField>
          <Button formAction="submit" disabled={!typeValid || working}>{t('List resolvers', 'リゾルバーを一覧')}</Button>
        </SpaceBetween>
      </form>
      <Table items={resolvers} trackBy="arn" wrapLines loading={listLoading} loadingText={t('Loading resolvers', 'リゾルバーを読み込み中')}
        ariaLabels={{tableLabel: t('Resolvers', 'リゾルバー')}}
        empty={<Box textAlign="center" color="inherit">{t('This type has no resolvers.', 'この型にリゾルバーはありません。')}</Box>}
        header={<Header variant="h2" counter={listLoading || listError ? undefined : '(' + resolvers.length + ')'}
          description={t('From ListResolvers for type ', '次の型に対する ListResolvers の結果です: ') + typeName + t('. Mapping templates and code are stored and never run.', '。マッピングテンプレートとコードは保存されるだけで実行されません。')}>
          {t('Resolvers', 'リゾルバー')}</Header>}
        columnDefinitions={[
          {id: 'field', header: t('Field', 'フィールド'), minWidth: 180, cell: row => <span className="catalog-key">{row.typeName + '.' + row.fieldName}</span>, isRowHeader: true},
          {id: 'source', header: t('Data source', 'データソース'), minWidth: 160, cell: row => row.dataSource},
          {id: 'language', header: t('Resolver language', 'リゾルバーの言語'), minWidth: 170, cell: row => row.language},
          {id: 'arn', header: 'ARN', minWidth: 320, cell: row => <span className="catalog-key">{row.arn}</span>},
          {id: 'actions', header: t('Actions', '操作'), minWidth: 130, cell: row => <Button disabled={working || listLoading} loading={deleting === row.arn}
            ariaLabel={t('Delete resolver ', 'リゾルバーを削除: ') + row.typeName + '.' + row.fieldName} onClick={() => remove(row)}>{t('Delete', '削除')}</Button>},
        ]}/>
    </SpaceBetween>
  </SpaceBetween>;
}
