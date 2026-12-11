import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import Header from '@cloudscape-design/components/header';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import {useLocale} from './i18n.jsx';
import {classifierRows, collectPages, jobRows, parseBody, requestFor} from './comprehend-classification.mjs';

// One list section: its own rows, loading state and error, so a failure of
// one list is never hidden by the other. A newer load aborts the older one.
function useList(request, region, op, items) {
  const [state, setState] = useState({rows: null, complete: true, busy: false, error: ''});
  const active = useRef(null);
  async function load() {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    setState(s => ({...s, busy: true, error: ''}));
    try {
      const out = await collectPages(async input => {
        const {path, options} = requestFor(op, input, region);
        const response = await request(path, {...options, signal: controller.signal});
        return parseBody(response.status, await response.text());
      }, items);
      if (active.current === controller) setState({rows: out.rows, complete: out.complete, busy: false, error: ''});
    } catch (e) {
      if (active.current === controller && !controller.signal.aborted) setState({rows: null, complete: true, busy: false, error: e.message});
    }
  }
  useEffect(() => {load(); return () => active.current?.abort();}, [region]);
  return [state, load];
}

// Read-only overview of trained classifiers and classification jobs. Both
// are created through the API; training and the job finish inside the call.
export default function ComprehendClassification({region, request}) {
  const {t} = useLocale();
  const [classifiers, loadClassifiers] = useList(request, region, 'ListDocumentClassifiers', 'DocumentClassifierPropertiesList');
  const [jobs, loadJobs] = useList(request, region, 'ListDocumentClassificationJobs', 'DocumentClassificationJobPropertiesList');
  const incomplete = t('The list stopped before its last page.', '最後のページの前で一覧が止まりました。');
  return <Container header={<Header variant="h2"
    description={t('Classifiers are the simulator\'s naive Bayes models trained from your local S3 data, not Amazon Comprehend models; jobs write output.tar.gz to local S3.', '分類子はローカル S3 のデータから学習したシミュレーター独自のナイーブベイズモデルで、Amazon Comprehend のモデルではありません。ジョブはローカル S3 に output.tar.gz を書き込みます。')}>
    {t('Document classifiers and classification jobs', 'ドキュメント分類子と分類ジョブ')}</Header>}>
    <SpaceBetween size="m">
      {classifiers.error && <Alert type="error" header={t('Classifiers could not be listed', '分類子を一覧できませんでした')}>{classifiers.error}</Alert>}
      {!classifiers.complete && <Alert type="warning">{incomplete}</Alert>}
      <Table variant="embedded" loading={classifiers.busy && !classifiers.rows} items={classifiers.rows ? classifierRows(classifiers.rows) : []} trackBy="arn"
        header={<Header variant="h3" counter={classifiers.rows ? '(' + classifiers.rows.length + ')' : undefined}
          actions={<Button iconName="refresh" ariaLabel={t('Refresh classifiers', '分類子を更新')} loading={classifiers.busy} onClick={loadClassifiers}/>}>{t('Document classifiers', 'ドキュメント分類子')}</Header>}
        empty={<Box textAlign="center">{t('No document classifiers', 'ドキュメント分類子なし')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Name / version', '名前 / バージョン'), cell: r => r.name, minWidth: 180},
          {id: 'status', header: t('Status', 'ステータス'), cell: r => r.status, minWidth: 110},
          {id: 'language', header: t('Language', '言語'), cell: r => r.language, minWidth: 90},
          {id: 'labels', header: t('Labels', 'ラベル数'), cell: r => r.labels === '' ? '-' : r.labels, minWidth: 90},
          {id: 'documents', header: t('Trained documents', '学習ドキュメント数'), cell: r => r.documents === '' ? '-' : r.documents, minWidth: 140},
          {id: 'submitted', header: t('Submitted', '送信日時'), cell: r => r.submitted, minWidth: 200},
          {id: 'message', header: t('Message', 'メッセージ'), cell: r => r.message || '-', minWidth: 220},
        ]}/>
      {jobs.error && <Alert type="error" header={t('Jobs could not be listed', 'ジョブを一覧できませんでした')}>{jobs.error}</Alert>}
      {!jobs.complete && <Alert type="warning">{incomplete}</Alert>}
      <Table variant="embedded" loading={jobs.busy && !jobs.rows} items={jobs.rows ? jobRows(jobs.rows) : []} trackBy="id"
        header={<Header variant="h3" counter={jobs.rows ? '(' + jobs.rows.length + ')' : undefined}
          actions={<Button iconName="refresh" ariaLabel={t('Refresh jobs', 'ジョブを更新')} loading={jobs.busy} onClick={loadJobs}/>}>{t('Classification jobs', '分類ジョブ')}</Header>}
        empty={<Box textAlign="center">{t('No classification jobs', '分類ジョブなし')}</Box>}
        columnDefinitions={[
          {id: 'name', header: t('Job name', 'ジョブ名'), cell: r => r.name || '-', minWidth: 140},
          {id: 'id', header: t('Job ID', 'ジョブ ID'), cell: r => r.id, minWidth: 280},
          {id: 'status', header: t('Status', 'ステータス'), cell: r => r.status, minWidth: 110},
          {id: 'classifier', header: t('Classifier', '分類子'), cell: r => r.classifier, minWidth: 160},
          {id: 'submitted', header: t('Submitted', '送信日時'), cell: r => r.submitted, minWidth: 200},
          {id: 'output', header: t('Output', '出力'), cell: r => r.output || r.message || '-', minWidth: 260},
        ]}/>
    </SpaceBetween>
  </Container>;
}
