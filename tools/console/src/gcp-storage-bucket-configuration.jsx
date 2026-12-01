import React, {useEffect, useState} from 'react';
import {useLocale} from './i18n.jsx';
import {BucketConfigurationError, readBucketConfiguration} from './gcp-storage-bucket-configuration.mjs';

const configurationErrors = {
  selection: ['The selected bucket could not be verified. Return to Buckets and select it again.', '選択したバケットを確認できませんでした。バケット一覧から選び直してください。'],
  metadata: ['The server returned invalid metadata for this bucket.', 'サーバーから返されたバケットのメタデータが不正です。'],
  request: ['Could not read this bucket’s configuration. Check access or refresh.', 'バケットの構成を読み取れませんでした。アクセス権を確認するか、更新してください。'],
};

export default function GCPBucketConfiguration({request, bucket, onBack}) {
  const {t} = useLocale();
  const [revision, setRevision] = useState(0);
  const [result, setResult] = useState(null);
  useEffect(() => {
    const controller = new AbortController();
    const stamp = {request, bucket, revision};
    readBucketConfiguration(request, bucket, controller.signal).then(
      data => { if (!controller.signal.aborted) setResult({...stamp, data}); },
      error => {
        if (!controller.signal.aborted) {
          setResult({...stamp, error: error instanceof BucketConfigurationError ? error.code : 'request'});
        }
      }
    );
    return () => controller.abort();
  }, [request, bucket, revision]);

  const current = result && result.request === request && result.bucket === bucket && result.revision === revision ? result : null;
  const data = current?.data;
  const fields = data && [
    [t('Bucket name', 'バケット名'), data.name],
    [t('Location', 'ロケーション'), data.location],
    [t('Default storage class', 'デフォルトのストレージクラス'), data.storageClass],
    [t('Project number', 'プロジェクト番号'), data.projectNumber],
    [t('Metageneration', 'メタ世代'), data.metageneration],
    [t('Created', '作成日時'), data.timeCreated],
    [t('Updated', '更新日時'), data.updated],
  ];
  return <div aria-busy={!current}>
    <div className="gcp-storage-toolbar">
      <button type="button" disabled={!current} onClick={() => setRevision(value => value + 1)}>{t('Refresh configuration', '構成を更新')}</button>
      <button type="button" onClick={onBack}>{t('Back to buckets', 'バケット一覧に戻る')}</button>
    </div>
    {!current && <p role="status">{t('Loading bucket configuration…', 'バケットの構成を読み込み中…')}</p>}
    {current?.error && <p className="gcp-storage-error" role="alert">{t(...(configurationErrors[current.error] || configurationErrors.request))}</p>}
    {fields && <dl className="gcp-storage-metadata">{fields.map(([label, value]) => <React.Fragment key={label}><dt>{label}</dt><dd>{value}</dd></React.Fragment>)}</dl>}
    <p>{t('Read-only local metadata. Location does not imply geographic replication, and bucket settings cannot be edited here.', '読み取り専用のローカルメタデータです。表示されるロケーションは実際の地理分散を示しません。ここでは構成を変更できません。')}</p>
  </div>;
}
